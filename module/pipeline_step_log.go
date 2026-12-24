package module

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/GoCodeAlone/modular"
)

// LogStep logs a template-resolved message at a specified level.
type LogStep struct {
	name    string
	level   slog.Level
	message string
	tmpl    *TemplateEngine
	logger  modular.Logger
}

// NewLogStepFactory returns a StepFactory that creates LogStep instances.
func NewLogStepFactory() StepFactory {
	return func(name string, config map[string]any, app modular.Application) (PipelineStep, error) {
		level, _ := config["level"].(string)
		if level == "" {
			level = "info"
		}

		var logLevel slog.Level
		switch level {
		case "debug":
			logLevel = slog.LevelDebug
		case "info":
			logLevel = slog.LevelInfo
		case "warn":
			logLevel = slog.LevelWarn
		case "error":
			logLevel = slog.LevelError
		default:
			return nil, fmt.Errorf("log step %q: invalid level %q (expected debug, info, warn, or error)", name, level)
		}

		message, _ := config["message"].(string)
		if message == "" {
			return nil, fmt.Errorf("log step %q: 'message' is required", name)
		}

		// Keep the configured application logger intact, including any
		// adapters/decorators that implement filtering or redaction.
		var logger modular.Logger
		if app != nil {
			logger = app.Logger()
		}
		return &LogStep{
			name:    name,
			level:   logLevel,
			message: message,
			tmpl:    NewTemplateEngine(),
			logger:  logger,
		}, nil
	}
}

// Name returns the step name.
func (s *LogStep) Name() string { return s.name }

// Execute resolves the message template and logs it at the configured level.
func (s *LogStep) Execute(ctx context.Context, pc *PipelineContext) (*StepResult, error) {
	resolved, err := s.tmpl.Resolve(s.message, pc)
	if err != nil {
		return nil, fmt.Errorf("log step %q: failed to resolve message: %w", s.name, err)
	}

	// A directly constructed step may not have an application. Honor its
	// pipeline logger before falling back to the legacy process default.
	logger := s.logger
	if logger == nil {
		if pc != nil && pc.Logger != nil {
			logger = pc.Logger
		} else {
			logger = slog.Default()
		}
	}
	if sl, ok := logger.(*slog.Logger); ok {
		sl.Log(ctx, s.level, resolved, "step", s.name)
	} else {
		// Modular.Logger has no context-aware methods. Do not unwrap a
		// decorator or adapter merely to obtain the underlying slog logger.
		switch s.level {
		case slog.LevelDebug:
			logger.Debug(resolved, "step", s.name)
		case slog.LevelInfo:
			logger.Info(resolved, "step", s.name)
		case slog.LevelWarn:
			logger.Warn(resolved, "step", s.name)
		case slog.LevelError:
			logger.Error(resolved, "step", s.name)
		}
	}

	return &StepResult{Output: map[string]any{}}, nil
}
