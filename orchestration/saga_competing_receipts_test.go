package orchestration

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSagaCompetingFinalReceiptsAndFinishes(t *testing.T) {
	const id = "order-359"
	c := NewCoordinator(newTestLogger())
	cfg := SagaConfig{Enabled: true, TrackCompensation: true, CompensationOrder: "reverse"}
	start := c.StartSaga(id, "checkout", cfg)
	steps := []CompletedStep{{Name: "reserve", CompletedAt: time.Now()}, {Name: "charge", CompletedAt: time.Now()}}
	for _, step := range steps {
		if err := c.RecordStepCompleted(id, step, &CompensationStep{StepName: step.Name, Type: "undo"}); err != nil {
			t.Fatal(err)
		}
	}
	plan, err := c.TriggerCompensation(t.Context(), id, "ship", errors.New("shipment failed"))
	if err != nil || plan == nil || plan.SagaID != id || len(plan.Steps) != 2 ||
		plan.Steps[0].StepName != "charge" || plan.Steps[1].StepName != "reserve" {
		t.Fatalf("unexpected compensation plan: %+v, err=%v", plan, err)
	}

	read := func() *SagaState {
		t.Helper()
		state, err := c.GetState(id)
		if err != nil || state == nil {
			t.Fatalf("read saga: state=%+v err=%v", state, err)
		}
		return state
	}
	want := SagaState{
		ID: id, PipelineName: "checkout", Config: cfg, StartedAt: start.StartedAt,
		Status: SagaCompensating, CompletedSteps: steps,
		FailedStep: "ship", FailureError: "shipment failed",
	}
	check := func() {
		t.Helper()
		if got := read(); !reflect.DeepEqual(got, &want) {
			t.Fatalf("saga state: got %+v, want %+v", got, &want)
		}
	}
	check()
	if err := c.RecordCompensation(id, "charge", nil); err != nil {
		t.Fatal(err)
	}
	first := read()
	if len(first.CompensatedSteps) != 1 || first.CompensatedSteps[0].CompensatedAt.IsZero() {
		t.Fatalf("missing first receipt: %+v", first)
	}
	want.CompensatedSteps = []CompensatedStep{{Name: "charge", CompensatedAt: first.CompensatedSteps[0].CompensatedAt}}
	check()
	if err := c.FinishCompensation(id); err == nil || !strings.Contains(err.Error(), "incomplete compensation evidence (1 of 2)") {
		t.Fatalf("premature finish: %v", err)
	}
	check()

	// Both callers reach a fresh gate before either can act. Identify the
	// winner by its return value, independent of scheduling and result order.
	compete := func(call func(int) error) (winner int, refusal error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		ready, gate, done := make(chan struct{}, 2), make(chan struct{}), make(chan struct{}, 2)
		var results [2]error
		for i := range results {
			go func() {
				ready <- struct{}{}
				select {
				case <-gate:
					results[i] = call(i)
					done <- struct{}{}
				case <-ctx.Done():
				}
			}()
		}
		waitBoth := func(ch <-chan struct{}) {
			t.Helper()
			for range 2 {
				select {
				case <-ch:
				case <-ctx.Done():
					t.Fatal("timed out waiting for both callers")
				}
			}
		}
		waitBoth(ready)
		close(gate)
		waitBoth(done)
		if (results[0] == nil) == (results[1] == nil) {
			t.Fatalf("expected exactly one accepted call: %v", results)
		}
		if results[0] == nil {
			return 0, results[1]
		}
		return 1, results[0]
	}

	outcomes := [2]error{nil, errors.New("release failed")}
	beforeReceipt := time.Now()
	winner, conflict := compete(func(i int) error {
		return c.RecordCompensation(id, "reserve", outcomes[i])
	})
	if !strings.Contains(conflict.Error(), `step "reserve" already has a different compensation outcome`) {
		t.Fatalf("unexpected receipt refusal: %v", conflict)
	}
	recorded := read()
	if len(recorded.CompensatedSteps) != 2 || recorded.CompensatedSteps[1].CompensatedAt.Before(beforeReceipt) {
		t.Fatalf("missing final receipt: %+v", recorded)
	}
	last := CompensatedStep{Name: "reserve", CompensatedAt: recorded.CompensatedSteps[1].CompensatedAt}
	terminal := SagaCompensated
	if outcomes[winner] != nil {
		last.Error = outcomes[winner].Error()
		terminal = SagaFailed
	}
	want.CompensatedSteps = append(want.CompensatedSteps, last)
	check()

	beforeFinish := time.Now()
	_, refusal := compete(func(int) error { return c.FinishCompensation(id) })
	if !strings.Contains(refusal.Error(), "is not compensating (status: "+string(terminal)+")") {
		t.Fatalf("unexpected finish refusal: %v", refusal)
	}
	final := read()
	if final.CompletedAt == nil || final.CompletedAt.Before(beforeFinish) {
		t.Fatalf("missing completion time: %+v", final)
	}
	finished := *final.CompletedAt
	want.Status, want.CompletedAt = terminal, &finished
	check()
	if err := c.RecordCompensation(id, "reserve", outcomes[1-winner]); err == nil {
		t.Fatal("accepted late conflicting receipt")
	}
	check()
}
