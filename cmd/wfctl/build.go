package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/plugin/builder"
)

// runBuild is the top-level `wfctl build` dispatcher.
// Accepts subcommands (go, ui, image, push, custom) or runs all target types
// present in the config when invoked without a subcommand.
func runBuild(args []string) error {
	// Explicit subcommand dispatch.
	if len(args) > 0 && !isFlag(args[0]) {
		sub := args[0]
		rest := args[1:]
		switch sub {
		case "go":
			return runBuildGo(rest)
		case "ui":
			return runBuildUIPlugin(rest)
		case "image":
			return runBuildImage(rest)
		case "push":
			return runBuildPush(rest)
		case "custom":
			return runBuildCustom(rest)
		case "audit":
			return runBuildSecurityAudit(rest)
		default:
			return fmt.Errorf("unknown build subcommand %q — valid: go, ui, image, push, custom, audit", sub)
		}
	}

	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		cfgPath         string
		dryRun          bool
		only            string
		skip            string
		tag             string
		metadataDir     string
		format          string
		noPush          bool
		envName         string
		fallbackGoBuild bool
	)
	fs.StringVar(&cfgPath, "config", "workflow.yaml", "Path to workflow config file")
	fs.StringVar(&cfgPath, "c", "workflow.yaml", "Path to workflow config file (short)")
	fs.BoolVar(&dryRun, "dry-run", false, "Print planned actions without executing")
	fs.StringVar(&only, "only", "", "Build only targets matching this name (comma-separated)")
	fs.StringVar(&skip, "skip", "", "Skip targets matching this name (comma-separated)")
	fs.StringVar(&tag, "tag", "", "Override image tag for all container targets")
	fs.StringVar(&metadataDir, "metadata-dir", "", "Fresh directory outside the build context for Buildx metadata")
	fs.StringVar(&format, "format", "table", "Output format: table | json | yaml")
	fs.BoolVar(&noPush, "no-push", false, "Build but do not push images to registries")
	fs.BoolVar(&fallbackGoBuild, "fallback-go-build", false, "Run go build ./... when ci.build has no build targets")
	var push bool
	fs.BoolVar(&push, "push", true, "Push images to registries after build (default true; --push=false is equivalent to --no-push)")
	fs.StringVar(&envName, "env", "", "Environment name for per-env config overrides")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// --push=false is equivalent to --no-push.
	if !push {
		noPush = true
	}

	if dryRun {
		os.Setenv("WFCTL_BUILD_DRY_RUN", "1")    //nolint:errcheck
		defer os.Unsetenv("WFCTL_BUILD_DRY_RUN") //nolint:errcheck
	}

	cfg, err := config.LoadFromFile(cfgPath)
	if err != nil {
		return fmt.Errorf("wfctl build: load config: %w", err)
	}
	if metadataDir != "" {
		if err := validateBuildMetadataTargets(cfg, buildOpts{only: splitCSV(only), skip: splitCSV(skip)}); err != nil {
			return err
		}
	}
	if cfg.CI == nil || cfg.CI.Build == nil || !hasConfiguredBuildTargets(cfg.CI.Build) {
		if fallbackGoBuild {
			return runDefaultGoBuild(dryRun)
		}
		fmt.Println("No build configuration, skipping build phase")
		return nil
	}

	return runBuildOrchestrate(cfg, buildOpts{
		dryRun:      dryRun,
		only:        splitCSV(only),
		skip:        splitCSV(skip),
		tag:         tag,
		format:      format,
		noPush:      noPush,
		envName:     envName,
		cfgPath:     cfgPath,
		metadataDir: metadataDir,
	})
}

func hasConfiguredBuildTargets(build *config.CIBuildConfig) bool {
	if build == nil {
		return false
	}
	return len(build.Targets) > 0 || len(build.Containers) > 0 || len(build.Assets) > 0
}

