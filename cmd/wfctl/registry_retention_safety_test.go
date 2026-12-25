package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/plugin/registry"
)

type retentionFixtureGitLab struct {
	registry.RegistryProvider
	prunes int
}

func (p *retentionFixtureGitLab) Prune(_ registry.Context, _ registry.ProviderConfig) error {
	p.prunes++
	return nil
}

func configuredRetentionFixture(t *testing.T, provider, retention string) string {
	t.Helper()
	const supported = `ci:
  registries:
    - name: first
      type: gitlab
      path: registry.gitlab.com/fixture/app
      retention:
        keep_latest: 5
        schedule: "0 7 * * 0"
`
	data := supported + fmt.Sprintf("    - name: blocked\n      type: %s\n      path: registry.invalid/fixture/app\n      auth:\n        env: WFCTL_RETENTION_TEST_UNUSED_TOKEN\n%s", provider, retention)
	path := filepath.Join(t.TempDir(), "app.yaml")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	// No real credentials, even when running against the historical providers.
	t.Setenv("WFCTL_RETENTION_TEST_UNUSED_TOKEN", "")
	return path
}

func TestRegistryPruneMixedSelectionFailsBeforeProviderDispatch(t *testing.T) {
	original, ok := registry.Get("gitlab")
	if !ok {
		t.Fatal("GitLab provider not registered")
	}
	fake := &retentionFixtureGitLab{RegistryProvider: original}
	registry.Register(fake)
	t.Cleanup(func() { registry.Register(original) })
	for _, provider := range []string{"do", "github", "ghcr"} {
		for _, retention := range []string{"      retention: {}\n", "      retention:\n        keep_latest: 5\n", "      retention:\n        keep_latest: 5\n        untagged_ttl: 168h\n"} {
			for _, dryRun := range []bool{false, true} {
				name := fmt.Sprintf("%s/%d/dry=%t", provider, len(retention), dryRun)
				t.Run(name, func(t *testing.T) {
					path := configuredRetentionFixture(t, provider, retention)
					args := []string{"--config", path}
					if dryRun {
						args = append(args, "--dry-run")
					}
					before := fake.prunes
					err := runRegistryPrune(args)
					if err == nil || !strings.Contains(err.Error(), "retention is disabled") {
						t.Errorf("want explicit unsupported retention refusal: %v", err)
					}
					if fake.prunes != before {
						t.Error("other selected provider invoked before unsupported retention refusal")
					}
					if err := runRegistryPrune(append(args, "--registry", "blocked")); err == nil || !strings.Contains(err.Error(), "retention is disabled") {
						t.Errorf("explicitly selected unsupported retention not refused: %v", err)
					}
					// Selecting only the independent GitLab registry still dispatches.
					if err := runRegistryPrune(append(args, "--registry", "first")); err != nil {
						t.Fatalf("selected supported registry refused: %v", err)
					}
					if fake.prunes != before+1 {
						t.Error("selected supported provider not invoked exactly once")
					}
				})
			}
		}
	}
	// A nil policy for DO/GH does not block the supported registry.
	for _, provider := range []string{"do", "github", "ghcr"} {
		t.Run(provider+"/nil-retention", func(t *testing.T) {
			path := configuredRetentionFixture(t, provider, "")
			before := fake.prunes
			if err := runRegistryPrune([]string{"--config", path}); err != nil {
				t.Fatal(err)
			}
			if fake.prunes != before+1 {
				t.Fatal("nil retention prevented supported provider")
			}
		})
	}
}

func TestCIInitUnsupportedRetentionFailsBeforeWrites(t *testing.T) {
	for _, provider := range []string{"do", "github", "ghcr"} {
		for _, retention := range []string{"      retention: {}\n", "      retention:\n        keep_latest: 5\n        schedule: '0 7 * * 0'\n"} {
			for _, platform := range []string{"github-actions", "gitlab-ci"} {
				t.Run(fmt.Sprintf("%s/%d/%s", provider, len(retention), platform), func(t *testing.T) {
					path := configuredRetentionFixture(t, provider, retention)
					t.Chdir(t.TempDir())
					if err := os.MkdirAll(".github/workflows", 0700); err != nil {
						t.Fatal(err)
					}
					const prior = "existing output must survive"
					paths := []string{"ci.yaml", ".github/workflows/deploy.yml", ".github/workflows/registry-retention.yml"}
					for _, p := range paths {
						if err := os.WriteFile(p, []byte(prior), 0600); err != nil {
							t.Fatal(err)
						}
					}
					err := runCIInit([]string{"--config", path, "--platform", platform, "--output", "ci.yaml"})
					if err == nil || !strings.Contains(err.Error(), "retention is disabled") {
						t.Errorf("want explicit unsupported retention refusal: %v", err)
					}
					for _, p := range paths {
						body, err := os.ReadFile(p)
						if err != nil || string(body) != prior {
							t.Errorf("existing output modified before retention refusal: %s", p)
						}
					}
				})
			}
		}
	}
}

func TestCIInitGitLabRetentionAndNilDOStillGenerates(t *testing.T) {
	path := configuredRetentionFixture(t, "do", "")
	t.Chdir(t.TempDir())
	if err := runCIInit([]string{"--config", path, "--platform", "github-actions"}); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(".github/workflows/registry-retention.yml")
	if err != nil || !strings.Contains(string(body), "wfctl registry prune --registry first") || !strings.Contains(string(body), "0 7 * * 0") || strings.Contains(string(body), "--registry blocked") {
		t.Fatalf("supported registry scheduled incorrectly: %v", err)
	}
}

func TestCIInitImportedUnsupportedRetentionFailsBeforeWrites(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	imported := configuredRetentionFixture(t, "ghcr", "      retention:\n        keep_latest: 5\n        schedule: '0 7 * * 0'\n")
	if err := os.WriteFile("app.yaml", []byte("imports:\n  - "+imported+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	err := runCIInit([]string{"--config", "app.yaml"})
	if err == nil || !strings.Contains(err.Error(), "retention is disabled") {
		t.Errorf("resolved imported retention not refused: %v", err)
	}
	if _, err := os.Stat(".github"); !os.IsNotExist(err) {
		t.Fatal("generated output directory created before imported retention refusal")
	}
}
