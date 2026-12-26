package module

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestStateMachineRecoveryFailureRetainsDurableProcessingAndHoldsReplay(t *testing.T) {
	ps := newTestPersistenceStore(t)
	ps.SetEncryptor(nil)
	first := NewStateMachineEngine("recovery-first")
	first.SetPersistence(ps)
	if err := first.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := first.CreateWorkflow("order-workflow", "one", nil); err != nil {
		t.Fatal(err)
	}
	if err := first.TriggerTransition(t.Context(), "one", "process", nil); err != nil {
		t.Fatal(err)
	}
	first.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error {
		return errors.New("external hook outcome uncertain")
	}))
	count, err := first.RecoverProcessingInstancesWithError(t.Context(), []string{"processing"})
	if err == nil || count != 0 {
		t.Errorf("failed recovery count=%d err=%v", count, err)
	}
	rows, err := ps.LoadWorkflowInstances("order-workflow")
	if err != nil || len(rows) != 1 || rows[0].CurrentState != "processing" {
		t.Errorf("failed replay lost durable processing state: %+v %v", rows, err)
	}

	// Restart from the same durable store. Neither automatic recovery nor an
	// ordinary competing transition may replay/rewrite uncertain custody.
	second := NewStateMachineEngine("recovery-restart")
	second.SetPersistence(ps)
	if err := second.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if err := second.LoadAllPersistedInstances(); err != nil {
		t.Fatal(err)
	}
	hooks := 0
	second.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { hooks++; return nil }))
	count, err = second.RecoverProcessingInstancesWithError(t.Context(), []string{"processing"})
	if err == nil || count != 0 || hooks != 0 {
		t.Errorf("restart failed to hold uncertain recovery: count=%d hooks=%d err=%v", count, hooks, err)
	}
	if err := second.TriggerTransition(t.Context(), "one", "process", nil); err == nil {
		t.Error("ordinary replay admitted uncertain recovery")
	}
	if err := second.TriggerTransition(t.Context(), "one", "ship", nil); err == nil {
		t.Error("competing transition admitted uncertain recovery")
	}
	if hooks != 0 {
		t.Errorf("unexpected external hooks after recovery failure: %d", hooks)
	}
}

func TestStateMachineStopDeadlineIndependentOfBlockedDatabaseWriter(t *testing.T) {
	ps := newTestPersistenceStore(t)
	ps.SetEncryptor(nil)
	ps.db.SetMaxOpenConns(1)
	e := NewStateMachineEngine("stop-db")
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
	create := make(chan error, 1)
	go func() { _, err := e.CreateWorkflow("order-workflow", "one", nil); create <- err }()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for ps.db.Stats().WaitCount <= baseline {
		select {
		case err := <-create:
			t.Fatalf("create did not block: %v", err)
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("create did not reach database wait")
		}
	}
	stopCtx, stopCancel := context.WithCancel(t.Context())
	stopCancel()
	stopped := make(chan error, 1)
	go func() { stopped <- e.Stop(stopCtx) }()
	select {
	case err := <-stopped:
		if err == nil {
			t.Error("shutdown acknowledged before database writer drained")
		}
	case <-time.After(250 * time.Millisecond):
		t.Error("shutdown could not honor deadline while database writer held engine mutex")
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-create:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("accepted creation did not drain")
	}
}

func TestStateMachineCompletedRecoveryReceiptPreventsRepeatAfterRestart(t *testing.T) {
	ps := newTestPersistenceStore(t)
	ps.SetEncryptor(nil)
	first := NewStateMachineEngine("receipt-first")
	first.SetPersistence(ps)
	if err := first.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := first.CreateWorkflow("order-workflow", "one", nil); err != nil {
		t.Fatal(err)
	}
	if err := first.TriggerTransition(t.Context(), "one", "process", nil); err != nil {
		t.Fatal(err)
	}
	hooks := 0
	first.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { hooks++; return nil }))
	if count, err := first.RecoverProcessingInstancesWithError(t.Context(), []string{"processing"}); err != nil || count != 1 || hooks != 1 {
		t.Fatalf("first recovery: %d %d %v", count, hooks, err)
	}
	second := NewStateMachineEngine("receipt-restart")
	second.SetPersistence(ps)
	if err := second.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if err := second.LoadAllPersistedInstances(); err != nil {
		t.Fatal(err)
	}
	second.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { hooks++; return nil }))
	if count, err := second.RecoverProcessingInstancesWithError(t.Context(), []string{"processing"}); err != nil || count != 0 || hooks != 1 {
		t.Errorf("completed durable recovery was repeated: %d %d %v", count, hooks, err)
	}
	if err := second.TriggerTransition(t.Context(), "one", "ship", nil); err != nil || hooks != 2 {
		t.Errorf("completed receipt blocked legitimate next transition: %v hooks=%d", err, hooks)
	}
}