func runDefaultGoBuild(dryRun bool) error {
	if dryRun {
		fmt.Println("[dry-run] go build ./...")
		return nil
	}
	fmt.Println("No build targets configured, running go build ./...")
	cmd := exec.Command("go", "build", "./...")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// buildOpts carries parsed build flags for use across subcommands.
type buildOpts struct {
	dryRun      bool
	only        []string
	skip        []string
	tag         string
	format      string
	noPush      bool
	envName     string
	cfgPath     string
	metadataDir string
}

// runBuildOrchestrate chains all target-type sub-handlers: go → ui → image → push.
// Honors --only, --skip, --no-push. Behavior is wired fully in T19.
func runBuildOrchestrate(cfg *config.WorkflowConfig, opts buildOpts) error {
	return runBuildOrchestrateWithImages(cfg, opts, runBuildImage)
}

func runBuildOrchestrateWithImages(cfg *config.WorkflowConfig, opts buildOpts, images func([]string) error) error {
	if opts.metadataDir != "" {
		if err := validateBuildMetadataTargets(cfg, opts); err != nil {
			return err
		}
		if _, err := buildMetadataPath(opts.metadataDir); err != nil {
			return err
		}
	}
	build := cfg.CI.Build

	// Detect hardened mode once; with buildx (docker-container driver) the push
	// must be done inside the buildx invocation itself — a separate docker push
	// would fail because the image is only in buildkit's cache, not the local daemon.
	hardened := cfg.CI.Build.Security != nil && cfg.CI.Build.Security.Hardened

	// Go targets.
	for i := range build.Targets {
		t := &build.Targets[i]
		if t.Type != "go" || !shouldInclude(t.Name, opts) {
			continue
		}
		b, ok := builder.Get("go")
		if !ok {
			return fmt.Errorf("go builder not registered")
		}
		if opts.dryRun {
			fmt.Printf("[dry-run] go build: %s (path: %s)\n", t.Name, t.Path)
			continue
		}
		out := &builder.Outputs{}
		if err := b.Build(context.Background(), builderCfgFromTarget(t), out); err != nil {
			return fmt.Errorf("go build %q: %w", t.Name, err)
		}
	}

	// NodeJS/UI targets.
	for i := range build.Targets {
		t := &build.Targets[i]
		if t.Type != "nodejs" || !shouldInclude(t.Name, opts) {
			continue
		}
		b, ok := builder.Get("nodejs")
		if !ok {
			return fmt.Errorf("nodejs builder not registered")
		}
		if opts.dryRun {
			fmt.Printf("[dry-run] nodejs build: %s (path: %s)\n", t.Name, t.Path)
			continue
		}
		out := &builder.Outputs{}
		if err := b.Build(context.Background(), builderCfgFromTarget(t), out); err != nil {
			return fmt.Errorf("nodejs build %q: %w", t.Name, err)
		}
	}

	// Container image targets.
	if len(build.Containers) > 0 {
		imgArgs := []string{}
		if opts.metadataDir != "" {
			imgArgs = append(imgArgs, "--metadata-dir", opts.metadataDir)
		}
		if opts.cfgPath != "" {
			imgArgs = append(imgArgs, "--config", opts.cfgPath)
		}
		if opts.dryRun {
			imgArgs = append(imgArgs, "--dry-run")
		}
		if opts.tag != "" {
			imgArgs = append(imgArgs, "--tag", opts.tag)
		}
		if len(opts.only) > 0 {
			imgArgs = append(imgArgs, "--only", strings.Join(opts.only, ","))
		}
		if len(opts.skip) > 0 {
			imgArgs = append(imgArgs, "--skip", strings.Join(opts.skip, ","))
		}
		// For hardened builds (docker buildx with docker-container driver), pass
		// --push so buildx pushes directly from the buildkit cache. Without this,
		// buildx would silently cache the result and the subsequent docker push
		// would fail with "image does not exist locally".
		if !opts.noPush && hardened {
			imgArgs = append(imgArgs, "--push")
		}
		if err := images(imgArgs); err != nil {
			return err
		}
	}

	// Push step (unless --no-push, dry-run, or hardened mode where buildx
	// already pushed directly from the buildkit cache).
	if !opts.noPush && !opts.dryRun && !hardened {
		pushArgs := []string{}
		if opts.cfgPath != "" {
			pushArgs = append(pushArgs, "--config", opts.cfgPath)
		}
		if opts.tag != "" {
			pushArgs = append(pushArgs, "--tag", opts.tag)
		}
		if len(opts.only) > 0 {
			pushArgs = append(pushArgs, "--only", strings.Join(opts.only, ","))
		}
		if len(opts.skip) > 0 {
			pushArgs = append(pushArgs, "--skip", strings.Join(opts.skip, ","))
		}
		if err := runBuildPush(pushArgs); err != nil {
			return fmt.Errorf("push: %w", err)
		}
	}

	if opts.dryRun {
		fmt.Println("[dry-run] build plan complete")
	}
	return nil
}

func shouldInclude(name string, opts buildOpts) bool {
	for _, s := range opts.skip {
		if s == name {
			return false
		}
	}
	if len(opts.only) > 0 {
		for _, o := range opts.only {
			if o == name {
				return true
			}
		}
		return false
	}
	return true
}

func builderCfgFromTarget(t *config.CITarget) builder.Config {
	return builder.Config{
		TargetName: t.Name,
		Path:       t.Path,
		Fields:     t.Config,
	}
}

func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func isFlag(s string) bool {
	return len(s) > 0 && s[0] == '-'
}
