package module

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PostgresConn abstracts the database operations used by PostgresIaCStateStore.
type PostgresConn interface {
	UpsertState(ctx context.Context, state *IaCState) error
	GetState(ctx context.Context, name string) (*IaCState, error)
	ListRows(ctx context.Context) ([]*IaCState, error)
	DeleteRow(ctx context.Context, name string) (deleted bool, err error)
	AcquireAdvisoryLock(ctx context.Context, key int64) error
	// released reports whether ownership has been consumed, even after discard with an error.
	ReleaseAdvisoryLock(ctx context.Context, key int64) (released bool, err error)
	Close()
}

// PostgresIaCStateStore persists IaC state in a PostgreSQL table using pgx/v5.
// Locking uses pg_advisory_lock() for serialised access per resource.
type PostgresIaCStateStore struct {
	conn      PostgresConn
	mu        sync.Mutex
	held      map[string]int64 // resourceID -> advisory key
	acquiring map[string]struct{}
	releasing map[string]struct{}
}

// NewPostgresIaCStateStore creates a PostgreSQL-backed state store.
// dsn is a standard PostgreSQL connection string or DSN.
// The iac_resources table is created if it does not exist. The pool must
// have at least two connections; an advisory lock uses a dedicated session,
// and one connection is reserved for CRUD. Lock reports capacity exhaustion
// rather than waiting for a caller's own lock.
func NewPostgresIaCStateStore(ctx context.Context, dsn string) (*PostgresIaCStateStore, error) {
	if dsn == "" {
		return nil, fmt.Errorf("iac postgres state: dsn must not be empty")
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("iac postgres state: connect: %w", err)
	}
	conn, err := newPGXRealConn(pool)
	if err != nil {
		pool.Close()
		return nil, err
	}
	if err := conn.createTable(ctx); err != nil {
		conn.Close()
		return nil, fmt.Errorf("iac postgres state: create table: %w", err)
	}
	return &PostgresIaCStateStore{
		conn:      conn,
		held:      make(map[string]int64),
		acquiring: make(map[string]struct{}),
		releasing: make(map[string]struct{}),
	}, nil
}

// NewPostgresIaCStateStoreWithConn creates a store with an injected connection (for testing).
func NewPostgresIaCStateStoreWithConn(conn PostgresConn) *PostgresIaCStateStore {
	return &PostgresIaCStateStore{
		conn:      conn,
		held:      make(map[string]int64),
		acquiring: make(map[string]struct{}),
		releasing: make(map[string]struct{}),
	}
}

// GetState retrieves a state record by resource ID. Returns nil, nil when not found.
func (s *PostgresIaCStateStore) GetState(ctx context.Context, resourceID string) (*IaCState, error) {
	st, err := s.conn.GetState(ctx, resourceID)
	if err != nil {
		return nil, fmt.Errorf("iac postgres state: GetState %q: %w", resourceID, err)
	}
	return st, nil
}

// SaveState inserts or replaces a state record.
func (s *PostgresIaCStateStore) SaveState(ctx context.Context, state *IaCState) error {
	if state == nil {
		return fmt.Errorf("iac postgres state: SaveState: state must not be nil")
	}
	if state.ResourceID == "" {
		return fmt.Errorf("iac postgres state: SaveState: resource_id must not be empty")
	}
	if err := s.conn.UpsertState(ctx, state); err != nil {
		return fmt.Errorf("iac postgres state: SaveState %q: %w", state.ResourceID, err)
	}
	return nil
}

// ListStates returns all state records matching the provided key=value filter.
func (s *PostgresIaCStateStore) ListStates(ctx context.Context, filter map[string]string) ([]*IaCState, error) {
	rows, err := s.conn.ListRows(ctx)
	if err != nil {
		return nil, fmt.Errorf("iac postgres state: ListStates: %w", err)
	}
	var results []*IaCState
	for _, st := range rows {
		if matchesFilter(st, filter) {
			results = append(results, st)
		}
	}
	return results, nil
}

// DeleteState removes a state record by resource ID.
func (s *PostgresIaCStateStore) DeleteState(ctx context.Context, resourceID string) error {
	deleted, err := s.conn.DeleteRow(ctx, resourceID)
	if err != nil {
		return fmt.Errorf("iac postgres state: DeleteState %q: %w", resourceID, err)
	}
	if !deleted {
		return fmt.Errorf("iac postgres state: DeleteState %q: not found", resourceID)
	}
	return nil
}

