package store

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// Use database/sql's FromDB seam. SQLite performs all reads, writes and
// transaction boundaries. Only the first selected write commit reply is lost.
// Rollback is a separate positive control with the same outward error.
type optInCut struct {
	base             driver.Driver
	path             string
	rollback         bool
	reply            error
	inserts          atomic.Int32
	effectPrefix     string
	effects          atomic.Int32
	commits          atomic.Int32
	rollbackObserved atomic.Bool
}

func (c *optInCut) Driver() driver.Driver { return c.base }

func (c *optInCut) Connect(_ context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.path)
	if err != nil {
		return nil, err
	}
	return &optInConn{Conn: conn, cut: c}, nil
}

type optInConn struct {
	driver.Conn
	cut *optInCut
}

func (c *optInConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *optInConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	beginner, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("DLQ recovery fixture requires driver.ConnBeginTx")
	}
	tx, err := beginner.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &optInTx{Tx: tx, cut: c.cut}, nil
}

func (c *optInConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(q)), "INSERT") {
		c.cut.inserts.Add(1)
	}
	if c.cut.effectPrefix != "" && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(q)), c.cut.effectPrefix) {
		c.cut.effects.Add(1)
	}
	if e, ok := c.Conn.(driver.ExecerContext); ok {
		return e.ExecContext(ctx, q, args)
	}
	return nil, driver.ErrSkip
}

type optInTx struct {
	driver.Tx
	cut *optInCut
}

func (tx *optInTx) Commit() error {
	writes := tx.cut.inserts.Load()
	if tx.cut.effectPrefix != "" {
		writes = tx.cut.effects.Load()
	}
	if writes == 0 || tx.cut.commits.Add(1) != 1 {
		return tx.Tx.Commit()
	}
	finish := tx.Tx.Commit
	if tx.cut.rollback {
		finish = tx.Rollback
	}
	if err := finish(); err != nil {
		return err
	}
	tx.cut.rollbackObserved.Store(tx.cut.rollback)
	return tx.cut.reply
}

func optInPool(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	db.SetMaxOpenConns(1)
	return db
}

// Use different files and the same ID. Selecting one instance must not change
// another instance's duplicate handling or close its pool.
func TestDLQOptInSQLitePairing(t *testing.T) {
	for _, order := range []string{"legacy-first", "strict-first"} {
		t.Run(order, func(t *testing.T) {
			ctx := t.Context()
			open := func(strict bool) *SQLiteDLQStore {
				constructor := NewSQLiteDLQStore
				if strict {
					constructor = NewStrictSQLiteDLQStore
				}
				s, err := constructor(filepath.Join(t.TempDir(), "owned.db"))
				require.NoError(t, err)
				pool := s.db
				t.Cleanup(func() { require.NoError(t, pool.Close()) })
				return s
			}
			first := open(order == "strict-first")
			second := open(order != "strict-first")
			legacy, strict := first, second
			if order == "strict-first" {
				legacy, strict = second, first
			}
			id := uuid.New()
			for _, s := range []*SQLiteDLQStore{legacy, strict} {
				require.NoError(t, s.Add(ctx, &DLQEntry{ID: id, StepName: "one"}))
			}
			require.Error(t, legacy.Add(ctx, &DLQEntry{ID: id, StepName: "one"}))
			require.NoError(t, strict.Add(ctx, &DLQEntry{ID: id, StepName: "one"}))
			require.ErrorIs(t, strict.Add(ctx, &DLQEntry{ID: id, StepName: "two"}), ErrConflict)
			for _, s := range []*SQLiteDLQStore{first, second} {
				pool := s.db
				require.Equal(t, "one", optInGet(t, s, id).StepName)
				require.NoError(t, pool.PingContext(ctx))
				require.NoError(t, s.Close())
				require.Error(t, pool.PingContext(ctx))
				require.NoError(t, ctx.Err())
			}
		})
	}
}

func TestDLQOptInFromDB(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wrap     func(*sql.DB) (*SQLiteDLQStore, error)
		borrowed bool
	}{{"legacy", NewSQLiteDLQStoreFromDB, false}, {"strict", NewStrictSQLiteDLQStoreFromDB, true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			db := optInPool(t, filepath.Join(t.TempDir(), "owned.db"))
			s, err := tc.wrap(db)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, "CREATE TEMP TABLE pool_marker AS SELECT 42 AS n")
			require.NoError(t, err)
			row := makeDLQEntry("p", "s", "error", "type")
			require.NoError(t, s.Add(ctx, row))
			var id string
			require.NoError(t, db.QueryRowContext(ctx, "SELECT id FROM dlq_entries").Scan(&id))
			require.Equal(t, row.ID.String(), id)
			require.NoError(t, s.Close())
			if tc.borrowed {
				var marker int
				require.NoError(t, db.QueryRowContext(ctx, "SELECT n FROM pool_marker").Scan(&marker))
				require.Equal(t, 42, marker)
			} else {
				require.Error(t, db.PingContext(ctx))
			}
		})
	}
}

