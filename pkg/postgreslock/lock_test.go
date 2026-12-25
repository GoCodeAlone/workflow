package postgreslock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestAcquireRejectsNilPool(t *testing.T) {
	if _, err := Acquire(t.Context(), nil, 1, Exclusive); err == nil {
		t.Fatal("nil pool accepted")
	}
}

func TestAcquireRejectsUnknownMode(t *testing.T) {
	if _, err := Acquire(t.Context(), nil, 1, Mode(99)); err == nil || err.Error() != "invalid postgres advisory lock mode" {
		t.Fatalf("unexpected invalid mode result: %v", err)
	}
}

func liveFixture(t *testing.T, maxConns int32) (context.Context, *pgxpool.Pool, *pgx.Conn, int64) {
	t.Helper()
	dsn := os.Getenv("POSTGRES_TEST_URL")
	if dsn == "" {
		t.Skip("POSTGRES_TEST_URL requires a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid PostgreSQL test configuration")
	}
	cfg.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	observer, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = observer.Close(context.Background()) })
	id := uuid.New()
	var key int64
	for _, b := range id[:8] {
		key = key<<8 | int64(b)
	}
	return ctx, pool, observer, key
}

func observeExclusive(t *testing.T, ctx context.Context, observer *pgx.Conn, key int64, want bool) {
	t.Helper()
	var got bool
	if err := observer.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", key).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got {
		var unlocked bool
		if err := observer.QueryRow(ctx, "SELECT pg_advisory_unlock($1)", key).Scan(&unlocked); err != nil || !unlocked {
			t.Fatal("observer failed to release test key")
		}
	}
	if got != want {
		t.Fatalf("independent observer acquisition=%v want=%v", got, want)
	}
}

func acquireLive(t *testing.T, ctx context.Context, pool *pgxpool.Pool, key int64, mode Mode) *Lease {
	t.Helper()
	lease, err := Acquire(ctx, pool, key, mode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Release(context.Background()) })
	return lease
}

func releaseLive(t *testing.T, ctx context.Context, l *Lease) {
	t.Helper()
	if err := l.Release(ctx); err != nil || !l.Released() {
		t.Fatalf("release: consumed=%v err=%v", l.Released(), err)
	}
}

func expectExclusiveBlocked(t *testing.T, ctx context.Context, pool *pgxpool.Pool, key int64) {
	t.Helper()
	wait, stop := context.WithTimeout(ctx, 100*time.Millisecond)
	defer stop()
	if lease, err := Acquire(wait, pool, key, Exclusive); err == nil {
		_ = lease.Release(context.Background())
		t.Fatal("exclusive lock accepted during outstanding ownership")
	}
}

// Observe the actual backend waiting on this fixture's unique key before
// cancellation. The rightful owner stays held while the canceled Acquire
// returns and until its exact backend has exited. Driver cleanup acknowledges
// closure of client resources, not scheduling of the server cancellation.
func expectCanceledWaiterCleared(t *testing.T, ctx context.Context, pool *pgxpool.Pool, observer *pgx.Conn, key int64) {
	t.Helper()
	wait, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		lease, err := Acquire(wait, pool, key, Exclusive)
		if lease != nil {
			_ = lease.Release(context.Background())
			done <- errors.New("canceled acquisition returned ownership")
			return
		}
		done <- err
	}()
	waiters := func() (int, int) {
		t.Helper()
		var count, pid int
		if err := observer.QueryRow(ctx, `SELECT count(*), COALESCE(max(pid),0) FROM pg_locks
			WHERE locktype='advisory' AND classid::bigint=$1 AND objid::bigint=$2
			AND objsubid=1 AND NOT granted`,
			int64(uint64(key)>>32), int64(uint64(key)&0xffffffff)).Scan(&count, &pid); err != nil {
			t.Fatal(err)
		}
		return count, pid
	}
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	var pid int
	for {
		count, observedPID := waiters()
		if count == 1 && observedPID > 0 {
			pid = observedPID
			break
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			t.Fatal("exact PostgreSQL waiter never entered")
		case err := <-done:
			t.Fatalf("acquisition ended before cancellation: %v", err)
		}
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected canceled acquisition, got %v", err)
		}
	case <-ctx.Done():
		t.Fatal("canceled acquisition did not finish")
	}
	// PostgreSQL may acknowledge the cancel socket before the target backend
	// processes it. Require backend termination, not merely disappearance of
	// the wait row (it could otherwise have become a granted lock).
	cleanup, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	if err := waitForBackendGone(cleanup, observer, pid); err != nil {
		t.Fatal(err)
	}
	if got, _ := waiters(); got != 0 {
		t.Fatalf("canceled acquisition left %d backend advisory waiters", got)
	}
	observeExclusive(t, ctx, observer, key, false)
	// The discarded session must never return to the caller-owned pool.
	replacement, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Release()
	if replacement.Conn().PgConn().PID() == uint32(pid) {
		t.Fatal("discarded backend returned to pool")
	}
}

