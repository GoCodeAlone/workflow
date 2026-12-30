package statemachine

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/module"
)

func TestConnectorTransitionTiming(t *testing.T) {
	for _, mode := range []string{"legacy", "strict", "strict-handler-error", "strict-replaced", "strict-start"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			var f *orderFixture
			if mode == "legacy" {
				legacy, err := makeOrderFixture(ctx, "new", 0)
				t.Cleanup(func() { must(legacy.close()) })
				must(err)
				f = legacy
			} else {
				owner := openStrictParityOwner(t, ctx, filepath.Join(t.TempDir(), "strict.db"), nil)
				_, err := owner.engine.CreateWorkflow("order", matrixID, map[string]any{"owner": "fixture"})
				must(err)
				owner.pending = mode == "strict-handler-error"
				f = &owner.orderFixture
			}
			tracker := module.NewStateTracker("")
			must(tracker.Init(f.app))
			must(f.app.RegisterService(tracker.Name(), tracker))
			must(tracker.Start(ctx))
			defer func() { must(tracker.Stop(ctx)) }()
			connector := module.NewStateMachineStateConnector("")
			connector.RegisterMapping("orders", "fsm", "id")
			must(connector.Init(f.app))
			defer func() { must(connector.Stop(ctx)) }()
			if mode != "strict-start" {
				must(connector.Start(ctx))
			}
			saved := f.engine.GetTransitionHandler()
			if mode == "strict-replaced" {
				// Keep the saved connector independently callable after detachment.
				outer := module.NewCompositeTransitionHandler()
				outer.AddHandler(saved)
				f.engine.SetTransitionHandler(outer)
			}

			var nested map[string]any
			f.engine.AddTransitionListener(func(event module.TransitionEvent) {
				if mode == "strict-start" {
					must(connector.Start(ctx))
				}
				if mode == "strict-replaced" {
					f.engine.SetTransitionHandler(nil)
					must(saved.HandleTransition(ctx, event))
				}
				want := "new"
				if mode == "legacy" {
					want = "processing"
				}
				local, err := f.engine.GetInstanceSnapshot(matrixID)
				must(err)
				got, ok := tracker.GetState("orders", matrixID)
				if nested != nil || local.CurrentState != "new" || !ok || got.CurrentState != want {
					t.Fatalf("listener saw source=%q tracker=%q, want new/%s exactly once", local.CurrentState, got.CurrentState, want)
				}
				nested = map[string]any{"value": "recorded"}
				event.Data["change"] = nested
			})
			declined := errors.New("later handler declined")
			if mode == "strict-handler-error" {
				f.engine.AddGlobalTransitionHandler(module.NewFunctionTransitionHandler(func(context.Context, module.TransitionEvent) error {
					return declined
				}))
			}
			err := f.apply(ctx, "go", "process")
			wantLocal, wantTracker := "processing", "processing"
			if mode == "strict-handler-error" {
				if !errors.Is(err, declined) {
					t.Fatalf("expected handler refusal, got %v", err)
				}
				wantLocal, wantTracker = "new", "new"
			} else {
				must(err)
				if mode == "strict-replaced" {
					wantTracker = "new"
				}
			}
			local, err := f.engine.GetInstanceSnapshot(matrixID)
			must(err)
			got, ok := tracker.GetState("orders", matrixID)
			if nested == nil || local.CurrentState != wantLocal || !ok || got.CurrentState != wantTracker {
				t.Fatalf("after listener engine=%q tracker=%q, want %s/%s", local.CurrentState, got.CurrentState, wantLocal, wantTracker)
			}
			if mode == "strict" || mode == "strict-start" {
				nested["value"] = "changed by callback owner"
				edits := map[string]any{"last_event": "process", "change": map[string]any{"value": "recorded"}}
				if !reflect.DeepEqual(got.Data, edits) {
					t.Fatal("tracker did not receive detached event edits")
				}
				got.Data["change"].(map[string]any)["value"] = "changed by tracker"
				fresh, err := f.engine.GetInstanceSnapshot(matrixID)
				must(err)
				if !reflect.DeepEqual(fresh.Data["change"], edits["change"]) {
					t.Fatal("authoritative state aliases connector or handler data")
				}
			}
		})
	}
}