// This independent fixture database represents the producer's existing durable
// operation record. Never recover an operation ID from a DLQ search or rebuild
// intent from SQLite Get (which deliberately decodes JSON numbers as float64).
func optInIntent(t *testing.T, path string) *DLQEntry {
	t.Helper()
	db := optInPool(t, path)
	var data []byte
	err := db.QueryRowContext(t.Context(), "SELECT payload FROM operation").Scan(&data)
	require.NoError(t, db.Close())
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	require.NoError(t, err)
	var row DLQEntry
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	require.NoError(t, d.Decode(&row))
	require.NotEqual(t, uuid.Nil, row.ID)
	require.Equal(t, json.Number("9007199254740993"), row.Metadata["seq"])
	return &row
}

func optInOpen(t *testing.T, path string) *SQLiteDLQStore {
	t.Helper()
	s, err := NewStrictSQLiteDLQStore(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s
}

func optInAge(t *testing.T, s *SQLiteDLQStore, id uuid.UUID) {
	t.Helper()
	require.NoError(t, s.Resolve(t.Context(), id))
	result, err := s.db.ExecContext(t.Context(), "UPDATE dlq_entries SET updated_at='2001-01-01T00:00:00Z' WHERE id=?", id.String())
	require.NoError(t, err)
	n, err := result.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
}

func TestDLQOptInSQLiteRecovery(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"lost_commit", "retained"},
		{"confirmed_rollback", "rollback"},
		{"lost_identity", "missing producer"},
		{"conflicting_intent", "conflict"},
		{"invalid_evidence", "ambiguous"},
		{"intervening_purge", "purged"},
		{"unexplained_absence", "unknown"},
	} {
		name := tc.name
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			dir := t.TempDir()
			path, journal := filepath.Join(dir, "queue.db"), filepath.Join(dir, "producer.db")
			row := makeDLQEntry("p", "s", "err", "kind")
			row.Status = ""
			row.Metadata = map[string]any{"seq": json.Number("9007199254740993")}
			encoded, err := json.Marshal(row)
			require.NoError(t, err)
			producer := optInPool(t, journal)
			_, err = producer.ExecContext(ctx, "CREATE TABLE operation(payload BLOB NOT NULL, evidence TEXT)")
			require.NoError(t, err)
			_, err = producer.ExecContext(ctx, "INSERT INTO operation(payload) VALUES(?)", encoded)
			require.NoError(t, err)
			require.NoError(t, producer.Close())
			attempt := optInIntent(t, journal)
			require.Equal(t, row, attempt)
			// Seed the schema without injecting faults into initialization.
			initial := optInOpen(t, path)
			cut := &optInCut{base: initial.db.Driver(), path: path, rollback: name == "confirmed_rollback", reply: errors.New("synthetic lost transaction reply")}
			require.NoError(t, initial.Close())
			pool := sql.OpenDB(cut)
			t.Cleanup(func() { require.NoError(t, pool.Close()) })
			s, err := NewStrictSQLiteDLQStoreFromDB(pool)
			require.NoError(t, err)
			require.Zero(t, cut.commits.Load())
			require.Zero(t, cut.inserts.Load())
			err = s.Add(ctx, attempt)
			require.ErrorIs(t, err, cut.reply)
			require.NotErrorIs(t, err, ErrConflict)
			require.Equal(t, row, attempt)
			require.Equal(t, int32(1), cut.commits.Load(), "unknown outcome must not be retried")
			require.Equal(t, int32(1), cut.inserts.Load(), "one INSERT even if another attempt would roll back")
			require.NoError(t, s.Close())
			require.NoError(t, pool.Close())

			reopened := optInOpen(t, path)
			history := optInPool(t, journal)
			// A successful rollback observed inside the driver, not the public
			// error or the absence of a row, is the independent control.
			if cut.rollbackObserved.Load() {
				optInMissing(t, reopened, row.ID)
				_, err = history.ExecContext(ctx, "UPDATE operation SET evidence='rollback'")
				require.NoError(t, err)
			} else {
				optInPending(t, reopened, row)
			}
			// Disturbances before the owner can fence. The case label injects
			// the fault and never supplies the reconciliation decision.
			switch name {
			case "lost_identity":
				_, err = history.ExecContext(ctx, "DELETE FROM operation")
				require.NoError(t, err)
			case "conflicting_intent", "invalid_evidence":
				metadata := `{"seq":9007199254740992}`
				if name == "invalid_evidence" {
					metadata = `{"seq":1,"seq":9007199254740993}`
				}
				_, err = reopened.db.ExecContext(ctx, "UPDATE dlq_entries SET metadata=? WHERE id=?", metadata, row.ID.String())
				require.NoError(t, err)
			case "intervening_purge", "unexplained_absence":
				optInAge(t, reopened, row.ID)
				n, err := reopened.Purge(ctx, time.Hour)
				require.NoError(t, err)
				require.Equal(t, int64(1), n)
				if name == "intervening_purge" {
					_, err = history.ExecContext(ctx, "UPDATE operation SET evidence='purged'")
					require.NoError(t, err)
				}
			}
			require.NoError(t, history.Close())
			require.NoError(t, reopened.Close())
			current := optInOpen(t, path)
			decision, original := optInOwnerFence(t, ctx, path, journal, current, row.ID)
			require.Equal(t, tc.want, decision)
			switch decision {
			case "rollback":
				require.Equal(t, row, original)
				optInMissing(t, current, row.ID)
				require.NoError(t, current.Add(ctx, original))
				require.Equal(t, row.ID, original.ID)
				require.NoError(t, current.Close())
				current = optInOpen(t, path)
				optInPending(t, current, row)
			case "retained":
				require.Equal(t, row, original)
				optInPending(t, current, row)
			default:
				require.Nil(t, original, "no retryable input for a quarantined operation")
				return
			}

			// Both successful paths must preserve exact intent and lifecycle
			// through every replay, including the adjacent rounded integer.
			pending := optInReadRaw(t, current.db, row.ID)
			require.NotNil(t, pending)
			optInAge(t, current, row.ID)
			before := optInReadRaw(t, current.db, row.ID)
			require.NotNil(t, before)
			require.Equal(t, optInFields(t, row), before.intent)
			require.Equal(t, pending.created, before.created)
			require.Equal(t, pending.retry, before.retry)
			require.Equal(t, string(DLQStatusResolved), before.status)
			require.Equal(t, "2001-01-01T00:00:00Z", before.updated)
			require.True(t, before.resolved.Valid)
			resolved, err := time.Parse(time.RFC3339Nano, before.resolved.String)
			require.NoError(t, err)
			require.False(t, resolved.IsZero())
			unchanged := func() {
				t.Helper()
				require.Equal(t, before, optInReadRaw(t, current.db, row.ID))
			}
			replay := optInIntent(t, journal)
			require.NoError(t, current.Add(ctx, replay))
			require.Equal(t, row, replay)
			unchanged()
			rounded := optInIntent(t, journal)
			rounded.Metadata["seq"] = optInGet(t, current, row.ID).Metadata["seq"]
			require.Equal(t, float64(9007199254740992), rounded.Metadata["seq"])
			require.ErrorIs(t, current.Add(ctx, rounded), ErrConflict)
			unchanged()
			require.NoError(t, current.UpdateStatus(ctx, row.ID, DLQStatusResolved))
			unchanged()
			require.ErrorIs(t, current.Retry(ctx, row.ID), ErrConflict)
			unchanged()
			n, err := current.Purge(ctx, time.Hour)
			require.NoError(t, err)
			require.Equal(t, int64(1), n)
			optInMissing(t, current, row.ID)
		})
	}
}

