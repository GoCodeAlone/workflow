package cigen_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/cigen"
	"gopkg.in/yaml.v3"
)

// The released Linux/amd64 wfctl asset is independently pinned, not derived
// from the installer or its response at runtime.
// #nosec G101 -- public release binary digest, not a credential.
const gha367Digest = "ad4d84a3166be89f380428d7557ec8059a858a6c124ecf0cae474fec4ffda093"

// Decode the shared portable plan JSON, not a test-only surrogate or a fake
// renderer. The baseline ignores the new provenance fields.
func gha367DecodePlan(t *testing.T, version string, sha, target json.RawMessage) (*cigen.CIPlan, error) {
	t.Helper()
	raw, err := json.Marshal(richCIPlan())
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	fields["wfctl_version"], err = json.Marshal(version)
	if err != nil {
		t.Fatal(err)
	}
	if sha != nil {
		fields["wfctl_sha256"] = sha
	}
	if target != nil {
		fields["wfctl_target"] = target
	}
	raw, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	var plan cigen.CIPlan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return nil, err
	}
	return &plan, nil
}
func gha367Plan(t *testing.T, version string, sha, target json.RawMessage) *cigen.CIPlan {
	t.Helper()
	plan, err := gha367DecodePlan(t, version, sha, target)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

type gha367Step struct {
	Name            string            `yaml:"name"`
	Uses            string            `yaml:"uses"`
	Run             string            `yaml:"run"`
	Shell           string            `yaml:"shell"`
	If              string            `yaml:"if"`
	ContinueOnError bool              `yaml:"continue-on-error"`
	With            map[string]string `yaml:"with"`
}

type gha367Job struct {
	Steps           []gha367Step `yaml:"steps"`
	If              string       `yaml:"if"`
	Needs           string       `yaml:"needs"`
	RunsOn          string       `yaml:"runs-on"`
	ContinueOnError bool         `yaml:"continue-on-error"`
}

func gha367Jobs(t *testing.T, plan *cigen.CIPlan) map[string]gha367Job {
	t.Helper()
	files, err := cigen.RenderGitHubActions(plan)
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one real GHA workflow: files=%d err=%v", len(files), err)
	}
	content, ok := files[".github/workflows/myapp.yml"]
	if !ok {
		t.Fatal("expected generated myapp workflow")
	}
	var doc struct {
		Jobs map[string]gha367Job `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		t.Fatal(err)
	}
	jobs := doc.Jobs
	if len(jobs) != 4 {
		t.Fatalf("unexpected jobs: %d", len(jobs))
	}
	for _, name := range []string{"plan", "apply-prereq", "apply-deploy", "smoke"} {
		if len(jobs[name].Steps) == 0 {
			t.Fatalf("missing real job %q", name)
		}
	}
	return jobs
}

func gha367Installer(t *testing.T, steps []gha367Step) int {
	t.Helper()
	index := -1
	for i, step := range steps {
		if strings.HasPrefix(strings.ToLower(step.Uses), "gocodealone/setup-wfctl@") {
			if index != -1 {
				t.Fatal("multiple installer actions")
			}
			index = i
		}
	}
	return index
}

const gha367ApplyCondition = "(github.event_name == 'push' && github.ref == 'refs/heads/main') || github.event_name == 'workflow_dispatch'"

func gha367ProvenanceError(err error) bool {
	if err == nil {
		return false
	}
	detail := strings.ToLower(err.Error())
	return strings.Contains(detail, "wfctl_sha256") || strings.Contains(detail, "wfctl_target") || strings.Contains(detail, "provenance") || strings.Contains(detail, "installer")
}

func TestGHA367ExplicitWfctlProvenance(t *testing.T) {
	sha := json.RawMessage(`"` + gha367Digest + `"`)
	target := json.RawMessage(`{"os":"linux","arch":"amd64"}`)
	jobs := gha367Jobs(t, gha367Plan(t, "v0.96.2", sha, target))
	for _, name := range []string{"plan", "apply-prereq", "apply-deploy"} {
		t.Run(name, func(t *testing.T) {
			job := jobs[name]
			condition, needs := gha367ApplyCondition, ""
			if name == "plan" {
				condition = "github.event_name == 'pull_request'"
			}
			if name == "apply-deploy" {
				needs = "apply-prereq"
			}
			if job.If != condition || job.Needs != needs || job.RunsOn != "ubuntu-latest" || job.ContinueOnError {
				t.Errorf("explicit installer changed job authority/dependencies: %+v", job)
			}
			steps := job.Steps
			i := gha367Installer(t, steps)
			if i != 2 {
				t.Fatal("only checkout and target guard may precede installer; no preinstalled wfctl or go install @latest")
			}
			checkout := steps[0]
			if checkout.Uses != "actions/checkout@df4cb1c069e1874edd31b4311f1884172cec0e10" || checkout.Run != "" || checkout.If != "" || checkout.ContinueOnError {
				t.Error("unexpected pre-install checkout step")
			}
			// The explicit target must be checked on the actual runner; a
			// conditional installer skip is not a substitute for refusal.
			guard := steps[i-1]
			if guard.Shell != "bash" || guard.Uses != "" || guard.If != "" || guard.ContinueOnError ||
				strings.TrimSpace(guard.Run) != `test "$RUNNER_OS" = Linux && test "$RUNNER_ARCH" = X64` {
				t.Error("explicit Linux/amd64 target guard must fail closed before install")
			}
			step := steps[i]
			if step.Uses != "GoCodeAlone/setup-wfctl@2e0915cc52dc050bd004dd2116ee151f5c243de7" ||
				step.Run != "" || step.If != "" || step.ContinueOnError {
				t.Errorf("expected unconditional immutable setup-wfctl v1.3.0, got %q", step.Uses)
			}
			want := map[string]string{
				"version":         "v0.96.2",
				"expected-sha256": gha367Digest,
				"use-cache":       "false",
				"install-dir":     "${{ runner.temp }}/wfctl-${{ github.run_id }}-${{ github.run_attempt }}-${{ github.job }}",
			}
			for key, value := range want {
				if step.With[key] != value {
					t.Errorf("installer input %s=%q, want %q", key, step.With[key], value)
				}
			}
			for key, value := range step.With {
				if _, ok := want[key]; ok {
					continue
				}
				// These two optional security-preserving inputs do not relax the
				// independent binary digest or authorize another installation path.
				if (key == "skip-update" && value == "true") || (key == "token" && value == "") {
					continue
				}
				t.Errorf("unexpected installer input %s=%q", key, value)
			}
			after := steps[i+1:]
			var commands []string
			var names []string
			for _, next := range after {
				if next.If != "" || next.ContinueOnError || next.Shell != "" || strings.Contains(next.Run, "go install") || strings.Contains(next.Run, "@latest") {
					t.Errorf("unexpected post-install skip or installer: %+v", next)
				}
				names = append(names, next.Name)
				commands = append(commands, strings.TrimSpace(next.Run))
				if next.Name == "Post plan comment" {
					if next.Uses != "actions/github-script@3a2844b7e9c422d3c10d287c895573f7108da1b3" || !strings.Contains(next.With["script"], "github.rest.issues.createComment") {
						t.Error("missing original plan comment action")
					}
				} else if next.Uses != "" {
					t.Errorf("unexpected alternate action: %q", next.Uses)
				}
			}
			if name == "plan" {
				if !reflect.DeepEqual(names, []string{"Install plugins (prereq)", "Install plugins (deploy)", "Plan prereq", "Plan deploy", "Post plan comment"}) ||
					!reflect.DeepEqual(commands, []string{"wfctl plugin install --config 'deploy.prereq.yaml'", "wfctl plugin install --config 'deploy.yaml'", "wfctl infra plan --config 'deploy.prereq.yaml' --format markdown >> plan.md", "wfctl infra plan --config 'deploy.yaml' --format markdown >> plan.md", ""}) {
					t.Errorf("missing/changed actual plan commands: %v %v", names, commands)
				}
			} else {
				config := "deploy.prereq.yaml"
				wantNames := []string{"Install plugins", "Plan guard", "Apply prereq"}
				if name == "apply-deploy" {
					config = "deploy.yaml"
					wantNames = []string{"Install plugins", "Plan guard", "Run migrations", "Apply deploy"}
				}
				if !reflect.DeepEqual(names, wantNames) {
					t.Errorf("missing/changed apply step order: %v", names)
					return
				}
				if commands[0] != "wfctl plugin install --config '"+config+"'" || !strings.HasPrefix(commands[1], "wfctl infra plan --config '"+config+"' | tee plan-guard.txt") || !strings.Contains(commands[1], "exit 1") || commands[len(commands)-1] != "wfctl infra apply --config '"+config+"' --auto-approve" {
					t.Errorf("missing/changed actual apply commands: %v", commands)
				}
				if name == "apply-deploy" && commands[2] != "wfctl migrations up --config 'deploy.yaml' --format json" {
					t.Errorf("missing original migration command: %q", commands[2])
				}
			}
		})
	}
	smoke := jobs["smoke"]
	if smoke.If != "github.event_name == 'push' && github.ref == 'refs/heads/main'" || smoke.Needs != "apply-deploy" || smoke.RunsOn != "ubuntu-latest" || smoke.ContinueOnError ||
		len(smoke.Steps) != 1 || smoke.Steps[0].If != "" || smoke.Steps[0].ContinueOnError || smoke.Steps[0].Uses != "" || strings.TrimSpace(smoke.Steps[0].Run) != "curl --fail --max-time 30 'https://myapp.example.com/healthz'" {
		t.Errorf("unrelated smoke job changed: %+v", smoke)
	}
}

func TestGHA367RejectIncompleteOrInvalidProvenance(t *testing.T) {
	sha := json.RawMessage(`"` + gha367Digest + `"`)
	target := json.RawMessage(`{"os":"linux","arch":"amd64"}`)
	for _, tc := range []struct {
		name, version string
		sha, target   json.RawMessage
	}{
		{"digest_only", "v0.96.2", sha, nil},
		{"target_only", "v0.96.2", nil, target},
		{"mutable_latest", "latest", sha, target},
		{"empty_version", "", sha, target},
		{"malformed_digest", "v0.96.2", json.RawMessage(`"not-a-digest"`), target},
		{"uppercase_digest", "v0.96.2", json.RawMessage(`"` + strings.ToUpper(gha367Digest) + `"`), target},
		{"incomplete_target", "v0.96.2", sha, json.RawMessage(`{"os":"linux"}`)},
		{"unsupported_target", "v0.96.2", sha, json.RawMessage(`{"os":"windows","arch":"amd64"}`)},
		{"null_digest", "v0.96.2", json.RawMessage(`null`), target},
		{"empty_digest", "v0.96.2", json.RawMessage(`""`), target},
		{"null_target", "v0.96.2", sha, json.RawMessage(`null`)},
		{"empty_target", "v0.96.2", sha, json.RawMessage(`{}`)},
		{"missing_target_os", "v0.96.2", sha, json.RawMessage(`{"arch":"amd64"}`)},
		{"unqualified_arm64", "v0.96.2", sha, json.RawMessage(`{"os":"linux","arch":"arm64"}`)},
		{"both_explicit_null", "v0.96.2", json.RawMessage(`null`), json.RawMessage(`null`)},
		{"both_explicit_empty", "v0.96.2", json.RawMessage(`""`), json.RawMessage(`{}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := gha367DecodePlan(t, tc.version, tc.sha, tc.target)
			if err != nil {
				// A future strict JSON decoder may refuse before rendering.
				if !gha367ProvenanceError(err) {
					t.Errorf("unrelated decoder failure: %v", err)
				}
				return
			}
			files, err := cigen.RenderGitHubActions(plan)
			if !gha367ProvenanceError(err) || len(files) != 0 {
				t.Errorf("explicit invalid installer provenance must refuse before output: files=%d err=%v", len(files), err)
			}
		})
	}
}

