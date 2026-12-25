package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/GoCodeAlone/workflow"
	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/handlers"
	"github.com/GoCodeAlone/workflow/module"
	allplugins "github.com/GoCodeAlone/workflow/plugins/all"

	// Blank import registers default handler/trigger factories used by wfctl's
	// own embedded CLI engine in main.go (buildRunEngine registers plugins plus
	// uncovered stock event/CLI handlers and trigger directly).
	_ "github.com/GoCodeAlone/workflow/setup"
)

func runRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	logLevel := fs.String("log-level", "info", "Log level (debug, info, warn, error)")
	env := fs.String("env", "", "Environment name (sets WORKFLOW_ENV)")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: wfctl run [options] <config.yaml>\n\nRun a workflow engine from a config file.\n\nOptions:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *env != "" {
		if err := os.Setenv("WORKFLOW_ENV", *env); err != nil {
			return fmt.Errorf("failed to set WORKFLOW_ENV: %w", err)
		}
	}
	if fs.NArg() < 1 {
		fs.Usage()
		return fmt.Errorf("config file path is required")
	}

	cfg, err := config.LoadFromFile(fs.Arg(0))
	if err != nil {
		return fmt.Errorf("failed to load config: %w", err)
	}

	var level slog.Level
	switch *logLevel {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	engine, err := buildRunEngine(cfg, logger)
	if err != nil {
		return fmt.Errorf("failed to build workflow: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := engine.Start(ctx); err != nil {
		return fmt.Errorf("failed to start engine: %w", err)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	fmt.Println("Workflow engine started. Press Ctrl+C to stop.")
	<-sigCh

	fmt.Println("Shutting down...")
	cancel()
	if err := engine.Stop(context.Background()); err != nil {
		return fmt.Errorf("shutdown error: %w", err)
	}

	fmt.Println("Shutdown complete")
	return nil
}

func buildRunEngine(cfg *config.WorkflowConfig, logger *slog.Logger) (*workflow.StdEngine, error) {
	// Built-in plugins own their respective workflow handlers and triggers
	// (including pipeline-steps, which wires and registers its single
	// PipelineWorkflowHandler service). Explicitly add only the uncovered stock
	// event/CLI handlers and CLI trigger so WithAllDefaults() does not append
	// duplicate concrete registrations ahead of plugin-owned instances.
	return workflow.NewEngineBuilder().
		WithLogger(logger).
		WithDynamicComponents().
		WithPlugins(allplugins.DefaultPlugins()...).
		WithHandler(handlers.NewEventWorkflowHandler()).
		WithHandler(handlers.NewCLIWorkflowHandler()).
		WithTrigger(module.NewCLITrigger()).
		BuildFromConfig(cfg)
}
