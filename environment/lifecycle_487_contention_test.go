package environment

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/tenant"
	"modernc.org/sqlite"
)

// The first policy callback is an observable barrier inside the real SQLite
// write transaction. A distinct connection must contend before its own
// policy callback; after the winner commits, the identical loser is stale.
func TestCompetingLifecycleWriters487(t *testing.T) {
	ctx, cancel := context.WithTimeout(tenant.ContextWithTenant(t.Context(), "a"), 10*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "environments.db")
	a, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	// This test-only connection makes actual lock contention deterministic.
	// There is one connection per SQLiteStore. No sleep or elapsed-time
	// heuristic is used to infer acquisition or contention.
	if _, err := b.db.ExecContext(ctx, "PRAGMA busy_timeout=0"); err != nil {
		t.Fatal(err)
	}
	var busyTimeout int
	if err := b.db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil || busyTimeout != 0 {
		t.Fatalf("busy timeout fixture: %d %v", busyTimeout, err)
	}
	e := &Environment{WorkflowID: "wf", Name: "preview", Provider: "test", Region: "east", Status: StatusActive}
	if err := a.Create(ctx, e); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	d := now.Add(time.Hour)
	d2 := d.Add(time.Hour)
	key := LifecycleBinding{
		TenantID: "a", EnvironmentID: e.ID, WorkflowID: e.WorkflowID, Provider: e.Provider, Region: e.Region,
		Revision: "rev", PlanScope: "plan", Budget: LifecycleGrant{"budget", 2}, Retention: LifecycleGrant{"keep", 3},
		Compute:  LifecycleResource{"a", "app", "app-gen", "app-journal"},
		Retained: LifecycleResource{"a", "db", "db-gen", "db-journal"},
		External: LifecycleResource{"outside", "objects", "store-gen", ""},
	}
	allow := func(context.Context, LifecycleRequest, time.Time) (string, error) { return "operator", nil }
	initial := NewLifecycleWriter(a, allow)
	initial.now = func() time.Time { return now }
	if _, err := initial.Apply(ctx, LifecycleRequest{Binding: key, OperationID: "bind", Action: "bind", Deadline: d}); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	first := NewLifecycleWriter(a, func(c context.Context, _ LifecycleRequest, _ time.Time) (string, error) {
		close(entered)
		select {
		case <-release:
			return "operator", nil
		case <-c.Done():
			return "", c.Err()
		}
	})
	first.now = func() time.Time { return now }
	win := LifecycleRequest{Binding: key, OperationID: "winner", Action: "extend", ExpectedGeneration: 1, Deadline: d2}
	lose := win
	lose.OperationID = "loser"
	lose.Deadline = d2.Add(time.Minute)
	type outcome struct {
		receipt LifecycleReceipt
		err     error
	}
	done := make(chan outcome, 1)
	joined := false
	defer func() {
		unblock()
		cancel()
		if !joined {
			// Hard join: never leave a live owner goroutine behind this test.
			// The outer go test watchdog remains the final bound.
			<-done
		}
	}()
	go func() {
		receipt, err := first.Apply(ctx, win)
		done <- outcome{receipt, err}
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("first writer did not acquire transaction", ctx.Err())
	}

	var calls atomic.Int32
	second := NewLifecycleWriter(b, func(context.Context, LifecycleRequest, time.Time) (string, error) {
		calls.Add(1)
		return "operator", nil
	})
	second.now = func() time.Time { return now }
	got, err := second.Apply(ctx, lose)
	var sqliteErr *sqlite.Error
	// SQLITE_BUSY is primary code 5; extended code low byte is the primary.
	// A generic denial, deadline or unrelated SQL error is not contention.
	if got != (LifecycleReceipt{}) || !errors.As(err, &sqliteErr) || sqliteErr.Code()&0xff != 5 || calls.Load() != 0 {
		t.Fatalf("expected actual SQLite writer contention before policy, got %+v %v calls=%d", got, err, calls.Load())
	}

	unblock()
	var winner outcome
	select {
	case winner = <-done:
		joined = true
	case <-ctx.Done():
		t.Fatal("winner did not settle", ctx.Err())
	}
	want := LifecycleReceipt{Generation: 2, Deadline: d2, Desired: "running"}
	if winner.err != nil || winner.receipt != want {
		t.Fatalf("winner=%+v", winner)
	}
	got, err = second.Apply(ctx, lose)
	if got != (LifecycleReceipt{}) || !errors.Is(err, ErrLifecycleStale) || calls.Load() != 1 {
		t.Fatalf("distinct loser after commit: %+v %v calls=%d", got, err, calls.Load())
	}
	var count int
	if err := b.db.QueryRowContext(ctx, "SELECT count(*) FROM environment_operations WHERE environment_id=?", e.ID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("committed operation count=%d %v", count, err)
	}
	var generation int64
	var deadline string
	if err := b.db.QueryRowContext(ctx, "SELECT generation,deadline FROM environment_lifecycle WHERE environment_id=?", e.ID).Scan(&generation, &deadline); err != nil || generation != 2 || deadline != d2.Format(time.RFC3339Nano) {
		t.Fatalf("winner persisted generation=%d deadline=%s %v", generation, deadline, err)
	}
}
