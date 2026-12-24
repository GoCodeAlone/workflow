package workflow

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoCodeAlone/modular"
	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/module"
	pluginpipeline "github.com/GoCodeAlone/workflow/plugins/pipelinesteps"
	pluginstorage "github.com/GoCodeAlone/workflow/plugins/storage"
)

type sqliteContractFixture struct {
	ctx      context.Context
	dbPath   string
	dsn      string
	observer *sql.DB
}

func newSQLiteContractFixture(t *testing.T) sqliteContractFixture {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)

	dbPath := filepath.Join(t.TempDir(), "sqlite-contract.db")
	// Model an existing pre-upgrade rollback-journal file. The shorthand DSN
	// historically did not configure modernc SQLite; v1.55+ now applies it.
	legacy, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy sqlite file: %v", err)
	}
	t.Cleanup(func() { _ = legacy.Close() })

	schema := `
		CREATE TABLE records (
			id TEXT PRIMARY KEY,
			state TEXT NOT NULL,
			big_int INTEGER NOT NULL DEFAULT 0,
			ratio REAL NOT NULL DEFAULT 0,
			flag INTEGER NOT NULL DEFAULT 0,
			note TEXT,
			raw_blob BLOB NOT NULL DEFAULT X'',
			opt_blob BLOB,
			details TEXT NOT NULL DEFAULT '{}'
		);
		INSERT INTO records (id, state, big_int, ratio, flag, note, raw_blob, opt_blob, details) VALUES
			('seed',    'pending', 9007199254740993, -12.75, 1, 'hello-utf8-✓', X'', NULL, '{"kind":"synthetic","n":256}'),
			('blocked', 'pending', 0,                0.0,    0, NULL,           X'', NULL, '{}'),
			('failure', 'pending', 1,                1.5,    1, '',             X'', NULL, '{}'),
			('ignored', 'pending', 2,                2.5,    0, 'keep',         X'', NULL, '{}'),
			('cached',  'pending', 42,               3.25,   1, 'cached-value', X'', NULL, '{}'),
			('marker',  'pending', 3,                0.0,    0, NULL, X'', NULL, '{}');
	`
	if _, err := legacy.ExecContext(ctx, schema); err != nil {
		t.Fatalf("init sqlite fixture schema: %v", err)
	}
	var beforeJournal string
	if err := legacy.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&beforeJournal); err != nil || beforeJournal != "delete" {
		t.Fatalf("legacy journal mode = %q err=%v, want delete", beforeJournal, err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}

	dsn := dbPath + "?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=ON"
	observer, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open observer sqlite: %v", err)
	}
	observer.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := observer.Close(); err != nil {
			t.Errorf("close observer sqlite: %v", err)
		}
	})

	return sqliteContractFixture{
		ctx:      ctx,
		dbPath:   dbPath,
		dsn:      dsn,
		observer: observer,
	}
}

type sqliteContractCommand struct {
	name   string
	kind   string // "exec" or "query"
	sql    string
	params int
}

type sqliteContractResult struct {
	affected int64
	rows     []map[string]any
}

type sqliteContractCall func(ctx context.Context, cmd sqliteContractCommand, args ...any) (sqliteContractResult, error)

var sqliteContractCommands = []sqliteContractCommand{
	{
		name:   "insert_record",
		kind:   "exec",
		sql:    "INSERT INTO records (id, state, big_int, ratio, flag, note, raw_blob, opt_blob, details) VALUES (?, ?, ?, ?, ?, ?, X'', NULL, ?)",
		params: 7,
	},
	{
		name:   "update_state",
		kind:   "exec",
		sql:    "UPDATE records SET state = ? WHERE id = ?",
		params: 2,
	},
	{
		name:   "select_by_id",
		kind:   "query",
		sql:    "SELECT id, state, big_int, ratio, flag, note, raw_blob, opt_blob, details FROM records WHERE id = ?",
		params: 1,
	},
	{
		name:   "select_by_prefix",
		kind:   "query",
		sql:    "SELECT id, state, big_int FROM records WHERE id LIKE ? ORDER BY big_int ASC",
		params: 1,
	},
}

