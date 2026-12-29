package config

// PipelineOutputDef describes a single declared output field of a pipeline.
// When a pipeline declares its outputs, callers (HTTP triggers,
// step.workflow_call, wfctl contract test) can validate or document the
// expected response shape.
type PipelineOutputDef struct {
	Type        string `json:"type" yaml:"type"`
	Description string `json:"description,omitempty" yaml:"description,omitempty"`
}

// PipelineConfig represents a single composable pipeline definition.
type PipelineConfig struct {
	Trigger      PipelineTriggerConfig `json:"trigger" yaml:"trigger"`
	Steps        []PipelineStepConfig  `json:"steps" yaml:"steps"`
	OnError      string                `json:"on_error,omitempty" yaml:"on_error,omitempty"`
	Timeout      string                `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	Compensation []PipelineStepConfig  `json:"compensation,omitempty" yaml:"compensation,omitempty"`
	// Outputs declares the named output fields that this pipeline is expected
	// to produce. This is an optional, backwards-compatible declaration —
	// existing pipelines without an Outputs block continue to work unchanged.
	// When present, it enables:
	//   - wfctl contract test to include response schemas in endpoint contracts
	//   - tools that understand pipeline outputs (for example, step.workflow_call)
	//     to validate or document output_mapping and other response shapes
	Outputs map[string]PipelineOutputDef `json:"outputs,omitempty" yaml:"outputs,omitempty"`
	// StrictTemplates causes the pipeline to return an error when any template
	// expression references a missing map key, instead of silently using the zero
	// value. Useful for catching typos in step field references at runtime.
	// Default is false (missing keys produce a warning log and resolve to zero).
	StrictTemplates bool `json:"strict_templates,omitempty" yaml:"strict_templates,omitempty"`
	// CheckContextOnExhaustion fails the pipeline if its context is canceled
	// or its deadline has expired when it runs out of steps. It defaults to
	// false. An explicit successful Stop still completes the pipeline.
	CheckContextOnExhaustion bool `json:"check_context_on_exhaustion,omitempty" yaml:"check_context_on_exhaustion,omitempty"`
}

// PipelineTriggerConfig defines what starts a pipeline.
type PipelineTriggerConfig struct {
	Type   string         `json:"type" yaml:"type"`
	Config map[string]any `json:"config,omitempty" yaml:"config,omitempty"`
}

// PipelineStepConfig defines a single step in a pipeline.
type PipelineStepConfig struct {
	Name    string         `json:"name" yaml:"name"`
	Type    string         `json:"type" yaml:"type"`
	Config  map[string]any `json:"config,omitempty" yaml:"config,omitempty"`
	OnError string         `json:"on_error,omitempty" yaml:"on_error,omitempty"`
	Timeout string         `json:"timeout,omitempty" yaml:"timeout,omitempty"`
	// SkipIf is an optional Go template expression. When it evaluates to a
	// truthy value (non-empty, not "false", not "0"), the step is skipped and
	// the pipeline continues with the next step. Falsy or absent → execute.
	SkipIf string `json:"skip_if,omitempty" yaml:"skip_if,omitempty"`
	// If is the logical inverse of SkipIf: the step executes only when the
	// template evaluates to truthy. Falsy or absent with no SkipIf → execute.
	// When both SkipIf and If are set, SkipIf takes precedence.
	If string `json:"if,omitempty" yaml:"if,omitempty"`
	// ErrorStatus overrides the HTTP response status code when this step fails.
	// Use 400 for bad requests, 422 for unprocessable entity, etc.
	// When set, the step error is wrapped in a ValidationError so the HTTP
	// handler returns the specified status code instead of 500.
	ErrorStatus int `json:"error_status,omitempty" yaml:"error_status,omitempty"`
}
