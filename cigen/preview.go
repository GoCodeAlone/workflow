// Package cigen provides CI planning, rendering, and validation. Preview-only
// consumers can import cigen/plan to avoid linking writer-specific linter
// dependencies. CI file writers should still call ValidateRenderedFiles.
package cigen

import "github.com/GoCodeAlone/workflow/cigen/plan"

// Keep the existing source-level API and JSON types. The canonical definitions
// live in plan so preview and writer consumers share one implementation.
type (
	Options        = plan.Options
	CIPlan         = plan.CIPlan
	BuildSpec      = plan.BuildSpec
	SecretRef      = plan.SecretRef
	DeployPhase    = plan.DeployPhase
	MigrationsSpec = plan.MigrationsSpec
	SmokeSpec      = plan.SmokeSpec
	TriggerSpec    = plan.TriggerSpec
)

// Analyze derives a CI plan from one or more workflow configs.
func Analyze(configs []string, opts Options) (*CIPlan, error) {
	return plan.Analyze(configs, opts)
}

// RenderCircleCI renders a CircleCI configuration.
func RenderCircleCI(p *CIPlan) (map[string]string, error) {
	return plan.RenderCircleCI(p)
}

// RenderGitHubActions renders a GitHub Actions configuration.
func RenderGitHubActions(p *CIPlan) (map[string]string, error) {
	return plan.RenderGitHubActions(p)
}

// RenderGitLabCI renders a GitLab CI configuration.
func RenderGitLabCI(p *CIPlan) (map[string]string, error) {
	return plan.RenderGitLabCI(p)
}

// RenderJenkins renders a Jenkinsfile.
func RenderJenkins(p *CIPlan) (map[string]string, error) {
	return plan.RenderJenkins(p)
}