func TestGHA367LegacyVersionOnlyCompatibility(t *testing.T) {
	const applyCondition = "(github.event_name == 'push' && github.ref == 'refs/heads/main') || github.event_name == 'workflow_dispatch'"
	wants := map[string]struct {
		condition, needs string
		names            []string
	}{
		"plan":         {"github.event_name == 'pull_request'", "", []string{"", "Install wfctl", "Install plugins (prereq)", "Install plugins (deploy)", "Plan prereq", "Plan deploy", "Post plan comment"}},
		"apply-prereq": {applyCondition, "", []string{"", "Install wfctl", "Install plugins", "Plan guard", "Apply prereq"}},
		"apply-deploy": {applyCondition, "apply-prereq", []string{"", "Install wfctl", "Install plugins", "Plan guard", "Run migrations", "Apply deploy"}},
		"smoke":        {"github.event_name == 'push' && github.ref == 'refs/heads/main'", "apply-deploy", []string{"Smoke test"}},
	}
	for _, runner := range []string{"ubuntu-latest", "macos-latest", "windows-latest"} {
		for _, version := range []string{"latest", "v0.66.0"} {
			t.Run(runner+"/"+version, func(t *testing.T) {
				plan := gha367Plan(t, version, nil, nil)
				plan.Runner = runner
				jobs := gha367Jobs(t, plan)
				for name, want := range wants {
					job := jobs[name]
					if job.If != want.condition || job.Needs != want.needs || job.RunsOn != runner || job.ContinueOnError {
						t.Errorf("legacy %s job condition/runner/dependency changed: %+v", name, job)
					}
					var names []string
					for _, step := range job.Steps {
						names = append(names, step.Name)
						if step.If != "" || step.Shell != "" || step.ContinueOnError || strings.Contains(step.Run, "RUNNER_OS") || strings.Contains(step.Run, "RUNNER_ARCH") || strings.Contains(step.Run, "go install") {
							t.Errorf("legacy %s gained a guard, skip or alternate installer: %+v", name, step)
						}
					}
					if !reflect.DeepEqual(names, want.names) {
						t.Errorf("legacy %s step order changed: %v", name, names)
					}
					i := gha367Installer(t, job.Steps)
					if name == "smoke" {
						if i != -1 {
							t.Error("legacy smoke gained installer")
						}
						continue
					}
					if i != 1 {
						t.Errorf("legacy %s installer position changed: %d", name, i)
						continue
					}
					step := job.Steps[i]
					if step.Uses != "GoCodeAlone/setup-wfctl@4a3e8d3ec34557eabe95a04e964f50e1d9d06ac1" || len(step.With) != 1 || step.With["version"] != version || step.Run != "" {
						t.Errorf("legacy %s installer changed: %+v", name, step)
					}
				}
			})
		}
	}
}
