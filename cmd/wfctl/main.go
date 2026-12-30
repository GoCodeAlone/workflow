package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	workflow "github.com/GoCodeAlone/workflow"
	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/handlers"
	"github.com/GoCodeAlone/workflow/module"
)

// wfctlConfigBytes is the embedded workflow config that declares wfctl's CLI
// structure and maps every command to a pipeline triggered via the "cli"
// trigger type. The engine resolves these pipelines at startup so each command
// flows through the workflow engine as a proper workflow primitive.
//
//go:embed wfctl.yaml
var wfctlConfigBytes []byte

// version is set by release builds via:
//
//	go build -ldflags "-X main.version=vX.Y.Z"
//
// Keep the declaration as a constant string initializer so the linker can
// override it. init falls back to Go build metadata for module-installed builds.
var version = "dev"

func init() {
	if version == "dev" {
		version = buildVersion()
	}
}

func buildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return cleanBuildVersion(info.Main.Version)
	}
	return "dev"
}

// cleanBuildVersion strips the +dirty suffix that the Go toolchain appends when
// the working tree has uncommitted changes. The marker reflects the build-time
// VCS state of the wfctl binary itself, not a meaningful version difference.
// Pseudo-version strings with +dirty (e.g. v0.22.8-20260510180701-a851625d3bf0+dirty)
// are also not valid Go module pseudo-versions, so downstream callers like
// CanonicalEvidenceEngineVersion would silently fall back to "v0.0.0". Stripping
// the suffix here lets the real commit-bound pseudo-version propagate.
func cleanBuildVersion(raw string) string {
	return strings.TrimSuffix(raw, "+dirty")
}

// isHelpRequested reports whether the error originated from the user
// requesting help (--help / -h). flag.ErrHelp propagates through the
// pipeline engine as a step failure; catching it here lets us exit 0
// instead of printing a confusing "error: flag: help requested" message.
func isHelpRequested(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "flag: help requested")
}

type contextualCLIError struct {
	err error
}

func (e contextualCLIError) Error() string {
	if e.err == nil {
		return ""
	}
	return e.err.Error()
}

func (e contextualCLIError) Unwrap() error {
	return e.err
}