// Lock acquires a PostgreSQL advisory lock for the resource.
func (s *PostgresIaCStateStore) Lock(ctx context.Context, resourceID string) error {
	s.mu.Lock()
	if _, held := s.held[resourceID]; held {
		s.mu.Unlock()
		return fmt.Errorf("iac postgres state: Lock %q: already locked", resourceID)
	}
	if s.acquiring == nil {
		s.acquiring = make(map[string]struct{})
	}
	if _, acquiring := s.acquiring[resourceID]; acquiring {
		s.mu.Unlock()
		return fmt.Errorf("iac postgres state: Lock %q: already locking", resourceID)
	}
	s.acquiring[resourceID] = struct{}{}
	s.mu.Unlock()

	key := advisoryKey(resourceID)
	if err := s.conn.AcquireAdvisoryLock(ctx, key); err != nil {
		s.mu.Lock()
		delete(s.acquiring, resourceID)
		s.mu.Unlock()
		return fmt.Errorf("iac postgres state: Lock %q: %w", resourceID, err)
	}

	s.mu.Lock()
	delete(s.acquiring, resourceID)
	s.held[resourceID] = key
	s.mu.Unlock()
	return nil
}

// Unlock releases the PostgreSQL advisory lock for the resource. This legacy
// resource-ID-only API cannot distinguish a stale caller arriving after a
// successor acquired the same resource; callers must coordinate that lifetime.
// Consumers needing acquisition-specific fencing should use postgreslock.Lease.
func (s *PostgresIaCStateStore) Unlock(ctx context.Context, resourceID string) error {
	s.mu.Lock()
	key, held := s.held[resourceID]
	if !held {
		s.mu.Unlock()
		return fmt.Errorf("iac postgres state: Unlock %q: not locked", resourceID)
	}
	if _, releasing := s.releasing[resourceID]; releasing {
		s.mu.Unlock()
		return fmt.Errorf("iac postgres state: Unlock %q: already unlocking", resourceID)
	}
	s.releasing[resourceID] = struct{}{}
	s.mu.Unlock()
	released, err := s.conn.ReleaseAdvisoryLock(ctx, key)
	s.mu.Lock()
	delete(s.releasing, resourceID)
	if released {
		delete(s.held, resourceID)
	}
	s.mu.Unlock()
	if err != nil {
		return fmt.Errorf("iac postgres state: Unlock %q: %w", resourceID, err)
	}
	if !released {
		return fmt.Errorf("iac postgres state: Unlock %q: advisory lock not released", resourceID)
	}
	return nil
}

// advisoryKey converts a string resource ID to a stable int64 for pg_advisory_lock.
func advisoryKey(resourceID string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(resourceID))
	return int64(h.Sum64() & 0x7FFFFFFFFFFFFFFF)
}

// CreateTableSQL is the DDL for the iac_resources table.
// Exported so tests can assert schema completeness.
const CreateTableSQL = `
CREATE TABLE IF NOT EXISTS iac_resources (
    name           TEXT PRIMARY KEY,
    type           TEXT NOT NULL DEFAULT '',
    provider       TEXT NOT NULL DEFAULT '',
    provider_ref   TEXT NOT NULL DEFAULT '',
    provider_id    TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL DEFAULT '',
    config_hash    TEXT NOT NULL DEFAULT '',
    applied_config JSONB NOT NULL DEFAULT '{}',
    outputs        JSONB NOT NULL DEFAULT '{}',
    dependencies   TEXT[] NOT NULL DEFAULT '{}',
    lifecycle      JSONB,
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
)`

// MigrateTableSQL is additive DDL for iac_resources tables created by older
// Workflow versions before provider metadata and config_hash were tracked.
var MigrateTableSQL = []string{
	`ALTER TABLE iac_resources ADD COLUMN IF NOT EXISTS provider TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE iac_resources ADD COLUMN IF NOT EXISTS provider_ref TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE iac_resources ADD COLUMN IF NOT EXISTS provider_id TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE iac_resources ADD COLUMN IF NOT EXISTS config_hash TEXT NOT NULL DEFAULT ''`,
	`ALTER TABLE iac_resources ADD COLUMN IF NOT EXISTS dependencies TEXT[] NOT NULL DEFAULT '{}'`,
	`ALTER TABLE iac_resources ADD COLUMN IF NOT EXISTS lifecycle JSONB`,
}

var migrateTableColumns = []string{
	"provider",
	"provider_ref",
	"provider_id",
	"config_hash",
	"dependencies",
	"lifecycle",
}

