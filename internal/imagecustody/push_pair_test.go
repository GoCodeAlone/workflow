package imagecustody

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/plugin/registry"
)

type pairFixtureProvider struct {
	name                string
	validations, pushes []string
	configs             []registry.ProviderConfig
	requests            []registry.GuardedPushRequest
	refuseImage         string
	failAt              int
	badReceipt          bool
	fail                error
}

func (p *pairFixtureProvider) Name() string { return p.name }
func (*pairFixtureProvider) Login(registry.Context, registry.ProviderConfig) error {
	panic("unexpected login")
}
func (*pairFixtureProvider) Logout(registry.Context, registry.ProviderConfig) error {
	panic("unexpected logout")
}
func (*pairFixtureProvider) Push(registry.Context, registry.ProviderConfig, string) error {
	panic("ordinary push")
}
func (*pairFixtureProvider) Prune(registry.Context, registry.ProviderConfig) error {
	panic("unexpected prune")
}

func (p *pairFixtureProvider) ValidateGuardedPush(_ registry.ProviderConfig, req registry.GuardedPushRequest) error {
	p.validations = append(p.validations, req.ImageRef)
	if req.ImageRef == p.refuseImage {
		return registry.NewGuardedPushFailure("invocation", "invalid_job", false)
	}
	return nil
}

func (p *pairFixtureProvider) PushGuarded(_ registry.Context, cfg registry.ProviderConfig, req registry.GuardedPushRequest) (registry.GuardedPushReceipt, error) {
	p.pushes = append(p.pushes, req.ImageRef)
	p.configs = append(p.configs, cfg)
	p.requests = append(p.requests, req)
	if p.failAt == len(p.pushes) && p.fail != nil {
		return registry.GuardedPushReceipt{}, p.fail
	}
	receipt := registry.GuardedPushReceipt{Version: "workflow.registry-guarded-push.v1", Provider: p.name,
		ImageRef: req.ImageRef, ManifestDigest: digest([]byte(req.ImageRef)), DaemonID: req.DaemonID, ImageID: req.ImageID}
	if p.failAt == len(p.pushes) && p.badReceipt {
		receipt.ImageID = digest([]byte("foreign"))
	}
	return receipt, nil
}

func pairFixture(t *testing.T) (Expected, []byte, *config.CIConfig, []PairDestination, []PairDestination, []PairLocalImage, *pairFixtureProvider) {
	t.Helper()
	expected, artifact := fixtureBundle(t, nil, nil)
	provider := &pairFixtureProvider{name: "imagecustody-pair-fixture"}
	registry.Register(provider)
	approved := []PairDestination{
		{Role: "app", Container: "service", Registry: "release", Provider: provider.Name(), RegistryPath: "registry.example.invalid/project", Tag: "reviewed"},
		{Role: "migrate", Container: "migration", Registry: "release", Provider: provider.Name(), RegistryPath: "registry.example.invalid/project", Tag: "reviewed"},
	}
	ci := &config.CIConfig{
		Registries: []config.CIRegistry{{Name: "release", Type: provider.Name(), Path: approved[0].RegistryPath}},
		Build: &config.CIBuildConfig{Containers: []config.CIContainerTarget{
			{Name: "service", Tag: "reviewed", PushTo: []string{"release"}},
			{Name: "migration", Tag: "reviewed", PushTo: []string{"release"}},
			{Name: "unselected", External: true},
		}},
	}
	local := make([]PairLocalImage, 2)
	for i, destination := range approved {
		witness := []Witness{expected.App, expected.Migrate}[i]
		local[i] = PairLocalImage{
			Destination: destination, ConfigDigest: witness.Config,
			Request: registry.GuardedPushRequest{
				ConfigDir: filepath.Join(t.TempDir(), "config"), DaemonID: "fixture-daemon",
				ImageRef: destination.RegistryPath + "/" + destination.Container + ":" + destination.Tag,
				ImageID:  digest([]byte(destination.Role + "-actual-image-id")),
			},
		}
	}
	return expected, artifact, ci, approved, append([]PairDestination(nil), approved...), local, provider
}

