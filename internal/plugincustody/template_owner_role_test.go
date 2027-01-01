package plugincustody

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestExplicitTemplateRoleStructuralBoundary(t *testing.T) {
	role := TemplateOwnerRole{
		Repository: "example/workflow-plugin-fixture", Catalog: "fixture", Artifact: "workflow-plugin-fixture",
		Stamp:           TemplateStampGoReleaserVersioned,
		VersionedPolicy: &VersionedTemplatePolicy{Platforms: []TemplatePlatform{{OS: "linux", Arch: "amd64"}}, SourceDownloadVersion: "0.2.12"},
		MemberPolicy: &TemplateMemberPolicy{
			Required:    []TemplateArchiveMember{{Name: "plugin.json", Mode: 0644}},
			Executables: []TemplateExecutableMember{{Platform: TemplatePlatform{OS: "linux", Arch: "amd64"}, Name: "workflow-plugin-fixture", Mode: 0755}},
		},
	}
	if err := ValidateTemplateOwnerRole(role); err != nil {
		t.Fatal(err)
	}
	if _, ok := RegisteredTemplateOwner(role.Repository); ok {
		t.Fatal("structural validation registered a publisher")
	}
	for _, legacy := range legacyRegisteredTemplateOwners() {
		if err := ValidateTemplateOwnerRole(legacy); err != nil {
			t.Fatal(err)
		}
		changed := legacy
		changed.VersionedPolicy = role.VersionedPolicy
		if err := ValidateTemplateOwnerRole(changed); err == nil {
			t.Fatal("legacy owner policy overridden")
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*TemplateOwnerRole)
	}{
		{"legacy repository alias", func(r *TemplateOwnerRole) { r.Repository = "gocodealone/workflow-plugin-agent" }},
		{"legacy catalog alias", func(r *TemplateOwnerRole) { r.Catalog = "GitHub" }},
		{"missing policy", func(r *TemplateOwnerRole) { r.VersionedPolicy = nil }},
		{"missing member policy", func(r *TemplateOwnerRole) { r.MemberPolicy = nil }},
		{"wrong stamp", func(r *TemplateOwnerRole) { r.Stamp = TemplateStampDirectoryOnly }},
		{"wrong repo", func(r *TemplateOwnerRole) { r.Repository = "example/../other" }},
		{"wrong profile", func(r *TemplateOwnerRole) { r.CatalogProfile = "unknown" }},
		{"wrong artifact", func(r *TemplateOwnerRole) { r.Artifact = "../outside" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := role
			tc.change(&bad)
			if err := ValidateTemplateOwnerRole(bad); err == nil {
				t.Fatal("invalid declaration admitted")
			}
		})
	}
}

func TestExplicitTemplateRolePublicMetadataPrivateSeam(t *testing.T) {
	const repo = "example/workflow-plugin-fixture"
	const tag = "v1.2.3"
	const source = `{"name":"workflow-plugin-fixture","version":"0.0.0","repository":"https://github.com/example/workflow-plugin-fixture","downloads":[{"os":"linux","arch":"amd64","url":"https://github.com/example/workflow-plugin-fixture/releases/download/v0.2.12/workflow-plugin-fixture_0.2.12_linux_amd64.tar.gz"}]}`
	role := TemplateOwnerRole{
		Repository: repo, Catalog: "fixture", Artifact: "workflow-plugin-fixture", Stamp: TemplateStampGoReleaserVersioned,
		VersionedPolicy: &VersionedTemplatePolicy{Platforms: []TemplatePlatform{{OS: "linux", Arch: "amd64"}}, SourceDownloadVersion: "0.2.12"},
		MemberPolicy: &TemplateMemberPolicy{
			Required:    []TemplateArchiveMember{{Name: "plugin.json", Mode: 0644}},
			Executables: []TemplateExecutableMember{{Platform: TemplatePlatform{OS: "linux", Arch: "amd64"}, Name: "workflow-plugin-fixture", Mode: 0755}},
		},
	}
	commit := strings.Repeat("a", 40)
	blob := metadataFixtureSHA("blob", []byte(source))
	blobBytes, err := hex.DecodeString(blob)
	if err != nil {
		t.Fatal(err)
	}
	tree := metadataFixtureSHA("tree", append([]byte("100644 plugin.json\x00"), blobBytes...))
	prefix := "/repos/" + repo
	js := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	asset := func(id int, name string) map[string]any {
		return map[string]any{"id": id, "name": name, "size": 1, "digest": "sha256:" + strings.Repeat("d", 64), "browser_download_url": "https://github.com/" + repo + "/releases/download/" + tag + "/" + name}
	}
	assets := []map[string]any{asset(1, "workflow-plugin-fixture_1.2.3_linux_amd64.tar.gz"), asset(2, "checksums.txt")}
	responses := map[string]string{
		prefix + "/git/ref/tags/" + tag:                    js(map[string]any{"ref": "refs/tags/" + tag, "object": map[string]any{"type": "commit", "sha": commit}}),
		prefix + "/git/commits/" + commit:                  js(map[string]any{"sha": commit, "tree": map[string]any{"sha": tree}, "verification": map[string]any{"verified": true, "reason": "valid"}}),
		prefix + "/git/trees/" + tree:                      js(map[string]any{"sha": tree, "truncated": false, "tree": []map[string]any{{"path": "plugin.json", "mode": "100644", "type": "blob", "sha": blob}}}),
		prefix + "/git/blobs/" + blob:                      js(map[string]any{"sha": blob, "size": len(source), "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(source))}),
		prefix + "/releases/tags/" + tag:                   js(map[string]any{"id": 88, "tag_name": tag, "target_commitish": "main", "draft": false, "prerelease": false, "immutable": true, "assets": assets}),
		prefix + "/releases/88/assets?per_page=100&page=1": js(assets),
	}
	tr, calls := metadataFixtureTransport(t, responses, "")
	if _, err := readPublicTemplateMetadata(t.Context(), repo, tag, tr); err == nil || calls.Load() != 0 {
		t.Fatal("legacy metadata reader self-authorized new declaration")
	}
	got, err := readPublicTemplateMetadataForRole(t.Context(), role, tag, tr)
	if err != nil || calls.Load() != 6 || got.BlobSHA != blob || got.TreeSHA != tree || got.SourceDigest != digest([]byte(source)) || len(got.Release.Assets) != 2 {
		t.Fatalf("explicit role metadata custody: calls=%d err=%v", calls.Load(), err)
	}
	bad := role
	bad.VersionedPolicy = &VersionedTemplatePolicy{Platforms: role.VersionedPolicy.Platforms, SourceDownloadVersion: "0.2.11"}
	if _, err := readPublicTemplateMetadataForRole(t.Context(), bad, tag, tr); err == nil || calls.Load() != 10 {
		t.Fatalf("wrong source policy reached release request: calls=%d err=%v", calls.Load(), err)
	}
}
