package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/handlers"
	"github.com/GoCodeAlone/workflow/module"
	allplugins "github.com/GoCodeAlone/workflow/plugins/all"
	pluginpipeline "github.com/GoCodeAlone/workflow/plugins/pipelinesteps"
	"github.com/GoCodeAlone/workflow/setup"
)

type recordingEventRecorder struct {
	mu     sync.Mutex
	events []string
}

func (r *recordingEventRecorder) RecordEvent(_ context.Context, _ string, eventType string, _ map[string]any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, eventType)
	return nil
}

func (r *recordingEventRecorder) count(eventType string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, ev := range r.events {
		if ev == eventType {
			n++
		}
	}
	return n
}

func (r *recordingEventRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.events))
	copy(out, r.events)
	return out
}

type syncedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestBuildRunEngine_SingleAuthoritativeHandlersTriggersAndPluginOrder(t *testing.T) {
	t.Setenv("WORKFLOW_LICENSE_TOKEN", "")
	engine, err := buildRunEngine(config.NewEmptyWorkflowConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("build run engine: %v", err)
	}

	// Preserve exact default plugin load order (including license first).
	wantPlugins := allplugins.DefaultPlugins()
	gotPlugins := engine.LoadedPlugins()
	if len(gotPlugins) != len(wantPlugins) {
		t.Fatalf("loaded plugins = %d, want %d", len(gotPlugins), len(wantPlugins))
	}
	for i := range wantPlugins {
		if gotPlugins[i].Name() != wantPlugins[i].Name() {
			t.Fatalf("plugin[%d] = %q, want %q", i, gotPlugins[i].Name(), wantPlugins[i].Name())
		}
	}

	// Every registered runtime trigger must have a unique concrete type and name,
	// and cover every trigger from setup.DefaultTriggers() without duplication.
	seenTriggerTypes := make(map[reflect.Type]string)
	seenTriggerNames := make(map[string]reflect.Type)
	for _, tr := range engine.Triggers() {
		typ := reflect.TypeOf(tr)
		if prev, dup := seenTriggerTypes[typ]; dup {
			t.Fatalf("duplicate concrete trigger type %v (names %q and %q)", typ, prev, tr.Name())
		}
		seenTriggerTypes[typ] = tr.Name()
		if prev, dup := seenTriggerNames[tr.Name()]; dup {
			t.Fatalf("duplicate trigger name %q (types %v and %v)", tr.Name(), prev, typ)
		}
		seenTriggerNames[tr.Name()] = typ
	}
	for _, defTr := range setup.DefaultTriggers() {
		typ := reflect.TypeOf(defTr)
		if _, ok := seenTriggerTypes[typ]; !ok {
			t.Fatalf("missing default trigger type %v (%q) in buildRunEngine", typ, defTr.Name())
		}
	}

	// Every concrete workflow handler from loaded plugins plus the two explicitly
	// preserved stock handlers (Event, CLI) must be unique and cover all
	// setup.DefaultHandlers() with zero overlap.
	handlerSources := make(map[reflect.Type]string)
	for _, p := range gotPlugins {
		for key, factory := range p.WorkflowHandlers() {
			inst := factory()
			typ := reflect.TypeOf(inst)
			src := fmt.Sprintf("plugin:%s(%s)", p.Name(), key)
			if prev, dup := handlerSources[typ]; dup {
				t.Fatalf("duplicate concrete workflow handler type %v from %s and %s", typ, prev, src)
			}
			handlerSources[typ] = src
		}
	}
	for _, explicit := range []any{
		handlers.NewEventWorkflowHandler(),
		handlers.NewCLIWorkflowHandler(),
	} {
		typ := reflect.TypeOf(explicit)
		if prev, dup := handlerSources[typ]; dup {
			t.Fatalf("explicit stock handler %v duplicates plugin-owned registration %s", typ, prev)
		}
		handlerSources[typ] = "explicit-stock"
	}
	for _, defH := range setup.DefaultHandlers() {
		typ := reflect.TypeOf(defH)
		if _, ok := handlerSources[typ]; !ok {
			t.Fatalf("missing default workflow handler type %v in buildRunEngine", typ)
		}
	}
}

