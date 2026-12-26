package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type migrationQueryTrace struct {
	mu              sync.Mutex
	pids            []uint32
	owner           uint32
	held            bool
	earlyRelease    bool
	receiptWrites   int
	dropUnlock      bool
	interruptUnlock func(context.Context, uint32) error
	faultErr        error
}

func (tr *migrationQueryTrace) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	pid := conn.PgConn().PID()
	tr.pids = append(tr.pids, pid)
	if strings.HasPrefix(data.SQL, "INSERT INTO schema_migrations (version)") {
		tr.receiptWrites++
	}
	if strings.Contains(data.SQL, "pg_advisory_lock(") {
		tr.owner, tr.held = pid, true
	}
	if strings.Contains(data.SQL, "pg_advisory_unlock(") {
		if tr.interruptUnlock != nil {
			tr.faultErr = tr.interruptUnlock(ctx, pid)
		}
		if tr.dropUnlock {
			// Test-only fault: take away the lock from this exact physical
			// owner before the real unlock. Raw PG bypasses this query tracer.
			result, err := conn.PgConn().Exec(ctx, "SELECT pg_advisory_unlock(1)").ReadAll()
			switch {
			case err != nil:
				tr.faultErr = err
			case len(result) != 1 || len(result[0].Rows) != 1 || len(result[0].Rows[0]) != 1 || string(result[0].Rows[0][0]) != "t":
				tr.faultErr = errors.New("fault did not release the owning backend's lock")
			}
		}
		tr.held = false
	}
	return ctx
}

func (*migrationQueryTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (tr *migrationQueryTrace) afterRelease(conn *pgx.Conn) bool {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.held && conn.PgConn().PID() == tr.owner {
		// Force the pre-fix pooled execution path to lose the session.
		// A correct migrator never returns the session before unlock.
		tr.earlyRelease = true
		return false
	}
	return true
}

func newMigratorLiveFixture(t *testing.T, maxConns int32, trace *migrationQueryTrace) (context.Context, *pgxpool.Pool, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("POSTGRES_TEST_URL")
	if dsn == "" {
		t.Skip("POSTGRES_TEST_URL requires a disposable PostgreSQL database")
	}
	if other := os.Getenv("PG_URL"); other != "" && other != dsn {
		t.Fatal("refusing conflicting PostgreSQL fixture URLs")
	}
	schemaDSN, _, observer := openIsolatedPGSchemaDSN(t, "migrator_lock")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	cfg, err := pgxpool.ParseConfig(schemaDSN)
	if err != nil {
		t.Fatal("invalid migrator PostgreSQL fixture")
	}
	cfg.MaxConns = maxConns
	cfg.ConnConfig.Tracer = trace
	cfg.AfterRelease = trace.afterRelease
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return ctx, pool, observer
}

// Verify the real embedded migration receipts rather than only the return code.
func assertMigrationReceipts(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	files, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	want := 0
	for _, entry := range files {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") {
			want++
		}
	}
	var got int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM schema_migrations").Scan(&got); err != nil || got != want {
		t.Fatalf("migration receipts=%d want=%d err=%v", got, want, err)
	}
}

func assertMigratorLockFree(t *testing.T, ctx context.Context, observer *pgxpool.Pool) {
	t.Helper()
	// Both operations must be on the observer's own session.
	conn, err := observer.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	var acquired, released bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock(1)").Scan(&acquired); err != nil || !acquired {
		t.Fatalf("migration key still held: acquired=%t err=%v", acquired, err)
	}
	if err := conn.QueryRow(ctx, "SELECT pg_advisory_unlock(1)").Scan(&released); err != nil || !released {
		t.Fatalf("observer unlock=%t err=%v", released, err)
	}
}

func TestMigratorOwnedSessionLive(t *testing.T) {
	for _, maxConns := range []int32{1, 2} {
		t.Run(fmt.Sprint(maxConns), func(t *testing.T) {
			trace := &migrationQueryTrace{}
			ctx, pool, observer := newMigratorLiveFixture(t, maxConns, trace)
			migrator := NewMigrator(pool)
			if err := migrator.Migrate(ctx); err != nil {
				t.Fatal(err)
			}
			trace.mu.Lock()
			owner, early, pids := trace.owner, trace.earlyRelease, append([]uint32(nil), trace.pids...)
			trace.mu.Unlock()
			if owner == 0 || early || len(pids) < 5 {
				t.Fatalf("migration session not owned: pid=%d early release=%t queries=%d", owner, early, len(pids))
			}
			for _, pid := range pids {
				if pid != owner {
					t.Fatalf("migration query on pid=%d instead of owner=%d", pid, owner)
				}
			}
			assertMigrationReceipts(t, ctx, pool)
			assertMigratorLockFree(t, ctx, observer)
			if err := migrator.Migrate(ctx); err != nil {
				t.Fatal("rerun:", err)
			}
			assertMigrationReceipts(t, ctx, pool)
			assertMigratorLockFree(t, ctx, observer)
		})
	}
}