func TestPairPushPreflightRejectsWholePlan(t *testing.T) {
	for _, name := range []string{
		"wrong_artifact", "missing_selection", "extra_selection", "duplicate_role", "swapped_destination",
		"external_target", "missing_target", "duplicate_target", "extra_push_destination",
		"wrong_provider", "unregistered_owner", "owner_without_preflight", "duplicate_registry", "invalid_second_request", "wrong_second_local_config",
		"unapproved_registry_api_base", "unapproved_registry_auth", "unapproved_registry_retention",
		"duplicate_local_role", "owner_refuses_second",
	} {
		t.Run(name, func(t *testing.T) {
			expected, artifact, ci, approved, selected, local, provider := pairFixture(t)
			switch name {
			case "wrong_artifact":
				expected.ArtifactDigest = digest([]byte("foreign"))
			case "missing_selection":
				selected = selected[:1]
			case "extra_selection":
				selected = append(selected, selected[0])
			case "duplicate_role":
				selected[1] = selected[0]
			case "swapped_destination":
				selected[0].Container, selected[1].Container = selected[1].Container, selected[0].Container
			case "external_target":
				ci.Build.Containers[1].External = true
			case "missing_target":
				ci.Build.Containers = ci.Build.Containers[:1]
			case "duplicate_target":
				ci.Build.Containers = append(ci.Build.Containers, ci.Build.Containers[1])
			case "extra_push_destination":
				ci.Build.Containers[1].PushTo = append(ci.Build.Containers[1].PushTo, "other")
			case "wrong_provider":
				ci.Registries[0].Type = "unregistered-fixture-provider"
			case "unregistered_owner":
				ci.Registries[0].Type = "unregistered-fixture-provider"
				for i := range approved {
					approved[i].Provider = ci.Registries[0].Type
					selected[i].Provider = ci.Registries[0].Type
					local[i].Destination.Provider = ci.Registries[0].Type
				}
			case "owner_without_preflight":
				registry.Register(&struct {
					registry.RegistryProvider
					registry.GuardedPushProvider
				}{provider, provider})
			case "unapproved_registry_api_base":
				ci.Registries[0].APIBaseURL = "https://foreign.invalid"
			case "unapproved_registry_auth":
				ci.Registries[0].Auth = &config.CIRegistryAuth{Env: "UNAPPROVED_FIXTURE"}
			case "unapproved_registry_retention":
				ci.Registries[0].Retention = &config.CIRegistryRetention{KeepLatest: 1}
			case "duplicate_registry":
				ci.Registries = append(ci.Registries, ci.Registries[0])
			case "invalid_second_request":
				local[1].Request.ImageID = "not-a-digest"
			case "wrong_second_local_config":
				local[1].ConfigDigest = expected.App.Config
			case "duplicate_local_role":
				local[1] = local[0]
			case "owner_refuses_second":
				provider.refuseImage = local[1].Request.ImageRef
			}
			plan, err := PreparePairPush(bytes.NewReader(artifact), expected, defaultLimits(), ci, approved, selected, local)
			if !errors.Is(err, ErrPairPushUnproved) || plan != nil || len(provider.pushes) != 0 {
				t.Fatal("invalid whole plan retained dispatch authority")
			}
			if name == "owner_refuses_second" && len(provider.validations) != 2 {
				t.Fatal("second registered-owner preflight not exercised")
			}
		})
	}
}

