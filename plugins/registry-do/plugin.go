// Package registrydo provides the DigitalOcean container registry provider.
package registrydo

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/GoCodeAlone/workflow/plugin/registry"
)

func init() {
	registry.Register(New())
}

// DOProvider implements registry.RegistryProvider for DigitalOcean Container Registry.
type DOProvider struct{}

// New returns a new DOProvider.
func New() registry.RegistryProvider { return &DOProvider{} }

func (d *DOProvider) Name() string { return "do" }

func (d *DOProvider) Login(ctx registry.Context, cfg registry.ProviderConfig) error {
	token, err := resolveToken(cfg)
	if err != nil {
		return err
	}

	args := []string{"registry", "login", "--expiry-seconds", "3600"}
	if ctx.DryRun() {
		fmt.Fprintf(ctx.Out(), "[dry-run] DIGITALOCEAN_TOKEN=<token> doctl %s\n",
			joinArgs(args))
		return nil
	}

	cmd := exec.CommandContext(ctx, "doctl", args...) //nolint:gosec
	cmd.Env = append(os.Environ(), "DIGITALOCEAN_TOKEN="+token)
	cmd.Stdout = ctx.Out()
	cmd.Stderr = ctx.Out()
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("doctl registry login: %w", err)
	}
	return nil
}

func (d *DOProvider) Logout(ctx registry.Context, cfg registry.ProviderConfig) error {
	args := []string{"registry", "logout"}
	if ctx.DryRun() {
		fmt.Fprintf(ctx.Out(), "[dry-run] doctl %s\n", joinArgs(args))
		return nil
	}
	cmd := exec.CommandContext(ctx, "doctl", args...) //nolint:gosec // G204: command constructed from config, not user input
	cmd.Stdout = ctx.Out()
	cmd.Stderr = ctx.Out()
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("doctl registry logout: %w", err)
	}
	return nil
}

func (d *DOProvider) Push(ctx registry.Context, cfg registry.ProviderConfig, imageRef string) error {
	if ctx.DryRun() {
		fmt.Fprintf(ctx.Out(), "[dry-run] docker push %s\n", imageRef)
		return nil
	}
	cmd := exec.CommandContext(ctx, "docker", "push", imageRef) //nolint:gosec
	cmd.Stdout = ctx.Out()
	cmd.Stderr = ctx.Out()
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker push %s: %w", imageRef, err)
	}
	return nil
}

// PushGuarded retains the registered DO registry's exact image authority and
// shares its existing Docker transport, with explicit local custody and no
// implicit login, fallback, tag rewrite or retry.
func (d *DOProvider) PushGuarded(ctx registry.Context, cfg registry.ProviderConfig, req registry.GuardedPushRequest) (registry.GuardedPushReceipt, error) {
	if err := d.ValidateGuardedPush(cfg, req); err != nil {
		return registry.GuardedPushReceipt{}, err
	}
	const host = "registry.digitalocean.com"
	receipt, err := registry.RunGuardedDockerPush(ctx, req, host)
	if err != nil {
		return registry.GuardedPushReceipt{}, err
	}
	receipt.Provider = d.Name()
	return receipt, nil
}

// ValidateGuardedPush checks the same exact owner destination without effects.
// The transport still independently checks daemon/config/image custody at push.
func (d *DOProvider) ValidateGuardedPush(cfg registry.ProviderConfig, req registry.GuardedPushRequest) error {
	path := cfg.Registry.Path
	const host = "registry.digitalocean.com"
	name, ok := strings.CutPrefix(path, host+"/")
	if !ok || !doGuardedRegistryName.MatchString(name) || cfg.Registry.Auth != nil {
		return registry.NewGuardedPushFailure("invocation", "invalid_job", false)
	}
	rest, ok := strings.CutPrefix(req.ImageRef, path+"/")
	repo, tag, tagged := strings.Cut(rest, ":")
	if !ok || !tagged || len(repo) > 255 || !doGuardedRepository.MatchString(repo) || !doGuardedTag.MatchString(tag) {
		return registry.NewGuardedPushFailure("invocation", "invalid_job", false)
	}
	if !registry.ValidGuardedPushRequest(req) {
		return registry.NewGuardedPushFailure("invocation", "invalid_arguments", false)
	}
	return nil
}

var (
	doGuardedRegistryName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	doGuardedRepository   = regexp.MustCompile(`^[a-z0-9]+(?:[._-][a-z0-9]+)*(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)*$`)
	doGuardedTag          = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
)

var _ registry.GuardedPushPreflightProvider = (*DOProvider)(nil)

// Prune fails closed until repository-scoped retention can protect deployed and
// rollback digests and require approval of each irreversible deletion.
func (d *DOProvider) Prune(ctx registry.Context, cfg registry.ProviderConfig) error {
	ret := cfg.Registry.Retention
	if ret == nil {
		return nil
	}
	if err := validatePrunePath(cfg.Registry.Path); err != nil {
		return err
	}
	if ret.KeepLatest <= 0 {
		return fmt.Errorf("do registry %q: retention.keep_latest must be positive", cfg.Registry.Name)
	}
	if ret.UntaggedTTL != "" {
		return fmt.Errorf("do registry %q: retention.untagged_ttl is unsupported; registry-wide garbage collection cannot enforce repository scope or age", cfg.Registry.Name)
	}
	return fmt.Errorf("do registry %q: pruning disabled: repository-scoped garbage collection cannot protect deployed/rollback digests; explicit approval of each irreversible deletion is required", cfg.Registry.Name)
}

func resolveToken(cfg registry.ProviderConfig) (string, error) {
	if cfg.Registry.Auth == nil || cfg.Registry.Auth.Env == "" {
		return "", fmt.Errorf("do registry %q: auth.env is required", cfg.Registry.Name)
	}
	envVar := cfg.Registry.Auth.Env
	token := os.Getenv(envVar)
	if token == "" {
		return "", fmt.Errorf("do registry %q: env var %s is not set or empty", cfg.Registry.Name, envVar)
	}
	return token, nil
}

func joinArgs(args []string) string {
	out := ""
	for i, a := range args {
		if i > 0 {
			out += " "
		}
		out += a
	}
	return out
}