func runSQLiteQueryContract(
	t *testing.T,
	f sqliteContractFixture,
	db *sql.DB,
	call sqliteContractCall,
	reopen func(t *testing.T) sqliteContractCall,
) {
	t.Helper()

	t.Run("shorthand-pragmas-on-two-physical-connections", func(t *testing.T) {
		// Holding the first connection while acquiring the second prevents
		// database/sql from recycling the same physical session.
		ctx, cancel := context.WithTimeout(f.ctx, 3*time.Second)
		defer cancel()
		first, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer first.Close()
		second, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer second.Close()
		for i, conn := range []*sql.Conn{first, second} {
			var mode, state string
			var busy, foreignKeys int
			if err = conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
				t.Fatal(err)
			}
			if err = conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busy); err != nil {
				t.Fatal(err)
			}
			if err = conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
				t.Fatal(err)
			}
			if err = conn.QueryRowContext(ctx, "SELECT state FROM records WHERE id='seed'").Scan(&state); err != nil {
				t.Fatal(err)
			}
			if mode != "wal" || busy != 5000 || foreignKeys != 1 || state != "pending" {
				t.Fatalf("connection %d: journal=%q busy=%d foreign_keys=%d state=%q", i, mode, busy, foreignKeys, state)
			}
		}
	})

	t.Run("typed-roundtrip-and-empty-blob-vs-null", func(t *testing.T) {
		res, err := call(f.ctx, sqliteContractCommands[2], "seed")
		if err != nil || len(res.rows) != 1 {
			t.Fatalf("select seed: rows=%v err=%v", res.rows, err)
		}
		row := res.rows[0]
		if row["state"] != "pending" {
			t.Errorf("state = %v, want pending", row["state"])
		}
		if row["big_int"] != int64(9007199254740993) {
			t.Errorf("big_int = %#v (%T), want int64(9007199254740993)", row["big_int"], row["big_int"])
		}
		if row["ratio"] != float64(-12.75) {
			t.Errorf("ratio = %#v, want -12.75", row["ratio"])
		}
		if row["note"] != "hello-utf8-✓" {
			t.Errorf("note = %#v, want hello-utf8-✓", row["note"])
		}
		// modernc.org/sqlite v1.63+ returns empty BLOB as non-nil []byte{} rather than nil.
		// WorkflowDatabase converts []byte via parseJSONBytesOrString -> "" while NULL stays nil.
		if row["raw_blob"] != "" {
			t.Errorf("empty BLOB raw_blob = %#v (%T), want empty string (not nil)", row["raw_blob"], row["raw_blob"])
		}
		if row["opt_blob"] != nil {
			t.Errorf("NULL opt_blob = %#v, want nil", row["opt_blob"])
		}

		// Insert a fresh row with values outside 0..255 and read back.
		ins, err := call(f.ctx, sqliteContractCommands[0], "crud", "created", "-999999", "4.5", "1", "fresh", `{"ok":true}`)
		if err != nil || ins.affected != 1 {
			t.Fatalf("insert crud: affected=%d err=%v", ins.affected, err)
		}
		got, err := call(f.ctx, sqliteContractCommands[2], "crud")
		if err != nil || len(got.rows) != 1 {
			t.Fatalf("select crud: rows=%v err=%v", got.rows, err)
		}
		if got.rows[0]["big_int"] != int64(-999999) || got.rows[0]["raw_blob"] != "" || got.rows[0]["opt_blob"] != nil {
			t.Fatalf("unexpected crud row: %#v", got.rows[0])
		}
	})

	t.Run("constraint-violation-rejected", func(t *testing.T) {
		if _, err := call(f.ctx, sqliteContractCommands[0], "seed", "dup", "0", "0", "0", "dup", `{}`); err == nil {
			t.Fatal("duplicate primary key must fail")
		}
		got, err := call(f.ctx, sqliteContractCommands[2], "seed")
		if err != nil || len(got.rows) != 1 || got.rows[0]["state"] != "pending" {
			t.Fatalf("existing seed row corrupted after failed insert: %v, err=%v", got.rows, err)
		}
	})

	t.Run("lock-contention-honors-context-cancellation-and-recovers", func(t *testing.T) {
		// Hold a real SQLite RESERVED/EXCLUSIVE write lock from the observer connection.
		tx, err := f.observer.BeginTx(f.ctx, nil)
		if err != nil {
			t.Fatalf("observer begin: %v", err)
		}
		if _, err := tx.ExecContext(f.ctx, "UPDATE records SET state = 'observer-locked' WHERE id = 'blocked'"); err != nil {
			_ = tx.Rollback()
			t.Fatalf("observer lock update: %v", err)
		}

		// With busy_timeout(5000), a canceled context must return promptly (<2s),
		// exercising modernc.org/sqlite's context-aware busy wait.
		shortCtx, cancel := context.WithTimeout(f.ctx, 150*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err = call(shortCtx, sqliteContractCommands[1], "should-cancel", "blocked")
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			_ = tx.Rollback()
			t.Fatalf("contending write must report deadline, got %v", err)
		}
		if elapsed > 2*time.Second {
			_ = tx.Rollback()
			t.Fatalf("canceled write waited %v (appears to have ignored context and hit busy_timeout)", elapsed)
		}

		if err := tx.Rollback(); err != nil {
			t.Fatalf("observer rollback: %v", err)
		}

		// Never overwrite the canceled row with a recovery write: that could
		// hide a late mutation. Verify the original row, settle a different
		// row, and verify both now and again after restart.
		got, err := call(f.ctx, sqliteContractCommands[2], "blocked")
		if err != nil || len(got.rows) != 1 || got.rows[0]["state"] != "pending" {
			t.Fatalf("canceled row = %v, err=%v", got.rows, err)
		}
		upd, err := call(f.ctx, sqliteContractCommands[1], "recovered", "marker")
		if err != nil || upd.affected != 1 {
			t.Fatalf("recovery update failed: affected=%d err=%v", upd.affected, err)
		}
		got, err = call(f.ctx, sqliteContractCommands[2], "blocked")
		if err != nil || len(got.rows) != 1 || got.rows[0]["state"] != "pending" {
			t.Fatalf("canceled row after independent recovery = %v, err=%v", got.rows, err)
		}

	})

	t.Run("concurrent-wal-reads-and-writes", func(t *testing.T) {
		const writers = 6
		const readers = 4
		var wg sync.WaitGroup
		errCh := make(chan error, writers+readers)

		for i := range writers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				id := fmt.Sprintf("conc-%02d", idx)
				res, err := call(f.ctx, sqliteContractCommands[0], id, "written", strconv.Itoa(1000+idx), "1.25", "1", "ok", `{"conc":true}`)
				if err != nil || res.affected != 1 {
					errCh <- fmt.Errorf("writer %d: affected=%d err=%v", idx, res.affected, err)
				}
			}(i)
		}
		for r := range readers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				for range 5 {
					if _, err := call(f.ctx, sqliteContractCommands[3], "conc-%"); err != nil {
						errCh <- fmt.Errorf("reader %d: %w", idx, err)
						return
					}
				}
			}(r)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Error(err)
		}

		got, err := call(f.ctx, sqliteContractCommands[3], "conc-%")
		if err != nil || len(got.rows) != writers {
			t.Fatalf("concurrent writes persisted = %d (err=%v), want %d", len(got.rows), err, writers)
		}
	})

	t.Run("restart-preserves-persisted-rows", func(t *testing.T) {
		reopened := reopen(t)
		gotSeed, err := reopened(f.ctx, sqliteContractCommands[2], "seed")
		if err != nil || len(gotSeed.rows) != 1 || gotSeed.rows[0]["big_int"] != int64(9007199254740993) || gotSeed.rows[0]["raw_blob"] != "" || gotSeed.rows[0]["opt_blob"] != nil {
			t.Fatalf("seed row after restart = %v (err=%v)", gotSeed.rows, err)
		}
		gotBlocked, err := reopened(f.ctx, sqliteContractCommands[2], "blocked")
		if err != nil || len(gotBlocked.rows) != 1 || gotBlocked.rows[0]["state"] != "pending" {
			t.Fatalf("blocked row after restart = %v (err=%v)", gotBlocked.rows, err)
		}
		gotMarker, err := reopened(f.ctx, sqliteContractCommands[2], "marker")
		if err != nil || len(gotMarker.rows) != 1 || gotMarker.rows[0]["state"] != "recovered" {
			t.Fatalf("marker after restart = %v (err=%v)", gotMarker.rows, err)
		}
		// Journal mode is a persistent file property, not just per-query
		// state. Re-open without shorthand and verify the actual mode.
		plain, err := sql.Open("sqlite", f.dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer plain.Close()
		var mode string
		if err := plain.QueryRowContext(f.ctx, "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
			t.Fatalf("plain reopened journal = %q err=%v, want wal", mode, err)
		}

		gotConc, err := reopened(f.ctx, sqliteContractCommands[3], "conc-%")
		if err != nil || len(gotConc.rows) != 6 {
			t.Fatalf("conc rows after restart = %d (err=%v), want 6", len(gotConc.rows), err)
		}
	})
}

