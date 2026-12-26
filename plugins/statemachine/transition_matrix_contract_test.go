package statemachine

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/GoCodeAlone/modular/statetest"
	"github.com/GoCodeAlone/workflow/module"
	"gopkg.in/yaml.v3"
)

const matrixID = "order-matrix"

// The expected transition graph is declared independently of the registered
// definition. Every refusal must preserve full owner state and effect history.
func orderMatrix(entry string) statetest.Spec {
	spec := statetest.Spec{
		States: []string{"new", "processing", "shipped", "delivered", "cancelled"},
		Events: []string{"process", "ship", "deliver", "cancel", "unknown"},
	}
	targets := [][]string{
		{"processing", "", "", "cancelled", ""},
		{"", "shipped", "", "", ""},
		{"", "", "delivered", "", ""},
		{"", "", "", "", ""},
		{"", "", "", "", ""},
	}
	requiredSource := []string{"new", "processing", "shipped", "new", ""}
	for row, from := range spec.States {
		for col, event := range spec.Events {
			cell := statetest.Cell{From: from, Event: event}
			if to := targets[row][col]; to != "" {
				cell.To, cell.Outcome = to, statetest.Accept
				cell.Check = func(before, after statetest.Snapshot) error {
					return checkOrderEffect(before, after, from, event, to)
				}
			} else {
				cell.Outcome = statetest.Refuse
				reason := fmt.Sprintf("cannot trigger transition '%s' from state '%s', expected '%s'", event, from, requiredSource[col])
				if event == "unknown" {
					reason = "transition 'unknown' not found in workflow 'order'"
				}
				cell.MatchError = func(err error) bool {
					return err != nil && err.Error() == orderBoundaryError(entry, reason)
				}
			}
			spec.Cells = append(spec.Cells, cell)
		}
	}
	return spec
}

func orderBoundaryError(entry, reason string) string {
	if entry == "go" {
		return reason
	}
	return fmt.Sprintf("statemachine_transition step %q: transition failed: %s", "order-matrix", reason)
}

type orderEvidence struct {
	Instance module.WorkflowInstance
	Trace    []module.TransitionEvent
}

func checkOrderEffect(before, after statetest.Snapshot, from, event, to string) error {
	var old, next orderEvidence
	if err := json.Unmarshal([]byte(before.Evidence), &old); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(after.Evidence), &next); err != nil {
		return err
	}
	if len(next.Trace) != len(old.Trace)+1 || !slices.EqualFunc(old.Trace, next.Trace[:len(old.Trace)], func(a, b module.TransitionEvent) bool {
		return reflect.DeepEqual(a, b)
	}) {
		return fmt.Errorf("expected exactly one appended real handler event")
	}
	last := next.Trace[len(old.Trace)]
	wantData := map[string]any{"last_event": event}
	if last.WorkflowID != matrixID || last.TransitionID != event || last.FromState != from || last.ToState != to ||
		last.Timestamp.IsZero() || !last.Timestamp.Equal(next.Instance.LastUpdated) || !reflect.DeepEqual(last.Data, wantData) {
		return fmt.Errorf("handler event differs from independent transition contract")
	}
	want := old.Instance
	want.CurrentState, want.PreviousState = to, from
	want.Completed = to == "delivered" || to == "cancelled"
	if to == "cancelled" {
		want.Error = "Workflow ended in error state"
	}
	if next.Instance.LastUpdated.Before(old.Instance.LastUpdated) || next.Instance.LastUpdated.IsZero() {
		return fmt.Errorf("owner timestamp regressed or missing")
	}
	want.LastUpdated = next.Instance.LastUpdated
	want.Data = map[string]any{"owner": "fixture", "last_event": event}
	if want.ID != matrixID || want.WorkflowType != "order" || !reflect.DeepEqual(want, next.Instance) {
		return fmt.Errorf("owner instance differs from independent transition contract")
	}
	return nil
}

type orderFixture struct {
	engine *module.StateMachineEngine
	app    *module.MockApplication
	mu     sync.Mutex
	trace  []module.TransitionEvent
}

// The definition is a normal production registration, not the oracle input.
func makeOrderFixture(ctx context.Context, initial string, traceCopies int) (*orderFixture, error) {
	f := &orderFixture{engine: module.NewStateMachineEngine("fsm"), app: module.NewMockApplication()}
	if err := f.engine.RegisterDefinition(&module.StateMachineDefinition{
		Name: "order", InitialState: "new",
		States: map[string]*module.State{
			"new": {Name: "new"}, "processing": {Name: "processing"}, "shipped": {Name: "shipped"},
			"delivered": {Name: "delivered", IsFinal: true}, "cancelled": {Name: "cancelled", IsFinal: true, IsError: true},
		},
		Transitions: map[string]*module.Transition{
			"process": {Name: "process", FromState: "new", ToState: "processing"},
			"ship":    {Name: "ship", FromState: "processing", ToState: "shipped"},
			"deliver": {Name: "deliver", FromState: "shipped", ToState: "delivered"},
			"cancel":  {Name: "cancel", FromState: "new", ToState: "cancelled"},
		},
	}); err != nil {
		return f, err
	}
	if err := f.app.RegisterService("fsm", f.engine); err != nil {
		return f, err
	}
	f.engine.SetTransitionHandler(module.NewFunctionTransitionHandler(func(_ context.Context, event module.TransitionEvent) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		event.Data = maps.Clone(event.Data) // fixture values are scalar
		for range traceCopies {
			f.trace = append(f.trace, event)
		}
		return nil
	}))
	if _, err := f.engine.CreateWorkflow("order", matrixID, map[string]any{"owner": "fixture"}); err != nil {
		return f, err
	}
	prefixes := map[string][]string{
		"new": {}, "processing": {"process"}, "shipped": {"process", "ship"},
		"delivered": {"process", "ship", "deliver"}, "cancelled": {"cancel"},
	}
	prefix, ok := prefixes[initial]
	if !ok {
		return f, fmt.Errorf("unknown fixture starting state %q", initial)
	}
	for _, event := range prefix {
		if err := f.apply(ctx, "go", event); err != nil {
			return f, err
		}
	}
	return f, nil
}

