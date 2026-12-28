package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/GoCodeAlone/modular"
	"github.com/GoCodeAlone/workflow"
	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/handlers"
	"github.com/GoCodeAlone/workflow/module"
	"github.com/GoCodeAlone/workflow/plugin"
	pluginpipeline "github.com/GoCodeAlone/workflow/plugins/pipelinesteps"
)

type pipelineRecordRequest struct {
	Config               *config.WorkflowConfig `json:"config"`
	Pipeline             string                 `json:"pipeline"`
	ResultStep           string                 `json:"result_step"`
	PluginDir            string                 `json:"plugin_dir"`
	Input                map[string]any         `json:"input"`
	ParentPID            int                    `json:"parent_pid"`
	ParentStart          string                 `json:"parent_start"`
	CompletePluginOutput bool                   `json:"complete_plugin_output"`
}

func executePipelineRecord(ctx context.Context, request pipelineRecordRequest) (envelope map[string]any) {
	if request.CompletePluginOutput {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
	}
	failure := func(code string) map[string]any {
		return map[string]any{"status": "error", "code": code}
	}
	if request.Config == nil {
		return failure("pipeline_failed")
	}
	closure, err := selectPipelineClosure(request.Config, request.Pipeline, true)
	if err != nil || closure.names[request.ResultStep] != 1 {
		return failure("result_invalid")
	}
	installed, err := inspectPipelineInstallations(request.PluginDir)
	if err != nil {
		return failure("pipeline_failed")
	}
	names, err := installed.resolve(closure.types)
	if err != nil || (len(names) != 0 && !request.CompletePluginOutput) {
		return failure("pipeline_failed")
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	builtin := pluginpipeline.New()
	engine, err := workflow.NewEngineBuilder().WithLogger(logger).
		WithHandler(handlers.NewPipelineWorkflowHandler()).WithPlugin(builtin).Build()
	if err != nil {
		return failure("pipeline_failed")
	}
	registerPipelineFailureFactories(engine, builtin.StepFactories())
	var shutdown func()
	var complete func(context.Context) error
	if request.CompletePluginOutput {
		type loadedPlugins struct {
			complete func(context.Context) error
			shutdown func()
		}
		loaded, loadErr := runPipelineRecordPhaseValue(ctx, func() (loadedPlugins, error) {
			complete, shutdown, err := loadPipelineRecordedPlugins(ctx, engine, request.PluginDir, names, logger)
			return loadedPlugins{complete: complete, shutdown: shutdown}, err
		})
		complete, shutdown, err = loaded.complete, loaded.shutdown, loadErr
	} else {
		shutdown, err = loadPipelineExternalPlugins(engine, request.PluginDir, names, logger)
	}
	if err != nil {
		return failure("pipeline_failed")
	}
	defer func() {
		if !request.CompletePluginOutput {
			shutdown()
			return
		}
		cleanupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		// Always attempt owned cleanup, even when the join deadline is already
		// cancelled. An unjoined operation remains in the record child's custody.
		cleanup := newPipelineRecordPhase(func() (struct{}, error) {
			shutdown()
			return struct{}{}, nil
		})
		if _, err := cleanup.wait(cleanupCtx); err != nil {
			envelope = failure("pipeline_failed")
		}
	}()
	if err := engine.BuildFromConfig(closure.config); err != nil {
		return failure("pipeline_failed")
	}
	pipeline, ok := engine.GetPipeline(request.Pipeline)
	if !ok {
		return failure("pipeline_failed")
	}
	pc, err := pipeline.Execute(ctx, request.Input)
	if err != nil || ctx.Err() != nil {
		return failure("pipeline_failed")
	}
	if complete != nil {
		completionCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := runPipelineRecordPhase(completionCtx, func() error {
			return complete(completionCtx)
		})
		cancel()
		if err != nil {
			return failure("pipeline_failed")
		}
	}
	output, exists := pc.StepOutputs[request.ResultStep]
	if !exists {
		return failure("result_missing")
	}
	if _, err := workflowCanonicalJSONV1(output); err != nil {
		return failure("result_invalid")
	}
	return map[string]any{"status": "ok", "output": output}
}

type pipelineFailureStep struct{ inner module.PipelineStep }

func (s pipelineFailureStep) Name() string { return s.inner.Name() }

func (s pipelineFailureStep) Execute(ctx context.Context, pc *module.PipelineContext) (*module.StepResult, error) {
	result, err := s.inner.Execute(ctx, pc)
	if err == nil {
		err = stoppedPipelineError(result)
	}
	return result, err
}

func registerPipelineFailureFactories(engine *workflow.StdEngine, factories map[string]plugin.StepFactory) {
	for stepType, factory := range factories {
		engine.AddStepType(stepType, func(name string, cfg map[string]any, app modular.Application) (module.PipelineStep, error) {
			raw, err := factory(name, cfg, app)
			if err != nil {
				return nil, err
			}
			step, ok := raw.(module.PipelineStep)
			if !ok || step == nil {
				return nil, fmt.Errorf("record step factory returned an invalid pipeline step")
			}
			return pipelineFailureStep{inner: step}, nil
		})
	}
}