func TestStateMachineRecoveryFinalWriteFailureRetainsPendingClaim(t *testing.T) {
	ps := newTestPersistenceStore(t)
	ps.SetEncryptor(nil)
	e := NewStateMachineEngine("finish-failure")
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
	if _, err := ps.db.Exec(`CREATE TRIGGER refuse_final BEFORE UPDATE ON workflow_recovery_holds WHEN NEW.status='completed'
		BEGIN SELECT RAISE(ABORT,'synthetic finalization failure');END`); err != nil {
		t.Fatal(err)
	}
	before, _ := e.GetInstanceSnapshot("one")
	hooks := 0
	e.SetTransitionHandler(NewFunctionTransitionHandler(func(context.Context, TransitionEvent) error { hooks++; return nil }))
	if count, err := e.RecoverProcessingInstancesWithError(t.Context(), []string{"processing"}); err == nil || count != 0 || hooks != 1 {
		t.Errorf("failed receipt finalization: %d %d %v", count, hooks, err)
	}
	rows, err := ps.LoadWorkflowInstances("order-workflow")
	if err != nil || len(rows) != 1 || rows[0].CurrentState != "processing" || !rows[0].LastUpdated.Equal(before.LastUpdated) {
		t.Errorf("failed transaction changed durable version: %+v %v", rows, err)
	}
	ids, err := ps.LoadPendingWorkflowRecoveryIDs()
	if err != nil || len(ids) != 1 || ids[0] != "one" {
		t.Errorf("pending custody missing: %v %v", ids, err)
	}
	// Even a direct existing store upsert must not overwrite a held instance.
	stale := *before
	stale.CurrentState = "new"
	if err := ps.SaveWorkflowInstance(&stale); err == nil {
		t.Error("ordinary upsert overwrote durable held recovery")
	}
}

func TestStateMachineSnapshotDetachesTopLevelState(t *testing.T) {
	e := NewStateMachineEngine("snapshot")
	if err := e.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := e.CreateWorkflow("order-workflow", "one", map[string]any{"original": true}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := e.GetInstanceSnapshot("one")
	if err != nil {
		t.Fatal(err)
	}
	snapshot.ID = "modified"
	snapshot.CurrentState = "cancelled"
	snapshot.Data["original"] = false
	all, err := e.GetAllInstancesSnapshot()
	if err != nil || len(all) != 1 {
		t.Fatal("missing snapshot")
	}
	all[0].Data["added"] = "mutated"
	got, err := e.GetInstanceSnapshot("one")
	if err != nil || got.ID != "one" || got.CurrentState != "new" || got.Data["original"] != true || got.Data["added"] != nil {
		t.Errorf("read snapshot modified canonical data: %+v %v", got, err)
	}
}

func TestStateMachineFreshEngineCreateCannotRewriteDurableIdentity(t *testing.T) {
	ps := newTestPersistenceStore(t)
	ps.SetEncryptor(nil)
	first := NewStateMachineEngine("durable-existing")
	first.SetPersistence(ps)
	if err := first.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := first.CreateWorkflow("order-workflow", "one", nil); err != nil {
		t.Fatal(err)
	}
	if err := first.TriggerTransition(t.Context(), "one", "cancel", nil); err != nil {
		t.Fatal(err)
	}
	second := NewStateMachineEngine("not-loaded")
	second.SetPersistence(ps)
	if err := second.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := second.CreateWorkflow("order-workflow", "one", nil); err == nil {
		t.Error("fresh engine rewrote existing durable identity")
	}
	rows, err := ps.LoadWorkflowInstances("order-workflow")
	if err != nil || len(rows) != 1 || rows[0].CurrentState != "cancelled" {
		t.Errorf("durable terminal identity lost: %+v %v", rows, err)
	}
}
