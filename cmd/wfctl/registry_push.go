package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/GoCodeAlone/workflow/config"
	registrypkg "github.com/GoCodeAlone/workflow/plugin/registry"
)

// runRegistryPush implements `wfctl registry push`.
// Reads ci.registries[] + each container's push_to[], and for each
// registry calls provider.Push(). Uses docker push as the default
// implementation; provider-specific push is wired via T22/T23.
func runRegistryPush(args []string) error {
	fs := flag.NewFlagSet("registry push", flag.ContinueOnError)
	cfgPath := fs.String("config", "workflow.yaml", "Config file")
	dryRun := fs.Bool("dry-run", false, "Print planned push actions without executing")
	imageRef := fs.String("image", "", "Specific image ref to push (overrides auto-detect)")
	registryName := fs.String("registry", "", "Push to this registry only (default: all in push_to)")
	guardedConfig := fs.String("guarded-config-dir", "", "Exact privately owned Docker configuration directory for guarded push")
	expectedDaemon := fs.String("expected-daemon-id", "", "Exact previously observed Docker daemon ID for guarded push")
	expectedImage := fs.String("expected-image-id", "", "Exact previously inspected Docker image ID for guarded push")
	// Detect explicit guard intent anywhere, even after a positional token
	// or "--" (the standard flag parser can otherwise stop early and run
	// the ordinary push). Guarded parse errors must never print raw args.
	guarded := guardedRegistryPushRequested(args)
	if guarded {
		fs.SetOutput(io.Discard)
	}
	if err := fs.Parse(args); err != nil {
		if guarded {
			return emitGuardedPushFailure(registrypkg.NewGuardedPushFailure("invocation", "invalid_arguments", false))
		}
		return err
	}

	if os.Getenv("WFCTL_BUILD_DRY_RUN") == "1" {
		*dryRun = true
	}

	request := registrypkg.GuardedPushRequest{ConfigDir: *guardedConfig, ImageRef: *imageRef, DaemonID: *expectedDaemon, ImageID: *expectedImage}
	refuse := func(stage, category string, attempted bool) error {
		return emitGuardedPushFailure(registrypkg.NewGuardedPushFailure(stage, category, attempted))
	}
	if guarded && (*dryRun || *registryName == "" || fs.NArg() != 0 || !guardedRegistryPushFlagsExact(args) || !registrypkg.ValidGuardedPushRequest(request)) {
		return refuse("invocation", "invalid_arguments", false)
	}

	cfg, err := config.LoadFromFile(*cfgPath)
	if err != nil {
		if guarded {
			return refuse("invocation", "config_unavailable", false)
		}
		return fmt.Errorf("registry push: load config: %w", err)
	}
	if cfg.CI == nil || cfg.CI.Build == nil {
		if guarded {
			return refuse("invocation", "invalid_job", false)
		}
		fmt.Println("registry push: no ci.build section — nothing to push")
		return nil
	}

	// Build a map of registry name → CIRegistry for quick lookup.
	regs := make(map[string]config.CIRegistry, len(cfg.CI.Registries))
	for _, r := range cfg.CI.Registries {
		if _, exists := regs[r.Name]; guarded && exists {
			return refuse("invocation", "invalid_job", false)
		}
		regs[r.Name] = r
	}

	// Collect image refs to push.
	type pushJob struct {
		imageRef     string
		registryName string
		registry     config.CIRegistry
	}
	var jobs []pushJob

	for i := range cfg.CI.Build.Containers {
		ctr := cfg.CI.Build.Containers[i]
		if ctr.External {
			continue // external refs are not built locally → don't push
		}
		targets := ctr.PushTo
		if guarded && !slices.Contains(targets, *registryName) {
			return refuse("invocation", "invalid_job", false)
		}
		if *registryName != "" {
			targets = []string{*registryName}
		}
		for _, regName := range targets {
			reg, ok := regs[regName]
			if !ok {
				if guarded {
					return refuse("invocation", "invalid_job", false)
				}
				return fmt.Errorf("registry push: container %q push_to references unknown registry %q", ctr.Name, regName)
			}
			ref := *imageRef
			if ref == "" {
				ref = reg.Path + "/" + ctr.Name + ":latest"
			}
			// The guarded image must belong to the exact configured job's
			// repository, not merely another repo in the same registry.
			if guarded && (ctr.Name == "" || !strings.HasPrefix(ref, reg.Path+"/"+ctr.Name+":")) {
				return refuse("invocation", "invalid_job", false)
			}
			jobs = append(jobs, pushJob{imageRef: ref, registryName: regName, registry: reg})
		}
	}

	if guarded {
		// One explicitly named job, one registered guarded provider. No
		// unguarded fallback, duplicate push, auto-detected ref or dry-run.
		if len(jobs) != 1 || len(cfg.CI.Build.Containers) != 1 {
			return refuse("invocation", "invalid_job", false)
		}
		job := jobs[0]
		provider, ok := registrypkg.Get(job.registry.Type)
		if !ok {
			return refuse("invocation", "unregistered_provider", false)
		}
		guardedProvider, ok := provider.(registrypkg.GuardedPushProvider)
		if !ok {
			return refuse("invocation", "unregistered_provider", false)
		}
		ctx := registrypkg.NewContext(context.Background(), io.Discard, false)
		receipt, err := guardedProvider.PushGuarded(ctx, registrypkg.ProviderConfig{Registry: job.registry}, request)
		if err != nil {
			return emitGuardedPushFailure(err)
		}
		if !registrypkg.ValidGuardedPushReceipt(receipt, request, provider.Name()) {
			return refuse("receipt", "invalid", true)
		}
		if err := json.NewEncoder(os.Stdout).Encode(receipt); err != nil {
			return registrypkg.NewGuardedPushFailure("receipt", "invalid", true)
		}
		return nil
	}

	if len(jobs) == 0 {
		fmt.Println("registry push: no push targets found")
		return nil
	}

	for _, job := range jobs {
		if *dryRun {
			fmt.Printf("[dry-run] push %s → %s (%s)\n", job.imageRef, job.registryName, job.registry.Path)
			continue
		}

		provider, ok := registrypkg.Get(job.registry.Type)
		if !ok {
			// Fallback: docker push directly when no provider registered.
			fmt.Printf("push %s → %s (docker push)\n", job.imageRef, job.registryName)
			if err := dockerPushToRegistry(job.registry.Path + "/" + job.imageRef); err != nil {
				return fmt.Errorf("push %s: %w", job.imageRef, err)
			}
			continue
		}

		ctx := registrypkg.NewContext(context.Background(), os.Stdout, false)
		pcfg := registrypkg.ProviderConfig{Registry: job.registry}
		if err := provider.Push(ctx, pcfg, job.imageRef); err != nil {
			return fmt.Errorf("push %s via %s: %w", job.imageRef, job.registry.Type, err)
		}
	}
	return nil
}

