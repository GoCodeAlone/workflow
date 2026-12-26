package module

import (
	"errors"
	"github.com/GoCodeAlone/workflow/pkg/sqlpool"
	"testing"

	"github.com/GoCodeAlone/workflow/pkg/tlsutil"
)

func TestRedisCacheConfig_TLSField(t *testing.T) {
	cfg := RedisCacheConfig{
		Address: "localhost:6380",
		TLS: tlsutil.TLSConfig{
			Enabled:    true,
			SkipVerify: true,
		},
	}
	if !cfg.TLS.Enabled {
		t.Error("expected TLS.Enabled to be true")
	}
}

func TestKafkaBroker_SetTLSConfig(t *testing.T) {
	broker := NewKafkaBroker("test-kafka")
	broker.SetTLSConfig(KafkaTLSConfig{
		TLSConfig: tlsutil.TLSConfig{
			Enabled:    true,
			SkipVerify: true,
		},
		SASL: KafkaSASLConfig{
			Mechanism: "PLAIN",
			Username:  "user",
			Password:  "pass",
		},
	})

	broker.mu.RLock()
	defer broker.mu.RUnlock()
	if !broker.tlsCfg.Enabled {
		t.Error("expected TLS enabled")
	}
	if broker.tlsCfg.SASL.Mechanism != "PLAIN" {
		t.Errorf("expected PLAIN, got %s", broker.tlsCfg.SASL.Mechanism)
	}
}

func TestNATSBroker_SetTLSConfig(t *testing.T) {
	broker := NewNATSBroker("test-nats")
	broker.SetTLSConfig(tlsutil.TLSConfig{
		Enabled:    true,
		SkipVerify: true,
	})

	broker.mu.RLock()
	defer broker.mu.RUnlock()
	if !broker.tlsCfg.Enabled {
		t.Error("expected TLS enabled")
	}
}

func TestHTTPServer_SetTLSConfig(t *testing.T) {
	srv := NewStandardHTTPServer("test", ":8443")
	srv.SetTLSConfig(HTTPServerTLSConfig{
		Mode: "manual",
		Manual: tlsutil.TLSConfig{
			CertFile: "/tmp/cert.pem",
			KeyFile:  "/tmp/key.pem",
		},
	})
	if srv.tlsCfg.Mode != "manual" {
		t.Errorf("expected mode 'manual', got %q", srv.tlsCfg.Mode)
	}
}

func TestDatabaseConfig_TLSField(t *testing.T) {
	// A configured secure PGX URL opens lazily using the shared pool policy.
	db := NewWorkflowDatabase("test-db", DatabaseConfig{Driver: "pgx", DSN: "postgres://localhost:5432/mydb", TLS: DatabaseTLSConfig{Mode: "verify-full"}})
	if _, err := db.Open(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
}

func TestDatabaseConfig_TLSDisabled(t *testing.T) {
	db := NewWorkflowDatabase("test-db", DatabaseConfig{Driver: "pgx", DSN: "postgres://localhost:5432/mydb?sslmode=require", TLS: DatabaseTLSConfig{Mode: "disable"}})
	if _, err := db.Open(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
}

func TestDatabaseConfig_TLSDefault(t *testing.T) {
	db := NewWorkflowDatabase("test-db", DatabaseConfig{Driver: "pgx", DSN: "postgres://localhost:5432/mydb"})
	if _, err := db.Open(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
}

func TestDatabaseConfig_TLS_ExistingQueryString(t *testing.T) {
	db := NewWorkflowDatabase("test-db", DatabaseConfig{Driver: "pgx", DSN: "postgres://localhost:5432/mydb?connect_timeout=10", TLS: DatabaseTLSConfig{Mode: "require"}})
	if _, err := db.Open(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
}

func TestDatabaseConfig_TLSConflictsRefused(t *testing.T) {
	for _, cfg := range []DatabaseConfig{
		{Driver: "pgx", DSN: "postgres://localhost:5432/mydb?sslmode=disable", TLS: DatabaseTLSConfig{Mode: "verify-full"}},
		{Driver: "postgres", DSN: "postgres://localhost:5432/mydb", TLS: DatabaseTLSConfig{Mode: "verify-full"}},
	} {
		db := NewWorkflowDatabase("test-db", cfg)
		if _, err := db.Open(); !errors.Is(err, sqlpool.ErrInvalidConfig) || db.DB() != nil {
			t.Fatalf("invalid TLS accepted: %v", err)
		}
	}
}
