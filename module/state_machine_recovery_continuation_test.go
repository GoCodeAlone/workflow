package module

import (
	"context"
	"errors"
	"testing"
	"time"
)

func recoveryContinuationDefinition() *StateMachineDefinition {
	def := newTestDefinition()
	def.Transitions["ship"].AutoTransform = true
	return def
}

func stoppedBeforeRecoveryContinuation(t *testing.T, ps *PersistenceStore) {
	t.Helper()
	e := NewStateMachineEngine("stopped-before-continuation")
	e.SetPersistence(ps)
	if err := e.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateWorkflow("order-workflow", "one", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.TriggerTransition(t.Context(), "one", "process", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.RegisterDefinition(recoveryContinuationDefinition()); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	e.SetTransitionHandler(NewFunctionTransitionHandler(func(_ context.Context, event TransitionEvent) error {
		if event.TransitionID != "process" {
			t.Errorf("unexpected edge before stop: %s", event.TransitionID)
			return nil
		}
		close(entered)
		<-release
		return nil
	}))
	done := make(chan error, 1)
	go func() {
		_, err := e.RecoverProcessingInstancesWithError(t.Context(), []string{"processing"})
		done <- err
	}()
	<-entered
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := e.Stop(ctx); err == nil {
		t.Error("stop acknowledged active recovery hook")
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("recovery did not drain")
	}
	if err := e.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows, err := ps.LoadWorkflowInstances("order-workflow")
	if err != nil || len(rows) != 1 || rows[0].CurrentState != "processing" {
		t.Fatalf("expected durable processing with lost outgoing queue: %+v %v", rows, err)
	}
}

func TestStateMachineCompletedRecoveryResumesOnlyEligibleOutgoingEdge(t *testing.T) {
	ps := newTestPersistenceStore(t)
	ps.SetEncryptor(nil)
	stoppedBeforeRecoveryContinuation(t, ps)
	e := NewStateMachineEngine("continuation-restart")
	e.SetPersistence(ps)
	if err := e.RegisterDefinition(recoveryContinuationDefinition()); err != nil {
		t.Fatal(err)
	}
	if err := e.LoadAllPersistedInstances(); err != nil {
		t.Fatal(err)
	}
	var prior, outgoing int
	e.SetTransitionHandler(NewFunctionTransitionHandler(func(_ context.Context, event TransitionEvent) error {
		switch event.TransitionID {
		case "process":
			prior++
		case "ship":
			outgoing++
		default:
			t.Errorf("unexpected edge %s", event.TransitionID)
		}
		return nil
	}))
	count, err := e.RecoverProcessingInstancesWithError(t.Context(), []string{"processing"})
	if err != nil || count != 1 || prior != 0 || outgoing != 1 {
		t.Errorf("resume prior=%d outgoing=%d recovery=%d err=%v", prior, outgoing, count, err)
	}
	rows, err := ps.LoadWorkflowInstances("order-workflow")
	if err != nil || len(rows) != 1 || rows[0].CurrentState != "shipped" {
		t.Errorf("outgoing did not durably finish: %+v %v", rows, err)
	}
	if count, err := e.RecoverProcessingInstancesWithError(t.Context(), []string{"processing"}); err != nil || count != 0 || prior != 0 || outgoing != 1 {
		t.Errorf("repeat recovery re-executed edge: %d %v", count, err)
	}
}

func TestStateMachineUnknownOutgoingRecoveryContinuationHeldAcrossRestart(t *testing.T) {
	ps := newTestPersistenceStore(t)
	ps.SetEncryptor(nil)
	stoppedBeforeRecoveryContinuation(t, ps)
	e := NewStateMachineEngine("continuation-failure")
	e.SetPersistence(ps)
	if err := e.RegisterDefinition(recoveryContinuationDefinition()); err != nil {
		t.Fatal(err)
	}
	if err := e.LoadAllPersistedInstances(); err != nil {
		t.Fatal(err)
	}
	var outgoing int
	e.SetTransitionHandler(NewFunctionTransitionHandler(func(_ context.Context, event TransitionEvent) error {
		if event.TransitionID != "ship" {
			t.Errorf("wrong edge: %s", event.TransitionID)
		}
		outgoing++
		return errors.New("unknown outgoing external outcome")
	}))
	if count, err := e.RecoverProcessingInstancesWithError(t.Context(), []string{"processing"}); err == nil || count != 0 || outgoing != 1 {
		t.Errorf("outgoing uncertainty: %d %v effects=%d", count, err, outgoing)
	}
	fresh := NewStateMachineEngine("unknown-continuation-restart")
	fresh.SetPersistence(ps)
	if err := fresh.RegisterDefinition(recoveryContinuationDefinition()); err != nil {
		t.Fatal(err)
	}
	if err := fresh.LoadAllPersistedInstances(); err != nil {
		t.Fatal(err)
	}
	fresh.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { outgoing++; return nil }))
	if count, err := fresh.RecoverProcessingInstancesWithError(t.Context(), []string{"processing"}); err == nil || count != 0 || outgoing != 1 {
		t.Errorf("unknown receipt repeated: %d %v effects=%d", count, err, outgoing)
	}
	if err := fresh.TriggerTransition(t.Context(), "one", "ship", nil); err == nil {
		t.Error("ordinary writer bypassed pending continuation")
	}
	if outgoing != 1 {
		t.Errorf("unknown outgoing hook repeated %d times", outgoing)
	}
}