func (c *pgxRealConn) createTable(ctx context.Context) error {
	if _, err := c.pool.Exec(ctx, CreateTableSQL); err != nil {
		return err
	}
	existingColumns, err := c.iacResourceColumns(ctx)
	if err != nil {
		return err
	}
	for _, stmt := range migrateStatementsForExistingColumns(existingColumns) {
		if _, err := c.pool.Exec(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func (c *pgxRealConn) iacResourceColumns(ctx context.Context) (map[string]struct{}, error) {
	rows, err := c.pool.Query(ctx, `
		SELECT column_name
		FROM information_schema.columns
		WHERE table_schema = current_schema()
		  AND table_name = 'iac_resources'
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	columns := make(map[string]struct{})
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			return nil, err
		}
		columns[column] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return columns, nil
}

func migrateStatementsForExistingColumns(existingColumns map[string]struct{}) []string {
	if len(existingColumns) == 0 {
		return MigrateTableSQL
	}
	statements := make([]string, 0, len(MigrateTableSQL))
	for i, column := range migrateTableColumns {
		if _, ok := existingColumns[column]; !ok {
			statements = append(statements, MigrateTableSQL[i])
		}
	}
	return statements
}

func (c *pgxRealConn) UpsertState(ctx context.Context, st *IaCState) error {
	cfg, err := json.Marshal(st.Config)
	if err != nil {
		return err
	}
	out, err := json.Marshal(st.Outputs)
	if err != nil {
		return err
	}
	lifecycle, err := json.Marshal(st.Lifecycle)
	if err != nil {
		return err
	}
	dependencies := st.Dependencies
	if dependencies == nil {
		dependencies = []string{}
	}
	_, err = c.pool.Exec(ctx, `
		INSERT INTO iac_resources (name, type, provider, provider_ref, provider_id, config_hash, status, applied_config, outputs, dependencies, lifecycle, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NOW())
		ON CONFLICT (name) DO UPDATE SET
			type           = EXCLUDED.type,
			provider       = EXCLUDED.provider,
			provider_ref   = EXCLUDED.provider_ref,
			provider_id    = EXCLUDED.provider_id,
			config_hash    = EXCLUDED.config_hash,
			status         = EXCLUDED.status,
			applied_config = EXCLUDED.applied_config,
			outputs        = EXCLUDED.outputs,
			dependencies   = EXCLUDED.dependencies,
			lifecycle      = EXCLUDED.lifecycle,
			updated_at     = NOW()
	`, st.ResourceID, st.ResourceType, st.Provider, st.ProviderRef, st.ProviderID, st.ConfigHash, st.Status, string(cfg), string(out), dependencies, string(lifecycle))
	return err
}

func (c *pgxRealConn) GetState(ctx context.Context, name string) (*IaCState, error) {
	var st IaCState
	var cfgJSON, outJSON, lifecycleJSON string
	var createdAt, updatedAt time.Time
	var deps []string
	err := c.pool.QueryRow(ctx, `
		SELECT name, type, provider, provider_ref, provider_id, config_hash, status, applied_config::text, outputs::text, dependencies, created_at, updated_at, COALESCE(lifecycle::text, 'null')
		FROM iac_resources WHERE name = $1
	`, name).Scan(&st.ResourceID, &st.ResourceType, &st.Provider, &st.ProviderRef, &st.ProviderID, &st.ConfigHash, &st.Status,
		&cfgJSON, &outJSON, &deps, &createdAt, &updatedAt, &lifecycleJSON)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	st.Dependencies = append([]string(nil), deps...)
	st.CreatedAt = createdAt.UTC().Format(time.RFC3339Nano)
	st.UpdatedAt = updatedAt.UTC().Format(time.RFC3339Nano)
	if err := decodeIaCStatePayloads(&st, cfgJSON, outJSON, lifecycleJSON); err != nil {
		return nil, err
	}
	return &st, nil
}

func (c *pgxRealConn) ListRows(ctx context.Context) ([]*IaCState, error) {
	rows, err := c.pool.Query(ctx, `
		SELECT name, type, provider, provider_ref, provider_id, config_hash, status, applied_config::text, outputs::text, dependencies, COALESCE(lifecycle::text, 'null')
		FROM iac_resources
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanIaCStateRows(rows)
}

type iacStateRows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}

func scanIaCStateRows(rows iacStateRows) ([]*IaCState, error) {
	var results []*IaCState
	for rows.Next() {
		var st IaCState
		var cfgJSON, outJSON, lifecycleJSON string
		if err := rows.Scan(&st.ResourceID, &st.ResourceType, &st.Provider, &st.ProviderRef, &st.ProviderID, &st.ConfigHash, &st.Status, &cfgJSON, &outJSON, &st.Dependencies, &lifecycleJSON); err != nil {
			return nil, fmt.Errorf("scan iac_resources row: %w", err)
		}
		if err := decodeIaCStatePayloads(&st, cfgJSON, outJSON, lifecycleJSON); err != nil {
			return nil, err
		}
		results = append(results, &st)
	}
	return results, rows.Err()
}

func decodeIaCStatePayloads(st *IaCState, cfgJSON, outJSON, lifecycleJSON string) error {
	if err := json.Unmarshal([]byte(cfgJSON), &st.Config); err != nil {
		return fmt.Errorf("decode iac_resources %q applied_config: %w", st.ResourceID, err)
	}
	if err := json.Unmarshal([]byte(outJSON), &st.Outputs); err != nil {
		return fmt.Errorf("decode iac_resources %q outputs: %w", st.ResourceID, err)
	}
	if err := json.Unmarshal([]byte(lifecycleJSON), &st.Lifecycle); err != nil {
		return fmt.Errorf("decode iac_resources %q lifecycle: %w", st.ResourceID, err)
	}
	return nil
}

func (c *pgxRealConn) DeleteRow(ctx context.Context, name string) (bool, error) {
	tag, err := c.pool.Exec(ctx, `DELETE FROM iac_resources WHERE name = $1`, name)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}