func waitForBackendGone(ctx context.Context, observer *pgx.Conn, pid int) error {
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	var active bool
	var locks int
	for {
		if err := observer.QueryRow(ctx, `SELECT
			EXISTS(SELECT 1 FROM pg_stat_activity WHERE pid=$1),
			(SELECT count(*) FROM pg_locks WHERE pid=$1 AND locktype='advisory')`, pid).Scan(&active, &locks); err != nil {
			return fmt.Errorf("observe canceled backend %d (last active=%t, advisory locks=%d): %w", pid, active, locks, err)
		}
		if !active && locks == 0 {
			return nil
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return fmt.Errorf("canceled backend %d still present (active=%t, advisory locks=%d): %w", pid, active, locks, ctx.Err())
		}
	}
}

func TestOwnedSessionLive(t *testing.T) {
	ctx, pool, observer, key := liveFixture(t, 2)
	first := acquireLive(t, ctx, pool, key, Exclusive)
	observeExclusive(t, ctx, observer, key, false)
	borrowed, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	unlock, stop := context.WithTimeout(ctx, time.Second)
	err = first.Release(unlock)
	stop()
	borrowed.Release()
	if err != nil {
		t.Fatal(err)
	}
	observeExclusive(t, ctx, observer, key, true)
	second := acquireLive(t, ctx, pool, key, Exclusive)
	releaseLive(t, ctx, first)
	observeExclusive(t, ctx, observer, key, false)
	expectCanceledWaiterCleared(t, ctx, pool, observer, key)
	releaseLive(t, ctx, second)
	observeExclusive(t, ctx, observer, key, true)
}