type optInRawIntent struct {
	id, event, pipeline, step, message, kind, metadata string
	maxRetries                                         int
}

func optInFields(t *testing.T, row *DLQEntry) optInRawIntent {
	t.Helper()
	data, err := json.Marshal(row.Metadata)
	require.NoError(t, err)
	return optInRawIntent{row.ID.String(), string(row.OriginalEvent), row.PipelineName, row.StepName, row.ErrorMessage, row.ErrorType, string(data), row.MaxRetries}
}

type optInRaw struct {
	intent                   optInRawIntent
	retry                    int
	status, created, updated string
	resolved                 sql.NullString
}

func optInReadRaw(t *testing.T, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id uuid.UUID) *optInRaw {
	t.Helper()
	var r optInRaw
	var classes string
	a := &r.intent
	err := q.QueryRowContext(t.Context(), `
 SELECT id, original_event,pipeline_name,step_name,error_message,error_type,metadata,max_retries,
 retry_count,status,created_at,updated_at,resolved_at,
 typeof(id)||','||typeof(original_event)||','||typeof(pipeline_name)||','||typeof(step_name)||','||
 typeof(error_message)||','||typeof(error_type)||','||typeof(metadata)||','||typeof(max_retries)||','||
 typeof(retry_count)||','||typeof(status)||','||typeof(created_at)||','||typeof(updated_at)||','||typeof(resolved_at)
 FROM dlq_entries WHERE id=?`, id.String()).Scan(&a.id, &a.event, &a.pipeline, &a.step, &a.message, &a.kind, &a.metadata, &a.maxRetries,
		&r.retry, &r.status, &r.created, &r.updated, &r.resolved, &classes)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	require.NoError(t, err)
	resolution := "null"
	if r.resolved.Valid {
		resolution = "text"
	}
	require.Equal(t, "text,text,text,text,text,text,text,integer,integer,text,text,text,"+resolution, classes)
	return &r
}