func (f *orderFixture) read() (statetest.Snapshot, error) {
	inst, err := f.engine.GetInstanceSnapshot(matrixID)
	if err != nil {
		return statetest.Snapshot{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	// Serialize snapshot immediately; fixture data contains only scalar values.
	data, err := json.Marshal(orderEvidence{Instance: *inst, Trace: f.trace})
	if err != nil {
		return statetest.Snapshot{}, err
	}
	return statetest.Snapshot{State: inst.CurrentState, Evidence: string(data)}, nil
}

func (f *orderFixture) close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	return f.engine.Stop(ctx)
}

func (f *orderFixture) apply(ctx context.Context, entry, event string) error {
	if entry == "go" {
		return f.engine.TriggerTransition(ctx, matrixID, event, map[string]any{"last_event": event})
	}
	var step module.PipelineStep
	var err error
	switch entry {
	case "go-step":
		step, err = module.NewStateMachineTransitionStepFactory()("order-matrix", map[string]any{
			"statemachine": "fsm", "entity_id": matrixID, "event": event, "fail_on_error": true,
			"data": map[string]any{"last_event": event},
		}, f.app)
	case "registered-yaml":
		var cfg struct {
			Type   string         `yaml:"type"`
			Config map[string]any `yaml:"config"`
		}
		if err = yaml.Unmarshal([]byte(fmt.Sprintf("type: step.statemachine_transition\nconfig:\n  statemachine: fsm\n  entity_id: %s\n  event: %s\n  fail_on_error: true\n  data:\n    last_event: %s\n", matrixID, event, event)), &cfg); err != nil {
			return err
		}
		factory := New().StepFactories()[cfg.Type]
		if factory == nil {
			return fmt.Errorf("registered step factory missing")
		}
		raw, buildErr := factory("order-matrix", cfg.Config, f.app)
		if buildErr != nil {
			return buildErr
		}
		var ok bool
		step, ok = raw.(module.PipelineStep)
		if !ok {
			return fmt.Errorf("registered step is not a pipeline step")
		}
	default:
		return fmt.Errorf("unknown adapter %q", entry)
	}
	if err != nil {
		return err
	}
	result, err := step.Execute(ctx, module.NewPipelineContext(nil, nil))
	if err != nil {
		return err
	}
	inst, err := f.engine.GetInstanceSnapshot(matrixID)
	if err != nil {
		return err
	}
	if result == nil || result.Output["transition_ok"] != true || result.Output["new_state"] != inst.CurrentState {
		return fmt.Errorf("step did not report authoritative transition result")
	}
	return nil
}

func orderAdapter(ctx context.Context, entry string, traceCopies int) statetest.Adapter {
	return statetest.Adapter{Name: entry, Setup: func(state string) (statetest.Driver, error) {
		f, err := makeOrderFixture(ctx, state, traceCopies)
		return statetest.Driver{Apply: func(event string) error { return f.apply(ctx, entry, event) }, Read: f.read, Close: f.close}, err
	}}
}

func requireOrderReport(t *testing.T, report statetest.Report, err error, count int) {
	t.Helper()
	if err != nil || report.Executed != count || report.Excluded != 0 || report.Failed != 0 || len(report.Results) != count || len(report.FixtureFailures) != 0 {
		t.Fatalf("model qualification failed: executed=%d excluded=%d failed=%d results=%d fixtureFailures=%v err=%v", report.Executed, report.Excluded, report.Failed, len(report.Results), report.FixtureFailures, err)
	}
}

func TestTransitionMatrixContractAcrossEntrypoints(t *testing.T) {
	for _, entry := range []string{"go", "go-step", "registered-yaml"} {
		t.Run(entry, func(t *testing.T) {
			spec := orderMatrix(entry)
			adapter := orderAdapter(t.Context(), entry, 1)
			report, err := statetest.RunMatrix(spec, adapter)
			requireOrderReport(t, report, err, 25)
			accept, refuse := 0, 0
			for _, r := range report.Results {
				switch r.Outcome {
				case statetest.Accept:
					accept++
				case statetest.Refuse:
					refuse++
				default:
					t.Fatalf("unexpected outcome %s", r.Outcome)
				}
			}
			if accept != 4 || refuse != 21 {
				t.Fatalf("wrong coverage: %d accept, %d refuse", accept, refuse)
			}
			for _, seed := range []uint64{1, 17, 42} {
				t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
					report, err := statetest.RunSequence(spec, adapter, "new", seed, 40)
					requireOrderReport(t, report, err, 40)
				})
			}
		})
	}
}

func TestTransitionMatrixRefusesBrokenEffectEvidence(t *testing.T) {
	// Mutate the test observer only, never the production state machine.
	for _, copies := range []int{0, 2} {
		t.Run(fmt.Sprintf("copies-%d", copies), func(t *testing.T) {
			report, err := statetest.RunMatrix(orderMatrix("go"), orderAdapter(t.Context(), "go", copies))
			if err == nil || report.Failed != 4 || report.Executed != 25 || report.Excluded != 0 {
				t.Fatalf("expected all four acceptance effect checks to fail; report=%+v err=%v", report, err)
			}
		})
	}
}
