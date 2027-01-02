package registrydo_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/plugin/registry"
	registrydo "github.com/GoCodeAlone/workflow/plugins/registry-do"
)

func TestDOProviderGuardedPreflight(t *testing.T) {
	p, ok := registrydo.New().(registry.GuardedPushPreflightProvider)
	if !ok {
		t.Fatal("registered provider has no guarded push preflight")
	}
	cfg := registry.ProviderConfig{Registry: config.CIRegistry{Name: "release", Type: "do", Path: "registry.digitalocean.com/fixture"}}
	req := registry.GuardedPushRequest{
		ConfigDir: filepath.Join(t.TempDir(), "not-present"),
		ImageRef:  cfg.Registry.Path + "/service:reviewed",
		DaemonID:  "fixture-daemon", ImageID: "sha256:" + strings.Repeat("a", 64),
	}
	// This deliberately absent directory is not opened by pure preflight.
	// Actual PushGuarded must still establish physical local custody.
	if err := p.ValidateGuardedPush(cfg, req); err != nil {
		t.Fatal("valid destination rejected")
	}
	for _, name := range []string{"foreign_host", "wrong_registry", "auth_override", "empty_tag", "bad_image_id"} {
		t.Run(name, func(t *testing.T) {
			candidate, request := cfg, req
			switch name {
			case "foreign_host":
				candidate.Registry.Path = "foreign.invalid/fixture"
				request.ImageRef = candidate.Registry.Path + "/service:reviewed"
			case "wrong_registry":
				request.ImageRef = "registry.digitalocean.com/other/service:reviewed"
			case "auth_override":
				candidate.Registry.Auth = &config.CIRegistryAuth{Env: "FIXTURE_UNUSED"}
			case "empty_tag":
				request.ImageRef = candidate.Registry.Path + "/service:"
			case "bad_image_id":
				request.ImageID = "not-digest"
			}
			var failure registry.GuardedPushFailure
			if err := p.ValidateGuardedPush(candidate, request); !errors.As(err, &failure) || !failure.Valid() || failure.Attempted {
				t.Fatal("invalid destination was not refused before effects")
			}
		})
	}
}