func TestStateMachineRecoveryImmediateAutoContinuationUsesSameClaim(t *testing.T) {
	ps := newTestPersistenceStore(t)
	ps.SetEncryptor(nil)
	e := NewStateMachineEngine("immediate-continuation")
	e.SetPersistence(ps)
	if err := e.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateWorkflow("order-workflow", "one", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.TriggerTransition(t.Context(), "one", "process", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.RegisterDefinition(recoveryContinuationDefinition()); err != nil {
		t.Fatal(err)
	}
	var prior, outgoing int
	e.SetTransitionHandler(NewFunctionTransitionHandler(func(_ context.Context, event TransitionEvent) error {
		switch event.TransitionID {
		case "process":
			prior++
		case "ship":
			outgoing++
		default:
			t.Errorf("unexpected edge %q", event.TransitionID)
		}
		return nil
	}))
	if count, err := e.RecoverProcessingInstancesWithError(t.Context(), []string{"processing"}); err != nil || count != 1 {
		t.Fatalf("recovery failed: %d %v", count, err)
	}
	// The async continuation was admitted before Stop; drain it and verify
	// its durable result, rather than waiting with an arbitrary sleep.
	if err := e.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows, err := ps.LoadWorkflowInstances("order-workflow")
	if err != nil || len(rows) != 1 || rows[0].CurrentState != "shipped" || prior != 1 || outgoing != 1 {
		t.Errorf("immediate continuation prior=%d outgoing=%d durable=%+v err=%v", prior, outgoing, rows, err)
	}
	var status, state string
	if err := ps.db.QueryRow("SELECT status,current_state FROM workflow_recovery_holds WHERE instance_id='one'").Scan(&status, &state); err != nil || status != "completed" || state != "shipped" {
		t.Errorf("continuation receipt status=%s state=%s err=%v", status, state, err)
	}
}

func TestStateMachineCompletedRecoveryAmbiguousAutoEdgesRefuse(t *testing.T) {
	ps := newTestPersistenceStore(t)
	ps.SetEncryptor(nil)
	stoppedBeforeRecoveryContinuation(t, ps)
	e := NewStateMachineEngine("ambiguous-continuation")
	e.SetPersistence(ps)
	def := recoveryContinuationDefinition()
	def.Transitions["alternate"] = &Transition{Name: "alternate", FromState: "processing", ToState: "cancelled", AutoTransform: true}
	if err := e.RegisterDefinition(def); err != nil {
		t.Fatal(err)
	}
	if err := e.LoadAllPersistedInstances(); err != nil {
		t.Fatal(err)
	}
	hooks := 0
	e.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { hooks++; return nil }))
	count, err := e.RecoverProcessingInstancesWithError(t.Context(), []string{"processing"})
	if err == nil || count != 0 || hooks != 0 {
		t.Errorf("ambiguous edge arbitrarily invoked: %d %v hooks=%d", count, err, hooks)
	}
	var status string
	if err := ps.db.QueryRow("SELECT status FROM workflow_recovery_holds WHERE instance_id='one'").Scan(&status); err != nil || status != "completed" {
		t.Errorf("ambiguous edge claimed marker: %q %v", status, err)
	}
}