func TestPairPushUsesVerifiedCaptureOneShot(t *testing.T) {
	for _, name := range []string{"both_receipts", "first_refused", "first_joined_ambiguous", "first_wrapped_refusal", "second_unknown", "second_bad_receipt"} {
		t.Run(name, func(t *testing.T) {
			expected, artifact, ci, approved, selected, local, provider := pairFixture(t)
			switch name {
			case "first_refused":
				provider.failAt, provider.fail = 1, registry.NewGuardedPushFailure("local_image", "identity_mismatch", false)
			case "first_joined_ambiguous":
				provider.failAt, provider.fail = 1, errors.Join(
					registry.NewGuardedPushFailure("local_image", "identity_mismatch", false),
					registry.NewGuardedPushFailure("push", "transport", true))
			case "first_wrapped_refusal":
				provider.failAt, provider.fail = 1, fmt.Errorf("opaque wrapper: %w", registry.NewGuardedPushFailure("local_image", "identity_mismatch", false))
			case "second_unknown":
				provider.failAt, provider.fail = 2, errors.New("private raw provider error")
			case "second_bad_receipt":
				provider.failAt, provider.badReceipt = 2, true
			}
			// Input ordering is not destination authority; roles are explicit.
			selected[0], selected[1] = selected[1], selected[0]
			local[0], local[1] = local[1], local[0]
			plan, err := PreparePairPush(bytes.NewReader(artifact), expected, defaultLimits(), ci, approved, selected, local)
			if err != nil || plan == nil || len(provider.validations) != 2 || len(provider.pushes) != 0 {
				t.Fatal("exact guarded pair not prepared")
			}
			// Caller mutations do not change the retained plan or its one-shot
			// state, even if the opaque plan value itself is copied.
			ci.Registries[0].Path = "foreign.invalid"
			selected[0].Tag = "foreign"
			local[0].Request.ImageRef = "foreign.invalid/image:tag"
			copyOfPlan := *plan
			result, err := plan.PushOnce(context.Background())
			if result.Source != expected.Source || result.CaptureID != expected.CaptureID ||
				result.ArtifactID != expected.ArtifactID || result.ArtifactDigest != expected.ArtifactDigest || result.ArtifactSize != expected.ArtifactSize ||
				len(provider.pushes) == 0 || provider.pushes[0] != "registry.example.invalid/project/service:reviewed" ||
				provider.configs[0].Registry.Path != approved[0].RegistryPath ||
				provider.requests[0].ImageID != digest([]byte("app-actual-image-id")) {
				t.Fatal("verified bundle / first destination custody lost")
			}
			if name == "first_refused" {
				if !errors.Is(err, ErrPairPushUnproved) || len(provider.pushes) != 1 ||
					result.Observations[0].Disposition != PairPushRefusedBeforeEffect ||
					result.Observations[1].Disposition != PairPushNotAttempted {
					t.Fatal("refused first push did not stop pair")
				}
			} else if name == "first_joined_ambiguous" || name == "first_wrapped_refusal" {
				if !errors.Is(err, ErrPairPushUnproved) || len(provider.pushes) != 1 ||
					result.Observations[0].Disposition != PairPushUnknown || result.Observations[0].Receipt != nil ||
					result.Observations[1].Disposition != PairPushNotAttempted {
					t.Fatal("ambiguous wrapper was misclassified or pair continued")
				}
			} else if name == "both_receipts" {
				if err != nil || len(provider.pushes) != 2 ||
					result.Observations[0].Disposition != PairPushReceiptUnverified ||
					result.Observations[1].Disposition != PairPushReceiptUnverified ||
					result.Observations[0].Receipt == nil || result.Observations[1].Receipt == nil {
					t.Fatal("valid receipt pair not retained as unverified")
				}
			} else {
				if !errors.Is(err, ErrPairPushUnproved) || len(provider.pushes) != 2 ||
					result.Observations[0].Disposition != PairPushReceiptUnverified ||
					result.Observations[0].Receipt == nil || result.Observations[1].Disposition != PairPushUnknown ||
					result.Observations[1].Receipt != nil {
					t.Fatal("partial/unknown custody lost")
				}
			}
			if len(provider.pushes) == 2 && (provider.pushes[1] != "registry.example.invalid/project/migration:reviewed" || provider.configs[1].Registry.Path != approved[1].RegistryPath || provider.requests[1].ImageID != digest([]byte("migrate-actual-image-id"))) {
				t.Fatal("second exact destination changed")
			}
			before := len(provider.pushes)
			if _, err := plan.PushOnce(context.Background()); !errors.Is(err, ErrPairPushUnproved) {
				t.Fatal("pair replay admitted")
			}
			if _, err := copyOfPlan.PushOnce(context.Background()); !errors.Is(err, ErrPairPushUnproved) || len(provider.pushes) != before {
				t.Fatal("copied pair replay admitted")
			}
		})
	}
}
