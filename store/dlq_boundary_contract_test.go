package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// The actual SQLite driver commits or rolls back before the fixture loses its
// reply. Neither an outward error nor a zero Purge count proves rollback.
func TestDLQTerminalSQLiteUnknownWriteOutcome(t *testing.T) {
	for _, operation := range []string{"resolve", "retry", "purge"} {
		for _, rollback := range []bool{false, true} {
			name := operation + "/lost-commit"
			if rollback {
				name = operation + "/confirmed-rollback"
			}
			t.Run(name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				path := filepath.Join(t.TempDir(), "queue.db")
				initial := optInOpen(t, path)
				ids := []uuid.UUID{uuid.New()}
				if operation == "purge" {
					ids = append(ids, uuid.New())
				}
				before := map[uuid.UUID]*optInRaw{}
				for _, id := range ids {
					row := dlqIntent()
					row.ID = id
					require.NoError(t, initial.Add(ctx, row))
					if operation == "purge" {
						optInAge(t, initial, id)
					}
					before[id] = optInReadRaw(t, initial.db, id)
					require.NotNil(t, before[id])
				}
				prefix := "UPDATE DLQ_ENTRIES SET STATUS=?"
				if operation == "purge" {
					prefix = "DELETE FROM DLQ_ENTRIES WHERE ID=?"
				}
				cut := &optInCut{base: initial.db.Driver(), path: path, rollback: rollback,
					reply: errors.New("synthetic lost write reply"), effectPrefix: prefix}
				require.NoError(t, initial.Close())
				pool := sql.OpenDB(cut)
				t.Cleanup(func() { require.NoError(t, pool.Close()) })
				s, err := NewStrictSQLiteDLQStoreFromDB(pool)
				require.NoError(t, err)
				require.Zero(t, cut.effects.Load())
				require.Zero(t, cut.commits.Load())
				switch operation {
				case "resolve":
					err = s.Resolve(ctx, ids[0])
				case "retry":
					err = s.Retry(ctx, ids[0])
				case "purge":
					var n int64
					n, err = s.Purge(ctx, time.Hour)
					require.Zero(t, n, "unknown commit cannot report successful purge")
				}
				require.ErrorIs(t, err, cut.reply)
				require.NotErrorIs(t, err, ErrConflict)
				require.EqualValues(t, 1, cut.commits.Load(), "never retry an unknown write")
				require.EqualValues(t, len(ids), cut.effects.Load())
				require.Zero(t, cut.inserts.Load())
				require.Equal(t, rollback, cut.rollbackObserved.Load())
				require.NoError(t, s.Close())
				require.NoError(t, pool.Close())

				reopened := optInOpen(t, path)
				for _, id := range ids {
					after := optInReadRaw(t, reopened.db, id)
					if rollback {
						require.Equal(t, before[id], after)
						continue
					}
					if operation == "purge" {
						require.Nil(t, after)
						continue
					}
					require.NotNil(t, after)
					want := *before[id]
					updated, err := time.Parse(time.RFC3339Nano, after.updated)
					require.NoError(t, err)
					old, err := time.Parse(time.RFC3339Nano, want.updated)
					require.NoError(t, err)
					require.False(t, updated.Before(old))
					want.updated = after.updated
					if operation == "resolve" {
						want.status = string(DLQStatusResolved)
						want.resolved = sql.NullString{String: after.updated, Valid: true}
					} else {
						want.status = string(DLQStatusRetrying)
						want.retry++
					}
					require.Equal(t, &want, after)
				}
			})
		}
	}
}

