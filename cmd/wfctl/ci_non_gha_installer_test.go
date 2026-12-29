package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/cigen"
	"gopkg.in/yaml.v3"
)

// These fixtures render inert generated CI into owned temporary directories.
// They never run a rendered command or install/resolve an actual binary.
type nonGHAInstallerCase struct {
	platform, path string
	render         func(*cigen.CIPlan) (map[string]string, error)
}

var nonGHAInstallerCases = []nonGHAInstallerCase{
	{"gitlab_ci", ".gitlab-ci.yml", cigen.RenderGitLabCI},
	{"circleci", ".circleci/config.yml", cigen.RenderCircleCI},
	{"jenkins", "Jenkinsfile", cigen.RenderJenkins},
}

func nonGHAInstallerPlan(version string) *cigen.CIPlan {
	return &cigen.CIPlan{
		Project: "synthetic", WfctlVersion: version, DefaultBranch: "main", Runner: "ubuntu-latest",
		PluginInstall: true, PlanGuard: true,
		Secrets: []cigen.SecretRef{},
		Phases: []cigen.DeployPhase{
			{Name: "prereq", ConfigPath: "infra/prereq.yaml", Scoped: true},
			{Name: "app", ConfigPath: "infra/app.yaml", Scoped: true},
		},
		Migrations: &cigen.MigrationsSpec{DBEnv: "DATABASE_URL", Source: "migrations", Env: "test"},
		Smoke:      &cigen.SmokeSpec{URL: "https://example.invalid/healthz", Path: "/healthz"},
		Triggers:   cigen.TriggerSpec{PR: true, PushMain: true, Dispatch: true}, Warnings: []string{},
	}
}

func writeNonGHAInstallerPlan(t *testing.T, root string, p *cigen.CIPlan, explicitProvenance bool) string {
	t.Helper()
	raw, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if explicitProvenance {
		// Supply the GitHub Actions installer fields by their wire names so
		// the fixture exercises the CLI's JSON import contract.
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			t.Fatal(err)
		}
		fields["wfctl_sha256"] = json.RawMessage(`"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"`)
		fields["wfctl_target"] = json.RawMessage(`{"os":"linux","arch":"amd64"}`)
		raw, err = json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(root, "plan.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func nonGHAInstallerFiles(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return files
}

func renderNonGHAImportedLegacy(t *testing.T, tc nonGHAInstallerCase, p *cigen.CIPlan) string {
	t.Helper()
	root := t.TempDir()
	input := writeNonGHAInstallerPlan(t, root, p, false)
	out := filepath.Join(root, "generated")
	if err := runCIGenerate([]string{"--platform", tc.platform, "--from-plan", input, "--output", out}); err != nil {
		t.Fatalf("complete legacy plan did not generate: %v", err)
	}
	if got := nonGHAInstallerFiles(t, out); !slices.Equal(got, []string{tc.path}) {
		t.Fatalf("legacy generated paths %v", got)
	}
	bytesOnDisk, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(tc.path)))
	if err != nil {
		t.Fatal(err)
	}
	direct, err := tc.render(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(direct) != 1 || direct[tc.path] != string(bytesOnDisk) {
		t.Fatal("direct Go render and actual CLI import output differ")
	}
	return string(bytesOnDisk)
}

