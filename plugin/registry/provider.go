// Package registry defines the RegistryProvider interface and global registry.
package registry

import (
	"context"
	"fmt"
	"io"
	"sync"

	"github.com/GoCodeAlone/workflow/config"
)

// Context carries request-scoped values for registry operations.
type Context struct {
	context.Context
	out    io.Writer
	dryRun bool
}

// NewContext creates a Context with an output writer and dry-run flag.
func NewContext(parent context.Context, out io.Writer, dryRun bool) Context {
	return Context{Context: parent, out: out, dryRun: dryRun}
}

// Out returns the output writer.
func (c Context) Out() io.Writer { return c.out }

// DryRun returns whether this is a dry-run invocation.
func (c Context) DryRun() bool { return c.dryRun }

// ProviderConfig carries the registry config for a single operation.
type ProviderConfig struct {
	Registry config.CIRegistry
}

// RegistryProvider is implemented by each container registry backend.
type RegistryProvider interface {
	Name() string
	Login(ctx Context, cfg ProviderConfig) error
	Logout(ctx Context, cfg ProviderConfig) error
	Push(ctx Context, cfg ProviderConfig, imageRef string) error
	Prune(ctx Context, cfg ProviderConfig) error
}

// GuardedPushRequest is an opt-in, exact locally owned Docker push. ImageID
// is the daemon's inspected identity (not necessarily the image config hash).
// A caller must independently verify the published manifest/qualified config.
type GuardedPushRequest struct {
	ConfigDir string
	ImageRef  string
	DaemonID  string
	ImageID   string
}

type GuardedPushReceipt struct {
	Version        string `json:"version"`
	Provider       string `json:"provider"`
	ImageRef       string `json:"image_ref"`
	ManifestDigest string `json:"manifest_digest"`
	DaemonID       string `json:"daemon_id"`
	ImageID        string `json:"image_id"`
}

type GuardedPushFailure struct {
	Version   string `json:"version"`
	Stage     string `json:"stage"`
	Category  string `json:"category"`
	Attempted bool   `json:"attempted"`
}

func (e GuardedPushFailure) Error() string {
	return "guarded registry push refused: " + e.Stage + ":" + e.Category
}

func (e GuardedPushFailure) Valid() bool {
	if e.Version != "workflow.registry-guarded-push-refusal.v1" {
		return false
	}
	switch e.Stage {
	case "invocation":
		return !e.Attempted && (e.Category == "invalid_arguments" || e.Category == "unregistered_provider" || e.Category == "invalid_job" || e.Category == "config_unavailable")
	case "config":
		return !e.Attempted && e.Category == "unproved"
	case "daemon", "local_image":
		return !e.Attempted && (e.Category == "unavailable" || e.Category == "identity_mismatch")
	case "push":
		if !e.Attempted {
			return false
		}
		switch e.Category {
		case "deadline", "output_limit", "daemon_transport", "authorization", "transport", "local_image", "rate_limit", "child_failed":
			return true
		}
	case "receipt":
		return e.Attempted && (e.Category == "invalid" || e.Category == "config_changed")
	}
	return false
}

func NewGuardedPushFailure(stage, category string, attempted bool) GuardedPushFailure {
	return GuardedPushFailure{Version: "workflow.registry-guarded-push-refusal.v1", Stage: stage, Category: category, Attempted: attempted}
}

// GuardedPushProvider is optional. It must never fall back to ordinary Push
// on a refusal or ambiguous result, and must attempt at most one push.
type GuardedPushProvider interface {
	PushGuarded(Context, ProviderConfig, GuardedPushRequest) (GuardedPushReceipt, error)
}

// GuardedPushPreflightProvider adds an effect-free validation of the exact
// provider destination and request. It must not perform I/O, inspect a daemon,
// authenticate, mutate, or dispatch a push. A multi-target owner uses it to
// reject an invalid complete plan before any effect; PushGuarded still
// revalidates ownership at dispatch. Existing single-push implementations
// and ordinary providers need not implement this optional contract.
type GuardedPushPreflightProvider interface {
	GuardedPushProvider
	ValidateGuardedPush(ProviderConfig, GuardedPushRequest) error
}

var (
	mu        sync.RWMutex
	providers = map[string]RegistryProvider{}
)

// Register adds p to the global registry. Safe to call from init().
func Register(p RegistryProvider) {
	mu.Lock()
	defer mu.Unlock()
	providers[p.Name()] = p
}

// Get returns the provider registered under name.
func Get(name string) (RegistryProvider, bool) {
	mu.RLock()
	defer mu.RUnlock()
	p, ok := providers[name]
	return p, ok
}

// List returns all registered providers.
func List() []RegistryProvider {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]RegistryProvider, 0, len(providers))
	for _, p := range providers {
		out = append(out, p)
	}
	return out
}

// ErrNotImplemented is returned by stub providers.
var ErrNotImplemented = fmt.Errorf("not implemented")