func TestMigratorCanceledWaiterLive(t *testing.T) {
	trace := &migrationQueryTrace{}
	ctx, pool, observer := newMigratorLiveFixture(t, 2, trace)
	holder, err := observer.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	if _, err := holder.Exec(ctx, "SELECT pg_advisory_lock(1)"); err != nil {
		t.Fatal(err)
	}
	held := true
	defer func() {
		if !held {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var released bool
		if err := holder.QueryRow(cleanup, "SELECT pg_advisory_unlock(1)").Scan(&released); err != nil || !released {
			t.Errorf("cleanup observer unlock=%t err=%v", released, err)
		}
	}()

	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- NewMigrator(pool).Migrate(wait) }()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	var pid int
	for pid == 0 {
		if err := holder.QueryRow(ctx, `SELECT COALESCE(max(pid),0) FROM pg_locks
			WHERE locktype='advisory' AND classid=0 AND objid=1 AND objsubid=1 AND NOT granted`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("no observed migration lock waiter")
		case err := <-done:
			t.Fatalf("unexpected completed migration before cancellation: %v", err)
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled migration: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("canceled migration did not finish")
	}
	var released bool
	if err := holder.QueryRow(ctx, "SELECT pg_advisory_unlock(1)").Scan(&released); err != nil || !released {
		t.Fatalf("holder lost ownership: %t %v", released, err)
	}
	held = false
	// A replacement must not be the uncertain canceled session.
	replacement, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	replacementPID := replacement.Conn().PgConn().PID()
	replacement.Release()
	if replacementPID == uint32(pid) {
		t.Fatal("canceled migration session was reused")
	}
	if err := NewMigrator(pool).Migrate(ctx); err != nil {
		t.Fatal("successor:", err)
	}
	assertMigrationReceipts(t, ctx, pool)
	assertMigratorLockFree(t, ctx, observer)
}

func TestMigratorLostUnlockLive(t *testing.T) {
	trace := &migrationQueryTrace{dropUnlock: true}
	ctx, pool, observer := newMigratorLiveFixture(t, 1, trace)
	err := NewMigrator(pool).Migrate(ctx)
	trace.mu.Lock()
	faultErr, owner := trace.faultErr, trace.owner
	trace.mu.Unlock()
	if faultErr != nil {
		t.Fatal(faultErr)
	}
	if err == nil || !strings.Contains(err.Error(), "unlock returned false") || owner == 0 {
		t.Fatalf("lost unlock incorrectly acknowledged: owner=%d err=%v", owner, err)
	}
	replacement, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pid := replacement.Conn().PgConn().PID()
	replacement.Release()
	if pid == owner {
		t.Fatal("uncertain unlock session was reused")
	}
	assertMigrationReceipts(t, ctx, pool)
	assertMigratorLockFree(t, ctx, observer)
}

// Terminate the exact owned backend before the unlock query is sent. This
// proves transport/unlock failure is surfaced and the old session is not reused,
// without claiming arbitrary network partitions terminate backend ownership.
func TestMigratorInterruptedUnlockLive(t *testing.T) {
	trace := &migrationQueryTrace{}
	ctx, pool, observer := newMigratorLiveFixture(t, 1, trace)
	trace.interruptUnlock = func(ctx context.Context, pid uint32) error {
		var terminated bool
		if err := observer.QueryRow(ctx, "SELECT pg_terminate_backend($1::int, 2000)", int64(pid)).Scan(&terminated); err != nil {
			return err
		}
		if !terminated {
			return errors.New("exact test backend did not terminate")
		}
		return nil
	}
	err := NewMigrator(pool).Migrate(ctx)
	trace.mu.Lock()
	faultErr, owner := trace.faultErr, trace.owner
	trace.mu.Unlock()
	if faultErr != nil {
		t.Fatal(faultErr)
	}
	if err == nil || !strings.Contains(err.Error(), "release migration advisory lock") || owner == 0 {
		t.Fatalf("interrupted unlock acknowledged: owner=%d err=%v", owner, err)
	}
	replacement, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pid := replacement.Conn().PgConn().PID()
	replacement.Release()
	if pid == owner {
		t.Fatal("terminated migration session was reused")
	}
	assertMigrationReceipts(t, ctx, pool)
	assertMigratorLockFree(t, ctx, observer)
}

// Force a failure when recording the actual first embedded migration, after
// its DDL executes. The file's schema change and receipt must roll back together.
func TestMigratorRollbackReceiptLive(t *testing.T) {
	trace := &migrationQueryTrace{}
	ctx, pool, observer := newMigratorLiveFixture(t, 1, trace)
	if _, err := pool.Exec(ctx, `CREATE TABLE schema_migrations (
		version TEXT PRIMARY KEY CHECK (version <> '001_companies'),
		applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW())`); err != nil {
		t.Fatal(err)
	}
	err := NewMigrator(pool).Migrate(ctx)
	if err == nil || !strings.Contains(err.Error(), "record migration 001_companies.sql") {
		t.Fatalf("expected failed receipt, got %v", err)
	}
	var count int
	var tableExists bool
	if err := pool.QueryRow(ctx, "SELECT count(*), to_regclass('companies') IS NOT NULL FROM schema_migrations").Scan(&count, &tableExists); err != nil || count != 0 || tableExists {
		t.Fatalf("partial migration committed: receipts=%d table=%t err=%v", count, tableExists, err)
	}
	assertMigratorLockFree(t, ctx, observer)
}

// Two independent pools actually contend on the same advisory key while an
// observer holds it. Both must succeed, one applying all files and the other
// reading the already-committed history without applying any file again.
func TestMigratorConcurrentContendersLive(t *testing.T) {
	first, second := &migrationQueryTrace{}, &migrationQueryTrace{}
	ctx, poolA, observer := newMigratorLiveFixture(t, 1, first)
	cfg := poolA.Config()
	cfg.ConnConfig.Tracer = second
	cfg.AfterRelease = second.afterRelease
	poolB, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(poolB.Close)

	holder, err := observer.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	if _, err := holder.Exec(ctx, "SELECT pg_advisory_lock(1)"); err != nil {
		t.Fatal(err)
	}
	held := true
	defer func() {
		if !held {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		var released bool
		if err := holder.QueryRow(cleanup, "SELECT pg_advisory_unlock(1)").Scan(&released); err != nil || !released {
			t.Errorf("cleanup observer unlock=%t err=%v", released, err)
		}
	}()

	work, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 2)
	for _, pool := range []*pgxpool.Pool{poolA, poolB} {
		go func() { done <- NewMigrator(pool).Migrate(work) }()
	}
	// This is an observed waiting state, not timing-based speculation.
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		var count int
		if err := holder.QueryRow(ctx, `SELECT count(DISTINCT l.pid)
            FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid
            WHERE l.locktype='advisory' AND l.classid=0 AND l.objid=1
            AND l.objsubid=1 AND NOT l.granted AND a.application_name=$1`,
			cfg.ConnConfig.RuntimeParams["application_name"]).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count == 2 {
			break
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatal("both actual migration lock waiters were not observed")
		case err := <-done:
			t.Fatalf("migration completed before holder released: %v", err)
		}
	}
	var released bool
	if err := holder.QueryRow(ctx, "SELECT pg_advisory_unlock(1)").Scan(&released); err != nil || !released {
		t.Fatalf("holder lost ownership: %t %v", released, err)
	}
	held = false
	for range 2 {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal("contending migrator failed:", err)
			}
		case <-ctx.Done():
			t.Fatal("contending migrator did not finish")
		}
	}

	// Verify each owner's entire SQL trace, then count the actual attempts to
	// insert each file's receipt, not just the final deduplicated rows.
	var owners []uint32
	var writes []int
	for _, tr := range []*migrationQueryTrace{first, second} {
		tr.mu.Lock()
		owner, early, pids, count := tr.owner, tr.earlyRelease, append([]uint32(nil), tr.pids...), tr.receiptWrites
		tr.mu.Unlock()
		if owner == 0 || early || len(pids) < 3 {
			t.Fatalf("invalid owned contender trace: owner=%d early release=%t queries=%d", owner, early, len(pids))
		}
		for _, pid := range pids {
			if pid != owner {
				t.Fatalf("contender SQL used pid=%d instead of owner=%d", pid, owner)
			}
		}
		owners = append(owners, owner)
		writes = append(writes, count)
	}
	if owners[0] == owners[1] {
		t.Fatal("contenders did not use distinct PostgreSQL backends")
	}
	files, err := fs.ReadDir(migrationsFS, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	want := 0
	for _, entry := range files {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") {
			want++
		}
	}
	if (writes[0] != want || writes[1] != 0) && (writes[1] != want || writes[0] != 0) {
		t.Fatalf("migration files applied more than once or incomplete: writes=%v expected %d+0", writes, want)
	}
	assertMigrationReceipts(t, ctx, poolA)
	assertMigratorLockFree(t, ctx, observer)
}
