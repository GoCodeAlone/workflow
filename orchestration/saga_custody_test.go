package orchestration

import (
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestSagaCannotFinishWithoutExpectedCompensationEvidence(t *testing.T) {
	for _, mode := range []string{"running", "unrecorded", "unknown", "duplicate", "complete"} {
		t.Run(mode, func(t *testing.T) {
			c := NewCoordinator(nil)
			c.StartSaga("s", "pipe", SagaConfig{Enabled: true, TrackCompensation: true})
			for _, name := range []string{"one", "two"} {
				if err := c.RecordStepCompleted("s", CompletedStep{Name: name}, &CompensationStep{StepName: name, Type: "restore"}); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "running" {
				plan, err := c.TriggerCompensation(t.Context(), "s", "third", errors.New("failed"))
				if err != nil || len(plan.Steps) != 2 {
					t.Fatalf("bad plan: %+v %v", plan, err)
				}
			}
			switch mode {
			case "unknown":
				if err := c.RecordCompensation("s", "unplanned", nil); err == nil {
					t.Error("unplanned compensation accepted")
				}
			case "duplicate":
				if err := c.RecordCompensation("s", "two", nil); err != nil {
					t.Fatal(err)
				}
				_ = c.RecordCompensation("s", "two", nil)
			case "complete":
				for _, name := range []string{"two", "one"} {
					if err := c.RecordCompensation("s", name, nil); err != nil {
						t.Fatal(err)
					}
				}
			}
			err := c.FinishCompensation("s")
			state, _ := c.GetState("s")
			if mode == "complete" {
				if err != nil || state.Status != SagaCompensated {
					t.Errorf("valid completion status=%s err=%v", state.Status, err)
				}
			} else if err == nil || state.Status == SagaCompensated || state.CompletedAt != nil {
				t.Errorf("unqualified completion accepted: status=%s err=%v", state.Status, err)
			}
		})
	}
}

func TestSagaCompensationReceiptsArePhaseAndPlanBound(t *testing.T) {
	c := NewCoordinator(nil)
	c.StartSaga("s", "pipe", SagaConfig{})
	if err := c.RecordCompensation("s", "one", nil); err == nil {
		t.Fatal("running receipt accepted")
	}
	if err := c.RecordStepCompleted("s", CompletedStep{Name: "one"}, &CompensationStep{StepName: "one", Type: "undo"}); err != nil {
		t.Fatal(err)
	}
	if err := c.RecordStepCompleted("s", CompletedStep{Name: "one"}, &CompensationStep{StepName: "one", Type: "replace"}); err == nil {
		t.Fatal("duplicate completion accepted")
	}
	if err := c.RecordStepCompleted("s", CompletedStep{Name: "two"}, nil); err != nil {
		t.Fatal(err)
	}
	plan, err := c.TriggerCompensation(t.Context(), "s", "failed", errors.New("error"))
	if err != nil || len(plan.Steps) != 1 || plan.Steps[0].Compensation.Type != "undo" {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	if err := c.RecordCompensation("s", "two", nil); err == nil {
		t.Fatal("non-compensated step receipt accepted")
	}
	if err := c.RecordCompensation("s", "one", errors.New("")); err != nil {
		t.Fatal(err)
	}
	before, _ := c.GetState("s")
	if err := c.RecordCompensation("s", "one", errors.New("")); err != nil {
		t.Fatal(err)
	}
	after, _ := c.GetState("s")
	if !reflect.DeepEqual(before, after) {
		t.Fatal("same receipt replay mutated state")
	}
	if err := c.RecordCompensation("s", "one", nil); err == nil {
		t.Fatal("conflicting success overwrote failed receipt")
	}
	if err := c.FinishCompensation("s"); err != nil {
		t.Fatal(err)
	}
	final, _ := c.GetState("s")
	if final.Status != SagaFailed || final.CompletedAt == nil || len(final.CompensatedSteps) != 1 || final.CompensatedSteps[0].Error == "" {
		t.Fatalf("invalid final state %+v", final)
	}
	if err := c.FinishCompensation("s"); err == nil {
		t.Fatal("late finish accepted")
	}
	if err := c.RecordCompensation("s", "one", nil); err == nil {
		t.Fatal("late receipt accepted")
	}
	after, _ = c.GetState("s")
	if !reflect.DeepEqual(final, after) {
		t.Fatal("terminal state changed")
	}
}

func TestSagaTriggeredEmptyPlanCanFinish(t *testing.T) {
	c := NewCoordinator(nil)
	c.StartSaga("empty", "pipe", SagaConfig{})
	if err := c.RecordStepCompleted("empty", CompletedStep{Name: "without-undo"}, nil); err != nil {
		t.Fatal(err)
	}
	plan, err := c.TriggerCompensation(t.Context(), "empty", "failed", errors.New("fail"))
	if err != nil || len(plan.Steps) != 0 {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	if err := c.FinishCompensation("empty"); err != nil {
		t.Fatal(err)
	}
	final, _ := c.GetState("empty")
	if final.Status != SagaCompensated || final.CompletedAt == nil {
		t.Fatalf("invalid completed state %+v", final)
	}
}

func TestSagaSnapshotsAndInputCannotForgePlanOrReceipt(t *testing.T) {
	c := NewCoordinator(nil)
	start := c.StartSaga("owned", "pipe", SagaConfig{CompensationOrder: "reverse"})
	start.Status = SagaCompensated
	original := map[string]any{"nested": []any{map[string]any{"key": "original"}}}
	config := map[string]any{"headers": map[string]string{"key": "original"}}
	comp := &CompensationStep{StepName: "one", Type: "undo", Config: config}
	if err := c.RecordStepCompleted("owned", CompletedStep{Name: "one", Output: original}, comp); err != nil {
		t.Fatal(err)
	}
	comp.Type = "changed"
	config["headers"].(map[string]string)["key"] = "changed"
	original["nested"].([]any)[0].(map[string]any)["key"] = "changed"
	got, _ := c.GetState("owned")
	got.CompletedSteps[0].Name = "forged"
	got.CompletedSteps[0].Output["nested"].([]any)[0].(map[string]any)["key"] = "forged"
	again := c.StartSaga("owned", "different", SagaConfig{})
	if again.PipelineName != "pipe" || again.Status != SagaRunning || again.CompletedSteps[0].Name != "one" {
		t.Fatalf("same ID reset saga: %+v", again)
	}
	plan, err := c.TriggerCompensation(t.Context(), "owned", "failure", errors.New("failed"))
	if err != nil || len(plan.Steps) != 1 {
		t.Fatalf("plan=%+v err=%v", plan, err)
	}
	if plan.Steps[0].Compensation.Type != "undo" || plan.Steps[0].Compensation.Config["headers"].(map[string]string)["key"] != "original" || plan.Steps[0].StepOutput["nested"].([]any)[0].(map[string]any)["key"] != "original" {
		t.Fatalf("input alias changed plan: %+v", plan)
	}
	plan.Steps[0].StepOutput["nested"].([]any)[0].(map[string]any)["key"] = "forged"
	list := c.ListSagas()
	list[0].Status = SagaCompensated
	list[0].CompensatedSteps = append(list[0].CompensatedSteps, CompensatedStep{Name: "one"})
	if err := c.FinishCompensation("owned"); err == nil {
		t.Fatal("forged receipt closed saga")
	}
	if err := c.RecordCompensation("owned", "one", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.FinishCompensation("owned"); err != nil {
		t.Fatal(err)
	}
	final, _ := c.GetState("owned")
	final.CompensatedSteps[0].Error = "forged"
	*final.CompletedAt = time.Time{}
	stored, _ := c.GetState("owned")
	if stored.CompensatedSteps[0].Error != "" || stored.CompletedAt.IsZero() || stored.CompletedSteps[0].Output["nested"].([]any)[0].(map[string]any)["key"] != "original" {
		t.Fatalf("snapshot changed retained state: %+v", stored)
	}
}

func TestSagaConcurrentReceiptReplayAndSnapshotMutation(t *testing.T) {
	c := NewCoordinator(nil)
	c.StartSaga("concurrent", "pipe", SagaConfig{})
	if err := c.RecordStepCompleted("concurrent", CompletedStep{Name: "one"}, &CompensationStep{Type: "undo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.TriggerCompensation(t.Context(), "concurrent", "failed", errors.New("failed")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := c.RecordCompensation("concurrent", "one", nil); err != nil {
				t.Error(err)
			}
			s, _ := c.GetState("concurrent")
			s.Status = SagaFailed
			s.CompensatedSteps[0].Error = "forged"
		}()
	}
	wg.Wait()
	if err := c.FinishCompensation("concurrent"); err != nil {
		t.Fatal(err)
	}
	s, _ := c.GetState("concurrent")
	if s.Status != SagaCompensated || len(s.CompensatedSteps) != 1 || s.CompensatedSteps[0].Error != "" {
		t.Fatalf("concurrent replay altered state: %+v", s)
	}
}

func TestSagaSnapshotCyclicContainerDoesNotAlias(t *testing.T) {
	c := NewCoordinator(nil)
	c.StartSaga("cycle", "pipe", SagaConfig{})
	cyclic := map[string]any{"value": "original"}
	cyclic["self"] = cyclic
	if err := c.RecordStepCompleted("cycle", CompletedStep{Name: "one", Output: cyclic}, nil); err != nil {
		t.Fatal(err)
	}
	cyclic["value"] = "changed"
	s, _ := c.GetState("cycle")
	copy := s.CompletedSteps[0].Output
	if copy["self"].(map[string]any)["value"] != "original" {
		t.Fatal("cyclic input alias")
	}
	copy["value"] = "forged"
	again, _ := c.GetState("cycle")
	if again.CompletedSteps[0].Output["value"] != "original" {
		t.Fatal("cyclic snapshot alias")
	}
}

func TestSagaTypedContainerSnapshotPreservesTypeAndDetaches(t *testing.T) {
	type namedTimeline []map[string]any
	type namedMap map[string]any
	type namedList []any
	c := NewCoordinator(nil)
	c.StartSaga("typed", "pipe", SagaConfig{})
	timeline := namedTimeline{{"name": "original"}}
	raw := json.RawMessage(`{"name":"original"}`)
	headers := map[string][]string{"X-Receipt": {"original"}}
	plainTimeline := []map[string]any{{"name": "original"}}
	cyclic := namedMap{"value": "original"}
	list := namedList{cyclic}
	cyclic["list"] = list
	data := map[string]any{"timeline": timeline, "raw": raw, "headers": headers, "plain": plainTimeline, "cycle": cyclic}
	if err := c.RecordStepCompleted("typed", CompletedStep{Name: "one", Output: data}, &CompensationStep{Type: "undo", Config: data}); err != nil {
		t.Fatal(err)
	}
	timeline[0]["name"] = "input mutation"
	raw[0] = 'X'
	headers["X-Receipt"][0] = "input mutation"
	plainTimeline[0]["name"] = "input mutation"
	cyclic["value"] = "input mutation"
	check := func(v map[string]any, label string) {
		t.Helper()
		if v["timeline"].(namedTimeline)[0]["name"] != "original" ||
			string(v["raw"].(json.RawMessage)) != `{"name":"original"}` ||
			v["headers"].(map[string][]string)["X-Receipt"][0] != "original" ||
			v["plain"].([]map[string]any)[0]["name"] != "original" ||
			v["cycle"].(namedMap)["list"].(namedList)[0].(namedMap)["value"] != "original" {
			t.Errorf("%s shared mutable typed container", label)
		}
	}
	mutate := func(v map[string]any) {
		v["timeline"].(namedTimeline)[0]["name"] = "snapshot mutation"
		v["raw"].(json.RawMessage)[0] = 'X'
		v["headers"].(map[string][]string)["X-Receipt"][0] = "snapshot mutation"
		v["plain"].([]map[string]any)[0]["name"] = "snapshot mutation"
		v["cycle"].(namedMap)["list"].(namedList)[0].(namedMap)["value"] = "snapshot mutation"
	}
	state, _ := c.GetState("typed")
	check(state.CompletedSteps[0].Output, "record output")
	mutate(state.CompletedSteps[0].Output)
	plan, err := c.TriggerCompensation(t.Context(), "typed", "failure", errors.New("failure"))
	if err != nil || len(plan.Steps) != 1 {
		t.Fatalf("plan err=%v", err)
	}
	check(plan.Steps[0].StepOutput, "plan output")
	check(plan.Steps[0].Compensation.Config, "plan config")
	mutate(plan.Steps[0].StepOutput)
	mutate(plan.Steps[0].Compensation.Config)
	again, _ := c.GetState("typed")
	check(again.CompletedSteps[0].Output, "retained output")
}

// Saga has no registered YAML entrypoint; exercise the same actual Coordinator
// contract for Go constructed and parsed-YAML data shaped values.
func TestSagaSnapshotGoAndParsedYAMLDataParity(t *testing.T) {
	for _, source := range []string{"go", "yaml"} {
		t.Run(source, func(t *testing.T) {
			data := map[string]any{"timeline": []any{map[string]any{"name": "original"}}}
			if source == "yaml" {
				if err := yaml.Unmarshal([]byte("timeline:\n  - name: original\n"), &data); err != nil {
					t.Fatal(err)
				}
			}
			c := NewCoordinator(nil)
			c.StartSaga(source, "pipe", SagaConfig{})
			if err := c.RecordStepCompleted(source, CompletedStep{Name: "one", Output: data}, &CompensationStep{Type: "undo", Config: data}); err != nil {
				t.Fatal(err)
			}
			data["timeline"].([]any)[0].(map[string]any)["name"] = "changed"
			plan, err := c.TriggerCompensation(t.Context(), source, "failure", errors.New("failed"))
			if err != nil || len(plan.Steps) != 1 {
				t.Fatalf("plan err=%v", err)
			}
			for _, payload := range []map[string]any{plan.Steps[0].StepOutput, plan.Steps[0].Compensation.Config} {
				if payload["timeline"].([]any)[0].(map[string]any)["name"] != "original" {
					t.Fatalf("%s data custody changed", source)
				}
				payload["timeline"].([]any)[0].(map[string]any)["name"] = "forged"
			}
			state, _ := c.GetState(source)
			if state.CompletedSteps[0].Output["timeline"].([]any)[0].(map[string]any)["name"] != "original" {
				t.Fatal("plan alias changed stored data")
			}
		})
	}
}

func TestSagaSnapshotCollectionNilArrayAndOpaqueContract(t *testing.T) {
	type namedSlice []string
	type namedMap map[string][]string
	type opaque struct{ Content map[string]string }
	var nilSlice namedSlice
	var nilMap namedMap
	value := &opaque{Content: map[string]string{"key": "original"}}
	array := [1]map[string]string{{"key": "original"}}
	data := map[string]any{"nilSlice": nilSlice, "nilMap": nilMap, "empty": namedSlice{}, "array": array, "opaque": value}
	c := NewCoordinator(nil)
	c.StartSaga("shapes", "pipe", SagaConfig{})
	if err := c.RecordStepCompleted("shapes", CompletedStep{Name: "one", Output: data}, nil); err != nil {
		t.Fatal(err)
	}
	array[0]["key"] = "changed"
	s, _ := c.GetState("shapes")
	out := s.CompletedSteps[0].Output
	if out["nilSlice"].(namedSlice) != nil || out["nilMap"].(namedMap) != nil || out["empty"].(namedSlice) == nil || out["array"].([1]map[string]string)[0]["key"] != "original" || out["opaque"] != value {
		t.Fatal("collection or opaque value contract changed")
	}
}

func TestSagaDetachedScalarMapAndDeferredPlanCustody(t *testing.T) {
	type label string
	c := NewCoordinator(nil)
	first := c.StartSaga("scalar", "pipe", SagaConfig{CompensationOrder: "reverse"})
	first.Status = SagaFailed

	output := map[string]any{"label": label("original"), "nil": nil}
	config := map[string]any{}
	if err := c.RecordStepCompleted("scalar", CompletedStep{Name: "without-undo"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.RecordStepCompleted("scalar", CompletedStep{Name: "with-undo", Output: output}, &CompensationStep{
		StepName: "with-undo", Type: "restore", Config: config,
	}); err != nil {
		t.Fatal(err)
	}
	output["label"] = label("input changed")
	config["unexpected"] = true

	repeated := c.StartSaga("scalar", "unrelated", SagaConfig{})
	if repeated.Status != SagaRunning || repeated.PipelineName != "pipe" ||
		repeated.CompletedSteps[1].Output["label"] != label("original") ||
		repeated.CompletedSteps[1].Output["nil"] != nil {
		t.Fatalf("retained saga or scalar type changed: %+v", repeated)
	}
	if repeated.compensations != nil || repeated.compensationRegistrations != nil {
		t.Fatal("snapshot exposed coordinator-private compensation plan")
	}
	repeated.CompletedSteps[1].Output["label"] = label("snapshot changed")

	plan, err := c.TriggerCompensation(t.Context(), "scalar", "failed", errors.New("failed"))
	if err != nil || len(plan.Steps) != 1 {
		t.Fatalf("unexpected plan: %+v %v", plan, err)
	}
	action := plan.Steps[0]
	if action.StepName != "with-undo" || action.Compensation.Type != "restore" ||
		action.Compensation.Config == nil || len(action.Compensation.Config) != 0 ||
		action.StepOutput["label"] != label("original") {
		t.Fatalf("deferred plan lost ownership or concrete types: %+v", action)
	}
	action.Compensation.Config["changed"] = true
	action.StepOutput["label"] = label("plan changed")
	if err := c.RecordCompensation("scalar", "without-undo", nil); err == nil {
		t.Fatal("unplanned receipt accepted")
	}
	if err := c.RecordCompensation("scalar", "with-undo", nil); err != nil {
		t.Fatal(err)
	}
	if err := c.FinishCompensation("scalar"); err != nil {
		t.Fatal(err)
	}
	final, err := c.GetState("scalar")
	if err != nil || final.Status != SagaCompensated ||
		final.CompletedSteps[1].Output["label"] != label("original") {
		t.Fatalf("detached data or final custody changed: %+v %v", final, err)
	}
}
