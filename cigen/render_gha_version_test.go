package cigen_test

import (
	"encoding/json"
	"testing"

	"github.com/GoCodeAlone/workflow/cigen"
)

func TestGHAExplicitInstallerContract(t *testing.T) {
	digest := json.RawMessage(`"` + gha367Digest + `"`)
	target := json.RawMessage(`{"os":"linux","arch":"amd64"}`)
	for _, tc := range []struct {
		name, version string
		sha, platform json.RawMessage
	}{
		{"moving_branch", "main", digest, target},
		{"short_tag", "v0.96", digest, target},
		{"unprefixed", "0.96.2", digest, target},
		{"invalid_semver", "v0.096.2", digest, target},
		{"non_string", "v0.96.2", json.RawMessage(`42`), target},
		{"extra_target_constraint", "v0.96.2", digest, json.RawMessage(`{"os":"linux","arch":"amd64","variant":"v3"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := gha367Plan(t, tc.version, tc.sha, tc.platform)
			files, err := cigen.RenderGitHubActions(plan)
			if !gha367ProvenanceError(err) || len(files) != 0 {
				t.Fatalf("expected installer refusal before output, got %d files and %v", len(files), err)
			}
		})
	}
}
