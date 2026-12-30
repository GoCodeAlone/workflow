package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/GoCodeAlone/workflow/config"
)

func runCIRun(args []string) error {
	fs := flag.NewFlagSet("ci run", flag.ContinueOnError)
	configFile := fs.String("config", "app.yaml", "Workflow config file")
	phases := fs.String("phase", "build,test", "Comma-separated phases: build, test, deploy")
	env := fs.String("env", "", "Target environment (required for deploy phase)")
	verbose := fs.Bool("verbose", false, "Show detailed output")
	dryRun := fs.Bool("dry-run", false, "Show planned operations without executing (deploy phase only)")
	dryRunFormat := fs.String("format", "table", "Dry-run output format: table, json")
	pluginDir := fs.String("plugin-dir", "", "Directory containing installed plugins (default: $WFCTL_PLUGIN_DIR or ./data/plugins)")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: wfctl ci run [options]\n\nRun CI phases from workflow config.\n\nOptions:\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.LoadFromFile(*configFile)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	phaseList := strings.Split(*phases, ",")
	// Validate the merged test config before an earlier build or deploy can run.
	if slices.ContainsFunc(phaseList, func(phase string) bool { return strings.TrimSpace(phase) == "test" }) {
		if _, err := planCITestPhases(ciTest(cfg)); err != nil {
			return fmt.Errorf("test phase failed: %w", err)
		}
	}
	for _, phase := range phaseList {
		switch strings.TrimSpace(phase) {
		case "build":
			if len(cfg.Services) > 0 {
				if err := runMultiServiceBuild(cfg.Services, *verbose); err != nil {
					return fmt.Errorf("build phase failed: %w", err)
				}
			}
			if err := runBuildPhase(ciBuild(cfg), *verbose); err != nil {
				return fmt.Errorf("build phase failed: %w", err)
			}
		case "test":
			if !hasConfiguredTests(ciTest(cfg)) {
				if err := runDefaultGoTests(*verbose); err != nil {
					return fmt.Errorf("test phase failed: %w", err)
				}
				continue
			}
			if err := runTestPhase(ciTest(cfg), *verbose); err != nil {
				return fmt.Errorf("test phase failed: %w", err)
			}
		case "deploy":
			if *env == "" {
				return fmt.Errorf("--env is required for deploy phase")
			}
			if *dryRun {
				return runDeployPhaseDryRun(ciDeploy(cfg), *env, cfg, cfg.Services, *dryRunFormat, *configFile)
			}
			if *pluginDir != "" {
				os.Setenv("WFCTL_PLUGIN_DIR", *pluginDir) //nolint:errcheck
			}
			if err := runMigrationDeployGuard(*configFile, *env, *pluginDir, cfg); err != nil {
				return fmt.Errorf("migration guard failed: %w", err)
			}
			if len(cfg.Services) > 0 {
				if err := runMultiServiceDeploy(ciDeploy(cfg), *env, cfg, cfg.Services, *verbose); err != nil {
					return fmt.Errorf("deploy phase failed: %w", err)
				}
			} else {
				if err := runDeployPhaseWithConfig(ciDeploy(cfg), *env, cfg, nil, *verbose); err != nil {
					return fmt.Errorf("deploy phase failed: %w", err)
				}
			}
		default:
			return fmt.Errorf("unknown phase: %q (valid: build, test, deploy)", phase)
		}
	}
	return nil
}

func ciBuild(cfg *config.WorkflowConfig) *config.CIBuildConfig {
	if cfg == nil || cfg.CI == nil {
		return nil
	}
	return cfg.CI.Build
}

func ciTest(cfg *config.WorkflowConfig) *config.CITestConfig {
	if cfg == nil || cfg.CI == nil {
		return nil
	}
	return cfg.CI.Test
}

func ciDeploy(cfg *config.WorkflowConfig) *config.CIDeployConfig {
	if cfg == nil || cfg.CI == nil {
		return nil
	}
	return cfg.CI.Deploy
}

func hasConfiguredTests(test *config.CITestConfig) bool {
	if test == nil {
		return false
	}
	return test.Unit != nil || test.Integration != nil || test.E2E != nil
}

