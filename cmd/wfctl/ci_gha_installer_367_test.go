package main

import (
	"encoding/json"
	"errors"
	"gopkg.in/yaml.v3"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const gha367PlainPlan = `{
  "project":"test","wfctl_version":"v0.96.2","default_branch":"main",
  "runner":"ubuntu-latest","plugin_install":false,
  "phases":[{"name":"deploy","config_path":"app.yaml"}],
  "secrets":[],"plan_guard":false,
  "triggers":{"pr":true,"push_main":true,"dispatch":true},"warnings":[]
 }`

// A known valid legacy plan with independently invalid provenance exercises
// the actual from-plan CLI boundary, not a fake file writer or renderer.
func TestGHA367FromPlanInvalidProvenanceDoesNotWrite(t *testing.T) {

	cases := []struct {
		name        string
		sha, target json.RawMessage
	}{
		{"digest_only", json.RawMessage(`"ad4d84a3166be89f380428d7557ec8059a858a6c124ecf0cae474fec4ffda093"`), nil},
		{"target_only", nil, json.RawMessage(`{"os":"linux","arch":"amd64"}`)},
		{"both_null", json.RawMessage(`null`), json.RawMessage(`null`)},
		{"malformed_digest", json.RawMessage(`"bad"`), json.RawMessage(`{"os":"linux","arch":"amd64"}`)},
		{"unsupported_target", json.RawMessage(`"ad4d84a3166be89f380428d7557ec8059a858a6c124ecf0cae474fec4ffda093"`), json.RawMessage(`{"os":"windows","arch":"amd64"}`)},
	}
	for _, tc := range cases {
		for _, mode := range []string{"--write", "--diff"} {
			for _, existing := range []bool{false, true} {
				rootMode := "missing_output"
				if existing {
					rootMode = "existing_sentinel"
				}
				t.Run(tc.name+"/"+mode+"/"+rootMode, func(t *testing.T) {
					dir := t.TempDir()
					var fields map[string]json.RawMessage
					if err := json.Unmarshal([]byte(gha367PlainPlan), &fields); err != nil {
						t.Fatal(err)
					}
					if tc.sha != nil {
						fields["wfctl_sha256"] = tc.sha
					}
					if tc.target != nil {
						fields["wfctl_target"] = tc.target
					}
					raw, err := json.Marshal(fields)
					if err != nil {
						t.Fatal(err)
					}
					planPath := filepath.Join(dir, "plan.json")
					if err := os.WriteFile(planPath, raw, 0o600); err != nil {
						t.Fatal(err)
					}
					out := filepath.Join(dir, "output")
					dest := filepath.Join(out, ".github", "workflows", "test.yml")
					sentinel := []byte("sentinel: must remain byte identical\n")
					var before os.FileInfo
					if existing {
						if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(dest, sentinel, 0o600); err != nil {
							t.Fatal(err)
						}
						before, err = os.Lstat(dest)
						if err != nil {
							t.Fatal(err)
						}
					}
					stdout, err := gha367CaptureStdout(t, func() error {
						return runCIGenerate([]string{"--platform", "github_actions", "--from-plan", planPath, "--output", out, mode})
					})
					if stdout != "" {
						t.Errorf("invalid provenance emitted output before refusal: %q", stdout)
					}
					if err == nil {
						t.Error("invalid installer provenance accepted by genuine from-plan CLI")
					} else {
						detail := strings.ToLower(err.Error())
						if !strings.Contains(detail, "wfctl_sha256") && !strings.Contains(detail, "wfctl_target") && !strings.Contains(detail, "provenance") && !strings.Contains(detail, "installer") {
							t.Errorf("unexpected refusal unrelated to provenance: %v", err)
						}
					}
					if !existing {
						if _, err := os.Lstat(out); !errors.Is(err, os.ErrNotExist) {
							t.Errorf("invalid provenance created output root: %v", err)
						}
						return
					}
					gha367UnchangedFile(t, dest, before, sentinel)
					var entries []string
					err = filepath.WalkDir(out, func(path string, d fs.DirEntry, err error) error {
						if err != nil {
							return err
						}
						rel, err := filepath.Rel(out, path)
						if err != nil {
							return err
						}
						entries = append(entries, filepath.ToSlash(rel))
						return nil
					})
					if err != nil || !reflect.DeepEqual(entries, []string{".", ".github", ".github/workflows", ".github/workflows/test.yml"}) {
						t.Errorf("invalid provenance changed output inventory: %v, %v", entries, err)
					}
				})
			}
		}
	}
}

// These tests are serial; drain stdout concurrently to avoid pipe-capacity
// deadlock and restore it even on an exceptional return.
func gha367CaptureStdout(t *testing.T, call func() error) (string, error) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = old; _ = w.Close(); _ = r.Close() }()
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() { data, err := io.ReadAll(r); done <- result{data, err} }()
	callErr := call()
	os.Stdout = old
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	captured := <-done
	if captured.err != nil {
		t.Fatal(captured.err)
	}
	return string(captured.data), callErr
}

