package interfaces

import (
	"errors"
	"strings"
	"testing"
)

func TestExistingImageRolloutValidation(t *testing.T) {
	prior := "sha256:" + strings.Repeat("a", 64)
	next := "sha256:" + strings.Repeat("b", 64)
	req := ExistingImageRolloutRequest{Target: ResourceRef{Name: "app", Type: "infra.container_service", ProviderID: "explicit-id"}, ExpectedActiveDeploymentID: "active-id", ComponentKind: "service", ComponentName: "server", Repository: "ghcr.io/example/server", ExpectedTag: "old", ExpectedActiveDigest: prior, NewDigest: next}
	if err := req.Validate(); err != nil {
		t.Fatal(err)
	}
	withPort := req
	withPort.Repository = "registry.example:5000/org/app"
	if err := withPort.Validate(); err != nil {
		t.Fatalf("valid registry port refused: %v", err)
	}
	for _, tc := range []struct {
		name   string
		change func(*ExistingImageRolloutRequest)
	}{
		{"missing id", func(r *ExistingImageRolloutRequest) { r.Target.ProviderID = "" }},
		{"missing component", func(r *ExistingImageRolloutRequest) { r.ComponentName = "" }},
		{"missing expected selector", func(r *ExistingImageRolloutRequest) { r.ExpectedTag = "" }},
		{"ambiguous selector", func(r *ExistingImageRolloutRequest) { r.ExpectedDigest = prior }},
		{"tagged repository", func(r *ExistingImageRolloutRequest) { r.Repository = "registry.example/app:tag" }},
		{"tagged short repository", func(r *ExistingImageRolloutRequest) { r.Repository = "app:tag" }},
		{"tagged repository with port", func(r *ExistingImageRolloutRequest) { r.Repository = "registry.example:5000/org/app:tag" }},
		{"invalid expected tag", func(r *ExistingImageRolloutRequest) { r.ExpectedTag = "bad!tag" }},
		{"overlong expected tag", func(r *ExistingImageRolloutRequest) { r.ExpectedTag = strings.Repeat("a", 129) }},
		{"mutable target", func(r *ExistingImageRolloutRequest) { r.NewDigest = "latest" }},
		{"missing observed digest", func(r *ExistingImageRolloutRequest) { r.ExpectedActiveDigest = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := req
			tc.change(&bad)
			if !errors.Is(bad.Validate(), ErrValidation) {
				t.Fatal("invalid request accepted")
			}
		})
	}
	result := ExistingImageRolloutResult{Status: ExistingImageRolloutConfirmed, PreviousDeploymentID: "active-id", DeploymentID: "new-id", ImageDigest: next}
	if err := result.ValidateFor(req); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*ExistingImageRolloutResult)
	}{
		{"wrong prior", func(r *ExistingImageRolloutResult) { r.PreviousDeploymentID = "other" }},
		{"wrong digest", func(r *ExistingImageRolloutResult) { r.ImageDigest = prior }},
		{"old deployment", func(r *ExistingImageRolloutResult) { r.DeploymentID = r.PreviousDeploymentID }},
		{"missing deployment", func(r *ExistingImageRolloutResult) { r.DeploymentID = "" }},
		{"unknown status", func(r *ExistingImageRolloutResult) { r.Status = "success" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := result
			tc.change(&bad)
			if !errors.Is(bad.ValidateFor(req), ErrValidation) {
				t.Fatal("invalid receipt accepted")
			}
		})
	}
}
