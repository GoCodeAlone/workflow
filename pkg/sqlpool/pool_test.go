package sqlpool

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func TestPoolLazyAndBounds(t *testing.T) {
	cfg, err := pgx.ParseConfig("postgres://localhost:5432/test?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		t.Error("lazy pool dialed unexpectedly")
		return nil, errors.New("unexpected dial")
	}
	token := stdlib.RegisterConnConfig(cfg)
	t.Cleanup(func() { stdlib.UnregisterConnConfig(token) })
	for _, driver := range []string{"pgx", "pgx/v5"} {
		db, err := Open(Config{Driver: driver, DSN: token, MaxOpenConns: 3, MaxIdleConns: 2, ConnMaxLifetime: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		if stats := db.Stats(); stats.MaxOpenConnections != 3 || stats.OpenConnections != 0 {
			t.Fatalf("bad lazy cap: %+v", stats)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := Validate(Config{Driver: "pgx", DSN: token, TLS: TLSConfig{Mode: "require"}}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatal("registered TLS overlay accepted")
	}
}

func TestStrictTLSURLOverlay(t *testing.T) {
	config := TLSConfig{Mode: "verify-full", CAFile: "/fake CA/path+name&x"}
	dsn, err := overlayTLS("postgres://localhost:5432/test?connect_timeout=5", config)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		t.Fatal(err)
	}
	if q.Get("sslmode") != "verify-full" || q.Get("sslrootcert") != config.CAFile || q.Get("connect_timeout") != "5" {
		t.Fatal("TLS overlay not exact")
	}
	for _, raw := range []string{
		"postgres://localhost/test?sslmode=disable",
		"postgres://localhost/test?sslmode=verify-full&%73slmode=verify-full",
		"postgres://localhost/test?SSLMode=verify-full",
		"postgres://localhost/test?sslrootcert=x&sslrootcert=y",
		"postgres://localhost/test?sslrootcert=x",
		"postgres://localhost/test?x=%GG",
		"postgres://localhost/test?x=1;y=2",
		"host=localhost dbname=test",
	} {
		t.Run(raw, func(t *testing.T) {
			if _, err := overlayTLS(raw, config); !errors.Is(err, ErrInvalidConfig) {
				t.Fatal("bad URL accepted")
			}
		})
	}
}

func requireEffectiveTLSRefusal(t *testing.T, config Config) {
	t.Helper()
	err := Validate(config)
	var typed *ConfigError
	if !errors.As(err, &typed) || typed.Field != "tls.mode" {
		t.Fatalf("expected effective TLS policy refusal, got %v", err)
	}
}

func TestEffectiveTLSModes(t *testing.T) {
	t.Setenv("PGSERVICE", "")
	t.Setenv("PGHOST", "localhost")
	for _, mode := range []string{"require", "verify-ca", "verify-full"} {
		for _, dsn := range []string{"postgres://localhost:5432/test", "postgres://localhost:5432,second.example:5432/test"} {
			if err := Validate(Config{Driver: "pgx", DSN: dsn, TLS: TLSConfig{Mode: mode}}); err != nil {
				t.Fatalf("valid secure policy %s: %v", mode, err)
			}
		}
		for _, dsn := range []string{"postgres://localhost/test?host=%2Ftmp", "postgres://localhost/test?host=localhost,%2Ftmp"} {
			requireEffectiveTLSRefusal(t, Config{Driver: "pgx", DSN: dsn, TLS: TLSConfig{Mode: mode}})
		}
	}
	t.Setenv("PGHOST", "/tmp")
	requireEffectiveTLSRefusal(t, Config{Driver: "pgx", DSN: "postgres:///test", TLS: TLSConfig{Mode: "require"}})
	t.Setenv("PGHOST", "localhost")
	serviceFile := filepath.Join(t.TempDir(), "pg_service.conf")
	if err := os.WriteFile(serviceFile, []byte("[test]\nhost=/tmp\nport=5432\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PGSERVICEFILE", serviceFile)
	requireEffectiveTLSRefusal(t, Config{Driver: "pgx", DSN: "postgres:///test?service=test", TLS: TLSConfig{Mode: "require"}})
}

func TestInvalidConfigAndRedaction(t *testing.T) {
	for _, cfg := range []Config{
		{MaxOpenConns: -1}, {MaxIdleConns: -1}, {ConnMaxLifetime: -time.Second}, {TLS: TLSConfig{Mode: "invalid"}},
		{Driver: "postgres", DSN: "postgres://localhost/test", TLS: TLSConfig{Mode: "verify-full"}},
		{Driver: "pgx", TLS: TLSConfig{Mode: "verify-full"}},
		{Driver: "pgx", DSN: "postgres://USERCANARY:PASSCANARY@HOSTCANARY/test?port=WRONGCANARY"},
		{Driver: "pgx", DSN: "postgres://USERCANARY:PASSCANARY@HOSTCANARY/test", TLS: TLSConfig{Mode: "verify-full", CAFile: "/PATHCANARY/missing"}},
	} {
		err := Validate(cfg)
		var typed *ConfigError
		if !errors.Is(err, ErrInvalidConfig) || !errors.As(err, &typed) {
			t.Fatalf("expected typed config refusal: %v", err)
		}
		if strings.Contains(fmt.Sprintf("%+v %#v", err, err), "CANARY") {
			t.Fatal("sensitive configuration escaped")
		}
		if errors.Unwrap(err) != ErrInvalidConfig {
			t.Fatal("raw cause retained")
		}
	}
	for _, cfg := range []Config{{}, {Driver: "postgres", DSN: "postgres://localhost/test?sslmode=require"}, {Driver: "pgx", DSN: "postgres://localhost/test?sslmode=require", TLS: TLSConfig{Mode: "disable"}}} {
		if err := Validate(cfg); err != nil {
			t.Fatalf("legacy no-overlay refused: %v", err)
		}
	}
}

func TestNoOverlayPreservesEffectiveTLS(t *testing.T) {
	for _, mode := range []string{"", "disable"} {
		raw := "postgres://localhost:5432/test?sslmode=require"
		dsn, config, err := prepare(Config{Driver: "pgx", DSN: raw, TLS: TLSConfig{Mode: mode}})
		if err != nil || dsn != raw || config == nil || config.TLSConfig == nil {
			t.Fatalf("legacy no-overlay changed TLS: %v", err)
		}
	}
}