func gha367UnchangedFile(t *testing.T, path string, before os.FileInfo, expected []byte) {
	t.Helper()
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) || after.Mode() != before.Mode() {
		t.Errorf("sentinel identity or mode changed: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !reflect.DeepEqual(data, expected) {
		t.Errorf("sentinel bytes changed: %v", err)
	}
}

func TestGHA367FromPlanValidProvenanceAndLegacy(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		name := "legacy"
		if explicit {
			name = "explicit"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			var fields map[string]json.RawMessage
			if err := json.Unmarshal([]byte(gha367PlainPlan), &fields); err != nil {
				t.Fatal(err)
			}
			const digest = "ad4d84a3166be89f380428d7557ec8059a858a6c124ecf0cae474fec4ffda093"
			action := "GoCodeAlone/setup-wfctl@4a3e8d3ec34557eabe95a04e964f50e1d9d06ac1"
			if explicit {
				fields["wfctl_sha256"] = json.RawMessage(`"` + digest + `"`)
				fields["wfctl_target"] = json.RawMessage(`{"os":"linux","arch":"amd64"}`)
				action = "GoCodeAlone/setup-wfctl@2e0915cc52dc050bd004dd2116ee151f5c243de7"
			}
			raw, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			plan := filepath.Join(dir, "plan.json")
			if err := os.WriteFile(plan, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(dir, "out")
			dest := filepath.Join(out, ".github", "workflows", "test.yml")
			sentinel := []byte("sentinel: original\n")
			if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dest, sentinel, 0o600); err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(dest)
			if err != nil {
				t.Fatal(err)
			}
			invoke := func(mode string) (string, error) {
				return gha367CaptureStdout(t, func() error {
					return runCIGenerate([]string{"--platform", "github_actions", "--from-plan", plan, "--output", out, mode})
				})
			}
			diff, err := invoke("--diff")
			if err != nil {
				t.Fatalf("valid from-plan diff failed: %v", err)
			}
			if !strings.Contains(diff, "+++ ") || !strings.Contains(diff, action) || !strings.Contains(diff, "wfctl infra apply") || (explicit && (!strings.Contains(diff, digest) || !strings.Contains(diff, "use-cache:"))) {
				t.Errorf("positive diff missing rendered installer or commands: %q", diff)
			}
			gha367UnchangedFile(t, dest, before, sentinel)
			if _, err := invoke("--write"); err != nil {
				t.Fatalf("valid from-plan write failed: %v", err)
			}
			data, err := os.ReadFile(dest)
			if err != nil {
				t.Fatal(err)
			}
			var doc struct {
				Jobs map[string]struct {
					Steps []struct {
						Uses string            `yaml:"uses"`
						With map[string]string `yaml:"with"`
						Run  string            `yaml:"run"`
					} `yaml:"steps"`
				} `yaml:"jobs"`
			}
			if err := yaml.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			if len(doc.Jobs) != 2 {
				t.Fatalf("unexpected generated jobs: %d", len(doc.Jobs))
			}
			for _, job := range []string{"plan", "apply"} {
				steps := doc.Jobs[job].Steps
				count := 0
				for _, step := range steps {
					if strings.HasPrefix(strings.ToLower(step.Uses), "gocodealone/setup-wfctl@") {
						count++
						if step.Uses != action || step.With["version"] != "v0.96.2" {
							t.Errorf("%s wrong action/version: %+v", job, step)
						}
						if explicit {
							if step.With["expected-sha256"] != digest || step.With["use-cache"] != "false" || step.With["install-dir"] != "${{ runner.temp }}/wfctl-${{ github.run_id }}-${{ github.run_attempt }}-${{ github.job }}" {
								t.Errorf("%s wrong explicit provenance: %+v", job, step)
							}
						} else if len(step.With) != 1 {
							t.Errorf("%s legacy installer changed: %+v", job, step)
						}
					}
				}
				if count != 1 {
					t.Errorf("%s installer count=%d", job, count)
				}
			}
		})
	}
}
