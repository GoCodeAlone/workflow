package module

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	_ "modernc.org/sqlite"
)

func openStrictFixture(t *testing.T, path string, strict bool) *PersistenceStore {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	p := NewPersistenceStore("strict-test", "database")
	p.SetDB(db)
	p.SetEncryptor(nil)
	if err := p.migrate(); err != nil {
		t.Fatal(err)
	}
	if strict {
		if err := p.EnableStrictWorkflowAuthority(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func strictEngine(t *testing.T, p *PersistenceStore) *StateMachineEngine {
	t.Helper()
	e := NewStateMachineEngine("strict-test")
	e.SetPersistence(p)
	if err := e.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestStrictWorkflowAuthorityLegacyAndMarkedWriters(t *testing.T) {
	t.Run("legacy-default-and-nonempty-refusal", func(t *testing.T) {
		p := openStrictFixture(t, filepath.Join(t.TempDir(), "legacy.sqlite"), false)
		e := strictEngine(t, p)
		inst, err := e.CreateWorkflow("order-workflow", "id", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := p.EnableStrictWorkflowAuthority(t.Context()); err == nil {
			t.Fatal("nonempty legacy DB acquired strict marker")
		}
		if err := e.TriggerTransition(t.Context(), "id", "process", nil); err != nil {
			t.Fatal(err)
		}
		if inst.CurrentState != "processing" {
			t.Fatal("legacy pointer semantics changed")
		}
	})
	t.Run("marked-requires-explicit-mode-and-denies-old-writers", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "strict.sqlite")
		p := openStrictFixture(t, path, true)
		e := strictEngine(t, p)
		inst, err := e.CreateWorkflow("order-workflow", "id", nil)
		if err != nil {
			t.Fatal(err)
		}
		legacy := openStrictFixture(t, path, false)
		if err := legacy.SaveWorkflowInstance(inst); err == nil {
			t.Fatal("direct save bypassed marker")
		}
		if err := legacy.CreateWorkflowInstance(&WorkflowInstance{ID: "other", WorkflowType: inst.WorkflowType}); err == nil {
			t.Fatal("direct create bypassed marker")
		}
		if _, err := legacy.BeginWorkflowRecovery(t.Context(), inst); err == nil {
			t.Fatal("direct recovery bypassed marker")
		}
		if err := legacy.BeginWorkflowContinuation(t.Context(), inst); err == nil {
			t.Fatal("direct continuation bypassed marker")
		}
		if err := legacy.FinishWorkflowRecovery(t.Context(), inst, inst); err == nil {
			t.Fatal("direct finish bypassed marker")
		}
		old := NewStateMachineEngine("legacy-on-marked")
		if err := old.RegisterDefinition(newTestDefinition()); err != nil {
			t.Fatal(err)
		}
		if _, err := old.CreateWorkflow("order-workflow", "id", nil); err != nil {
			t.Fatal(err)
		}
		old.SetPersistence(legacy)
		var effects int
		old.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { effects++; return nil }))
		if err := old.RegisterDefinition(newTestDefinition()); err == nil {
			t.Fatal("legacy engine accepted strict definition")
		}
		if err := old.TriggerTransition(t.Context(), "id", "process", nil); err == nil || effects != 0 {
			t.Fatal("marked legacy hook admitted")
		}
		old.SetPersistence(nil)
		if err := old.TriggerTransition(t.Context(), "id", "process", nil); err == nil || effects != 0 {
			t.Fatal("legacy engine effect admitted")
		}
		if err := e.TriggerTransition(t.Context(), "id", "process", nil); err != nil {
			t.Fatal(err)
		}
		reopened := strictEngine(t, openStrictFixture(t, path, true))
		if err := reopened.LoadAllPersistedInstances(); err != nil {
			t.Fatal(err)
		}
		got, err := reopened.GetInstance("id")
		if err != nil || got.CurrentState != "processing" {
			t.Fatalf("canonical reopen: %+v %v", got, err)
		}
	})
}

func TestStrictWorkflowAuthorityDetachedGraphAndEvent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "strict.sqlite")
	p := openStrictFixture(t, path, true)
	e := NewStateMachineEngine("strict")
	e.SetPersistence(p)
	def := newTestDefinition()
	def.Data = map[string]any{"nested": map[string]any{"x": "original"}}
	if err := e.RegisterDefinition(def); err != nil {
		t.Fatal(err)
	}
	def.Transitions["process"].ToState = "cancelled"
	def.Data["nested"].(map[string]any)["x"] = "foreign"
	initial := map[string]any{"nested": map[string]any{"x": "original"}}
	inst, err := e.CreateWorkflow("order-workflow", "id", initial)
	if err != nil {
		t.Fatal(err)
	}
	initial["nested"].(map[string]any)["x"] = "foreign"
	inst.Data["nested"].(map[string]any)["x"] = "foreign"
	inst.CurrentState = "cancelled"
	read, err := e.GetInstance("id")
	if err != nil {
		t.Fatal(err)
	}
	read.Data["nested"].(map[string]any)["x"] = "foreign"
	input := map[string]any{"event": map[string]any{"x": "input"}}
	e.SetTransitionHandler(NewFunctionTransitionHandler(func(_ context.Context, event TransitionEvent) error {
		if event.ToState != "processing" {
			t.Errorf("escaped graph: %+v", event)
		}
		event.Data["event"].(map[string]any)["x"] = "handler"
		return nil
	}))
	if err := e.TriggerTransition(t.Context(), "id", "process", input); err != nil {
		t.Fatal(err)
	}
	if input["event"].(map[string]any)["x"] != "input" {
		t.Fatal("escaped event mutation")
	}
	got, err := e.GetInstance("id")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"nested": map[string]any{"x": "original"}, "event": map[string]any{"x": "handler"}}
	if !reflect.DeepEqual(got.Data, want) || got.CurrentState != "processing" {
		t.Fatalf("canonical state %+v", got)
	}
	other := NewStateMachineEngine("other")
	other.SetPersistence(openStrictFixture(t, path, true))
	if err := other.RegisterDefinition(def); err == nil {
		t.Fatal("different pinned graph accepted")
	}
	if count, err := e.RecoverProcessingInstancesWithError(t.Context(), []string{"processing"}); count != 0 || err == nil {
		t.Fatal("strict recovery supported without qualification")
	}
}