// SQLite itself rejects the second delete, after the first has executed in
// the same transaction. Both entries and the transactional witness must roll
// back, and a later explicit success proves that the connection is usable.
func TestDLQTerminalSQLitePurgeAtomicAbort(t *testing.T) {
	ctx := t.Context()
	s := optInOpen(t, filepath.Join(t.TempDir(), "queue.db"))
	ids := []uuid.UUID{uuid.New(), uuid.New()}
	before := map[uuid.UUID]*optInRaw{}
	for _, id := range ids {
		row := dlqIntent()
		row.ID = id
		require.NoError(t, s.Add(ctx, row))
		optInAge(t, s, id)
		before[id] = optInReadRaw(t, s.db, id)
		require.NotNil(t, before[id])
	}
	_, err := s.db.ExecContext(ctx, "CREATE TABLE delete_witness (n INTEGER NOT NULL)")
	require.NoError(t, err)
	_, err = s.db.ExecContext(ctx, "INSERT INTO delete_witness VALUES(0)")
	require.NoError(t, err)
	_, err = s.db.ExecContext(ctx, `CREATE TRIGGER abort_second_delete BEFORE DELETE ON dlq_entries BEGIN
		UPDATE delete_witness SET n=n+1;
		SELECT CASE WHEN (SELECT n FROM delete_witness)=2 THEN RAISE(ABORT,'synthetic second delete') END;
	END`)
	require.NoError(t, err)
	n, err := s.Purge(ctx, time.Hour)
	require.ErrorContains(t, err, "synthetic second delete")
	require.Zero(t, n)
	for _, id := range ids {
		require.Equal(t, before[id], optInReadRaw(t, s.db, id))
	}
	var witness int
	require.NoError(t, s.db.QueryRowContext(ctx, "SELECT n FROM delete_witness").Scan(&witness))
	require.Zero(t, witness)
	_, err = s.db.ExecContext(ctx, "DROP TRIGGER abort_second_delete")
	require.NoError(t, err)
	n, err = s.Purge(ctx, time.Hour)
	require.NoError(t, err)
	require.EqualValues(t, len(ids), n)
	for _, id := range ids {
		optInMissing(t, s, id)
	}
}

