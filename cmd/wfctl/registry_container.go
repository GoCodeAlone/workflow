package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/plugin/registry"
)

const registryPruneSafetyHelp = "DOCR and GHCR refuse configured retention, including --dry-run; without retention, those providers remain a no-op."

// rejectUnsupportedRegistryRetention preflights the entire selected set before
// dispatch, and is reused before emitting a scheduled CI prune job. Direct
// provider calls independently enforce their own fail-closed boundary.
func rejectUnsupportedRegistryRetention(regs []config.CIRegistry) error {
	for _, reg := range regs {
		if reg.Retention == nil {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(reg.Type)) {
		case "do", "github", "ghcr":
			return fmt.Errorf("registry %q: retention is disabled for DOCR and GHCR; remove the retention block and disable existing scheduled prune steps before upgrading", reg.Name)
		}
	}
	return nil
}

// runRegistry is the new container-registry dispatcher for `wfctl registry`.
// Routes login|push|prune|logout to the appropriate sub-handler.
// The old plugin-catalog registry is now at `wfctl plugin-registry`.
func runRegistry(args []string) error {
	if len(args) < 1 || (len(args) > 0 && args[0] == "--help") {
		return registryContainerUsage()
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "login":
		return runRegistryLogin(rest)
	case "push":
		return runRegistryPush(rest)
	case "prune":
		return runRegistryPrune(rest)
	case "logout":
		return runRegistryLogout(rest)
	default:
		fmt.Fprintf(os.Stderr, "wfctl registry: unknown subcommand %q\n", sub)
		_ = registryContainerUsage()
		return fmt.Errorf("unknown registry subcommand %q — valid: login, push, prune, logout", sub)
	}
}

func registryContainerUsage() error {
	return registryContainerUsageTo(os.Stderr)
}

func registryContainerUsageTo(out io.Writer) error {
	fmt.Fprintf(out, `Usage: wfctl registry <subcommand> [options]

Manage container registries declared in ci.registries[].

Subcommands:
  login   Authenticate to a container registry
  push    Push an image to a declared registry
  prune   Request registry retention
  logout  Remove stored registry credentials

Options:
  --config <file>   Config file (default: workflow.yaml)
  --registry <name> Registry name from ci.registries[] (default: all)

%s

Use 'wfctl plugin-registry' for plugin catalog management.
`, registryPruneSafetyHelp)
	return fmt.Errorf("missing or unknown subcommand")
}

// runRegistryPrune dispatches retention requests. DOCR and GHCR refuse configured retention.
func runRegistryPrune(args []string) error {
	fs := flag.NewFlagSet("registry prune", flag.ContinueOnError)
	cfgPath := fs.String("config", "workflow.yaml", "Path to workflow config file")
	regName := fs.String("registry", "", "Prune this registry only (default: all)")
	dryRun := fs.Bool("dry-run", false, "Do not execute retention. "+registryPruneSafetyHelp)
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.LoadFromFile(*cfgPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	regs := resolveRegistries(cfg, *regName)
	if *regName != "" && len(regs) == 0 {
		return fmt.Errorf("no registry named %q found in config", *regName)
	}
	if err := rejectUnsupportedRegistryRetention(regs); err != nil {
		return err
	}

	ctx := registry.NewContext(context.Background(), os.Stdout, *dryRun)
	for _, reg := range regs {
		provider, ok := registry.Get(reg.Type)
		if !ok {
			return fmt.Errorf("no provider registered for registry type %q (registry: %s)", reg.Type, reg.Name)
		}
		if err := provider.Prune(ctx, registry.ProviderConfig{Registry: reg}); err != nil {
			return fmt.Errorf("prune %s: %w", reg.Name, err)
		}
	}
	return nil
}

// runRegistryLogout removes stored credentials for all registries (or one named by --registry).
func runRegistryLogout(args []string) error {
	fs := flag.NewFlagSet("registry logout", flag.ContinueOnError)
	cfgPath := fs.String("config", "workflow.yaml", "Path to workflow config file")
	regName := fs.String("registry", "", "Logout from this registry only (default: all)")
	dryRun := fs.Bool("dry-run", false, "Print planned commands without executing")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := config.LoadFromFile(*cfgPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	regs := resolveRegistries(cfg, *regName)
	if *regName != "" && len(regs) == 0 {
		return fmt.Errorf("no registry named %q found in config", *regName)
	}

	ctx := registry.NewContext(context.Background(), os.Stdout, *dryRun)
	for _, reg := range regs {
		provider, ok := registry.Get(reg.Type)
		if !ok {
			return fmt.Errorf("no provider registered for registry type %q (registry: %s)", reg.Type, reg.Name)
		}
		if err := provider.Logout(ctx, registry.ProviderConfig{Registry: reg}); err != nil {
			return fmt.Errorf("logout %s: %w", reg.Name, err)
		}
	}
	return nil
}