// These source installers cannot verify a binary digest or select a binary
// target. The CLI must refuse the request before generating any files.
func TestCIGenerateNonGHAUnsupportedProvenanceRefuses(t *testing.T) {
	for _, tc := range nonGHAInstallerCases {
		t.Run(tc.platform, func(t *testing.T) {
			p := nonGHAInstallerPlan("v0.96.2")
			legacy := renderNonGHAImportedLegacy(t, tc, p)
			root := t.TempDir()
			input := writeNonGHAInstallerPlan(t, root, p, true)
			out := filepath.Join(root, "generated")
			err := runCIGenerate([]string{"--platform", tc.platform, "--from-plan", input, "--output", out})
			paths := nonGHAInstallerFiles(t, out)
			if err == nil {
				if slices.Equal(paths, []string{tc.path}) {
					actual, readErr := os.ReadFile(filepath.Join(out, filepath.FromSlash(tc.path)))
					if readErr != nil {
						t.Fatal(readErr)
					}
					if bytes.Equal(actual, []byte(legacy)) {
						t.Fatalf("%s silently discarded explicit wfctl provenance and emitted byte-identical unverified legacy CI", tc.platform)
					}
				}
				t.Fatalf("%s accepted unsupported provenance without a reviewed verified installer (generated %d files)", tc.platform, len(paths))
			}
			if len(paths) != 0 {
				t.Fatalf("provenance refusal emitted %d files", len(paths))
			}
			detail := strings.ToLower(err.Error())
			if !strings.Contains(detail, "wfctl_sha256") && !strings.Contains(detail, "wfctl_target") && !strings.Contains(detail, "provenance") && !strings.Contains(detail, "installer") {
				t.Fatal("refusal did not identify the unsupported provenance request")
			}
		})
	}
}

type legacyGitLabInstallerJob struct {
	Script []string `yaml:"script"`
}
type legacyGitLabInstallerYAML struct {
	Stages       []string                 `yaml:"stages"`
	Variables    map[string]string        `yaml:"variables"`
	BeforeScript []string                 `yaml:"before_script"`
	PlanPrereq   legacyGitLabInstallerJob `yaml:"plan-prereq"`
	PlanApp      legacyGitLabInstallerJob `yaml:"plan-app"`
	ApplyPrereq  legacyGitLabInstallerJob `yaml:"apply-prereq"`
	ApplyApp     legacyGitLabInstallerJob `yaml:"apply-app"`
	Smoke        legacyGitLabInstallerJob `yaml:"smoke"`
}

func requireNonGHAInstallerOrder(t *testing.T, commands []string, wants ...string) {
	t.Helper()
	pos := 0
	for _, want := range wants {
		found := false
		for pos < len(commands) {
			command := commands[pos]
			pos++
			if strings.Contains(command, want) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("missing ordered legacy command %q", want)
		}
	}
}

func requireGitLabInstallerLegacy(t *testing.T, content, version string) {
	t.Helper()
	var doc legacyGitLabInstallerYAML
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Variables["WFCTL_VERSION"] != version || !slices.Equal(doc.Stages, []string{"plan", "apply", "smoke"}) {
		t.Fatal("GitLab version/stage structure changed")
	}
	wantSetup := []string{`go install "github.com/GoCodeAlone/workflow/cmd/wfctl@${WFCTL_VERSION}"`, `export PATH="$(go env GOPATH)/bin:$PATH"`, "wfctl plugin install --config 'infra/prereq.yaml'", "wfctl plugin install --config 'infra/app.yaml'"}
	if !slices.Equal(doc.BeforeScript, wantSetup) {
		t.Fatal("GitLab global inherited setup order changed")
	}
	requireNonGHAInstallerOrder(t, doc.PlanPrereq.Script, "wfctl infra plan --config 'infra/prereq.yaml'")
	requireNonGHAInstallerOrder(t, doc.PlanApp.Script, "wfctl infra plan --config 'infra/app.yaml'")
	requireNonGHAInstallerOrder(t, doc.ApplyPrereq.Script, "wfctl infra plan --config 'infra/prereq.yaml'", "wfctl infra apply --config 'infra/prereq.yaml'")
	requireNonGHAInstallerOrder(t, doc.ApplyApp.Script, "wfctl infra plan --config 'infra/app.yaml'", "wfctl migrations up", "wfctl infra apply --config 'infra/app.yaml'")
	if strings.Contains(strings.Join(doc.ApplyPrereq.Script, "\n"), "wfctl migrations up") {
		t.Fatal("GitLab moved migrations to nonfinal phase")
	}
	if !slices.Equal(doc.Smoke.Script, []string{"curl --fail --max-time 30 'https://example.invalid/healthz'"}) {
		t.Fatal("GitLab smoke script changed")
	}
}