func openGoSQLiteWorkflowDB(t *testing.T, dsn string) *module.WorkflowDatabase {
	t.Helper()
	db := module.NewWorkflowDatabase("sqlite-contract", module.DatabaseConfig{
		Driver:       "sqlite",
		DSN:          dsn,
		MaxOpenConns: 2,
		MaxIdleConns: 2,
	})
	if _, err := db.Open(); err != nil {
		t.Fatalf("open WorkflowDatabase sqlite: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close WorkflowDatabase sqlite: %v", err)
		}
	})
	return db
}

func sqliteGoCall(db *module.WorkflowDatabase) sqliteContractCall {
	return func(ctx context.Context, cmd sqliteContractCommand, args ...any) (sqliteContractResult, error) {
		if cmd.kind == "exec" {
			n, err := db.Execute(ctx, cmd.sql, args...)
			return sqliteContractResult{affected: n}, err
		}
		res, err := db.Query(ctx, cmd.sql, args...)
		if err != nil {
			return sqliteContractResult{}, err
		}
		return sqliteContractResult{rows: res.Rows}, nil
	}
}

func TestGoDatabase_SQLiteBehaviorContract(t *testing.T) {
	f := newSQLiteContractFixture(t)
	db := openGoSQLiteWorkflowDB(t, f.dsn)

	runSQLiteQueryContract(t, f, db.DB(), sqliteGoCall(db), func(t *testing.T) sqliteContractCall {
		t.Helper()
		if err := db.Close(); err != nil {
			t.Fatalf("close before restart: %v", err)
		}
		reopened := openGoSQLiteWorkflowDB(t, f.dsn)
		return sqliteGoCall(reopened)
	})

	// Direct database/sql driver regression checks for modernc.org/sqlite v1.53 -> v1.64 changes.
	t.Run("driver-v164-direct-scan-empty-blob-and-prepared-reuse", func(t *testing.T) {
		reopened := openGoSQLiteWorkflowDB(t, f.dsn)
		sqlDB := reopened.DB()

		// 1. Zero-length BLOB scans as non-nil empty []byte{}, distinct from NULL (v1.63+).
		var rawBlob, optBlob []byte
		if err := sqlDB.QueryRowContext(f.ctx, "SELECT raw_blob, opt_blob FROM records WHERE id = 'seed'").Scan(&rawBlob, &optBlob); err != nil {
			t.Fatalf("scan blobs: %v", err)
		}
		if rawBlob == nil || len(rawBlob) != 0 {
			t.Fatalf("empty BLOB scanned as %#v, want non-nil empty []byte{}", rawBlob)
		}
		if optBlob != nil {
			t.Fatalf("NULL BLOB scanned as %#v, want nil", optBlob)
		}
		// Writing scanned empty BLOB back into a BLOB NOT NULL column must succeed.
		if _, err := sqlDB.ExecContext(f.ctx, "UPDATE records SET raw_blob = ? WHERE id = 'seed'", rawBlob); err != nil {
			t.Fatalf("round-trip empty BLOB into BLOB NOT NULL failed: %v", err)
		}

		// 2. Go 1.27 driver.RowsColumnScanner direct scan into primitive + sql.Null* destinations (v1.64+).
		var (
			id       string
			bigInt   int64
			ratio    float64
			flag     bool
			note     sql.NullString
			nullNote sql.NullString
			nullInt  sql.NullInt64
			nullFlt  sql.NullFloat64
			nullBool sql.NullBool
		)
		if err := sqlDB.QueryRowContext(f.ctx, "SELECT id, big_int, ratio, flag, note, NULL, big_int, ratio, flag FROM records WHERE id = 'seed'").
			Scan(&id, &bigInt, &ratio, &flag, &note, &nullNote, &nullInt, &nullFlt, &nullBool); err != nil {
			t.Fatalf("direct scan seed: %v", err)
		}
		if id != "seed" || bigInt != 9007199254740993 || ratio != -12.75 || !flag ||
			!note.Valid || note.String != "hello-utf8-✓" || nullNote.Valid ||
			!nullInt.Valid || nullInt.Int64 != 9007199254740993 ||
			!nullFlt.Valid || nullFlt.Float64 != -12.75 ||
			!nullBool.Valid || !nullBool.Bool {
			t.Fatalf("unexpected direct scan values: id=%q bigInt=%d ratio=%v flag=%v note=%+v nullNote=%+v",
				id, bigInt, ratio, flag, note, nullNote)
		}

		// 3. Prepared statement reuse across 0, 1, and large integer bindings with ORDER BY (v1.61.1 / v1.64+).
		stmt, err := sqlDB.PrepareContext(f.ctx, "SELECT id FROM records WHERE big_int = ? ORDER BY id ASC")
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		defer stmt.Close()
		for _, tc := range []struct {
			bind int64
			want string
		}{
			{0, "blocked"},
			{1, "failure"},
			{2, "ignored"},
			{9007199254740993, "seed"},
		} {
			var gotID string
			if err := stmt.QueryRowContext(f.ctx, tc.bind).Scan(&gotID); err != nil {
				t.Fatalf("prepared query bind=%d: %v", tc.bind, err)
			}
			if gotID != tc.want {
				t.Fatalf("prepared query bind=%d got %q, want %q", tc.bind, gotID, tc.want)
			}
		}
	})
}

