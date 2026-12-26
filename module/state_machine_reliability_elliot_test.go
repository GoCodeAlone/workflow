package module

import (
	"context"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

// Regression for two mutually exclusive outgoing edges from the same state.
// Hold the first side effect open until the second contender enters its hook,
// returns a rejection, or the bounded watchdog releases the first contender.
// No ordering assumptions about the winner after release.
func TestStateMachineCompetingTransitionsSingleEffect(t *testing.T) {
	engine := NewStateMachineEngine("transition-contention")
	if err := engine.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.CreateWorkflow("order-workflow", "order-race", nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	firstEntered := make(chan struct{})
	secondEntered := make(chan struct{})
	release := make(chan struct{})
	var effects atomic.Int32
	engine.SetTransitionHandler(NewFunctionTransitionHandler(func(ctx context.Context, event TransitionEvent) error {
		effects.Add(1)
		if event.TransitionID == "process" {
			close(firstEntered)
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		close(secondEntered)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}))

	first, second := make(chan error, 1), make(chan error, 1)
	go func() {
		first <- engine.TriggerTransition(ctx, "order-race", "process", map[string]any{"processed": true})
	}()
	select {
	case <-firstEntered:
	case <-ctx.Done():
		close(release)
		t.Fatal("initial transition did not reach handler")
	}
	go func() {
		second <- engine.TriggerTransition(ctx, "order-race", "cancel", map[string]any{"cancelled": true})
	}()
	var secondErr error
	secondDone := false
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-secondEntered:
		// Both effects were admitted before either edge committed.
	case secondErr = <-second:
		secondDone = true
	case <-timer.C:
		// A correct serialized implementation may wait for the first hook.
	}
	close(release)
	select {
	case err := <-first:
		if err != nil {
			t.Errorf("initial reserved transition should complete: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("first transition did not finish")
	}
	if !secondDone {
		select {
		case secondErr = <-second:
		case <-ctx.Done():
			t.Fatal("second transition did not finish")
		}
	}
	if got := effects.Load(); got != 1 {
		t.Errorf("mutually exclusive edges produced %d effects, want 1", got)
	}
	if secondErr == nil {
		t.Error("second transition succeeded despite incompatible committed source state")
	}
	instance, err := engine.GetInstance("order-race")
	if err != nil {
		t.Fatal(err)
	}
	if instance.CurrentState != "processing" || instance.PreviousState != "new" ||
		instance.Completed || instance.Error != "" ||
		!reflect.DeepEqual(instance.Data, map[string]any{"processed": true}) {
		t.Errorf("unexpected committed state: %+v", instance)
	}
}

// SQLite explicitly rejects the transition write, but the DB remains readable,
// so both the durable and in-memory snapshots can be checked.
func TestStateMachineTransitionPersistenceFailureNotCommitted(t *testing.T) {
	ps := newTestPersistenceStore(t)
	ps.SetEncryptor(nil)
	engine := NewStateMachineEngine("transition-persistence")
	engine.SetPersistence(ps)
	if err := engine.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.CreateWorkflow("order-workflow", "order-persist", map[string]any{"before": true}); err != nil {
		t.Fatal(err)
	}
	initial, err := ps.LoadWorkflowInstances("order-workflow")
	if err != nil || len(initial) != 1 || initial[0].CurrentState != "new" {
		t.Fatalf("initial durable fixture missing: %v (%d instances)", err, len(initial))
	}
	if _, err := ps.db.Exec(`CREATE TRIGGER refuse_test_transition
		BEFORE UPDATE OF current_state ON workflow_instances
		WHEN NEW.id = 'order-persist' AND NEW.current_state <> OLD.current_state
		BEGIN SELECT RAISE(ABORT, 'injected transition persistence failure'); END`); err != nil {
		t.Fatal(err)
	}
	err = engine.TriggerTransition(t.Context(), "order-persist", "cancel", map[string]any{"after": true})
	if err == nil {
		t.Error("transition falsely reported success when durable write was refused")
	}
	instance, err := engine.GetInstance("order-persist")
	if err != nil {
		t.Fatal(err)
	}
	if instance.CurrentState != "new" || instance.PreviousState != "" ||
		instance.Completed || instance.Error != "" ||
		!reflect.DeepEqual(instance.Data, map[string]any{"before": true}) {
		t.Errorf("failed persistence modified in-memory state: %+v", instance)
	}
	persisted, err := ps.LoadWorkflowInstances("order-workflow")
	if err != nil || len(persisted) != 1 || !reflect.DeepEqual(initial[0], persisted[0]) {
		t.Errorf("failed transition changed durable snapshot: %v", err)
	}
}

func TestStateMachineReservationAllowsOtherInstancesAndReentrantRead(t *testing.T) {
	engine := NewStateMachineEngine("independent-reservations")
	if err := engine.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"one", "two"} {
		if _, err := engine.CreateWorkflow("order-workflow", id, nil); err != nil {
			t.Fatal(err)
		}
	}
	engine.SetTransitionHandler(NewFunctionTransitionHandler(func(ctx context.Context, event TransitionEvent) error {
		instance, err := engine.GetInstance(event.WorkflowID)
		if err != nil || instance.CurrentState != "new" {
			return fmt.Errorf("handler must see pre-transition state: %v", err)
		}
		if event.WorkflowID == "one" {
			if _, err := engine.CreateWorkflow("order-workflow", "one", nil); err == nil {
				return fmt.Errorf("creation replaced active transition instance")
			}
			if err := engine.TriggerTransition(ctx, "one", "cancel", nil); err == nil {
				return fmt.Errorf("same-instance reentrant competing effect admitted")
			}
			return engine.TriggerTransition(ctx, "two", "process", nil)
		}
		return nil
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- engine.TriggerTransition(ctx, "one", "process", nil) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("engine lock held across reentrant hook")
	}
	for _, id := range []string{"one", "two"} {
		got, err := engine.GetInstance(id)
		if err != nil || got.CurrentState != "processing" {
			t.Errorf("instance %q state = %+v, err=%v", id, got, err)
		}
	}
}
