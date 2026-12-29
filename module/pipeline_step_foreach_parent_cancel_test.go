package module

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/GoCodeAlone/modular"
)

// The same child is called concurrently. Record invocations independently of
// the foreach result, since an empty result slot need not imply execution.
type foreachParentCancelProbe struct {
	gates [2]chan struct{}
	mu    sync.Mutex
	seen  foreachParentCancelCounts
}

type foreachParentCancelCounts struct {
	started, canceled, finished [3]int
}

func (p *foreachParentCancelProbe) Name() string { return "probe" }

func (p *foreachParentCancelProbe) snapshot() foreachParentCancelCounts {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seen
}

func (p *foreachParentCancelProbe) Execute(ctx context.Context, pc *PipelineContext) (*StepResult, error) {
	i, ok := pc.Current["index"].(int)
	if !ok || i < 0 || i >= len(p.seen.started) {
		return nil, fmt.Errorf("unexpected child index %v", pc.Current["index"])
	}
	p.mu.Lock()
	p.seen.started[i]++
	p.mu.Unlock()

	if i < len(p.gates) {
		select {
		case <-ctx.Done():
			if ctx.Err() != context.Canceled {
				return nil, fmt.Errorf("unexpected child cancellation: %w", ctx.Err())
			}
			p.mu.Lock()
			p.seen.canceled[i]++
			p.mu.Unlock()
			<-p.gates[i]
		case <-p.gates[i]:
		}
	}

	// Model admitted work that still completes successfully after cancellation.
	p.mu.Lock()
	p.seen.finished[i]++
	p.mu.Unlock()
	return &StepResult{Output: map[string]any{"index": i, "item": pc.Current["item"]}}, nil
}

// Characterize the current direct step output, without prescribing how a
// pipeline should report cancellation or whether any work can be retried.
func TestForEachStep_ConcurrentParentCancellation(t *testing.T) {
	for _, tc := range []struct {
		name, strategy string
		cancelParent   bool
	}{
		{"default_canceled", "", true},
		{"default_live", "", false},
		{"collect_errors_canceled", "collect_errors", true},
		{"collect_errors_live", "collect_errors", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				probe := &foreachParentCancelProbe{gates: [2]chan struct{}{make(chan struct{}), make(chan struct{})}}
				registry := NewStepRegistry()
				registry.Register("step.probe", func(string, map[string]any, modular.Application) (PipelineStep, error) {
					return probe, nil
				})
				cfg := map[string]any{
					"collection": "items", "concurrency": 2,
					"step": map[string]any{"type": "step.probe", "name": probe.Name()},
				}
				if tc.strategy != "" {
					cfg["error_strategy"] = tc.strategy
				}
				factory := NewForEachStepFactory(func() *StepRegistry { return registry })
				step, err := factory("each", cfg, nil)
				if err != nil {
					t.Fatal(err)
				}

				pc := NewPipelineContext(map[string]any{"items": []any{"a", "b", "c"}}, nil)
				ctx, cancel := context.WithCancel(context.Background())
				releaseFirst := sync.OnceFunc(func() { close(probe.gates[0]) })
				releaseSecond := sync.OnceFunc(func() { close(probe.gates[1]) })
				done := make(chan struct{})
				var result *StepResult
				var execErr error
				var atReturn foreachParentCancelCounts
				go func() {
					defer close(done)
					result, execErr = step.Execute(ctx, pc)
					atReturn = probe.snapshot()
				}()
				defer func() {
					cancel()
					releaseFirst()
					releaseSecond()
					<-done
				}()

				want := foreachParentCancelCounts{started: [3]int{1, 1, 0}}
				checkBlocked := func(phase string) {
					t.Helper()
					synctest.Wait()
					select {
					case <-done:
						t.Fatalf("%s: foreach returned with a child still gated", phase)
					default:
					}
					if got := probe.snapshot(); got != want {
						t.Fatalf("%s: got %+v, want %+v", phase, got, want)
					}
				}

				// Make the third admission block before canceling. Keep both
				// slots occupied until cancellation has been processed.
				checkBlocked("saturated")
				if tc.cancelParent {
					cancel()
					want.canceled = [3]int{1, 1, 0}
				}
				checkBlocked("before release")

				// Finish out of input order and require the first child to be joined.
				releaseSecond()
				want.finished[1] = 1
				if !tc.cancelParent {
					want.started[2], want.finished[2] = 1, 1
				}
				checkBlocked("first child pending")
				releaseFirst()
				<-done
				want.finished[0] = 1
				if atReturn != want || probe.snapshot() != want {
					t.Fatalf("at return %+v, final %+v, want %+v", atReturn, probe.snapshot(), want)
				}
				if execErr != nil {
					t.Fatal(execErr)
				}
				results := []any{
					map[string]any{"index": 0, "item": "a"},
					map[string]any{"index": 1, "item": "b"},
					map[string]any{"index": 2, "item": "c"},
				}
				if tc.cancelParent {
					results[2] = map[string]any{}
				}
				expected := &StepResult{Output: map[string]any{"results": results, "count": 3}}
				if !reflect.DeepEqual(result, expected) {
					t.Fatalf("got %+v, want %+v", result, expected)
				}
			})
		})
	}
}
