package cigen

import (
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// CIPlan is data, not provider-specific executable configuration. Every
// renderer uses a common preflight because callers can bypass Analyze by
// supplying --from-plan JSON or calling the public rendering API directly.
// Use literal grammars that are safe in YAML, Groovy, shell and CI expression
// contexts; reject rather than attempting to repair ambiguous executable text.
var (
	displayNamePattern     = regexp.MustCompile(`^[\pL\pN_.][\pL\pN_. -]*$`)
	phaseNamePattern       = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	configPathPattern      = regexp.MustCompile(`^[\pL\pN_./@+ -]+$`)
	branchPattern          = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./-]*$`)
	versionPattern         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.+/~-]*$`)
	envPattern             = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
	secretNamePattern      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	runnerLabelListPattern = regexp.MustCompile(`^\[[A-Za-z0-9_][A-Za-z0-9_.-]*(, *[A-Za-z0-9_][A-Za-z0-9_.-]*)*\]$`)
	smokeURLPattern        = regexp.MustCompile(`^[A-Za-z0-9._~:/?&=+%#@,;!()*\[\]-]+$`)
)

func validateRenderPlan(p *CIPlan) error {
	invalid := func(field string) error { return fmt.Errorf("invalid CI plan field %s: expected literal data", field) }
	optional := func(value string, re *regexp.Regexp) bool { return value == "" || re.MatchString(value) }
	if !optional(p.Project, displayNamePattern) || strings.TrimSpace(p.Project) != p.Project {
		return invalid("project")
	}
	if !optional(p.DefaultBranch, branchPattern) || strings.Contains(p.DefaultBranch, "..") {
		return invalid("default_branch")
	}
	if !optional(p.WfctlVersion, versionPattern) {
		return invalid("wfctl_version")
	}
	if strings.TrimSpace(p.Runner) != p.Runner || (!optional(p.Runner, displayNamePattern) && !runnerLabelListPattern.MatchString(p.Runner)) {
		return invalid("runner")
	}
	if len(p.Phases) == 0 {
		return invalid("phases")
	}
	seen := map[string]bool{}
	for i, phase := range p.Phases {
		field := fmt.Sprintf("phases[%d]", i)
		if !phaseNamePattern.MatchString(phase.Name) || seen[phase.Name] {
			return invalid(field + ".name")
		}
		seen[phase.Name] = true
		clean := path.Clean(phase.ConfigPath)
		if !configPathPattern.MatchString(phase.ConfigPath) || strings.TrimSpace(phase.ConfigPath) != phase.ConfigPath || path.IsAbs(phase.ConfigPath) || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
			return invalid(field + ".config_path")
		}
		for _, part := range strings.Split(phase.ConfigPath, "/") {
			if part == ".." {
				return invalid(field + ".config_path")
			}
		}
		for _, secret := range phase.Secrets {
			if !secretNamePattern.MatchString(secret.Name) {
				return invalid(field + ".secrets")
			}
		}
	}
	for _, secret := range p.Secrets {
		if !secretNamePattern.MatchString(secret.Name) {
			return invalid("secrets")
		}
	}
	if p.Migrations != nil && !optional(p.Migrations.Env, envPattern) {
		return invalid("migrations.env")
	}
	if p.Smoke != nil {
		// Reject raw quote/interpolation and control characters before parsing.
		// Percent-encoded URL data remains supported and is never decoded into
		// a shell command by the generator.
		u, err := url.Parse(p.Smoke.URL)
		if !smokeURLPattern.MatchString(p.Smoke.URL) || err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
			return invalid("smoke.url")
		}
	}
	return nil
}

// renderLiteralYAMLScalar is called only after literal plan validation.
// Preserve the existing human-readable spelling unless YAML would infer a
// non-string scalar (e.g. a branch named "123" or runner named "true").
func renderLiteralYAMLScalar(value string) string {
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(value), &node); err == nil && len(node.Content) == 1 &&
		node.Content[0].Kind == yaml.ScalarNode && node.Content[0].Tag == "!!str" && node.Content[0].Value == value {
		return value
	}
	return "'" + value + "'"
}

func renderLiteralRunner(value string) string {
	if !runnerLabelListPattern.MatchString(value) {
		return renderLiteralYAMLScalar(value)
	}
	labels := strings.Split(strings.TrimSuffix(strings.TrimPrefix(value, "["), "]"), ",")
	for i, label := range labels {
		labels[i] = renderLiteralYAMLScalar(strings.TrimSpace(label))
	}
	return "[" + strings.Join(labels, ", ") + "]"
}
