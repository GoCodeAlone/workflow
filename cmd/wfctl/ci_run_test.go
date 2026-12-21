package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/interfaces"
)

func TestRunBuildPhase_NilConfig(t *testing.T) {
	if err := runBuildPhase(nil, false); err != nil {
		t.Fatalf("nil build config should not error: %v", err)
	}
}

func TestRunTestPhase_NilConfig(t *testing.T) {
	if err := runTestPhase(nil, false); err != nil {
		t.Fatalf("nil test config should not error: %v", err)
	}
}

func TestRunDeployPhase_NilConfig(t *testing.T) {
	err := runDeployPhase(nil, "staging", false)
	if err == nil {
		t.Fatal("expected error for nil deploy config")
	}
}

func TestRunDeployPhase_MissingEnv(t *testing.T) {
	deploy := &config.CIDeployConfig{
		Environments: map[string]*config.CIDeployEnvironment{
			"staging": {Provider: "aws-ecs"},
		},
	}
	err := runDeployPhase(deploy, "production", false)
	if err == nil {
		t.Fatal("expected error for missing environment")
	}
}

func TestRunDeployPhase_RequiresApproval(t *testing.T) {
	deploy := &config.CIDeployConfig{
		Environments: map[string]*config.CIDeployEnvironment{
			"prod": {Provider: "aws-ecs", RequireApproval: true},
		},
	}
	if err := runDeployPhase(deploy, "prod", false); err != nil {
		t.Fatalf("approval skip should not error: %v", err)
	}
}

func TestRunCIRunDeployRunsMigrationGuardBeforeDeploy(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "app.yaml")
	if err := os.WriteFile(cfgPath, []byte(`
version: 1
ci:
  deploy:
    environments:
      staging:
        provider: aws-ecs
        strategy: rolling
  migrations:
    - name: app
      source_dir: migrations
      database:
        env: DATABASE_URL
`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATABASE_URL", "postgres://secret@example/db")
	restore := stubMigrationStatusRunner(t, migrationCommandResult{
		Stdout: "Current: 20260426000005\nNo pending migrations.\nWARNING: database is in dirty state!\n",
	}, nil)
	defer restore()

	err := runCIRun([]string{"--config", cfgPath, "--phase", "deploy", "--env", "staging"})
	if err == nil {
		t.Fatal("expected deploy to fail before rollout on dirty migration")
	}
	if !strings.Contains(err.Error(), "migration guard failed") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunCIRunDeploySkipsMigrationGuardWhenNoMigrations(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "app.yaml")
	if err := os.WriteFile(cfgPath, []byte(`
version: 1
ci:
  deploy:
    environments:
      staging:
        provider: aws-ecs
        strategy: rolling
`), 0o644); err != nil {
		t.Fatal(err)
	}
	oldFactory := newMigrationPluginRunner
	newMigrationPluginRunner = func() migrationPluginRunner {
		return migrationPluginRunner{
			exec: func(context.Context, string, []string, map[string]string) (migrationCommandResult, error) {
				t.Fatal("migration guard should not run without ci.migrations")
				return migrationCommandResult{}, nil
			},
		}
	}
	defer func() { newMigrationPluginRunner = oldFactory }()

	if err := runCIRun([]string{"--config", cfgPath, "--phase", "deploy", "--env", "staging"}); err != nil {
		t.Fatalf("deploy without migrations should still run: %v", err)
	}
}

func TestRunCIRunPreDeployFailClosed(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "app.yaml")
	if err := os.WriteFile(cfgPath, []byte(`
version: 1
modules:
  - name: fake-provider
    type: iac.provider
    config:
      provider: fake-cloud
      credentials: env
  - name: my-app
    type: infra.container_service
    config:
      provider: fake-provider
      image: synthetic:exact
ci:
  deploy:
    environments:
      staging:
        provider: fake-cloud
        strategy: rolling
        preDeploy:
          - prepare
          - migrate
          - verify
`), 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"success", "failure", "cancelled", "dry-run"} {
		t.Run(mode, func(t *testing.T) {
			oldCommand := newCommandContext
			oldResolver := resolveIaCProvider
			t.Cleanup(func() { newCommandContext = oldCommand; resolveIaCProvider = oldResolver })
			steps := []string{}
			driver := &fakeResourceDriver{readOut: &interfaces.ResourceOutput{ProviderID: "synthetic-id"}, updateOut: &interfaces.ResourceOutput{ProviderID: "synthetic-id"}}
			resolved := 0
			resolveIaCProvider = func(context.Context, string, map[string]any) (interfaces.IaCProvider, io.Closer, error) {
				resolved++
				return &fakeIaCProvider{name: "fake-cloud", drivers: map[string]interfaces.ResourceDriver{"infra.container_service": driver}}, nil, nil
			}
			newCommandContext = func(ctx context.Context, name string, args ...string) *exec.Cmd {
				if name != "wfctl" || len(args) != 4 || strings.Join(args[:3], " ") != "infra apply --step" {
					t.Fatalf("unexpected pre-deploy invocation: %s %v", name, args)
				}
				steps = append(steps, args[3])
				if args[3] == "migrate" {
					switch mode {
					case "failure":
						return exec.CommandContext(ctx, exe, "-test.unrecognized-flag")
					case "cancelled":
						canceled, cancel := context.WithCancel(ctx)
						cancel()
						return exec.CommandContext(canceled, exe, "-test.run=^$")
					}
				}
				return exec.CommandContext(ctx, exe, "-test.run=^$")
			}
			args := []string{"--config", cfgPath, "--phase", "deploy", "--env", "staging"}
			if mode == "dry-run" {
				args = append(args, "--dry-run")
			}
			err := runCIRun(args)
			switch mode {
			case "success":
				if err != nil || strings.Join(steps, ",") != "prepare,migrate,verify" || resolved != 1 || !driver.updateCalled {
					t.Fatalf("successful deploy failed: steps=%v provider=%d updated=%t err=%v", steps, resolved, driver.updateCalled, err)
				}
			case "dry-run":
				if err != nil || len(steps) != 0 || resolved != 0 || driver.updateCalled {
					t.Fatalf("dry-run executed a step or provider: steps=%v provider=%d updated=%t err=%v", steps, resolved, driver.updateCalled, err)
				}
			default:
				if err == nil || !strings.Contains(err.Error(), "pre-deploy") || !strings.Contains(err.Error(), "migrate") || strings.Join(steps, ",") != "prepare,migrate" || resolved != 0 || driver.readCalled || driver.updateCalled || driver.createCalled {
					t.Fatalf("failed pre-deploy did not stop rollout: steps=%v provider=%d updated=%t err=%v", steps, resolved, driver.updateCalled, err)
				}
			}
		})
	}
}

