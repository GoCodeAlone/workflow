package module

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/pkg/sqlpool"
)

func TestConfiguredDatabaseSharedPoolOptions(t *testing.T) {
	db := NewConfiguredWorkflowDatabase("db", map[string]any{
		"driver": "pgx", "dsn": "postgres://localhost:5432/test", "maxOpenConns": int(3), "maxIdleConns": float64(2),
		"connMaxLifetime": "15s", "tls": map[string]any{"mode": "verify-full"},
	})
	if db.config.MaxOpenConns != 3 || db.config.MaxIdleConns != 2 || db.config.ConnMaxLifetime != 15*time.Second || db.config.TLS.Mode != "verify-full" {
		t.Fatal("configured option dropped")
	}
	if err := db.Init(CreateIsolatedApp(t)); err != nil {
		t.Fatal(err)
	}
	if err := db.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if db.DB().Stats().MaxOpenConnections != 3 {
		t.Fatal("actual DB pool cap lost")
	}
	if err := db.Stop(t.Context()); err != nil || db.DB() != nil {
		t.Fatalf("stop failed: %v", err)
	}
}

func TestConfiguredDatabaseInvalidEvenWithoutDSN(t *testing.T) {
	for _, raw := range []map[string]any{
		{"maxOpenConns": true}, {"maxOpenConns": -1}, {"maxOpenConns": 1.5}, {"maxOpenConns": math.Inf(1)},
		{"maxOpenConns": json.Number("999999999999999999999999")}, {"maxOpenConns": uint64(math.MaxUint64)},
		{"connMaxLifetime": "bad"}, {"connMaxLifetime": -time.Second}, {"tls": true},
		{"tls": map[string]any{"mode": "unsupported"}}, {"tls": map[string]any{"mode": true}},
		{"tls": map[string]any{"unknown": "foo"}}, {"driver": 5}, {"dsn": true},
	} {
		db := NewConfiguredWorkflowDatabase("db", raw)
		if err := db.Init(CreateIsolatedApp(t)); !errors.Is(err, sqlpool.ErrInvalidConfig) {
			t.Fatalf("invalid config admitted in Init: %v", err)
		}
		if err := db.Start(t.Context()); !errors.Is(err, sqlpool.ErrInvalidConfig) {
			t.Fatalf("invalid config admitted in empty-DSN Start: %v", err)
		}
		if _, err := db.Open(); !errors.Is(err, sqlpool.ErrInvalidConfig) || db.DB() != nil {
			t.Fatalf("invalid config admitted in Open: %v", err)
		}
	}
}

func TestDatabasePoolIntegerInput(t *testing.T) {
	for _, value := range []any{int(3), int64(3), uint64(3), float64(3), float32(3), json.Number("3")} {
		got, ok := parsePoolInteger(value)
		if !ok || got != 3 {
			t.Fatalf("valid integer rejected: %T", value)
		}
	}
}