func TestBuildRunEngine_BuiltinHTTP(t *testing.T) {
	t.Setenv("WORKFLOW_LICENSE_TOKEN", "")
	cfg, err := config.LoadFromBytes([]byte(`modules:
  - name: smoke-server
    type: http.server
    config:
      address: "127.0.0.1:18735"
  - name: smoke-router
    type: http.router
    dependsOn: [smoke-server]
  - name: smoke-handler
    type: http.handler
    config:
      contentType: application/json
workflows:
  http:
    server: smoke-server
    router: smoke-router
    routes:
      - method: GET
        path: /__workflow_core_smoke
        handler: smoke-handler
`))
	if err != nil {
		t.Fatal(err)
	}
	engine, err := buildRunEngine(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("build run engine with built-in HTTP modules: %v", err)
	}
	router, ok := engine.App().SvcRegistry()["smoke-router"].(*module.StandardHTTPRouter)
	if !ok {
		t.Fatal("run engine did not register its built-in HTTP router")
	}
	// Starting only the router compiles its in-process mux; the HTTP server is
	// never started, so this test does not bind a network listener.
	if err := router.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/__workflow_core_smoke", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", response.Code)
	}
	if got := response.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("GET content type = %q, want application/json", got)
	}
	want := "{\"handler\":\"smoke-handler\",\"message\":\"Default handler response\",\"status\":\"success\"}\n"
	if got := response.Body.String(); got != want {
		t.Fatalf("GET body = %q, want %q", got, want)
	}
	refusal := httptest.NewRecorder()
	router.ServeHTTP(refusal, httptest.NewRequest(http.MethodPost, "/__workflow_core_smoke", nil))
	if refusal.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", refusal.Code)
	}
}

