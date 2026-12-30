package main

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/GoCodeAlone/workflow/config"
)

// An empty executable search path and private working directory make a
// regression harmless. A lookup failure is never a valid preflight result.
func TestCIRunNeedsPreflight(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, tc := range []struct {
		name  string
		needs []string
		want  string
	}{
		{"unknown-late", []string{"postgres", "unknown"}, "ci.test.integration.needs[1]: unknown dependency (expected postgres, redis or mysql)"},
		{"blank", []string{""}, "ci.test.integration.needs[0]: blank dependency"},
		{"duplicate", []string{"redis", "redis"}, `ci.test.integration.needs[1]: duplicate dependency "redis"`},
		{"mixed", []string{"unknown"}, "ci.test.integration.needs[0]: unknown dependency (expected postgres, redis or mysql)"},
	} {
		for _, entry := range []string{"go", "yaml"} {
			if entry == "go" && tc.name == "mixed" {
				continue // Only the CLI selects build before test.
			}
			t.Run(entry+"/"+tc.name, func(t *testing.T) {
				t.Chdir(t.TempDir())
				test := &config.CITestConfig{Integration: &config.CITestPhase{Command: "marker-integration", Needs: tc.needs}}
				if tc.name == "unknown-late" {
					test.Unit = &config.CITestPhase{Command: "marker-unit"}
				}
				run := func() error { return runTestPhase(test, false) }
				want := tc.want
				if entry == "yaml" {
					needs, err := json.Marshal(tc.needs)
					if err != nil {
						t.Fatal(err)
					}
					imported := "ci:\n  test:\n    integration:\n      command: marker-integration\n      needs: " + string(needs) + "\n"
					main := "version: 1\nimports: [ci.yaml]\nci:\n"
					if test.Unit != nil {
						main += "  test:\n    unit:\n      command: marker-unit\n"
					} else {
						main += "  test: {}\n"
					}
					phases := "test"
					if tc.name == "mixed" {
						main += "  build:\n    containers:\n      - name: fixture\n        dockerfile: Dockerfile\n"
						phases = "build,test"
					}
					if err := os.WriteFile("ci.yaml", []byte(imported), 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile("app.yaml", []byte(main), 0o600); err != nil {
						t.Fatal(err)
					}
					run = func() error { return runCI([]string{"run", "--phase", phases, "--config", "app.yaml"}) }
					want = "test phase failed: " + want
				}
				out, err := captureStdout(t, run)
				if out != "" || err == nil || err.Error() != want {
					t.Fatalf("want silent rejection %q, got stdout %q and error %v", want, out, err)
				}
			})
		}
	}
}

func TestCIRunNeedsSelection(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	t.Chdir(t.TempDir())
	const cfg = `version: 1
ci:
  test:
    unit: {command: marker-unit}
    e2e: {command: marker-e2e, needs: [private-sentinel]}
`
	if err := os.WriteFile("app.yaml", []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runCI([]string{"run", "--phase", "build"}); err != nil {
		t.Fatalf("unselected test blocked build: %v", err)
	}
	const want = "test phase failed: ci.test.e2e.needs[0]: unknown dependency (expected postgres, redis or mysql)"
	for _, args := range [][]string{{"run"}, {"run", "--phase", "build, test "}, {"run", "--phase", "deploy,test"}} {
		out, err := captureStdout(t, func() error { return runCI(args) })
		if out != "" || err == nil || err.Error() != want {
			t.Errorf("%v: want silent rejection %q, got stdout %q and error %v", args, want, out, err)
		}
	}
}

func TestCITestNeedsPlan(t *testing.T) {
	for _, test := range []*config.CITestConfig{nil, {}, {Unit: &config.CITestPhase{}}, {Unit: &config.CITestPhase{Needs: []string{}}}} {
		if _, err := planCITestPhases(test); err != nil {
			t.Errorf("absent or empty needs: %v", err)
		}
	}
	test := &config.CITestConfig{
		Unit:        &config.CITestPhase{Needs: []string{"redis"}},
		Integration: &config.CITestPhase{Needs: []string{"mysql", "postgres", "redis"}},
		E2E:         &config.CITestPhase{Needs: []string{"mysql"}},
	}
	phases, err := planCITestPhases(test)
	want := []ciTestPhase{{"unit", test.Unit}, {"integration", test.Integration}, {"e2e", test.E2E}}
	if err != nil || !slices.Equal(phases, want) || !slices.Equal(test.Integration.Needs, []string{"mysql", "postgres", "redis"}) {
		t.Fatalf("valid dependency order or reuse changed: %v", err)
	}
	for _, dep := range []string{" \t", "Redis", " redis", "redis "} {
		test.Unit.Needs = []string{dep}
		if _, err := planCITestPhases(test); err == nil {
			t.Errorf("accepted non-exact dependency %q", dep)
		}
	}
}