func dockerPushToRegistry(ref string) error {
	return dockerPush(ref)
}

func guardedRegistryPushRequested(args []string) bool {
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if strings.HasPrefix(name, "guarded-") || strings.HasPrefix(name, "expected-daemon-") || strings.HasPrefix(name, "expected-image-") {
			return true
		}
	}
	return false
}

func guardedRegistryPushFlagsExact(args []string) bool {
	seen := map[string]bool{}
	for len(args) > 0 {
		arg := args[0]
		args = args[1:]
		if !strings.HasPrefix(arg, "-") {
			return false
		}
		name, value, inline := strings.Cut(strings.TrimPrefix(strings.TrimPrefix(arg, "-"), "-"), "=")
		switch name {
		case "config", "registry", "image", "guarded-config-dir", "expected-daemon-id", "expected-image-id":
		default:
			return false
		}
		if seen[name] {
			return false
		}
		seen[name] = true
		if !inline {
			if len(args) == 0 {
				return false
			}
			value = args[0]
			args = args[1:]
		}
		if value == "" {
			return false
		}
	}
	return len(seen) == 6
}

func emitGuardedPushFailure(err error) error {
	var failure registrypkg.GuardedPushFailure
	if !errors.As(err, &failure) || !failure.Valid() {
		// An untyped provider error cannot prove a pre-effect boundary.
		failure = registrypkg.NewGuardedPushFailure("push", "child_failed", true)
	}
	if encodeErr := json.NewEncoder(os.Stdout).Encode(failure); encodeErr != nil {
		return registrypkg.NewGuardedPushFailure("receipt", "invalid", true)
	}
	return failure
}