func runDefaultGoTests(_ bool) error {
	fmt.Println("No test configuration, running go test ./...")
	cmd := exec.Command("go", "test", "./...")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func runMigrationDeployGuard(configFile, envName, pluginDir string, cfg *config.WorkflowConfig) error {
	if cfg == nil || cfg.CI == nil || len(cfg.CI.Migrations) == 0 {
		return nil
	}
	args := []string{"ci-check", "--config", configFile, "--env", envName}
	if pluginDir != "" {
		args = append(args, "--plugin-dir", pluginDir)
	}
	args = append(args, "--validation-result", ".wfctl/migrations-result.json", "--require-validation-result")
	if commit := currentCICommitSHA(); commit != "" {
		args = append(args, "--commit", commit, "--require-same-sha")
	}
	return runMigrations(args)
}

func currentCICommitSHA() string {
	if value := os.Getenv("WFCTL_CI_COMMIT_SHA"); value != "" {
		return value
	}
	if eventPath := os.Getenv("GITHUB_EVENT_PATH"); eventPath != "" {
		data, err := os.ReadFile(eventPath)
		if err == nil {
			var event struct {
				WorkflowRun struct {
					HeadSHA string `json:"head_sha"`
				} `json:"workflow_run"`
			}
			if json.Unmarshal(data, &event) == nil && event.WorkflowRun.HeadSHA != "" {
				return event.WorkflowRun.HeadSHA
			}
		}
	}
	for _, key := range []string{"GITHUB_SHA", "CI_COMMIT_SHA"} {
		if value := os.Getenv(key); value != "" {
			return value
		}
	}
	return ""
}

func runBuildPhase(build *config.CIBuildConfig, verbose bool) error {
	if build == nil {
		fmt.Println("No build configuration, skipping build phase")
		return nil
	}

	// Build go targets (type: go or legacy binaries coerced to go)
	for _, bin := range build.Targets {
		if bin.Type != "go" && bin.Type != "" {
			continue // non-go targets handled by dedicated builders (Phase 2)
		}
		// Extract os/arch from Config map (set by backcompat shim or user config).
		// Values may be []string (direct config) or []any (YAML unmarshal).
		var osList, archList []string
		if v, ok := bin.Config["os"]; ok {
			switch val := v.(type) {
			case []string:
				osList = val
			case []any:
				for _, s := range val {
					osList = append(osList, fmt.Sprintf("%v", s))
				}
			}
		}
		if len(osList) == 0 {
			osList = []string{runtime.GOOS}
		}
		if v, ok := bin.Config["arch"]; ok {
			switch val := v.(type) {
			case []string:
				archList = val
			case []any:
				for _, s := range val {
					archList = append(archList, fmt.Sprintf("%v", s))
				}
			}
		}
		if len(archList) == 0 {
			archList = []string{runtime.GOARCH}
		}
		for _, goos := range osList {
			for _, goarch := range archList {
				outputName := fmt.Sprintf("bin/%s-%s-%s", bin.Name, goos, goarch)
				fmt.Printf("Building %s (%s/%s)...\n", bin.Name, goos, goarch)

				buildArgs := []string{"build", "-o", outputName}
				if ldf, ok := bin.Config["ldflags"].(string); ok && ldf != "" {
					ldflags := os.ExpandEnv(ldf)
					buildArgs = append(buildArgs, "-ldflags", ldflags)
				}
				buildArgs = append(buildArgs, bin.Path)

				cmd := exec.Command("go", buildArgs...) //nolint:gosec // args are from config
				cmd.Env = append(os.Environ(),
					"GOOS="+goos,
					"GOARCH="+goarch,
				)
				switch envVal := bin.Config["env"].(type) {
				case map[string]string:
					for k, v := range envVal {
						cmd.Env = append(cmd.Env, k+"="+os.ExpandEnv(v))
					}
				case map[string]any:
					for k, v := range envVal {
						cmd.Env = append(cmd.Env, k+"="+os.ExpandEnv(fmt.Sprintf("%v", v)))
					}
				}
				if verbose {
					cmd.Stdout = os.Stdout
					cmd.Stderr = os.Stderr
				}
				if err := cmd.Run(); err != nil {
					return fmt.Errorf("build %s (%s/%s): %w", bin.Name, goos, goarch, err)
				}
				fmt.Printf("  built %s\n", outputName)
			}
		}
	}

	// Build containers
	for i := range build.Containers {
		ctr := &build.Containers[i]
		fmt.Printf("Building container %s...\n", ctr.Name)
		dockerfile := ctr.Dockerfile
		if dockerfile == "" {
			dockerfile = "Dockerfile"
		}
		context := ctr.Context
		if context == "" {
			context = "."
		}
		tag := os.ExpandEnv(ctr.Tag)
		if tag == "" {
			tag = "latest"
		}
		registry := os.ExpandEnv(ctr.Registry)
		imageName := ctr.Name + ":" + tag
		if registry != "" && registry != "local" {
			imageName = registry + "/" + imageName
		}

		cmd := exec.Command("docker", "build", "-f", dockerfile, "-t", imageName, context) //nolint:gosec // args are from config
		if verbose {
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
		}
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("build container %s: %w", ctr.Name, err)
		}
		fmt.Printf("  built %s\n", imageName)
	}

	// Build assets
	for _, asset := range build.Assets {
		fmt.Printf("Building asset %s...\n", asset.Name)
		cmd := exec.Command("sh", "-c", asset.Build) //nolint:gosec // command is from config
		if verbose {
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
		}
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("build asset %s: %w", asset.Name, err)
		}
		fmt.Printf("  built %s -> %s\n", asset.Name, asset.Path)
	}

	return nil
}