func TestCurrentCICommitSHAUsesWorkflowRunHeadSHA(t *testing.T) {
	eventPath := filepath.Join(t.TempDir(), "event.json")
	if err := os.WriteFile(eventPath, []byte(`{"workflow_run":{"head_sha":"abc123"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_EVENT_PATH", eventPath)
	t.Setenv("GITHUB_SHA", "merge-ref-sha")

	if got := currentCICommitSHA(); got != "abc123" {
		t.Fatalf("currentCICommitSHA() = %q, want abc123", got)
	}
}

func TestCurrentCICommitSHAPrefersExplicitOverride(t *testing.T) {
	t.Setenv("WFCTL_CI_COMMIT_SHA", "override-sha")
	t.Setenv("GITHUB_SHA", "github-sha")

	if got := currentCICommitSHA(); got != "override-sha" {
		t.Fatalf("currentCICommitSHA() = %q, want override-sha", got)
	}
}

func TestCurrentCICommitSHAFallsBackToProviderSHA(t *testing.T) {
	t.Setenv("GITHUB_SHA", "github-sha")

	if got := currentCICommitSHA(); got != "github-sha" {
		t.Fatalf("currentCICommitSHA() = %q, want github-sha", got)
	}
}

func TestRunDeployPhase_Placeholder(t *testing.T) {
	deploy := &config.CIDeployConfig{
		Environments: map[string]*config.CIDeployEnvironment{
			"staging": {Provider: "aws-ecs", Strategy: "rolling"},
		},
	}
	if err := runDeployPhase(deploy, "staging", false); err != nil {
		t.Fatalf("placeholder deploy should not error: %v", err)
	}
}

func TestRunBuildPhase_EmptyBuild(t *testing.T) {
	build := &config.CIBuildConfig{}
	if err := runBuildPhase(build, false); err != nil {
		t.Fatalf("empty build config should not error: %v", err)
	}
}

func TestRunTestPhase_EmptyTest(t *testing.T) {
	test := &config.CITestConfig{}
	if err := runTestPhase(test, false); err != nil {
		t.Fatalf("empty test config should not error: %v", err)
	}
}

func TestRunCIRunTestFallsBackToGoTestWhenNoConfiguredTests(t *testing.T) {
	dir := t.TempDir()
	writeGoModule(t, dir, `package pkg

import "testing"

func TestFallbackRuns(t *testing.T) {
	t.Fatal("default go test fallback ran")
}
`)
	cfgPath := filepath.Join(dir, "app.yaml")
	if err := os.WriteFile(cfgPath, []byte(`
version: 1
`), 0o644); err != nil {
		t.Fatal(err)
	}

	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(orig); err != nil {
			t.Fatalf("restore cwd: %v", err)
		}
	}()

	err = runCIRun([]string{"--config", cfgPath, "--phase", "test"})
	if err == nil {
		t.Fatal("expected fallback go test failure")
	}
	if !strings.Contains(err.Error(), "test phase failed") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestRunCIRunLoadsImportedCIConfigForTests(t *testing.T) {
	dir := t.TempDir()
	writeGoModule(t, dir, `package pkg

import "testing"

func TestImportedConfig(t *testing.T) {}
`)
	if err := os.WriteFile(filepath.Join(dir, "ci.yaml"), []byte(`
ci:
  test:
    unit:
      command: go test ./pkg
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "app.yaml")
	if err := os.WriteFile(cfgPath, []byte(`
version: 1
imports:
  - ci.yaml
`), 0o644); err != nil {
		t.Fatal(err)
	}

	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chdir(orig); err != nil {
			t.Fatalf("restore cwd: %v", err)
		}
	}()

	if err := runCIRun([]string{"--config", cfgPath, "--phase", "test"}); err != nil {
		t.Fatalf("imported ci.test should run: %v", err)
	}
}

func writeGoModule(t *testing.T, dir, testFile string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.test/wfctl-ci\n\ngo 1.26\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pkgDir := filepath.Join(dir, "pkg")
	if err := os.Mkdir(pkgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "pkg_test.go"), []byte(testFile), 0o644); err != nil {
		t.Fatal(err)
	}
}