func TestBuildRunEngine_LoopbackAndStop(t *testing.T) {
	t.Setenv("WORKFLOW_LICENSE_TOKEN", "")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	cfg, err := config.LoadFromBytes([]byte(fmt.Sprintf(`modules:
  - name: smoke-server
    type: http.server
    config:
      address: %q
  - name: smoke-router
    type: http.router
    dependsOn: [smoke-server]
  - name: smoke-handler
    type: http.handler
    config:
      contentType: application/json
workflows:
  http:
    server: smoke-server
    router: smoke-router
    routes:
      - method: GET
        path: /__workflow_core_smoke
        handler: smoke-handler
`, addr)))
	if err != nil {
		t.Fatal(err)
	}
	engine, err := buildRunEngine(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("build run engine: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := engine.Start(ctx); err != nil {
		t.Fatalf("start engine: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_ = engine.Stop(stopCtx)
	})

	client := &http.Client{Timeout: time.Second}
	url := "http://" + addr + "/__workflow_core_smoke"
	var resp *http.Response
	deadline := time.Now().Add(3 * time.Second)
	for {
		resp, err = client.Get(url)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("loopback GET %s never became ready: %v", url, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", resp.StatusCode)
	}
	want := "{\"handler\":\"smoke-handler\",\"message\":\"Default handler response\",\"status\":\"success\"}\n"
	if string(body) != want {
		t.Fatalf("GET body = %q, want %q", string(body), want)
	}

	postResp, err := client.Post(url, "application/json", nil)
	if err != nil {
		t.Fatalf("loopback POST %s: %v", url, err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", postResp.StatusCode)
	}

	cancel()
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer stopCancel()
	if err := engine.Stop(stopCtx); err != nil {
		t.Fatalf("stop engine: %v", err)
	}
	if afterResp, err := client.Get(url); err == nil {
		_ = afterResp.Body.Close()
		t.Fatal("loopback endpoint still accepted requests after engine Stop")
	}
}

func TestBuildRunEngine_EmptyConfig(t *testing.T) {
	t.Setenv("WORKFLOW_LICENSE_TOKEN", "")
	if _, err := buildRunEngine(config.NewEmptyWorkflowConfig(), slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatalf("empty run configuration: %v", err)
	}
}

func TestBuildRunEngine_RejectsUnknownModule(t *testing.T) {
	t.Setenv("WORKFLOW_LICENSE_TOKEN", "")
	cfg := config.NewEmptyWorkflowConfig()
	cfg.Modules = []config.ModuleConfig{{Name: "unknown", Type: "run.test.missing"}}
	_, err := buildRunEngine(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "run.test.missing") {
		t.Fatalf("unknown module error = %v, want refusal naming run.test.missing", err)
	}
}

func TestBuildRunEngine_RejectsRequiredExternalPluginAndCapability(t *testing.T) {
	t.Setenv("WORKFLOW_LICENSE_TOKEN", "")

	t.Run("missing external plugin", func(t *testing.T) {
		cfg := config.NewEmptyWorkflowConfig()
		cfg.Requires = &config.RequiresConfig{
			Plugins: []config.PluginRequirement{
				{Name: "external-missing-plugin", Version: ">=1.0.0"},
			},
		}
		_, err := buildRunEngine(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err == nil || !strings.Contains(err.Error(), "external-missing-plugin") {
			t.Fatalf("missing external plugin error = %v, want fail-closed refusal naming external-missing-plugin", err)
		}
	})

	t.Run("missing external capability", func(t *testing.T) {
		cfg := config.NewEmptyWorkflowConfig()
		cfg.Requires = &config.RequiresConfig{
			Capabilities: []string{"external-missing-capability"},
		}
		_, err := buildRunEngine(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err == nil || !strings.Contains(err.Error(), "external-missing-capability") {
			t.Fatalf("missing capability error = %v, want fail-closed refusal naming external-missing-capability", err)
		}
	})
}

func TestBuildRunEngine_BuiltinPipelineExecutesOnce(t *testing.T) {
	t.Setenv("WORKFLOW_LICENSE_TOKEN", "")
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	cfg := config.NewEmptyWorkflowConfig()
	cfg.Pipelines = map[string]any{
		"smoke": map[string]any{
			"steps": []any{
				map[string]any{"name": "log-once", "type": "step.log", "config": map[string]any{"message": "socketless-run-pipeline-once"}},
				map[string]any{"name": "set-result", "type": "step.set", "config": map[string]any{"values": map[string]any{"marker": "run-builtin"}}},
				map[string]any{"name": "output", "type": "step.pipeline_output", "config": map[string]any{"source": "steps.set-result"}},
			},
		},
	}
	engine, err := buildRunEngine(cfg, logger)
	if err != nil {
		t.Fatal(err)
	}

	// Verify the named pipeline-workflow-handler service IS the single
	// authoritative handler configured with "smoke" (not an orphaned duplicate).
	rawSvc, ok := engine.App().SvcRegistry()[pluginpipeline.PipelineHandlerServiceName]
	if !ok {
		t.Fatalf("service %q not registered in app service registry", pluginpipeline.PipelineHandlerServiceName)
	}
	pipelineSvc, ok := rawSvc.(*handlers.PipelineWorkflowHandler)
	if !ok {
		t.Fatalf("service %q has type %T, want *handlers.PipelineWorkflowHandler", pluginpipeline.PipelineHandlerServiceName, rawSvc)
	}
	if !pipelineSvc.CanHandle("pipeline:smoke") {
		t.Fatalf("service %q CanHandle(\"pipeline:smoke\") = false, want true (duplicate PipelineWorkflowHandler registered)", pluginpipeline.PipelineHandlerServiceName)
	}

	p, ok := engine.GetPipeline("smoke")
	if !ok || p == nil {
		t.Fatal("engine.GetPipeline(\"smoke\") returned nil")
	}
	p.ExecutionID = "exec-smoke-once"

	recorder := &recordingEventRecorder{}
	pipelineSvc.SetEventRecorder(recorder)

	logs.Reset()
	result, err := engine.ExecutePipeline(context.Background(), "smoke", nil)
	if err != nil {
		t.Fatal(err)
	}
	if result["marker"] != "run-builtin" {
		t.Fatalf("pipeline output = %#v, want marker run-builtin", result)
	}
	if count := strings.Count(logs.String(), "socketless-run-pipeline-once"); count != 1 {
		t.Fatalf("pipeline log count = %d, want 1; logs: %s", count, logs.String())
	}
	if got := recorder.count("execution.started"); got != 1 {
		t.Fatalf("recorder execution.started count = %d, want 1; events=%v", got, recorder.snapshot())
	}
	if got := recorder.count("execution.completed"); got != 1 {
		t.Fatalf("recorder execution.completed count = %d, want 1; events=%v", got, recorder.snapshot())
	}
	if got := recorder.count("execution.failed"); got != 0 {
		t.Fatalf("recorder execution.failed count = %d, want 0; events=%v", got, recorder.snapshot())
	}
}

func TestBuildRunEngine_PreservesStockEventAndCLI(t *testing.T) {
	t.Setenv("WORKFLOW_LICENSE_TOKEN", "")

	t.Run("event workflow handler preserved", func(t *testing.T) {
		cfg, err := config.LoadFromBytes([]byte(`workflows:
  event:
    processor: missing-event-processor
    patterns:
      - patternId: p1
        eventTypes: [order.created]
`))
		if err != nil {
			t.Fatal(err)
		}
		_, err = buildRunEngine(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err == nil || !strings.Contains(err.Error(), "service 'missing-event-processor' not found") {
			t.Fatalf("event workflow error = %v, want EventWorkflowHandler service lookup error (not missing handler)", err)
		}
	})

	t.Run("cli workflow handler and cli trigger preserved", func(t *testing.T) {
		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		cfg, err := config.LoadFromBytes([]byte(`workflows:
  cli:
    name: run-cli-smoke
    commands:
      - name: ping
        description: smoke ping
pipelines:
  cmd-ping:
    trigger:
      type: cli
      config:
        command: ping
    steps:
      - name: log-cli
        type: step.log
        config:
          message: "wfctl-run-cli-command-once"
`))
		if err != nil {
			t.Fatal(err)
		}
		engine, err := buildRunEngine(cfg, logger)
		if err != nil {
			t.Fatalf("build run engine with CLI workflow/trigger: %v", err)
		}

		var cliHandler *handlers.CLIWorkflowHandler
		if err := engine.App().GetService(handlers.CLIWorkflowHandlerServiceName, &cliHandler); err != nil || cliHandler == nil {
			t.Fatalf("CLIWorkflowHandler service not registered: err=%v", err)
		}
		if _, ok := engine.App().SvcRegistry()[module.CLITriggerName].(*module.CLITrigger); !ok {
			t.Fatalf("CLITrigger service %q not registered", module.CLITriggerName)
		}
		pipelineSvc, ok := engine.App().SvcRegistry()[pluginpipeline.PipelineHandlerServiceName].(*handlers.PipelineWorkflowHandler)
		if !ok || !pipelineSvc.CanHandle("pipeline:cmd-ping") {
			t.Fatalf("pipeline service does not handle pipeline:cmd-ping")
		}
		cliPipe, ok := engine.GetPipeline("cmd-ping")
		if !ok || cliPipe == nil {
			t.Fatal("engine.GetPipeline(\"cmd-ping\") returned nil")
		}
		cliPipe.ExecutionID = "exec-cli-ping-once"
		recorder := &recordingEventRecorder{}
		pipelineSvc.SetEventRecorder(recorder)

		logs.Reset()
		if err := cliHandler.Dispatch([]string{"ping"}); err != nil {
			t.Fatalf("CLIWorkflowHandler.Dispatch(ping): %v", err)
		}
		if count := strings.Count(logs.String(), "wfctl-run-cli-command-once"); count != 1 {
			t.Fatalf("CLI pipeline log count = %d, want 1; logs: %s", count, logs.String())
		}
		if got := recorder.count("execution.completed"); got != 1 {
			t.Fatalf("CLI pipeline recorder execution.completed count = %d, want 1; events=%v", got, recorder.snapshot())
		}
	})
}

func TestBuildRunEngine_RejectsInvalidLicenseToken(t *testing.T) {
	t.Setenv("WORKFLOW_LICENSE_TOKEN", "test-invalid-license")
	_, err := buildRunEngine(config.NewEmptyWorkflowConfig(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err == nil || !strings.Contains(err.Error(), "license-validator-wiring") {
		t.Fatalf("invalid license error = %v, want explicit license-validator-wiring refusal", err)
	}
}

func TestRunRejectsMissingOrMalformedConfig(t *testing.T) {
	root := t.TempDir()
	malformed := filepath.Join(root, "malformed.yaml")
	if err := os.WriteFile(malformed, []byte("modules: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{name: "no argument", want: "config file path is required"},
		{name: "missing file", args: []string{filepath.Join(root, "absent.yaml")}, want: "failed to load config"},
		{name: "malformed file", args: []string{malformed}, want: "failed to load config"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := runRun(tt.args); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("runRun error = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestRunCLI_SubprocessLoopbackPipelineAndSIGTERM(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM subprocess test requires POSIX signal delivery")
	}

	tmpDir := t.TempDir()
	exe := filepath.Join(tmpDir, "wfctl")
	build := exec.Command("go", "build", "-o", exe, ".")
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build wfctl: %v\n%s", err, out)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve loopback port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	cfgPath := filepath.Join(tmpDir, "run-smoke.yaml")
	cfgYAML := fmt.Sprintf(`modules:
  - name: smoke-server
    type: http.server
    config:
      address: %q
  - name: smoke-router
    type: http.router
    dependsOn: [smoke-server]
  - name: smoke-handler
    type: http.handler
    config:
      contentType: application/json
workflows:
  http:
    server: smoke-server
    router: smoke-router
    routes:
      - method: GET
        path: /__workflow_core_smoke
        handler: smoke-handler
pipelines:
  smoke-event:
    trigger:
      type: http
      config:
        path: /__workflow_pipeline_smoke
        method: GET
    steps:
      - name: log-once
        type: step.log
        config:
          message: "wfctl-run-cli-pipeline-once"
      - name: respond
        type: step.json_response
        config:
          status: 200
          body:
            pipeline: smoke-event
            marker: cli-subprocess
`, addr)
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(exe, "run", cfgPath)
	cmd.Env = append(os.Environ(), "WORKFLOW_LICENSE_TOKEN=", "WFCTL_NO_UPDATE_CHECK=1", "CI=true")
	var output syncedBuffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatalf("start wfctl run: %v", err)
	}
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	})

	client := &http.Client{Timeout: time.Second}
	smokeURL := "http://" + addr + "/__workflow_core_smoke"
	pipelineURL := "http://" + addr + "/__workflow_pipeline_smoke"

	var resp *http.Response
	deadline := time.Now().Add(10 * time.Second)
	for {
		select {
		case waitErr := <-waitCh:
			t.Fatalf("wfctl run exited early: err=%v\noutput:\n%s", waitErr, output.String())
		default:
		}
		if strings.Contains(output.String(), "Workflow engine started.") {
			resp, err = client.Get(smokeURL)
			if err == nil {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("wfctl run never became ready on %s; last err=%v\noutput:\n%s", smokeURL, err, output.String())
		}
		time.Sleep(20 * time.Millisecond)
	}

	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", smokeURL, resp.StatusCode)
	}
	wantSmoke := "{\"handler\":\"smoke-handler\",\"message\":\"Default handler response\",\"status\":\"success\"}\n"
	if string(body) != wantSmoke {
		t.Fatalf("GET %s body = %q, want %q", smokeURL, string(body), wantSmoke)
	}

	postResp, err := client.Post(smokeURL, "application/json", nil)
	if err != nil {
		t.Fatalf("POST %s: %v", smokeURL, err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST %s status = %d, want 405", smokeURL, postResp.StatusCode)
	}

	pipeResp, err := client.Get(pipelineURL)
	if err != nil {
		t.Fatalf("GET %s: %v", pipelineURL, err)
	}
	pipeBody, err := io.ReadAll(pipeResp.Body)
	_ = pipeResp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if pipeResp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200; body=%s\noutput:\n%s", pipelineURL, pipeResp.StatusCode, string(pipeBody), output.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(pipeBody, &payload); err != nil {
		t.Fatalf("unmarshal pipeline response %q: %v", string(pipeBody), err)
	}
	if payload["pipeline"] != "smoke-event" || payload["marker"] != "cli-subprocess" {
		t.Fatalf("pipeline response = %#v, want pipeline=smoke-event marker=cli-subprocess", payload)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM to wfctl run: %v", err)
	}
	select {
	case waitErr := <-waitCh:
		if waitErr != nil {
			t.Fatalf("wfctl run did not exit cleanly on SIGTERM: %v\noutput:\n%s", waitErr, output.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("wfctl run timed out waiting for SIGTERM shutdown\noutput:\n%s", output.String())
	}

	outStr := output.String()
	if !strings.Contains(outStr, "Shutdown complete") {
		t.Fatalf("wfctl run output missing clean shutdown confirmation:\n%s", outStr)
	}
	if count := strings.Count(outStr, "wfctl-run-cli-pipeline-once"); count != 1 {
		t.Fatalf("subprocess pipeline log count = %d, want 1\noutput:\n%s", count, outStr)
	}

	if afterResp, err := client.Get(smokeURL); err == nil {
		_ = afterResp.Body.Close()
		t.Fatal("loopback endpoint still accepted requests after SIGTERM shutdown")
	}
}