// Explicit transactions and streaming Rows.Close have no YAML-step equivalent:
// the shared Go/YAML contract above checks per-statement autocommit. Exercise
// the actual programmatic database/sql lifecycle on separate rollback-journal
// files, where a reader can hold a SHARED lock against the final commit.
func TestGoDatabase_SQLiteRollbackJournalCancellation(t *testing.T) {
	for _, returning := range []bool{false, true} {
		name := "commit"
		if returning {
			name = "returning-close"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			db := openGoSQLiteWorkflowDB(t, filepath.Join(t.TempDir(), "rollback.db")+"?_pragma=journal_mode(DELETE)&_pragma=busy_timeout(5000)").DB()
			if _, err := db.ExecContext(ctx, "CREATE TABLE records(id TEXT PRIMARY KEY,state TEXT); INSERT INTO records VALUES('target','pending'),('marker','pending')"); err != nil {
				t.Fatal(err)
			}
			reader, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			writer, err := db.Conn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			held, err := reader.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer held.Rollback()
			var state string
			if err = held.QueryRowContext(ctx, "SELECT state FROM records WHERE id='target'").Scan(&state); err != nil || state != "pending" {
				t.Fatalf("held reader: state=%q err=%v", state, err)
			}
			writeCtx, cancelWrite := context.WithCancel(ctx)
			defer cancelWrite()
			var terminal func() error
			if returning {
				rows, e := writer.QueryContext(writeCtx, "INSERT INTO records VALUES('new','unexpected') RETURNING id")
				if e != nil {
					t.Fatal(e)
				}
				defer rows.Close()
				if !rows.Next() {
					t.Fatalf("expected first RETURNING row: %v", rows.Err())
				}
				var id string
				if e = rows.Scan(&id); e != nil || id != "new" {
					t.Fatalf("RETURNING id=%q err=%v", id, e)
				}
				terminal = func() error {
					if e := rows.Close(); e != nil {
						return e
					}
					return rows.Err()
				}
			} else {
				tx, e := writer.BeginTx(writeCtx, nil)
				if e != nil {
					t.Fatal(e)
				}
				defer tx.Rollback()
				if _, e = tx.ExecContext(writeCtx, "UPDATE records SET state='unexpected' WHERE id='target'"); e != nil {
					t.Fatal(e)
				}
				terminal = tx.Commit
			}
			// Start the cancellation window only after the transaction or
			// first RETURNING row is ready. The rightful reader remains held
			// until the terminal operation exits. Allow CI scheduling headroom
			// but distinguish cancellation from the 5s busy_timeout.
			timer := time.AfterFunc(200*time.Millisecond, cancelWrite)
			defer timer.Stop()
			start := time.Now()
			err = terminal()
			elapsed := time.Since(start)
			if !errors.Is(err, context.Canceled) || elapsed > 3*time.Second {
				t.Fatalf("terminal elapsed=%v err=%v; want prompt context cancellation", elapsed, err)
			}
			if err = held.Rollback(); err != nil {
				t.Fatal(err)
			}
			assertNoMutation := func() {
				t.Helper()
				var target string
				var inserted int
				if e := writer.QueryRowContext(ctx, "SELECT state FROM records WHERE id='target'").Scan(&target); e != nil {
					t.Fatal(e)
				}
				if e := writer.QueryRowContext(ctx, "SELECT count(*) FROM records WHERE id='new'").Scan(&inserted); e != nil {
					t.Fatal(e)
				}
				if target != "pending" || inserted != 0 {
					t.Fatalf("canceled operation changed durable state: target=%q inserted=%d", target, inserted)
				}
			}
			assertNoMutation()
			if _, err = writer.ExecContext(ctx, "UPDATE records SET state='recovered' WHERE id='marker'"); err != nil {
				t.Fatalf("healthy subsequent write: %v", err)
			}
			if err = writer.QueryRowContext(ctx, "SELECT state FROM records WHERE id='marker'").Scan(&state); err != nil || state != "recovered" {
				t.Fatalf("marker=%q err=%v", state, err)
			}
			assertNoMutation()
		})
	}
}

