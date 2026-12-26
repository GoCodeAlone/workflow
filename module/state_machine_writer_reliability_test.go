package module

import (
	"context"
	"testing"
	"time"
)

func TestStateMachineCreatePersistenceRefusalDoesNotPublish(t *testing.T) {
	ps := newTestPersistenceStore(t)
	ps.SetEncryptor(nil)
	engine := NewStateMachineEngine("creation")
	engine.SetPersistence(ps)
	if err := engine.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.db.Exec(`CREATE TRIGGER refuse_create BEFORE INSERT ON workflow_instances
		BEGIN SELECT RAISE(ABORT, 'injected creation refusal'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.CreateWorkflow("order-workflow", "blocked", nil); err == nil {
		t.Error("creation falsely succeeded")
	}
	if _, err := engine.GetInstance("blocked"); err == nil {
		t.Error("failed creation published memory state")
	}
	rows, err := ps.LoadWorkflowInstances("order-workflow")
	if err != nil || len(rows) != 0 {
		t.Fatalf("failed create durable state=%v err=%v", rows, err)
	}
}

func TestStateMachineDuplicateCreateCannotResetTerminal(t *testing.T) {
	e := NewStateMachineEngine("duplicate")
	if err := e.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateWorkflow("order-workflow", "one", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.TriggerTransition(t.Context(), "one", "cancel", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateWorkflow("order-workflow", "one", nil); err == nil {
		t.Error("duplicate create reset canonical terminal instance")
	}
	inst, _ := e.GetInstance("one")
	if inst.CurrentState != "cancelled" || !inst.Completed {
		t.Errorf("terminal state changed: %+v", inst)
	}
}

func TestStateMachineStopDoesNotOverwriteUncertainDurableOutcome(t *testing.T) {
	ps := newTestPersistenceStore(t)
	ps.SetEncryptor(nil)
	e := NewStateMachineEngine("stop")
	e.SetPersistence(ps)
	if err := e.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateWorkflow("order-workflow", "one", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.db.Exec(`CREATE TRIGGER refuse_transition BEFORE UPDATE OF current_state ON workflow_instances
		WHEN NEW.current_state <> OLD.current_state
		BEGIN SELECT RAISE(ABORT, 'injected uncertainty'); END`); err != nil {
		t.Fatal(err)
	}
	if err := e.TriggerTransition(t.Context(), "one", "cancel", nil); err == nil {
		t.Fatal("expected failed transition write")
	}
	if _, err := ps.db.Exec("DROP TRIGGER refuse_transition"); err != nil {
		t.Fatal(err)
	}
	// Simulate externally observed acknowledgement of a commit that differs
	// from the local pre-transition state. A shutdown flush must not overwrite it.
	if _, err := ps.db.Exec("UPDATE workflow_instances SET current_state='cancelled', completed=1 WHERE id='one'"); err != nil {
		t.Fatal(err)
	}
	if err := e.Stop(t.Context()); err == nil {
		t.Error("shutdown did not report unresolved write outcome")
	}
	rows, err := ps.LoadWorkflowInstances("order-workflow")
	if err != nil || len(rows) != 1 || rows[0].CurrentState != "cancelled" || !rows[0].Completed {
		t.Errorf("shutdown overwrote durable evidence: %+v %v", rows, err)
	}
}

func TestStateMachineStopWaitsForDirectHook(t *testing.T) {
	e := NewStateMachineEngine("stop-hook")
	if err := e.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateWorkflow("order-workflow", "one", nil); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	e.SetTransitionHandler(NewFunctionTransitionHandler(func(ctx context.Context, event TransitionEvent) error { close(entered); <-release; return nil }))
	done := make(chan error, 1)
	go func() { done <- e.TriggerTransition(t.Context(), "one", "process", nil) }()
	<-entered
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := e.Stop(ctx)
	close(release)
	if err == nil {
		t.Error("stop acknowledged while direct hook active and deadline expired")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("direct transition did not finish")
	}
}

func TestStateMachineDefinitionReplacementDuringHookRejected(t *testing.T) {
	e := NewStateMachineEngine("definition")
	if err := e.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateWorkflow("order-workflow", "one", nil); err != nil {
		t.Fatal(err)
	}
	e.SetTransitionHandler(NewFunctionTransitionHandler(func(ctx context.Context, event TransitionEvent) error {
		newDef := newTestDefinition()
		newDef.Transitions["process"].ToState = "shipped"
		if err := e.RegisterDefinition(newDef); err == nil {
			t.Error("replaced definition used by active hook")
		}
		return nil
	}))
	if err := e.TriggerTransition(t.Context(), "one", "process", nil); err != nil {
		t.Fatal(err)
	}
	got, _ := e.GetInstance("one")
	if got.CurrentState != "processing" {
		t.Errorf("unexpected state: %+v", got)
	}
}

func TestStateMachineRecoveryCannotResetActiveHook(t *testing.T) {
	e := NewStateMachineEngine("recover-active")
	if err := e.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateWorkflow("order-workflow", "one", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.TriggerTransition(t.Context(), "one", "process", nil); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	e.SetTransitionHandler(NewFunctionTransitionHandler(func(ctx context.Context, event TransitionEvent) error {
		if event.TransitionID == "ship" {
			close(entered)
			<-release
		}
		return nil
	}))
	done := make(chan error, 1)
	go func() { done <- e.TriggerTransition(t.Context(), "one", "ship", nil) }()
	<-entered
	if count := e.RecoverProcessingInstances(t.Context(), []string{"processing"}); count != 0 {
		t.Errorf("recovery admitted active instance: %d", count)
	}
	got, _ := e.GetInstance("one")
	if got.CurrentState != "processing" {
		t.Errorf("recovery changed live prehook state: %s", got.CurrentState)
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("in-flight transition failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("direct transition did not finish")
	}
}

func TestStateMachineCreateDoesNotExposeStateBeforeBlockedWrite(t *testing.T) {
	ps := newTestPersistenceStore(t)
	ps.SetEncryptor(nil)
	ps.db.SetMaxOpenConns(1)
	e := NewStateMachineEngine("creation-interleave")
	e.SetPersistence(ps)
	if err := e.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	conn, err := ps.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	baseline := ps.db.Stats().WaitCount
	done := make(chan error, 1)
	go func() { _, err := e.CreateWorkflow("order-workflow", "blocked", nil); done <- err }()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for ps.db.Stats().WaitCount <= baseline {
		select {
		case err := <-done:
			t.Fatalf("create ended before persistence released: %v", err)
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("create did not reach blocked database writer")
		}
	}
	// The SQL wait is an observed barrier; a reader must not enter the
	// canonical writer or see a published new instance before acknowledgement.
	if e.mutex.TryRLock() {
		if _, exists := e.instances["blocked"]; exists {
			t.Error("blocked create exposed unacknowledged memory state")
		}
		e.mutex.RUnlock()
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("creation failed to finish after releasing writer")
	}
	instance, err := e.GetInstance("blocked")
	if err != nil || instance.CurrentState != "new" {
		t.Errorf("successful create memory state=%+v err=%v", instance, err)
	}
	rows, err := ps.LoadWorkflowInstances("order-workflow")
	if err != nil || len(rows) != 1 || rows[0].ID != "blocked" {
		t.Errorf("successful create durable state=%+v err=%v", rows, err)
	}
}

func TestStateMachineRecoveryResetRefusalDoesNotReplayHook(t *testing.T) {
	ps := newTestPersistenceStore(t)
	ps.SetEncryptor(nil)
	e := NewStateMachineEngine("recovery-reset")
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
	if _, err := ps.db.Exec(`CREATE TRIGGER refuse_recovery BEFORE INSERT ON workflow_recovery_holds
		BEGIN SELECT RAISE(ABORT,'injected claim refusal'); END`); err != nil {
		t.Fatal(err)
	}
	hooks := 0
	e.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { hooks++; return nil }))
	count, err := e.RecoverProcessingInstancesWithError(t.Context(), []string{"processing"})
	if err == nil || count != 0 || hooks != 0 {
		t.Errorf("failed reset replayed: count=%d hooks=%d err=%v", count, hooks, err)
	}
	got, _ := e.GetInstance("one")
	rows, err := ps.LoadWorkflowInstances("order-workflow")
	if got.CurrentState != "processing" || err != nil || len(rows) != 1 || rows[0].CurrentState != "processing" {
		t.Errorf("failed reset changed current state: %+v %+v %v", got, rows, err)
	}
	if err := e.TriggerTransition(t.Context(), "one", "ship", nil); err == nil || hooks != 0 {
		t.Error("new effect admitted despite unresolved reset outcome")
	}
}

func TestStateMachineRecoveryRetainsLegacyPreHookStateAndCommitsReplay(t *testing.T) {
	ps := newTestPersistenceStore(t)
	ps.SetEncryptor(nil)
	e := NewStateMachineEngine("recovery-valid")
	e.SetPersistence(ps)
	if err := e.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateWorkflow("order-workflow", "one", map[string]any{"original": true}); err != nil {
		t.Fatal(err)
	}
	if err := e.TriggerTransition(t.Context(), "one", "process", nil); err != nil {
		t.Fatal(err)
	}
	hooks := 0
	e.SetTransitionHandler(NewFunctionTransitionHandler(func(_ context.Context, event TransitionEvent) error {
		hooks++
		got, err := e.GetInstance(event.WorkflowID)
		if err != nil || got.CurrentState != "processing" || event.FromState != "new" || event.ToState != "processing" {
			t.Errorf("recovery did not preserve canonical processing and historical edge semantics: %+v %+v %v", got, event, err)
		}
		return nil
	}))
	count, err := e.RecoverProcessingInstancesWithError(t.Context(), []string{"processing"})
	if err != nil || count != 1 || hooks != 1 {
		t.Errorf("valid replay: count=%d hooks=%d err=%v", count, hooks, err)
	}
	got, _ := e.GetInstance("one")
	rows, err := ps.LoadWorkflowInstances("order-workflow")
	if got.CurrentState != "processing" || got.PreviousState != "new" || got.Data["original"] != true ||
		err != nil || len(rows) != 1 || rows[0].CurrentState != "processing" {
		t.Errorf("valid recovery state: %+v %+v %v", got, rows, err)
	}
}