// commandErrorForDisplay strips workflow execution wrappers while preserving
// errors that intentionally carry concise CLI context.
func commandErrorForDisplay(err error) error {
	if err == nil {
		return nil
	}
	for {
		if _, ok := err.(contextualCLIError); ok {
			return err
		}
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}

// commands maps each CLI command name to its Go implementation. The command
// metadata (name, description) is declared in wfctl.yaml; this map provides
// the runtime functions that are registered in the CLICommandRegistry service
// and invoked by step.cli_invoke from within each command's pipeline.
var commands = map[string]func([]string) error{
	"audit":           runAudit,
	"init":            runInit,
	"validate":        runValidate,
	"inspect":         runInspect,
	"run":             runRun,
	"plugin":          runPlugin,
	"pipeline":        runPipeline,
	"schema":          runSchema,
	"snippets":        runSnippets,
	"manifest":        runManifest,
	"config":          runConfig,
	"migrate":         runMigrateDeprecated,
	"migrations":      runMigrations,
	"build-ui":        runBuildUI,
	"ui":              runUI,
	"publish":         runPublish,
	"deploy":          runDeploy,
	"api":             runAPI,
	"diff":            runDiff,
	"template":        runTemplate,
	"contract":        runContract,
	"compat":          runCompat,
	"generate":        runGenerate,
	"git":             runGit,
	"logs":            runLogs,
	"registry":        runRegistry,
	"plugin-registry": runPluginRegistry,
	"update":          runUpdate,
	"repair":          runRepair,
	"mcp":             runMCP,
	"modernize":       runModernize,
	"expr-migrate":    runExprMigrate,
	"infra":           runInfra,
	"docs":            runDocs,
	"doctor":          runDoctor,
	"editor-schemas":  runEditorSchemas,
	"editor-bundle":   runEditorBundle,
	"dsl-reference":   runDSLReference,
	"ci":              runCI,
	"override":        runOverride,
	"test":            runTest,
	"env":             runEnv,
	"secrets":         runSecrets,
	"vars":            runVars,
	"ports":           runPorts,
	"security":        runSecurity,
	"wizard":          runWizard,
	"dev":             runDev,
	"build":           runBuild,
	"scaffold":        runScaffoldCmd,
	"tenant":          runTenant,
	"capability":      runCapability,
}

func main() {
	if handled, code := pipelineRecordEarlyDispatch(os.Args[1:]); handled {
		os.Exit(code)
	}
	// Load the embedded config. All command definitions and pipeline wiring
	// live in wfctl.yaml — no hardcoded routing in this file.
	cfg, err := config.LoadFromBytes(wfctlConfigBytes)
	if err != nil {
		fmt.Fprintf(os.Stderr, "internal error: failed to load embedded config: %v\n", err) //nolint:gosec // G705
		os.Exit(1)
	}

	// Inject the build-time version into the cli workflow config map so that
	// --version and the usage header display the correct release string.
	if wfCfg, ok := cfg.Workflows["cli"].(map[string]any); ok {
		wfCfg["version"] = version
	}

	// Build the engine with all default handlers and triggers.
	// The discard logger is propagated to all cmd-* pipelines automatically
	// via configurePipelines, so internal plumbing logs do not appear in the
	// terminal. Each command creates its own logger when it needs output.
	engineLogger := slog.New(slog.NewTextHandler(io.Discard, nil))
	engineInst, err := workflow.NewEngineBuilder().
		WithLogger(engineLogger).
		WithAllDefaults().
		Build()
	if err != nil {
		fmt.Fprintf(os.Stderr, "internal error: failed to build engine: %v\n", err) //nolint:gosec // G705
		os.Exit(1)
	}

	// Register all Go command implementations in the CLICommandRegistry service
	// before BuildFromConfig so that step.cli_invoke can look them up at
	// pipeline execution time (service is resolved lazily on each Execute call).
	registry := module.NewCLICommandRegistry()
	for name, fn := range commands {
		registry.Register(name, module.CLICommandFunc(fn))
	}
	if err := engineInst.App().RegisterService(module.CLICommandRegistryServiceName, registry); err != nil {
		fmt.Fprintf(os.Stderr, "internal error: failed to register command registry: %v\n", err) //nolint:gosec // G705
		os.Exit(1)
	}

	// Register the CLI-specific step types on the engine's step registry.
	// step.cli_invoke calls a Go function by name from CLICommandRegistry.
	// step.cli_print writes a template-resolved message to stdout/stderr.
	// These are registered here rather than via the pipelinesteps plugin to
	// keep wfctl lean — only what the binary actually needs is loaded.
	engineInst.AddStepType("step.cli_invoke", module.NewCLIInvokeStepFactory())
	engineInst.AddStepType("step.cli_print", module.NewCLIPrintStepFactory())

	// BuildFromConfig wires the engine from wfctl.yaml:
	//   1. CLIWorkflowHandler is configured from workflows.cli (registers itself
	//      as "cliWorkflowHandler" in the app service registry).
	//   2. Each cmd-* pipeline is created and registered.
	//   3. CLITrigger is configured once per pipeline (via the "cli" inline
	//      trigger), accumulating command→pipeline mappings.
	if err := engineInst.BuildFromConfig(cfg); err != nil {
		fmt.Fprintf(os.Stderr, "internal error: failed to configure engine: %v\n", err) //nolint:gosec // G705
		os.Exit(1)
	}

	// Retrieve the CLIWorkflowHandler that registered itself during BuildFromConfig.
	var cliHandler *handlers.CLIWorkflowHandler
	if err := engineInst.App().GetService(handlers.CLIWorkflowHandlerServiceName, &cliHandler); err != nil || cliHandler == nil {
		fmt.Fprintf(os.Stderr, "internal error: CLIWorkflowHandler not found in service registry\n") //nolint:gosec // G705
		os.Exit(1)
	}
	// Error/usage output goes to stderr; command output goes to stdout.
	cliHandler.SetOutput(os.Stderr)

	if len(os.Args) < 2 {
		// No subcommand — print usage and exit 0 (help is not an error).
		_ = cliHandler.Dispatch([]string{"-h"})
		os.Exit(0)
	}

	cmd := os.Args[1]

	// Start the update check in the background before running the command so
	// that it runs concurrently. For long-running commands (mcp, run) we skip
	// it entirely. After the command finishes we wait briefly for the result.
	var updateNoticeDone <-chan struct{}
	if cmd != "mcp" && cmd != "run" {
		updateNoticeDone = checkForUpdateNotice()
	}

	if entry, err := lookupDynamicCLICommand(cmd); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err) //nolint:gosec // G705
		os.Exit(1)
	} else if entry != nil {
		if err := DispatchCLICommand(entry, os.Args[1:]); err != nil {
			if isPromptCancelled(err) {
				fmt.Fprintln(os.Stderr, "Cancelled.")
				os.Exit(0)
			}
			fmt.Fprintf(os.Stderr, "error: %v\n", err) //nolint:gosec // G705
			os.Exit(1)
		}
		if updateNoticeDone != nil {
			select {
			case <-updateNoticeDone:
			case <-time.After(time.Second):
			}
		}
		return
	}

	// Set up a context that is cancelled on SIGINT/SIGTERM so that long-running
	// commands (e.g. wfctl mcp, wfctl run) can be interrupted cleanly.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)

	// The invoke step resolves these handlers lazily and only passes argv.
	registry.Register("docs", func(args []string) error { return runDocsContext(ctx, args) })
	dispatchErr := dispatchWithCI(ctx, cliHandler, registry, newCIRunner(), os.Args[1:])
	// Release signal resources before waiting for the update notice or exiting.
	stop()

	if dispatchErr != nil {
		// If the user requested help, exit cleanly without printing the engine error.
		if isHelpRequested(dispatchErr) {
			os.Exit(0)
		}
		if isPromptCancelled(dispatchErr) {
			fmt.Fprintln(os.Stderr, "Cancelled.")
			os.Exit(0)
		}
		// The handler already printed routing errors (unknown/missing command).
		// Only emit the "error:" prefix for actual command execution failures.
		if _, isKnown := commands[cmd]; isKnown {
			rootErr := commandErrorForDisplay(dispatchErr)
			fmt.Fprintf(os.Stderr, "error: %v\n", rootErr) //nolint:gosec // G705
		}
		os.Exit(1)
	}

	// Wait briefly for the update notice after the command completes.
	// A 1-second ceiling ensures we never meaningfully delay the shell prompt.
	if updateNoticeDone != nil {
		select {
		case <-updateNoticeDone:
		case <-time.After(time.Second):
		}
	}
}