func sqliteContractYAML() string {
	var b strings.Builder
	for _, cmd := range sqliteContractCommands {
		step := "step.db_exec"
		if cmd.kind == "query" {
			step = "step.db_query"
		}
		fmt.Fprintf(&b, "  %s:\n    steps:\n      - name: result\n        type: %s\n        config:\n          database: contract-db\n          query: %s\n", cmd.name, step, strconv.Quote(cmd.sql))
		if cmd.kind == "query" {
			b.WriteString("          mode: list\n")
		}
		b.WriteString("          params: [")
		for i := range cmd.params {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(strconv.Quote(fmt.Sprintf("{{ .trigger.arg%d }}", i)))
		}
		b.WriteString("]\n")
	}
	return b.String()
}

const sqliteContractYAMLOnly = `  cached:
    steps:
      - name: lookup
        type: step.db_query_cached
        config:
          database: contract-db
          query: "SELECT note FROM records WHERE id = ?"
          params: ["{{ .trigger.id }}"]
          cache_key: "sqlite-record:{{ .trigger.id }}"
  failed:
    on_error: stop
    steps:
      - name: committed
        type: step.db_exec
        config:
          database: contract-db
          query: "UPDATE records SET state = 'committed' WHERE id = 'failure'"
      - name: duplicate
        type: step.db_exec
        config:
          database: contract-db
          query: "INSERT INTO records(id, state) VALUES ('failure', 'duplicate')"
      - name: never
        type: step.db_exec
        config:
          database: contract-db
          query: "UPDATE records SET state = 'unexpected' WHERE id = 'failure'"
  ignored:
    steps:
      - name: duplicate
        type: step.db_exec
        config:
          database: contract-db
          query: "INSERT INTO records(id, state) VALUES ('ignored', 'duplicate')"
          ignore_error: true
      - name: continued
        type: step.db_exec
        config:
          database: contract-db
          query: "UPDATE records SET state = 'continued' WHERE id = 'ignored'"
`

