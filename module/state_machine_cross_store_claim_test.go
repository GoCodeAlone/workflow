package module

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// Two independent engines must not admit mutually exclusive ordinary hooks
// from the same canonical source revision. This exercises the SQLite-backed
// PersistenceStore, not a simulated CAS or shared in-process engine lock.
func TestStateMachineCrossStoreCompetingTransitionsSingleEffect(t *testing.T) {
	const (
		workflowType = "order-workflow"
		instanceID   = "cross-store-order"
	)
	path := filepath.Join(t.TempDir(), "canonical.sqlite")
	openStore := func(name string) *PersistenceStore {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() {
			if err := db.Close(); err != nil {
				t.Errorf("close independent store %s: %v", name, err)
			}
		})
		if err := db.PingContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		store := NewPersistenceStore(name, "database")
		store.SetDB(db)
		store.SetEncryptor(nil)
		if err := store.migrate(); err != nil {
			t.Fatalf("migrate %s: %v", name, err)
		}
		if err := store.EnableStrictWorkflowAuthority(t.Context()); err != nil {
			t.Fatalf("strict authority %s: %v", name, err)
		}
		return store
	}
	storeA, storeB := openStore("cross-store-a"), openStore("cross-store-b")
	if storeA == storeB || storeA.db == storeB.db {
		t.Fatal("test requires independent stores and database pools")
	}
	engineA, engineB := NewStateMachineEngine("cross-engine-a"), NewStateMachineEngine("cross-engine-b")
	engineA.SetPersistence(storeA)
	engineB.SetPersistence(storeB)
	// Separate copies of the exact same graph, with process and cancel both
	// legal from new and neither automatic. No definition/version mismatch.
	if err := engineA.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if err := engineB.RegisterDefinition(newTestDefinition()); err != nil {
		t.Fatal(err)
	}
	if _, err := engineA.CreateWorkflow(workflowType, instanceID, map[string]any{"source": true}); err != nil {
		t.Fatal(err)
	}
	if err := engineB.LoadAllPersistedInstances(); err != nil {
		t.Fatal(err)
	}
	readCanonical := func(store *PersistenceStore) *WorkflowInstance {
		t.Helper()
		rows, err := observeStrictRows(store, workflowType)
		if err != nil || len(rows) != 1 || rows[0].ID != instanceID {
			t.Fatalf("expected one canonical instance: rows=%+v err=%v", rows, err)
		}
		return rows[0]
	}
	initial := readCanonical(storeA)
	loaded, err := engineB.GetInstance(instanceID)
	if err != nil || initial.CurrentState != "new" || initial.Completed ||
		loaded == nil || !reflect.DeepEqual(initial, loaded) {
		t.Fatalf("engines did not load the same canonical new revision: canonical=%+v loaded=%+v err=%v", initial, loaded, err)
	}
	if observed := readCanonical(storeB); !reflect.DeepEqual(initial, observed) {
		t.Fatalf("independent database connection sees a different source: %+v", observed)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	enteredA, releaseA := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseA) }) }
	defer release()
	var effectsA, effectsB atomic.Int32
	engineA.SetTransitionHandler(NewFunctionTransitionHandler(func(ctx context.Context, event TransitionEvent) error {
		if event.WorkflowID != instanceID || event.TransitionID != "process" ||
			event.FromState != "new" || event.ToState != "processing" {
			t.Errorf("unexpected A effect event: %+v", event)
		}
		effectsA.Add(1)
		close(enteredA)
		select {
		case <-releaseA:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}))
	engineB.SetTransitionHandler(NewFunctionTransitionHandler(func(_ context.Context, event TransitionEvent) error {
		if event.WorkflowID != instanceID || event.TransitionID != "cancel" ||
			event.FromState != "new" || event.ToState != "cancelled" {
			t.Errorf("unexpected B effect event: %+v", event)
		}
		effectsB.Add(1)
		return nil
	}))

	doneA, doneB := make(chan error, 1), make(chan error, 1)
	go func() {
		doneA <- engineA.TriggerTransition(ctx, instanceID, "process", map[string]any{"processed": true})
	}()
	select {
	case <-enteredA:
	case err := <-doneA:
		t.Fatalf("A returned before effect admission: %v", err)
	case <-ctx.Done():
		t.Fatal("A did not enter its hook before watchdog")
	}
	go func() {
		doneB <- engineB.TriggerTransition(ctx, instanceID, "cancel", map[string]any{"cancelled": true})
	}()

	// B must reach a terminal refusal while A remains blocked. A timeout is
	// an inconclusive/failing fixture, not evidence of single admission.
	var errB error
	select {
	case errB = <-doneB:
	case <-ctx.Done():
		t.Fatal("B did not reach terminal outcome while A was held")
	}
	beforeRelease := readCanonical(storeB)
	release()
	var errA error
	select {
	case errA = <-doneA:
	case <-ctx.Done():
		t.Fatal("A did not finish after release")
	}

	// Report the whole conflicting outcome even on the known broken baseline.
	// B's prior successful terminal write must not be hidden by A's last write.
	if effectsA.Load() != 1 || effectsB.Load() != 0 || errA != nil || errB == nil {
		t.Errorf("cross-store admission: effects A=%d B=%d, A=%v B=%v, durable before A release=%+v; want A success and B refused before hook",
			effectsA.Load(), effectsB.Load(), errA, errB, beforeRelease)
	}
	if beforeRelease.CurrentState != "new" || beforeRelease.Completed ||
		!reflect.DeepEqual(beforeRelease.Data, initial.Data) {
		t.Errorf("competing edge changed canonical source during A hook: %+v", beforeRelease)
	}
	finalA, finalB := readCanonical(storeA), readCanonical(storeB)
	if !reflect.DeepEqual(finalA, finalB) ||
		finalA.CurrentState != "processing" || finalA.PreviousState != "new" ||
		finalA.Completed || finalA.Error != "" ||
		!finalA.StartTime.Equal(initial.StartTime) ||
		!reflect.DeepEqual(finalA.Data, map[string]any{"source": true, "processed": true}) {
		t.Errorf("unexpected committed canonical edge: A=%+v B=%+v", finalA, finalB)
	}
}
