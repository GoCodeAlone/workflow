package environment

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/tenant"
)

func TestScopedEnvironmentExtensionSurvivesExpiry487(t *testing.T) {
	for _, order := range []string{"extend_first", "expire_first"} {
		t.Run(order, func(t *testing.T) { exerciseLifecycle487(t, order == "extend_first") })
	}
}

func exerciseLifecycle487(t *testing.T, extendFirst bool) {
	path := filepath.Join(t.TempDir(), "environments.db")
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	d := now.Add(time.Hour)
	d2 := d.Add(time.Hour)
	ctx := tenant.ContextWithTenant(t.Context(), "a")
	other := tenant.ContextWithTenant(t.Context(), "b")
	revoked := false
	subject := "operator"
	open := func() *SQLiteStore {
		t.Helper()
		s, err := NewSQLiteStore(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	a, b := open(), open()
	create := func(id string) (LifecycleBinding, *Environment) {
		t.Helper()
		e := &Environment{WorkflowID: "wf-" + id, Name: "preview", Provider: "test", Region: "east", Status: StatusActive}
		if err := a.Create(ctx, e); err != nil {
			t.Fatal(err)
		}
		saved, err := b.Get(ctx, e.ID)
		if err != nil {
			t.Fatal(err)
		}
		return LifecycleBinding{
			TenantID: id, EnvironmentID: e.ID, WorkflowID: e.WorkflowID, Provider: e.Provider, Region: e.Region,
			Revision: "rev", PlanScope: "plan", Budget: LifecycleGrant{"budget", 2}, Retention: LifecycleGrant{"keep", 3},
			Compute:  LifecycleResource{id, "app-" + id, "app-gen", "app-journal"},
			Retained: LifecycleResource{id, "db-" + id, "db-gen", "db-journal"},
			External: LifecycleResource{"outside", "objects-" + id, "store-gen", ""},
		}, saved
	}
	x, first := create("a")
	y, second := create("b")
	_, legacy := create("c")
	writer := func(s *SQLiteStore) *LifecycleWriter {
		w := NewLifecycleWriter(s, func(c context.Context, r LifecycleRequest, at time.Time) (string, error) {
			if revoked || tenant.TenantFromContext(c) != r.Binding.TenantID || !at.Equal(now) {
				return "", ErrLifecycleDenied
			}
			return subject, nil
		})
		w.now = func() time.Time { return now }
		return w
	}
	apply := func(s *SQLiteStore, who context.Context, r LifecycleRequest, want LifecycleReceipt, wantErr error) {
		t.Helper()
		got, err := writer(s).Apply(who, r)
		if !errors.Is(err, wantErr) || got != want {
			t.Fatalf("%s got %+v, %v, want %+v, %v", r.OperationID, got, err, want, wantErr)
		}
	}
	check := func(s *SQLiteStore, key LifecycleBinding, e *Environment, want LifecycleReceipt, n int) {
		t.Helper()
		row, err := s.Get(ctx, key.EnvironmentID)
		if err != nil || !reflect.DeepEqual(row, e) {
			t.Fatal("observed environment changed", err)
		}
		var binding []byte
		var deadline string
		var got LifecycleReceipt
		err = s.db.QueryRowContext(ctx, `SELECT binding,generation,deadline,desired FROM environment_lifecycle
			WHERE tenant_id=? AND environment_id=?`, key.TenantID, key.EnvironmentID).Scan(&binding, &got.Generation, &deadline, &got.Desired)
		if err != nil {
			t.Fatal(err)
		}
		var saved LifecycleBinding
		got.Deadline, err = time.Parse(time.RFC3339Nano, deadline)
		if err != nil || json.Unmarshal(binding, &saved) != nil || saved != key || got != want {
			t.Fatal("unexpected binding, inventory or desired state", err)
		}
		var count int
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM environment_lifecycle WHERE environment_id=?", key.EnvironmentID).Scan(&count); err != nil || count != 1 {
			t.Fatalf("ownership rows=%d want 1, %v", count, err)
		}
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM environment_operations WHERE environment_id=?", key.EnvironmentID).Scan(&count); err != nil || count != n {
			t.Fatalf("receipts=%d want %d, %v", count, n, err)
		}
	}
	zero := LifecycleReceipt{}
	initial := LifecycleReceipt{Generation: 1, Deadline: d, Desired: "running"}
	extended := LifecycleReceipt{Generation: 2, Deadline: d2, Desired: "running"}
	asleep := LifecycleReceipt{Generation: 3, Deadline: d2, Desired: "sleep"}
	bind := LifecycleRequest{Binding: x, OperationID: "bind", Action: "bind", Deadline: d}
	wrong := bind
	wrong.Binding.Region = "west"
	apply(a, ctx, wrong, zero, ErrLifecycleConflict)
	apply(a, ctx, bind, initial, nil)
	wrong = bind
	wrong.Binding.TenantID = "b"
	wrong.OperationID = "foreign-bind"
	apply(b, other, wrong, zero, ErrLifecycleConflict)
	bind.Binding = y
	apply(b, other, bind, initial, nil)
	check(a, x, first, initial, 1)
	check(b, x, first, initial, 1)

	patch := *first
	patch.WorkflowID = "different"
	if !errors.Is(b.Update(ctx, &patch), sql.ErrNoRows) || !errors.Is(b.Delete(ctx, first.ID), sql.ErrNoRows) {
		t.Fatal("legacy CRUD changed managed environment")
	}
	legacy.Name = "changed"
	if err := b.Update(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if row, err := a.Get(ctx, legacy.ID); err != nil || row.Name != legacy.Name {
		t.Fatal("legacy update was not persisted", err)
	}
	if err := b.Delete(ctx, legacy.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Get(ctx, legacy.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("legacy deletion was not persisted", err)
	}

	extend := LifecycleRequest{Binding: x, OperationID: "extend", Action: "extend", ExpectedGeneration: 1, Deadline: d2}
	for _, change := range []func(*LifecycleBinding){
		func(k *LifecycleBinding) { k.Revision = "other" },
		func(k *LifecycleBinding) { k.PlanScope = "other" },
		func(k *LifecycleBinding) { k.Budget.Version++ },
		func(k *LifecycleBinding) { k.Retention.Version++ },
		func(k *LifecycleBinding) { k.Compute.ID = "other" },
		func(k *LifecycleBinding) { k.Compute.Incarnation = "other" },
		func(k *LifecycleBinding) { k.Retained.Owner = "other" },
		func(k *LifecycleBinding) { k.External.ID = "other" },
	} {
		bad := extend
		change(&bad.Binding)
		apply(b, ctx, bad, zero, ErrLifecycleConflict)
	}
	if _, err := a.db.Exec(`CREATE TRIGGER abort_receipt BEFORE INSERT ON environment_operations
		BEGIN SELECT RAISE(ABORT, 'abort receipt'); END`); err != nil {
		t.Fatal(err)
	}
	if got, err := writer(a).Apply(ctx, extend); err == nil || !strings.Contains(err.Error(), "abort receipt") || got != zero {
		t.Fatal("receipt failure did not abort transition", err)
	}
	check(b, x, first, initial, 1)
	if _, err := a.db.Exec("DROP TRIGGER abort_receipt"); err != nil {
		t.Fatal(err)
	}
	apply(a, ctx, extend, extended, nil)
	stale := extend
	stale.OperationID = "other"
	apply(b, ctx, stale, zero, ErrLifecycleStale)
	check(b, x, first, extended, 2)
	if err := errors.Join(a.Close(), b.Close()); err != nil {
		t.Fatal(err)
	}
	c := open()
	apply(c, ctx, extend, extended, nil)
	changed := extend
	changed.Deadline = d2.Add(time.Minute)
	apply(c, ctx, changed, zero, ErrLifecycleConflict)
	apply(c, other, extend, zero, ErrLifecycleDenied)
	apply(c, t.Context(), extend, zero, ErrLifecycleDenied)
	if got, err := NewLifecycleWriter(c, nil).Apply(ctx, extend); !errors.Is(err, ErrLifecycleDenied) || got != zero {
		t.Fatal("missing policy returned a receipt", err)
	}
	subject = "other-operator"
	apply(c, ctx, extend, zero, ErrLifecycleConflict)
	subject = "operator"
	revoked = true
	apply(c, ctx, extend, zero, ErrLifecycleDenied)
	revoked = false
	now = d
	expire := LifecycleRequest{Binding: x, OperationID: "old", Action: "expire", ExpectedGeneration: 1, Deadline: d}
	apply(c, ctx, expire, zero, ErrLifecycleStale)
	expire.OperationID, expire.ExpectedGeneration, expire.Deadline = "expiry", 2, d2
	apply(c, ctx, expire, zero, ErrLifecycleDeadline)
	check(c, x, first, extended, 2)
	now = d2
	changed.OperationID, changed.ExpectedGeneration = "late", 2
	if extendFirst {
		apply(c, ctx, changed, zero, ErrLifecycleDeadline)
	}
	apply(c, ctx, expire, asleep, nil)
	if !extendFirst {
		apply(c, ctx, changed, zero, ErrLifecycleStale)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	last := open()
	apply(last, ctx, expire, asleep, nil)
	apply(last, ctx, extend, extended, nil)
	check(last, x, first, asleep, 3)
	check(last, y, second, initial, 1)
}
