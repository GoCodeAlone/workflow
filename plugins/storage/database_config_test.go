package storage

import (
	"errors"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/module"
	"github.com/GoCodeAlone/workflow/pkg/sqlpool"
)

// Shared case table invokes typed Go and the actual registered factory fed by
// Workflow's YAML parser. No network connection or database is created.
func TestDatabaseWorkflowTypedAndParsedYAMLPoolContract(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		typed      module.DatabaseConfig
		wantErr    bool
		cap        int
	}{
		{"bounded", `driver: pgx
      dsn: postgres://localhost:5432/test
      maxOpenConns: 3
      maxIdleConns: 2
      connMaxLifetime: 15s
      tls:
        mode: verify-full`, module.DatabaseConfig{Driver: "pgx", DSN: "postgres://localhost:5432/test", MaxOpenConns: 3, MaxIdleConns: 2, ConnMaxLifetime: 15 * time.Second, TLS: module.DatabaseTLSConfig{Mode: "verify-full"}}, false, 3},
		{"bad TLS", `driver: pgx
      dsn: postgres://localhost:5432/test?sslmode=disable
      tls:
        mode: verify-full`, module.DatabaseConfig{Driver: "pgx", DSN: "postgres://localhost:5432/test?sslmode=disable", TLS: module.DatabaseTLSConfig{Mode: "verify-full"}}, true, 0},
		{"invalid even empty DSN", "maxOpenConns: -1", module.DatabaseConfig{MaxOpenConns: -1}, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := config.LoadFromString("modules:\n  - name: db\n    type: database.workflow\n    config:\n      " + tc.yaml + "\n")
			if err != nil {
				t.Fatal(err)
			}
			cfg := parsed.Modules[0]
			fromYAML := New().ModuleFactories()[cfg.Type](cfg.Name, cfg.Config).(*module.WorkflowDatabase)
			fromGo := module.NewWorkflowDatabase("db", tc.typed)
			for _, db := range []*module.WorkflowDatabase{fromYAML, fromGo} {
				err := db.Start(t.Context())
				if tc.wantErr {
					if !errors.Is(err, sqlpool.ErrInvalidConfig) || db.DB() != nil {
						t.Fatalf("invalid configuration admitted: %v", err)
					}
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if db.DB().Stats().MaxOpenConnections != tc.cap {
					t.Fatal("actual pool cap dropped")
				}
				if err := db.Stop(t.Context()); err != nil || db.DB() != nil {
					t.Fatalf("close failed: %v", err)
				}
			}
		})
	}
}