type ciTestPhase struct {
	name  string
	phase *config.CITestPhase
}

// planCITestPhases checks every subphase before the first dependency or command.
// Only exact service names are accepted. Never print an unrecognized value.
func planCITestPhases(test *config.CITestConfig) ([]ciTestPhase, error) {
	if test == nil {
		return nil, nil
	}
	phases := []ciTestPhase{
		{"unit", test.Unit},
		{"integration", test.Integration},
		{"e2e", test.E2E},
	}
	for _, p := range phases {
		if p.phase == nil {
			continue
		}
		for i, dep := range p.phase.Needs {
			switch {
			case strings.TrimSpace(dep) == "":
				return nil, fmt.Errorf("ci.test.%s.needs[%d]: blank dependency", p.name, i)
			case ephemeralDepArgs(dep) == nil:
				return nil, fmt.Errorf("ci.test.%s.needs[%d]: unknown dependency (expected postgres, redis or mysql)", p.name, i)
			case slices.Contains(p.phase.Needs[:i], dep):
				return nil, fmt.Errorf("ci.test.%s.needs[%d]: duplicate dependency %q", p.name, i, dep)
			}
		}
	}
	return phases, nil
}

func runTestPhase(test *config.CITestConfig, verbose bool) error {
	if test == nil {
		fmt.Println("No test configuration, skipping test phase")
		return nil
	}
	phases, err := planCITestPhases(test)
	if err != nil {
		return err
	}
	for _, p := range phases {
		if p.phase == nil {
			continue
		}

		// Spin up ephemeral deps (e.g. postgres, redis) via Docker before running tests.
		for _, dep := range p.phase.Needs {
			if err := startEphemeralDep(dep, verbose); err != nil {
				return fmt.Errorf("start dep %s for %s tests: %w", dep, p.name, err)
			}
		}

		fmt.Printf("Running %s tests...\n", p.name)
		start := time.Now()

		cmd := exec.Command("sh", "-c", p.phase.Command) //nolint:gosec // command is from config
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s tests failed: %w", p.name, err)
		}
		fmt.Printf("  %s tests passed (%s)\n", p.name, time.Since(start).Truncate(time.Millisecond))

		// Tear down ephemeral deps after tests complete.
		for _, dep := range p.phase.Needs {
			if err := stopEphemeralDep(dep, verbose); err != nil {
				fmt.Printf("  warning: failed to stop dep %s: %v\n", dep, err)
			}
		}
	}

	return nil
}

// ephemeralDepArgs is the shared service allowlist for planning and startup.
func ephemeralDepArgs(dep string) []string {
	switch dep {
	case "postgres":
		return []string{
			"run", "--rm", "-d",
			"--name", "wfctl-ci-postgres",
			"-e", "POSTGRES_PASSWORD=test",
			"-e", "POSTGRES_USER=test",
			"-e", "POSTGRES_DB=test",
			"-p", "5432:5432",
			"postgres:16-alpine",
		}
	case "redis":
		return []string{
			"run", "--rm", "-d",
			"--name", "wfctl-ci-redis",
			"-p", "6379:6379",
			"redis:7-alpine",
		}
	case "mysql":
		return []string{
			"run", "--rm", "-d",
			"--name", "wfctl-ci-mysql",
			"-e", "MYSQL_ROOT_PASSWORD=test",
			"-e", "MYSQL_DATABASE=test",
			"-p", "3306:3306",
			"mysql:8",
		}
	default:
		return nil
	}
}