func TestDLQTerminalSQLiteTransitionAbort(t *testing.T) {
	ctx := t.Context()
	s := optInOpen(t, filepath.Join(t.TempDir(), "queue.db"))
	row := dlqIntent()
	require.NoError(t, s.Add(ctx, row))
	before := optInReadRaw(t, s.db, row.ID)
	require.NotNil(t, before)
	_, err := s.db.ExecContext(ctx, `CREATE TRIGGER abort_transition BEFORE UPDATE OF status ON dlq_entries
		WHEN NEW.status<>OLD.status BEGIN SELECT RAISE(ABORT,'synthetic status update'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, s.Resolve(ctx, row.ID), "synthetic status update")
	require.Equal(t, before, optInReadRaw(t, s.db, row.ID))
	_, err = s.db.ExecContext(ctx, "DROP TRIGGER abort_transition")
	require.NoError(t, err)
	require.NoError(t, s.Resolve(ctx, row.ID))
	after := optInReadRaw(t, s.db, row.ID)
	require.NotNil(t, after)
	require.Equal(t, before.intent, after.intent)
	require.Equal(t, before.created, after.created)
	require.Equal(t, string(DLQStatusResolved), after.status)
	require.True(t, after.resolved.Valid)
}

// Gate only the first real context.Err observation. Cancellation occurs
// after that observation and before the owned memory lock can be acquired.
// Do not depend on timing or claim an observed blocked mutex waiter.
type dlqFirstErrGate struct {
	context.Context
	once             sync.Once
	checked, proceed chan struct{}
}

func (c *dlqFirstErrGate) Err() error {
	err := c.Context.Err()
	c.once.Do(func() {
		close(c.checked)
		<-c.proceed
	})
	return err
}

func TestDLQTerminalMemoryCancellationBeforeWrite(t *testing.T) {
	for _, operation := range []string{"add", "resolve", "purge"} {
		t.Run(operation, func(t *testing.T) {
			s := NewStrictInMemoryDLQStore()
			row := dlqIntent()
			require.NoError(t, s.Add(t.Context(), row))
			if operation == "purge" {
				require.NoError(t, s.Resolve(t.Context(), row.ID))
				s.mu.Lock()
				s.entries[row.ID].UpdatedAt = time.Now().Add(-2 * time.Hour)
				s.mu.Unlock()
			}
			before := optInGet(t, s, row.ID)
			candidate := dlqIntent()
			candidate.ID = uuid.Nil
			want := dlqIntent()
			want.ID = uuid.Nil
			parent, cancel := context.WithCancel(t.Context())
			defer cancel()
			gate := &dlqFirstErrGate{Context: parent, checked: make(chan struct{}), proceed: make(chan struct{})}
			type result struct {
				n   int64
				err error
			}
			done := make(chan result, 1)
			s.mu.Lock()
			go func() {
				var r result
				switch operation {
				case "add":
					r.err = s.Add(gate, candidate)
				case "resolve":
					r.err = s.Resolve(gate, row.ID)
				case "purge":
					r.n, r.err = s.Purge(gate, time.Hour)
				}
				done <- r
			}()
			// Always release the fixture lock and gate, even on watchdog.
			select {
			case <-gate.checked:
				cancel()
				close(gate.proceed)
				s.mu.Unlock()
			case <-time.After(5 * time.Second):
				cancel()
				close(gate.proceed)
				s.mu.Unlock()
				t.Fatal("initial context observation not reached")
			}
			select {
			case result := <-done:
				require.ErrorIs(t, result.err, context.Canceled)
				require.Zero(t, result.n)
			case <-time.After(5 * time.Second):
				t.Fatal("cancelled operation did not return")
			}
			require.Equal(t, want, candidate)
			require.Equal(t, before, optInGet(t, s, row.ID))
			count, err := s.Count(t.Context(), DLQFilter{})
			require.NoError(t, err)
			require.EqualValues(t, 1, count)
		})
	}
}

// Exercise the exact SQLite purge writer and stored evidence, not just the
// timestamp parser. The cutoff is fixed and no wall-clock sleeps are needed.
func TestDLQTerminalSQLitePurgeTimestampAuthority(t *testing.T) {
	ctx := t.Context()
	s := optInOpen(t, filepath.Join(t.TempDir(), "queue.db"))
	cutoff := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, stamp string
		blob, purge bool
	}{
		{"old-z", "2020-01-01T23:59:59Z", false, true},
		{"old-offset", "2020-01-02T01:00:00+02:00", false, true},
		{"equal-offset", "2020-01-02T01:00:00+01:00", false, false},
		{"future", "2020-01-02T00:00:00.000000001Z", false, false},
		{"bad-date", "not-a-date", false, false},
		{"invalid-zone-hour", "2020-01-01T00:00:00+24:00", false, false},
		{"invalid-zone-minute", "2020-01-01T00:00:00+00:60", false, false},
		{"comma-fraction", "2020-01-01T00:00:00,1Z", false, false},
		{"overprecision", "2020-01-01T00:00:00.1234567890Z", false, false},
		{"zero-time", "0001-01-01T00:00:00Z", false, false},
		{"blob", "2020-01-01T23:59:59Z", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := dlqIntent()
			row.ID = uuid.New()
			require.NoError(t, s.Add(ctx, row))
			require.NoError(t, s.Resolve(ctx, row.ID))
			var err error
			if tc.blob {
				_, err = s.db.ExecContext(ctx, "UPDATE dlq_entries SET updated_at=CAST(? AS BLOB) WHERE id=?", tc.stamp, row.ID.String())
			} else {
				_, err = s.db.ExecContext(ctx, "UPDATE dlq_entries SET updated_at=? WHERE id=?", tc.stamp, row.ID.String())
			}
			require.NoError(t, err)
			// quote() preserves the storage class and exact value, including
			// BLOB evidence deliberately outside the text-only read helper.
			snapshot := func() [13]string {
				t.Helper()
				var data [13]string
				err := s.db.QueryRowContext(ctx, `SELECT quote(id),quote(original_event),quote(pipeline_name),
					quote(step_name),quote(error_message),quote(error_type),quote(metadata),quote(max_retries),
					quote(retry_count),quote(status),quote(created_at),quote(updated_at),quote(resolved_at)
					FROM dlq_entries WHERE id=?`, row.ID.String()).Scan(&data[0], &data[1], &data[2], &data[3],
					&data[4], &data[5], &data[6], &data[7], &data[8], &data[9], &data[10], &data[11], &data[12])
				require.NoError(t, err)
				return data
			}
			before := snapshot()
			n, err := s.purgeBefore(ctx, cutoff)
			require.NoError(t, err)
			if tc.purge {
				require.EqualValues(t, 1, n)
				optInMissing(t, s, row.ID)
			} else {
				require.Zero(t, n)
				require.Equal(t, before, snapshot())
				var kind string
				require.NoError(t, s.db.QueryRowContext(ctx, "SELECT typeof(updated_at) FROM dlq_entries WHERE id=?", row.ID.String()).Scan(&kind))
				if tc.blob {
					require.Equal(t, "blob", kind)
				} else {
					require.Equal(t, "text", kind)
				}
			}
			// Remove only this fixture before the next independent leaf.
			_, err = s.db.ExecContext(ctx, "DELETE FROM dlq_entries WHERE id=?", row.ID.String())
			require.NoError(t, err)
		})
	}
}
