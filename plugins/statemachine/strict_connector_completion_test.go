package statemachine

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/module"
)

func TestStrictConnectorCompletion(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
	}{
		{"committed", ""},
		{"refused-finish", "strict completion write refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(t.TempDir(), "strict.db")
			owner := openStrictParityOwner(t, ctx, path, nil)
			initial, err := owner.engine.CreateWorkflow("order", matrixID, map[string]any{"owner": "fixture"})
			must(err)
			want := module.WorkflowInstance{
				ID: matrixID, WorkflowType: "order", CurrentState: "new",
				Data: map[string]any{"owner": "fixture"}, StartTime: initial.StartTime, LastUpdated: initial.StartTime,
			}
			requireStrictLocal(t, owner, want)

			observer, err := sql.Open("sqlite", path)
			must(err)
			t.Cleanup(func() {
				if err := observer.Close(); err != nil {
					t.Error(err)
				}
			})
			var source string
			must(observer.QueryRowContext(ctx, `SELECT row_digest FROM workflow_authority_revisions
				WHERE instance_id=? AND revision=1 AND NOT EXISTS (SELECT 1 FROM workflow_authority_claims)`, matrixID).Scan(&source))
			if source == "" {
				t.Fatal("missing initial row digest")
			}

			tracker := module.NewStateTracker("")
			must(tracker.Init(owner.app))
			must(owner.app.RegisterService(tracker.Name(), tracker))
			must(tracker.Start(ctx))
			connector := module.NewStateMachineStateConnector("")
			connector.RegisterMapping("orders", "fsm", "id")
			t.Cleanup(func() {
				stop, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				if err := connector.Stop(stop); err != nil {
					t.Error(err)
				}
				if err := tracker.Stop(stop); err != nil {
					t.Error(err)
				}
			})
			must(connector.Init(owner.app))
			must(owner.app.RegisterService(connector.Name(), connector))
			must(connector.Start(ctx))
			checkViews := func(state string) {
				// A connector read can populate a missing entry from the engine.
				tracked, ok := tracker.GetState("orders", matrixID)
				if !ok || tracked.ID != matrixID || tracked.ResourceType != "orders" {
					t.Fatal("tracker missing the seeded order")
				}
				got, _, err := connector.GetResourceState("orders", matrixID)
				must(err)
				if tracked.CurrentState != state || got != state {
					t.Fatalf("tracker=%q connector=%q, want committed state %q", tracked.CurrentState, got, state)
				}
			}
			checkViews("new")

			refuse := tc.reason != ""
			if refuse {
				_, err := owner.database.DB().ExecContext(ctx, `CREATE TRIGGER refuse_finish BEFORE UPDATE OF current_state ON workflow_instances
					WHEN OLD.current_state='new' AND NEW.current_state='processing'
					BEGIN SELECT RAISE(ABORT,'fixture refused finish'); END`)
				must(err)
			}
			step, err := owner.prepare(t, "go", "process", true)(ctx)
			owner.pending = refuse // The shared cleanup checks for exactly one unresolved outcome.
			strictParityResult{step: step, err: err}.require(t, "go", true, tc.reason)
			if !refuse {
				snapshot, err := owner.engine.GetInstanceSnapshot(matrixID)
				must(err)
				want.PreviousState, want.CurrentState = "new", "processing"
				want.Data = map[string]any{"owner": "fixture", "last_event": "process"}
				want.LastUpdated = snapshot.LastUpdated
			}
			requireStrictLocal(t, owner, want)
			requireStrictReceipt(t, ctx, observer, want, source, "")
			checkViews(want.CurrentState)
		})
	}
}
