package module

import "github.com/GoCodeAlone/workflow/interfaces"

// PipelineContext carries data through a pipeline execution.
// Aliased from interfaces.PipelineContext for backwards compatibility.
type PipelineContext = interfaces.PipelineContext

// StepResult is the output of a single pipeline step execution.
// Aliased from interfaces.StepResult for backwards compatibility.
type StepResult = interfaces.StepResult

// NewPipelineContext creates a PipelineContext initialized with trigger data.
// Delegates to interfaces.NewPipelineContext.
var NewPipelineContext = interfaces.NewPipelineContext

// inheritChildTemplatePolicy preserves the parent's effective template
// policy and logger identity without changing the caller-owned child
// data copies. Nil logger remains nil so existing fallback semantics
// stay with the template/log step, never this boundary.
func inheritChildTemplatePolicy(parent, child *PipelineContext) *PipelineContext {
	if parent != nil {
		child.StrictTemplates = parent.StrictTemplates
		child.Logger = parent.Logger
	}
	return child
}
