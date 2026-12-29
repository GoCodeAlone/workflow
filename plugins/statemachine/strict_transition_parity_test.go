package statemachine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/module"
	"gopkg.in/yaml.v3"
)

// Only Go enrolls the store. The registered step consumes that same service.
func TestStrictTransitionParity(t *testing.T) {
	for _, entry := range []string{"go", "go-step", "registered-yaml"} {
		for _, fail := range []bool{true, false} {
			if entry == "go" && !fail {
				continue // Direct calls have no fail_on_error option.
			}
			name := entry
			if entry != "go" {
				name += fmt.Sprintf("/fail_on_error=%t", fail)
			}
			for _, scenario := range []string{"contention", "refused-finish", "pending-reopen"} {
				t.Run(name+"/"+scenario, func(t *testing.T) {
					checkStrictParity(t, entry, fail, scenario)
				})
			}
		}
	}
}

type strictParityOwner struct {
	orderFixture
	database        *module.WorkflowDatabase
	pending, closed bool
}

func openStrictParityOwner(t *testing.T, ctx context.Context, path string, handler module.TransitionHandler) *strictParityOwner {
	t.Helper()
	f := &strictParityOwner{
		orderFixture: orderFixture{engine: module.NewStateMachineEngine("fsm"), app: module.NewMockApplication()},
		database:     module.NewWorkflowDatabase("fsm-db", module.DatabaseConfig{Driver: "sqlite", DSN: path, MaxOpenConns: 1}),
	}
	t.Cleanup(func() { f.shutdown(t) })
	if err := f.database.Init(f.app); err != nil {
		t.Fatal(err)
	}
	store := module.NewPersistenceStore("fsm-store", "fsm-db")
	store.SetEncryptor(nil)
	if err := store.Init(f.app); err != nil {
		t.Fatal(err)
	}
	if err := store.EnableStrictWorkflowAuthority(ctx); err != nil {
		t.Fatal(err)
	}
	f.engine.SetPersistence(store)
	if err := f.engine.RegisterDefinition(&module.StateMachineDefinition{
		Name: "order", InitialState: "new",
		States: map[string]*module.State{
			"new": {Name: "new"}, "processing": {Name: "processing"}, "cancelled": {Name: "cancelled", IsFinal: true},
		},
		Transitions: map[string]*module.Transition{
			"process": {Name: "process", FromState: "new", ToState: "processing"},
			"cancel":  {Name: "cancel", FromState: "new", ToState: "cancelled"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	f.engine.SetTransitionHandler(handler)
	if err := f.app.RegisterService("fsm", f.engine); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *strictParityOwner) shutdown(t *testing.T) {
	t.Helper()
	if f.closed {
		return
	}
	f.closed = true
	err := f.close() // The shared order fixture bounds Stop independently.
	if f.pending {
		if err == nil || !strings.Contains(err.Error(), "1 unresolved persistence outcomes") {
			t.Errorf("expected one unresolved outcome at shutdown, got %v", err)
		}
	} else if err != nil {
		t.Error(err)
	}
	if err := f.database.Close(); err != nil {
		t.Error(err)
	}
}

// Build the actual step before starting the contender. Factory/setup errors
// cannot serve as evidence of a refused transition.
func (f *strictParityOwner) prepare(t *testing.T, entry, edge string, fail bool) func(context.Context) (*module.StepResult, error) {
	t.Helper()
	data := map[string]any{"last_event": edge}
	if entry == "go" {
		return func(ctx context.Context) (*module.StepResult, error) {
			return nil, f.engine.TriggerTransition(ctx, matrixID, edge, data)
		}
	}
	var step module.PipelineStep
	if entry == "go-step" {
		var err error
		step, err = module.NewStateMachineTransitionStepFactory()("strict", map[string]any{
			"statemachine": "fsm", "entity_id": matrixID, "event": edge, "fail_on_error": fail, "data": data,
		}, f.app)
		if err != nil {
			t.Fatal(err)
		}
	} else {
		var cfg struct {
			Type   string         `yaml:"type"`
			Config map[string]any `yaml:"config"`
		}
		raw := fmt.Sprintf("type: step.statemachine_transition\nconfig:\n  statemachine: fsm\n  entity_id: %s\n  event: %s\n  fail_on_error: %t\n  data:\n    last_event: %s\n", matrixID, edge, fail, edge)
		if err := yaml.Unmarshal([]byte(raw), &cfg); err != nil {
			t.Fatal(err)
		}
		factory := New().StepFactories()[cfg.Type]
		if factory == nil {
			t.Fatal("missing registered transition factory")
		}
		built, err := factory("strict", cfg.Config, f.app)
		if err != nil {
			t.Fatal(err)
		}
		var ok bool
		step, ok = built.(module.PipelineStep)
		if !ok {
			t.Fatal("expected registered PipelineStep")
		}
	}
	return func(ctx context.Context) (*module.StepResult, error) {
		return step.Execute(ctx, module.NewPipelineContext(nil, nil))
	}
}

type strictParityResult struct {
	step *module.StepResult
	err  error
}

func (r strictParityResult) require(t *testing.T, entry string, fail bool, reason string) {
	t.Helper()
	if reason == "" {
		want := map[string]any{"transition_ok": true, "new_state": "processing"}
		if r.err != nil || (entry == "go" && r.step != nil) || (entry != "go" && (r.step == nil || !reflect.DeepEqual(r.step.Output, want))) {
			t.Fatalf("expected accepted process, got %+v, %v", r.step, r.err)
		}
		return
	}
	var detail string
	if fail {
		if r.err == nil || r.step != nil {
			t.Fatalf("expected transition error, got %+v, %v", r.step, r.err)
		}
		detail = r.err.Error()
		if entry != "go" {
			var ok bool
			detail, ok = strings.CutPrefix(detail, `statemachine_transition step "strict": transition failed: `)
			if !ok {
				t.Fatalf("missing step error: %v", r.err)
			}
		}
	} else {
		if r.err != nil || r.step == nil || len(r.step.Output) != 2 || r.step.Output["transition_ok"] != false {
			t.Fatalf("expected refused step, got %+v, %v", r.step, r.err)
		}
		detail, _ = r.step.Output["error"].(string)
	}
	if reason == "strict completion write refused" {
		if !strings.HasPrefix(detail, reason+": ") || !strings.Contains(detail, "fixture refused finish") {
			t.Fatalf("wrong SQLite failure: %q", detail)
		}
	} else if detail != reason {
		t.Fatalf("got %q, want %q", detail, reason)
	}
}

func requireStrictLocal(t *testing.T, f *strictParityOwner, want module.WorkflowInstance) {
	t.Helper()
	got, err := f.engine.GetInstanceSnapshot(matrixID)
	if err != nil || !reflect.DeepEqual(got, &want) {
		t.Fatalf("local state %+v, want %+v: %v", got, want, err)
	}
}

// A separate SQLite pool reads row, revision and the single receipt together.
// Keep the first durable token across the callback, finish and reopen.
func requireStrictReceipt(t *testing.T, ctx context.Context, db *sql.DB, want module.WorkflowInstance, source, token string) string {
	t.Helper()
	data, err := json.Marshal(want.Data)
	if err != nil {
		t.Fatal(err)
	}
	var seen string
	err = db.QueryRowContext(ctx, `
        SELECT c.token FROM workflow_instances i
        JOIN workflow_authority_revisions r ON r.instance_id=i.id
        JOIN workflow_authority_claims c ON c.instance_id=i.id AND c.graph_digest=r.graph_digest
        WHERE i.id=? AND i.workflow_type='order' AND i.current_state=? AND i.previous_state=?
          AND i.data=? AND i.start_time=? AND i.last_updated=? AND i.completed=0 AND i.error_msg=''
          AND (SELECT COUNT(*) FROM workflow_authority_claims)=1
          AND c.source_revision=1 AND c.source_digest=? AND c.edge='process'
          AND c.from_state='new' AND c.to_state='processing'
          AND ((i.current_state='new' AND r.revision=1 AND r.row_digest=c.source_digest
                AND c.status='pending' AND c.next_revision=0 AND c.next_digest='')
            OR (i.current_state='processing' AND r.revision=2 AND c.status='committed'
                AND c.next_revision=2 AND c.next_digest=r.row_digest AND r.row_digest<>c.source_digest))`,
		matrixID, want.CurrentState, want.PreviousState, string(data), want.StartTime.Format(time.RFC3339Nano), want.LastUpdated.Format(time.RFC3339Nano), source).Scan(&seen)
	if err != nil || seen == "" || (token != "" && token != seen) {
		t.Fatalf("unexpected canonical %s row or claim: %v", want.CurrentState, err)
	}
	return seen
}

func checkStrictParity(t *testing.T, entry string, fail bool, scenario string) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	path := filepath.Join(t.TempDir(), "strict.db")
	entered, release := make(chan module.TransitionEvent, 1), make(chan struct{})
	unknown := errors.New("fixture unknown outcome")
	var effects atomic.Int32
	handler := module.NewFunctionTransitionHandler(func(ctx context.Context, e module.TransitionEvent) error {
		if effects.Add(1) != 1 {
			return errors.New("unexpected second effect")
		}
		entered <- e
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release:
			if scenario == "pending-reopen" {
				return unknown
			}
			return nil
		}
	})
	a := openStrictParityOwner(t, ctx, path, handler)
	initial, err := a.engine.CreateWorkflow("order", matrixID, map[string]any{"owner": "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	source := module.WorkflowInstance{ID: matrixID, WorkflowType: "order", CurrentState: "new", Data: map[string]any{"owner": "fixture"}, StartTime: initial.StartTime, LastUpdated: initial.StartTime}
	requireStrictLocal(t, a, source)
	openObserver := func() *sql.DB {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := db.Close(); err != nil {
				t.Error(err)
			}
		})
		return db
	}
	observer := openObserver()
	var digest string
	if err := observer.QueryRowContext(ctx, "SELECT row_digest FROM workflow_authority_revisions WHERE instance_id=? AND revision=1", matrixID).Scan(&digest); err != nil || digest == "" {
		t.Fatalf("missing source revision: %v", err)
	}
	var b *strictParityOwner
	if scenario == "contention" {
		b = openStrictParityOwner(t, ctx, path, handler)
		if err := b.engine.LoadAllPersistedInstances(); err != nil {
			t.Fatal(err)
		}
		requireStrictLocal(t, b, source)
	}
	if scenario == "refused-finish" {
		if _, err := a.database.DB().ExecContext(ctx, `CREATE TRIGGER refuse_finish BEFORE UPDATE OF current_state ON workflow_instances
            WHEN OLD.current_state='new' AND NEW.current_state='processing'
            BEGIN SELECT RAISE(ABORT,'fixture refused finish'); END`); err != nil {
			t.Fatal(err)
		}
	}
	// Buffered results and an independent cleanup join also cover early Fatal.
	start := func(f *strictParityOwner, edge string) <-chan strictParityResult {
		invoke := f.prepare(t, entry, edge, fail)
		result := make(chan strictParityResult, 1)
		done := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Error("transition did not drain after cancellation")
			}
		})
		go func() {
			defer close(done)
			step, err := invoke(ctx)
			result <- strictParityResult{step, err}
		}()
		return result
	}
	await := func(result <-chan strictParityResult) strictParityResult {
		select {
		case r := <-result:
			if ctx.Err() != nil {
				t.Fatal(ctx.Err())
			}
			return r
		case <-ctx.Done():
			t.Fatal(ctx.Err())
			return strictParityResult{}
		}
	}
	first := start(a, "process")
	var event module.TransitionEvent
	select {
	case event = <-entered:
	case r := <-first:
		t.Fatalf("no callback: %+v", r)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if event.WorkflowID != matrixID || event.FromState != "new" || event.ToState != "processing" || event.TransitionID != "process" || event.Timestamp.IsZero() || !reflect.DeepEqual(event.Data, map[string]any{"last_event": "process"}) {
		t.Fatalf("unexpected effect %+v", event)
	}
	token := requireStrictReceipt(t, ctx, observer, source, digest, "")
	requireStrictLocal(t, a, source)
	if b != nil {
		await(start(b, "cancel")).require(t, entry, fail, "strict workflow claim refused: pending, stale, or changed source")
		requireStrictLocal(t, b, source)
		requireStrictReceipt(t, ctx, observer, source, digest, token)
	}
	close(release)
	result := await(first)
	want := source
	a.pending = scenario != "contention"
	switch scenario {
	case "contention":
		result.require(t, entry, fail, "")
		want.PreviousState, want.CurrentState, want.LastUpdated = "new", "processing", event.Timestamp
		want.Data = map[string]any{"owner": "fixture", "last_event": "process"}
	case "refused-finish":
		result.require(t, entry, fail, "strict completion write refused")
	case "pending-reopen":
		result.require(t, entry, fail, "strict transition callback outcome requires reconciliation: "+unknown.Error())
		if fail && !errors.Is(result.err, unknown) {
			t.Fatal("handler cause lost")
		}
	}
	requireStrictLocal(t, a, want)
	requireStrictReceipt(t, ctx, observer, want, digest, token)
	if a.pending {
		// No engine or observer connection survives this restart.
		a.shutdown(t)
		if err := observer.Close(); err != nil {
			t.Fatal(err)
		}
		fresh := openStrictParityOwner(t, ctx, path, handler)
		if err := fresh.engine.LoadAllPersistedInstances(); err != nil {
			t.Fatal(err)
		}
		fresh.pending = true
		observer = openObserver()
		requireStrictLocal(t, fresh, source)
		requireStrictReceipt(t, ctx, observer, source, digest, token)
		await(start(fresh, "process")).require(t, entry, fail, "strict transition unavailable")
		requireStrictLocal(t, fresh, source)
		requireStrictReceipt(t, ctx, observer, source, digest, token)
	}
	if effects.Load() != 1 {
		t.Fatalf("effects=%d, want one", effects.Load())
	}
}