func startEphemeralDep(dep string, verbose bool) error {
	dockerArgs := ephemeralDepArgs(dep)
	if dockerArgs == nil {
		return fmt.Errorf("unknown dependency")
	}

	fmt.Printf("  starting ephemeral %s...\n", dep)
	cmd := exec.Command("docker", dockerArgs...) //nolint:gosec // args are controlled constants
	if verbose {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	}
	return cmd.Run()
}

// stopEphemeralDep stops and removes a previously started ephemeral dep container.
func stopEphemeralDep(dep string, verbose bool) error {
	containerName := "wfctl-ci-" + dep
	cmd := exec.Command("docker", "rm", "-f", containerName) //nolint:gosec // name is controlled
	if verbose {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	}
	return cmd.Run()
}

func runDeployPhase(deploy *config.CIDeployConfig, envName string, verbose bool) error {
	return runDeployPhaseWithConfig(deploy, envName, nil, nil, verbose)
}

// runDeployPhaseWithConfig is the full deploy implementation used by both
// single-service and multi-service paths.
func runDeployPhaseWithConfig(
	deploy *config.CIDeployConfig,
	envName string,
	wfCfg *config.WorkflowConfig,
	services map[string]*config.ServiceConfig,
	verbose bool,
) error {
	if deploy == nil {
		return fmt.Errorf("no deploy configuration")
	}
	env, ok := deploy.Environments[envName]
	if !ok {
		available := make([]string, 0, len(deploy.Environments))
		for k := range deploy.Environments {
			available = append(available, k)
		}
		return fmt.Errorf("environment %q not found (available: %s)", envName, strings.Join(available, ", "))
	}

	if env.RequireApproval {
		fmt.Printf("  environment %q requires approval — skipping in non-interactive mode\n", envName)
		return nil
	}

	ctx := context.Background()
	strategy := cmp(env.Strategy, "rolling")
	fmt.Printf("Deploying to %s (provider: %s, strategy: %s)...\n", envName, env.Provider, strategy)

	// Step 1: pre-deploy steps (IaC plan/apply).
	if len(env.PreDeploy) > 0 {
		if err := runPreDeploySteps(ctx, env.PreDeploy, verbose); err != nil {
			return fmt.Errorf("pre-deploy: %w", err)
		}
	}

	// Step 2: secret injection — route each secret to its correct store.
	secrets, err := injectSecrets(ctx, wfCfg, envName)
	if err != nil {
		return fmt.Errorf("secret injection: %w", err)
	}

	// Step 3: resolve provider and deploy.
	provider, err := newDeployProvider(env.Provider, wfCfg, envName)
	if err != nil {
		return err
	}
	if c, ok := provider.(io.Closer); ok {
		defer c.Close() //nolint:errcheck
	}

	deployCfg := DeployConfig{
		EnvName:  envName,
		Env:      env,
		Secrets:  secrets,
		AppName:  "app",
		ImageTag: os.Getenv("IMAGE_TAG"),
		Verbose:  verbose,
		Services: services,
	}

	if err := provider.Deploy(ctx, deployCfg); err != nil {
		return fmt.Errorf("deploy: %w", err)
	}

	// Step 4: health check.
	if err := provider.HealthCheck(ctx, deployCfg); err != nil {
		return fmt.Errorf("health check: %w", err)
	}

	fmt.Printf("  deployment complete\n")
	return nil
}

// runPreDeploySteps executes each pre-deploy step name via wfctl infra apply.
func runPreDeploySteps(ctx context.Context, steps []string, verbose bool) error {
	for _, step := range steps {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("step %q: %w", step, err)
		}
		fmt.Printf("  pre-deploy: %s\n", step)
		cmd := newCommandContext(ctx, "wfctl", "infra", "apply", "--step", step) //nolint:gosec // args from config
		if verbose {
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
		}
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("step %q: %w", step, err)
		}
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("step %q: %w", step, err)
		}
	}
	return nil
}

// newCommandContext wraps exec.CommandContext so tests can replace it.
var newCommandContext = exec.CommandContext //nolint:gosec // G204: subprocess args come from validated user config