func newSQLiteContractEngine(t *testing.T, ctx context.Context, dsn string) (*StdEngine, *module.WorkflowDatabase) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	app := modular.NewStdApplication(nil, logger)
	engine := NewStdEngine(app, logger)
	if err := engine.LoadPlugin(pluginstorage.New()); err != nil {
		t.Fatal(err)
	}
	if err := engine.LoadPlugin(pluginpipeline.New()); err != nil {
		t.Fatal(err)
	}
	yamlCfg := "modules:\n  - name: contract-db\n    type: database.workflow\n    config:\n      driver: \"sqlite\"\n      dsn: " + strconv.Quote(dsn) + "\n      maxOpenConns: 2\n      maxIdleConns: 2\npipelines:\n" + sqliteContractYAML() + sqliteContractYAMLOnly
	cfg, err := config.LoadFromString(yamlCfg)
	if err != nil {
		t.Fatalf("sqlite contract YAML parse failed: %v", err)
	}
	if err := engine.BuildFromConfig(cfg); err != nil {
		t.Fatalf("sqlite contract YAML build failed: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := engine.Stop(stopCtx); err != nil {
			t.Error(err)
		}
	})
	if err := engine.Start(ctx); err != nil {
		t.Fatalf("sqlite contract engine start failed: %v", err)
	}
	db, ok := app.SvcRegistry()["contract-db"].(*module.WorkflowDatabase)
	if !ok || db.DB() == nil {
		t.Fatal("registered YAML sqlite database service did not start")
	}
	return engine, db
}