// Bind the caller's cancellation to CI without bypassing cmd-ci or changing
// the shared command registry. Each CLI invocation owns its registry.
func dispatchWithCI(ctx context.Context, handler *handlers.CLIWorkflowHandler, registry *module.CLICommandRegistry, runner ciRunner, args []string) error {
	registry.Register("ci", func(argv []string) error { return runner.runCI(ctx, argv) })
	return handler.DispatchContext(ctx, args)
}

func lookupDynamicCLICommand(cmd string) (*CLIRegistryEntry, error) {
	if _, isStatic := commands[cmd]; isStatic {
		return nil, nil
	}
	projectPluginDir := defaultPluginCommandDir()
	projectRegistry, err := BuildCLIRegistry(projectPluginDir)
	if err != nil {
		return nil, fmt.Errorf("load project plugin CLI commands from %s: %w; inspect with 'wfctl plugin list --plugin-dir %s' and remove conflicts with 'wfctl plugin remove --plugin-dir %s <name>'", projectPluginDir, err, projectPluginDir, projectPluginDir)
	}
	if entry := projectRegistry.LookupCLICommand(cmd); entry != nil {
		return entry, nil
	}

	globalPluginDir := defaultGlobalPluginDir()
	if globalPluginDir == projectPluginDir {
		return nil, nil
	}
	globalRegistry, err := BuildCLIRegistry(globalPluginDir)
	if err != nil {
		return nil, fmt.Errorf("load global plugin CLI commands from %s: %w; inspect with 'wfctl plugin list -g' and remove conflicts with 'wfctl plugin remove -g <name>'", globalPluginDir, err)
	}
	return globalRegistry.LookupCLICommand(cmd), nil
}

func defaultPluginCommandDir() string {
	if pluginDir := strings.TrimSpace(os.Getenv("WFCTL_PLUGIN_DIR")); pluginDir != "" {
		return pluginDir
	}
	return defaultDataDir
}