func optInPending(t *testing.T, s *SQLiteDLQStore, row *DLQEntry) {
	t.Helper()
	raw := optInReadRaw(t, s.db, row.ID)
	require.NotNil(t, raw)
	require.Equal(t, optInFields(t, row), raw.intent)
	require.Equal(t, row.RetryCount, raw.retry)
	require.Equal(t, string(DLQStatusPending), raw.status)
	require.False(t, raw.resolved.Valid)
	require.Equal(t, raw.created, raw.updated)
	created, err := time.Parse(time.RFC3339Nano, raw.created)
	require.NoError(t, err)
	require.False(t, created.IsZero())
	got := optInList(t, s, row.ID)
	require.Equal(t, DLQStatusPending, got.Status)
	require.Equal(t, float64(9007199254740992), got.Metadata["seq"])
}

// Independent oracle only for this fixture's single-field producer JSON.
// Compare raw bytes, never the rounded Get value. This is not a general
// reconciliation algorithm or a claim of automatic recovery by the store.
func optInEvidence(t *testing.T, fence *sql.Tx, journal string) (string, *DLQEntry) {
	t.Helper()
	original := optInIntent(t, journal)
	if original == nil {
		return "missing producer", nil
	}
	record := optInPool(t, journal)
	var history sql.NullString
	require.NoError(t, record.QueryRowContext(t.Context(), "SELECT evidence FROM operation").Scan(&history))
	require.NoError(t, record.Close())
	raw := optInReadRaw(t, fence, original.ID)
	if raw == nil {
		switch history.String {
		case "rollback":
			return "rollback", original
		case "purged":
			return "purged", nil
		default:
			return "unknown", nil
		}
	}
	require.False(t, history.Valid)
	var fields, distinct int
	require.NoError(t, fence.QueryRowContext(t.Context(), "SELECT count(*),count(DISTINCT key) FROM json_each(?)", raw.intent.metadata).Scan(&fields, &distinct))
	if fields != distinct {
		return "ambiguous", nil
	}
	if raw.intent != optInFields(t, original) {
		return "conflict", nil
	}
	return "retained", original
}

// The owner holds a real SQLite writer fence while observing the fixture.
// BUSY establishes only exclusion. No competing write targets the damaged ID.
func optInOwnerFence(t *testing.T, ctx context.Context, path, journal string, s *SQLiteDLQStore, id uuid.UUID) (string, *DLQEntry) {
	t.Helper()
	witness := makeDLQEntry("witness", "s", "e", "t")
	require.NoError(t, s.Add(ctx, witness))
	optInAge(t, s, witness.ID)
	owner := optInPool(t, path)
	_, err := s.db.ExecContext(ctx, "PRAGMA busy_timeout=0")
	require.NoError(t, err)
	fence, err := owner.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer fence.Rollback()
	_, err = fence.ExecContext(ctx, "UPDATE dlq_entries SET status=status WHERE 0")
	require.NoError(t, err)
	// id is known to the test observer solely to detect side effects. The
	// decision itself may only use the reopened producer record and fenced row.
	before := optInReadRaw(t, fence, id)
	decision, original := optInEvidence(t, fence, journal)
	busy := func(err error) {
		var code interface{ Code() int }
		require.ErrorAs(t, err, &code)
		require.Equal(t, 5, code.Code()&255, "expected SQLite BUSY")
	}
	competing := &DLQEntry{ID: uuid.New(), PipelineName: "competing"}
	busy(s.Add(ctx, competing))
	require.Zero(t, competing.CreatedAt)
	n, err := s.Purge(ctx, time.Hour)
	busy(err)
	require.Zero(t, n)
	require.Equal(t, before, optInReadRaw(t, fence, id))
	require.NoError(t, fence.Rollback())
	require.Equal(t, DLQStatusResolved, optInGet(t, s, witness.ID).Status)
	// End fixture lock and prove the same writer can remove the unrelated
	// witness. The subject is pending or absent and never eligible for purge.
	n, err = s.Purge(ctx, time.Hour)
	require.NoError(t, err)
	require.Equal(t, int64(1), n)
	require.Equal(t, before, optInReadRaw(t, s.db, id))
	n, err = s.Count(ctx, DLQFilter{})
	require.NoError(t, err)
	if before == nil {
		require.Zero(t, n)
	} else {
		require.Equal(t, int64(1), n)
	}
	return decision, original
}
