package workflow

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/GoCodeAlone/modular"
	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/module"
	"github.com/GoCodeAlone/workflow/plugins/pipelinesteps"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

type parallelJoinProbe struct {
	cause          error
	fail, release  chan struct{}
	bad, sibling   atomic.Int32
	markers        atomic.Int32
	failed, exited atomic.Bool
	canceled       atomic.Bool
}

type parallelJoinStep struct {
	name string
	p    *parallelJoinProbe
}

func (s parallelJoinStep) Name() string { return s.name }

func (s parallelJoinStep) Execute(ctx context.Context, pc *module.PipelineContext) (*module.StepResult, error) {
	p := s.p
	switch s.name {
	case "bad":
		p.bad.Add(1)
		defer p.failed.Store(true)
		<-p.fail
		return nil, p.cause
	case "sibling":
		p.sibling.Add(1)
		defer p.exited.Store(true)
		select {
		case <-ctx.Done():
			p.canceled.Store(ctx.Err() == context.Canceled)
			// Cancellation starts cleanup. The caller must still wait for it.
			<-p.release
		case <-p.release:
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &module.StepResult{Output: map[string]any{"value": "ok"}}, nil
	case "after":
		p.markers.Add(1)
		if !p.failed.Load() || !p.exited.Load() || pc.StepOutputs["outer"] == nil {
			return nil, errors.New("downstream step ran before the parallel result")
		}
		return &module.StepResult{Output: map[string]any{"joined": true}}, nil
	default:
		return nil, errors.New("unexpected parallel test step")
	}
}

func parallelJoinRunner(t *testing.T, p *parallelJoinProbe, entry, strategy string) func(context.Context) (any, error) {
	t.Helper()
	const kind = "step.join_probe"
	factory := func(name string, _ map[string]any, _ modular.Application) (module.PipelineStep, error) {
		return parallelJoinStep{name, p}, nil
	}
	cfg := map[string]any{"steps": []any{
		map[string]any{"name": "bad", "type": kind},
		map[string]any{"name": "sibling", "type": kind},
	}}
	if strategy != "default" {
		cfg["error_strategy"] = strategy
	}
	if entry == "factory" {
		reg := module.NewStepRegistry()
		reg.Register(kind, factory)
		build := module.NewParallelStepFactory(func() *module.StepRegistry { return reg })
		step, err := build("outer", cfg, nil)
		require.NoError(t, err)
		return func(ctx context.Context) (any, error) {
			return step.Execute(ctx, module.NewPipelineContext(nil, nil))
		}
	}

	logger := slog.New(slog.DiscardHandler)
	engine := NewStdEngine(modular.NewStdApplication(nil, logger), logger)
	t.Cleanup(func() {
		if err := engine.Stop(context.Background()); err != nil {
			t.Errorf("stop test engine: %v", err)
		}
	})
	require.NoError(t, engine.LoadPlugin(pipelinesteps.New()))
	engine.AddStepType(kind, factory)
	raw, err := yaml.Marshal(map[string]any{"pipelines": map[string]any{
		"nested": map[string]any{"steps": []any{
			map[string]any{"name": "outer", "type": "step.parallel", "config": cfg},
			map[string]any{"name": "after", "type": kind},
		}},
	}})
	require.NoError(t, err)
	wf, err := config.LoadFromBytes(raw)
	require.NoError(t, err)
	require.NoError(t, engine.BuildFromConfig(wf))
	return func(ctx context.Context) (any, error) {
		pc, err := engine.ExecutePipelineContext(ctx, "nested", nil)
		if pc == nil {
			return nil, err
		}
		return pc.StepOutputs, err
	}
}

func TestParallelBranchJoin(t *testing.T) {
	for _, entry := range []string{"factory", "yaml"} {
		for _, strategy := range []string{"default", "fail_fast", "collect_errors"} {
			t.Run(entry+"/"+strategy, func(t *testing.T) {
				p := &parallelJoinProbe{cause: errors.New("initiating failure")}
				run := parallelJoinRunner(t, p, entry, strategy)
				collect := strategy == "collect_errors"

				// Only the execution and its gates use virtual time. The go test
				// timeout remains an independent wall-clock watchdog.
				synctest.Test(t, func(t *testing.T) {
					checkParallelJoin(t, p, run, entry, collect)
				})
			})
		}
	}
}

func checkParallelJoin(t *testing.T, p *parallelJoinProbe, run func(context.Context) (any, error), entry string, collect bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	p.fail, p.release = make(chan struct{}), make(chan struct{})
	fail := sync.OnceFunc(func() { close(p.fail) })
	release := sync.OnceFunc(func() { close(p.release) })
	done := make(chan struct{})
	var result any
	var err error
	var joined bool
	go func() {
		defer close(done)
		result, err = run(ctx)
		joined = p.failed.Load() && p.exited.Load()
	}()
	defer func() {
		cancel()
		fail()
		release()
		<-done
	}()

	checkPending := func() {
		t.Helper()
		synctest.Wait()
		require.NoError(t, ctx.Err())
		require.Equal(t, int32(1), p.bad.Load())
		require.Equal(t, int32(1), p.sibling.Load())
		require.False(t, p.exited.Load())
		require.Zero(t, p.markers.Load())
		select {
		case <-done:
			t.Fatal("parallel execution returned while the sibling was held")
		default:
		}
	}
	checkPending()
	require.False(t, p.failed.Load())
	require.False(t, p.canceled.Load())
	fail()
	checkPending()
	require.True(t, p.failed.Load())
	require.Equal(t, !collect, p.canceled.Load())

	release()
	<-done
	synctest.Wait()
	require.True(t, joined)
	require.NoError(t, ctx.Err())
	require.Equal(t, int32(1), p.bad.Load())
	require.Equal(t, int32(1), p.sibling.Load())
	if !collect {
		want := `parallel step "outer": branch "bad" failed: ` + p.cause.Error()
		if entry == "yaml" {
			want = `workflow execution failed: pipeline "nested" execution failed: step "outer" failed: ` + want
		}
		require.ErrorIs(t, err, p.cause)
		require.EqualError(t, err, want)
		require.Nil(t, result)
		require.Zero(t, p.markers.Load())
		return
	}
	require.NoError(t, err)
	want := map[string]any{
		"results":   map[string]any{"sibling": map[string]any{"value": "ok"}},
		"errors":    map[string]any{"bad": p.cause.Error()},
		"completed": 1,
		"failed":    1,
	}
	if entry == "factory" {
		require.Equal(t, &module.StepResult{Output: want}, result)
		require.Zero(t, p.markers.Load())
	} else {
		require.Equal(t, map[string]map[string]any{"outer": want, "after": {"joined": true}}, result)
		require.Equal(t, int32(1), p.markers.Load())
	}
}