func sqliteYAMLCall(engine *StdEngine) sqliteContractCall {
	return func(ctx context.Context, cmd sqliteContractCommand, args ...any) (sqliteContractResult, error) {
		data := make(map[string]any, len(args))
		for i, arg := range args {
			data[fmt.Sprintf("arg%d", i)] = fmt.Sprint(arg)
		}
		pc, err := engine.ExecutePipelineContext(ctx, cmd.name, data)
		if err != nil {
			return sqliteContractResult{}, err
		}
		out := pc.StepOutputs["result"]
		if cmd.kind == "exec" {
			n, ok := out["affected_rows"].(int64)
			if !ok {
				return sqliteContractResult{}, errors.New("unexpected YAML affected_rows type")
			}
			return sqliteContractResult{affected: n}, nil
		}
		rows, ok := out["rows"].([]map[string]any)
		count, countOK := out["count"].(int)
		if !ok || !countOK || count != len(rows) {
			return sqliteContractResult{}, errors.New("unexpected YAML query result")
		}
		return sqliteContractResult{rows: rows}, nil
	}
}

func TestYAMLDatabase_SQLiteBehaviorContract(t *testing.T) {
	f := newSQLiteContractFixture(t)
	engine, db := newSQLiteContractEngine(t, f.ctx, f.dsn)

	runSQLiteQueryContract(t, f, db.DB(), sqliteYAMLCall(engine), func(t *testing.T) sqliteContractCall {
		t.Helper()
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := engine.Stop(stopCtx); err != nil {
			t.Fatalf("stop engine before restart: %v", err)
		}
		reopenedEngine, _ := newSQLiteContractEngine(t, f.ctx, f.dsn)
		return sqliteYAMLCall(reopenedEngine)
	})

	// Re-open fresh engine for YAML-only cached query and step autocommit assertions.
	yamlEngine, yamlDB := newSQLiteContractEngine(t, f.ctx, f.dsn)
	t.Run("cached-query", func(t *testing.T) {
		for _, hit := range []bool{false, true} {
			pc, err := yamlEngine.ExecutePipelineContext(f.ctx, "cached", map[string]any{"id": "cached"})
			if err != nil {
				t.Fatal(err)
			}
			out := pc.StepOutputs["lookup"]
			if out["cache_hit"] != hit || out["note"] != "cached-value" {
				t.Fatalf("cache contract: %v", out)
			}
		}
	})
	t.Run("step-autocommit-and-error-strategy", func(t *testing.T) {
		if _, err := yamlEngine.ExecutePipelineContext(f.ctx, "failed", nil); err == nil {
			t.Fatal("duplicate insert must fail the pipeline")
		}
		res, err := yamlDB.Query(f.ctx, "SELECT state FROM records WHERE id = 'failure'")
		if err != nil || res.Count != 1 || res.Rows[0]["state"] != "committed" {
			t.Fatalf("failure state = %v (err=%v), want committed", res, err)
		}
		pc, err := yamlEngine.ExecutePipelineContext(f.ctx, "ignored", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := pc.StepOutputs["duplicate"]["ignored_error"].(string); !ok {
			t.Fatal("ignored error not reported")
		}
		if pc.StepOutputs["continued"]["affected_rows"] != int64(1) {
			t.Fatal("ignored error did not continue")
		}
		res, err = yamlDB.Query(f.ctx, "SELECT state FROM records WHERE id = 'ignored'")
		if err != nil || res.Count != 1 || res.Rows[0]["state"] != "continued" {
			t.Fatalf("ignored state = %v (err=%v), want continued", res, err)
		}
	})
}