type legacyCircleInstallerJob struct {
	Docker []struct {
		Image string `yaml:"image"`
	} `yaml:"docker"`
	Steps []yaml.Node `yaml:"steps"`
}

func legacyCircleInstallerCommands(t *testing.T, job legacyCircleInstallerJob) []string {
	t.Helper()
	var out []string
	for _, step := range job.Steps {
		if step.Kind == yaml.ScalarNode && step.Value == "checkout" {
			out = append(out, step.Value)
			continue
		}
		if step.Kind != yaml.MappingNode || len(step.Content) != 2 || step.Content[0].Value != "run" {
			t.Fatal("unexpected CircleCI setup/command node")
		}
		v := step.Content[1]
		switch v.Kind {
		case yaml.ScalarNode:
			out = append(out, v.Value)
		case yaml.MappingNode:
			var run struct {
				Command string `yaml:"command"`
			}
			if err := v.Decode(&run); err != nil || run.Command == "" {
				t.Fatal("invalid CircleCI run command block")
			}
			out = append(out, run.Command)
		default:
			t.Fatal("unexpected CircleCI run node")
		}
	}
	return out
}

func requireCircleInstallerLegacy(t *testing.T, content, version string) {
	t.Helper()
	var doc struct {
		Jobs map[string]legacyCircleInstallerJob `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Jobs) != 5 {
		t.Fatal("CircleCI legacy job count changed")
	}
	install := "go install github.com/GoCodeAlone/workflow/cmd/wfctl@" + version
	for _, phase := range []string{"prereq", "app"} {
		config := "'infra/" + phase + ".yaml'"
		for _, kind := range []string{"plan", "apply"} {
			job, ok := doc.Jobs[kind+"-"+phase]
			if !ok || len(job.Docker) != 1 || job.Docker[0].Image != "cimg/go:1.27.2" {
				t.Fatal("CircleCI legacy image/job changed")
			}
			commands := legacyCircleInstallerCommands(t, job)
			if len(commands) < 4 || !slices.Equal(commands[:3], []string{"checkout", install, "wfctl plugin install --config " + config}) {
				t.Fatal("CircleCI checkout/install/plugin ordering changed")
			}
			if kind == "plan" {
				requireNonGHAInstallerOrder(t, commands[3:], "wfctl infra plan --config "+config)
				continue
			}
			if phase == "app" {
				requireNonGHAInstallerOrder(t, commands[3:], "wfctl infra plan --config "+config, "wfctl migrations up", "wfctl infra apply --config "+config)
			} else {
				requireNonGHAInstallerOrder(t, commands[3:], "wfctl infra plan --config "+config, "wfctl infra apply --config "+config)
				if strings.Contains(strings.Join(commands, "\n"), "wfctl migrations up") {
					t.Fatal("CircleCI moved migrations to nonfinal phase")
				}
			}
		}
	}
	smoke := doc.Jobs["smoke"]
	if len(smoke.Docker) != 1 || smoke.Docker[0].Image != "cimg/base:current" || !slices.Equal(legacyCircleInstallerCommands(t, smoke), []string{"curl --fail --max-time 30 'https://example.invalid/healthz'"}) {
		t.Fatal("CircleCI smoke unexpectedly gained setup")
	}
}

func requireJenkinsInstallerLegacy(t *testing.T, content, version string) {
	t.Helper()
	if !strings.Contains(content, `GOBIN = "${WORKSPACE}/bin"`) || !strings.Contains(content, `PATH = "${WORKSPACE}/bin:${PATH}"`) || !strings.Contains(content, `WFCTL_VERSION = "`+version+`"`) {
		t.Fatal("Jenkins legacy environment changed")
	}
	// Jenkins is Groovy, not YAML. Inspect actual generated stage blocks and
	// command order; this is not a Groovy compiler or a pipeline execution.
	parts := strings.Split(content, "    stage('")
	if len(parts) != 6 {
		t.Fatal("Jenkins legacy stage count changed")
	}
	names := []string{"Plan prereq", "Plan app", "Apply prereq", "Apply app", "Smoke"}
	install := `sh 'go install github.com/GoCodeAlone/workflow/cmd/wfctl@${WFCTL_VERSION}'`
	for i, name := range names {
		block := parts[i+1]
		if !strings.HasPrefix(block, name+"') {") {
			t.Fatal("Jenkins stage order changed")
		}
		if name == "Smoke" {
			if strings.Contains(block, "go install") || strings.Contains(block, "wfctl ") || !strings.Contains(block, "curl --fail --max-time 30 'https://example.invalid/healthz'") {
				t.Fatal("Jenkins smoke unexpectedly gained setup")
			}
			continue
		}
		phase := strings.Fields(name)[1]
		config := "'infra/" + phase + ".yaml'"
		commands := strings.Split(block, "\n")
		requireNonGHAInstallerOrder(t, commands, install, "wfctl plugin install --config "+config)
		if strings.HasPrefix(name, "Plan") {
			requireNonGHAInstallerOrder(t, commands, install, "wfctl plugin install --config "+config, "wfctl infra plan --config "+config)
			continue
		}
		if phase == "app" {
			requireNonGHAInstallerOrder(t, commands, install, "wfctl plugin install --config "+config, "wfctl infra plan --config "+config, "wfctl migrations up", "wfctl infra apply --config "+config)
		} else {
			requireNonGHAInstallerOrder(t, commands, install, "wfctl plugin install --config "+config, "wfctl infra plan --config "+config, "wfctl infra apply --config "+config)
			if strings.Contains(block, "wfctl migrations up") {
				t.Fatal("Jenkins moved migrations to nonfinal phase")
			}
		}
	}
}

// Positive legacy behavior must remain exact for both empty/latest and an
// existing source version; pinned binary provenance is a separate contract.
func TestCIGenerateNonGHALegacyInstallerCompatibility(t *testing.T) {
	for _, tc := range nonGHAInstallerCases {
		for _, inputVersion := range []string{"", "latest", "v0.96.2"} {
			t.Run(tc.platform+"/"+inputVersion, func(t *testing.T) {
				content := renderNonGHAImportedLegacy(t, tc, nonGHAInstallerPlan(inputVersion))
				expected := inputVersion
				if expected == "" {
					expected = "latest"
				}
				switch tc.platform {
				case "gitlab_ci":
					requireGitLabInstallerLegacy(t, content, expected)
				case "circleci":
					requireCircleInstallerLegacy(t, content, expected)
				case "jenkins":
					requireJenkinsInstallerLegacy(t, content, expected)
				}
			})
		}
	}
}

func TestCIGenerateNonGHAProvenanceOutputIsolation(t *testing.T) {
	// CIPlan marshals an empty version as "". Use literal JSON so that the
	// legacy control genuinely omits wfctl_version and both provenance keys.
	const plan = `{
		"project":"synthetic", "default_branch":"main", "runner":"ubuntu-latest",
		"plugin_install":true, "plan_guard":true, "secrets":[], "warnings":[],
		"phases":[{"name":"prereq","config_path":"infra/prereq.yaml","scoped":true},
		          {"name":"app","config_path":"infra/app.yaml","scoped":true}],
		"migrations":{"db_env":"DATABASE_URL","source":"migrations","env":"test"},
		"smoke":{"url":"https://example.invalid/healthz","path":"/healthz"},
		"triggers":{"pr":true,"push_main":true,"dispatch":true}
	}`
	const digest = `"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"`
	const target = `{"os":"linux","arch":"amd64"}`
	const digestField = `"wfctl_sha256":` + digest
	const targetField = `"wfctl_target":` + target
	for _, tc := range nonGHAInstallerCases {
		t.Run(tc.platform, func(t *testing.T) {
			latest := renderNonGHAImportedLegacy(t, tc, nonGHAInstallerPlan("latest"))
			for _, input := range []struct{ name, fields, wantDigest, wantTarget string }{
				{"omitted", "", "", ""},
				{"sha256", digestField, digest, ""},
				{"target", targetField, "", target},
				{"sha256-null", `"wfctl_sha256":null`, "null", ""},
				{"target-null", `"wfctl_target":null`, "", "null"},
				{"both", digestField + "," + targetField, digest, target},
			} {
				raw := plan
				if input.fields != "" {
					raw = "{" + input.fields + "," + plan[1:]
				}
				// RawMessage retains explicit null. Only omitted fields stay nil.
				var decoded cigen.CIPlan
				if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
					t.Fatal(err)
				}
				if (decoded.WfctlSHA256 == nil) != (input.wantDigest == "") ||
					(decoded.WfctlTarget == nil) != (input.wantTarget == "") ||
					string(decoded.WfctlSHA256) != input.wantDigest || string(decoded.WfctlTarget) != input.wantTarget {
					t.Fatalf("%s: CIPlan did not preserve installer fields", input.name)
				}
				for _, mode := range []string{"default", "diff", "write"} {
					t.Run(input.name+"/"+mode, func(t *testing.T) {
						checkNonGHAInstallerOutput(t, tc, raw, mode, input.fields != "", latest)
					})
				}
			}
		})
	}
}

func checkNonGHAInstallerOutput(t *testing.T, tc nonGHAInstallerCase, raw, mode string, refuse bool, latest string) {
	t.Helper()
	root := t.TempDir()
	input := filepath.Join(root, "plan.json")
	if err := os.WriteFile(input, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(root, "generated")
	dest := filepath.Join(out, filepath.FromSlash(tc.path))
	args := []string{"--platform", tc.platform, "--from-plan", input, "--output", out}
	if mode != "default" {
		args = append(args, "--"+mode)
	}
	const sentinel = "existing CI must survive refusal\n"
	var before os.FileInfo
	if mode == "write" {
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dest, []byte(sentinel), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(dest)
		if err != nil {
			t.Fatal(err)
		}
		before = info
	}
	// captureStdout redirects the process stream. Keep these cases serial.
	stdout, err := captureStdout(t, func() error { return runCIGenerate(args) })
	if refuse {
		if err == nil || !strings.Contains(err.Error(), tc.platform+" does not support wfctl installer provenance") {
			t.Errorf("expected platform-specific provenance refusal, got %v", err)
		}
		if stdout != "" {
			t.Errorf("refusal printed %d bytes to stdout", len(stdout))
		}
	} else if err != nil {
		t.Fatalf("omitted version should default to latest: %v", err)
	} else if mode == "diff" && (latest == "" || !strings.Contains(stdout, "+ "+strings.ReplaceAll(latest, "\n", "\n+ "))) {
		t.Error("omitted version did not print the latest installer diff")
	}

	if mode == "diff" || (refuse && mode == "default") {
		if _, statErr := os.Lstat(out); !errors.Is(statErr, fs.ErrNotExist) {
			t.Fatalf("expected no output directory, stat error: %v", statErr)
		}
		return
	}
	// Include directories so even an extra empty output tree is observable.
	if err := filepath.WalkDir(out, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == dest && d.Type().IsRegular() {
			return nil
		}
		if d.IsDir() && (path == out || path == filepath.Dir(dest)) {
			return nil
		}
		t.Fatalf("unexpected output entry: %s", path)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !refuse {
		if latest == "" || string(got) != latest {
			t.Fatal("omitted version did not write the latest installer")
		}
		return
	}
	after, err := os.Lstat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != sentinel || !os.SameFile(before, after) || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
		t.Fatal("refused --write changed the existing output")
	}
}