func TestStrictWorkflowAuthorityUnknownAndStale(t *testing.T) {
	path := filepath.Join(t.TempDir(), "strict.sqlite")
	a := strictEngine(t, openStrictFixture(t, path, true))
	b := strictEngine(t, openStrictFixture(t, path, true))
	if _, err := a.CreateWorkflow("order-workflow", "id", nil); err != nil {
		t.Fatal(err)
	}
	if err := b.LoadAllPersistedInstances(); err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("external effect uncertain")
	effects := 0
	a.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { effects++; return sentinel }))
	if err := a.TriggerTransition(t.Context(), "id", "process", nil); !errors.Is(err, sentinel) {
		t.Fatalf("handler error lost: %v", err)
	}
	b.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { effects++; return nil }))
	if err := b.TriggerTransition(t.Context(), "id", "cancel", nil); err == nil {
		t.Fatal("pending claim admitted competitor")
	}
	fresh := strictEngine(t, openStrictFixture(t, path, true))
	if err := fresh.LoadAllPersistedInstances(); err != nil {
		t.Fatal(err)
	}
	fresh.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { effects++; return nil }))
	if err := fresh.TriggerTransition(t.Context(), "id", "process", nil); err == nil || effects != 1 {
		t.Fatal("pending claim replayed after reopen")
	}
	got, err := fresh.GetInstance("id")
	if err != nil || got.CurrentState != "new" {
		t.Fatalf("unknown state published: %+v %v", got, err)
	}
	if _, err := a.CreateWorkflow("order-workflow", "clean", nil); err != nil {
		t.Fatal(err)
	}
	// A's current local version is known; a second owner commits it first.
	a.SetTransitionHandler(nil)
	if err := b.LoadAllPersistedInstances(); err != nil {
		t.Fatal(err)
	}
	if err := a.TriggerTransition(t.Context(), "clean", "process", nil); err != nil {
		t.Fatal(err)
	}
	if err := b.TriggerTransition(t.Context(), "clean", "cancel", nil); err == nil {
		t.Fatal("stale source admitted")
	}
}

// Test-only raw SQL observation; never calls legacy public read APIs on a marked
// database. The fixture callers use disabled encryption, and encrypted custody
// is tested separately with explicit strict reopen and verified snapshot.
func observeStrictRows(p *PersistenceStore, kind string) ([]*WorkflowInstance, error) {
	if p.encryptor != nil && p.encryptor.Enabled() {
		return nil, errors.New("raw fixture requires disabled encryption")
	}
	rows, err := p.db.Query(`SELECT id,workflow_type,current_state,previous_state,data,start_time,last_updated,completed,error_msg FROM workflow_instances WHERE workflow_type=?`, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []*WorkflowInstance
	for rows.Next() {
		row, err := scanWorkflowInstance(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}