func TestSharedNativeSessionLive(t *testing.T) {
	ctx, pool, observer, key := liveFixture(t, 3)
	one := acquireLive(t, ctx, pool, key, Shared)
	two := acquireLive(t, ctx, pool, key, Shared)
	pids := make([]uint32, 2)
	for i, l := range []*Lease{one, two} {
		if err := l.WithConn(ctx, func(ctx context.Context, conn *pgx.Conn) error {
			pids[i] = conn.PgConn().PID()
			tx, err := conn.Begin(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			var pid uint32
			if err := tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
				return err
			}
			if pid != pids[i] {
				return errors.New("transaction changed session")
			}
			return tx.Commit(ctx)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if pids[0] == pids[1] {
		t.Fatal("shared holders on same physical session")
	}
	expectExclusiveBlocked(t, ctx, pool, key)
	releaseLive(t, ctx, one)
	expectExclusiveBlocked(t, ctx, pool, key)
	if err := one.WithConn(ctx, func(context.Context, *pgx.Conn) error { t.Error("released native callback invoked"); return nil }); !errors.Is(err, ErrReleased) {
		t.Fatal(err)
	}
	releaseLive(t, ctx, two)
	observeExclusive(t, ctx, observer, key, true)
	exclusive := acquireLive(t, ctx, pool, key, Exclusive)
	// Returning with an open transaction must discard the uncertain session.
	if err := exclusive.WithConn(ctx, func(ctx context.Context, conn *pgx.Conn) error { _, err := conn.Begin(ctx); return err }); err == nil || !exclusive.Released() {
		t.Fatalf("non-idle discard: %v", err)
	}
	if err := exclusive.WithConn(ctx, func(context.Context, *pgx.Conn) error { t.Error("discarded callback invoked"); return nil }); !errors.Is(err, ErrReleased) {
		t.Fatal(err)
	}
	replacement := acquireLive(t, ctx, pool, key, Exclusive)
	releaseLive(t, ctx, replacement)
}

func runCanceledWaiters(t *testing.T, lease *Lease) {
	t.Helper()
	wait, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	result := make(chan error, 2)
	go func() {
		result <- lease.WithConn(wait, func(context.Context, *pgx.Conn) error { return errors.New("expired callback improperly executed") })
	}()
	go func() { result <- lease.Release(wait) }()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for range 2 {
		select {
		case err := <-result:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("blocked operation did not honor deadline: %v", err)
			}
		case <-deadline.C:
			t.Fatal("blocked operation exceeded deadline while original owner held gate")
		}
	}
}

func TestCanceledOperationWaiters(t *testing.T) {
	lease := &Lease{gate: make(chan struct{}, 1)}
	if err := lease.enter(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if len(lease.gate) > 0 {
			lease.leave()
		}
	}()
	runCanceledWaiters(t, lease)
	if lease.Released() || len(lease.gate) != 1 {
		t.Fatal("canceled waiter modified gate or ownership")
	}
	lease.leave()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := lease.WithConn(canceled, func(context.Context, *pgx.Conn) error { return errors.New("canceled callback executed") }); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled WithConn: %v", err)
	}
	if err := lease.Release(canceled); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Release: %v", err)
	}
	if lease.Released() || len(lease.gate) != 0 {
		t.Fatal("free gate consumed after cancellation")
	}
}

func TestCanceledOperationWaitersLive(t *testing.T) {
	ctx, pool, observer, key := liveFixture(t, 2)
	lease := acquireLive(t, ctx, pool, key, Exclusive)
	entered := make(chan uint32, 1)
	finish := make(chan struct{})
	done := make(chan error, 1)
	defer func() {
		select {
		case <-finish:
		default:
			close(finish)
		}
	}()
	go func() {
		done <- lease.WithConn(ctx, func(ctx context.Context, conn *pgx.Conn) error {
			tx, err := conn.Begin(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			entered <- conn.PgConn().PID()
			select {
			case <-finish:
			case <-ctx.Done():
				return ctx.Err()
			}
			var pid uint32
			if err := tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
				return err
			}
			if pid != conn.PgConn().PID() {
				return errors.New("native session changed")
			}
			return tx.Commit(ctx)
		})
	}()
	var pid uint32
	select {
	case pid = <-entered:
	case err := <-done:
		t.Fatal(err)
	case <-time.After(5 * time.Second):
		t.Fatal("transaction did not enter")
	}
	runCanceledWaiters(t, lease)
	if lease.Released() {
		t.Fatal("canceled waiter consumed lease")
	}
	observeExclusive(t, ctx, observer, key, false)
	close(finish)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("original transaction did not finish")
	}
	if err := lease.WithConn(ctx, func(_ context.Context, conn *pgx.Conn) error {
		if conn.PgConn().PID() != pid {
			return errors.New("original session was replaced")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	releaseLive(t, ctx, lease)
	observeExclusive(t, ctx, observer, key, true)
	successor := acquireLive(t, ctx, pool, key, Exclusive)
	releaseLive(t, ctx, lease)
	observeExclusive(t, ctx, observer, key, false)
	releaseLive(t, ctx, successor)
}
