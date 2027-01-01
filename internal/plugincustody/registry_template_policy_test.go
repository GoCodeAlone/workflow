package plugincustody

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

func registryTemplatePolicyFixture() registryTemplatePolicyWire {
	role := func(catalog, repo, artifact, id string) registryTemplateRoleWire {
		return registryTemplateRoleWire{
			Catalog: catalog, PublisherRepository: repo, PublisherRepositoryID: id, PublisherOwnerID: "45",
			Artifact: artifact, MetadataFile: "plugin.json", CatalogProfile: "public", Stamp: "goreleaser-versioned",
			SourceDownloadVersion: "0.2.12",
			Platforms: []registryTemplatePlatformWire{
				{OS: "linux", Arch: "amd64", Executable: registryTemplateExecutableWire{Path: artifact, Mode: "0755"}},
				{OS: "windows", Arch: "amd64", Executable: registryTemplateExecutableWire{Path: artifact + ".exe", Mode: "0644"}},
			},
			RequiredMembers: []registryTemplateMemberWire{
				{Path: "LICENSE", Kind: "regular", Mode: "0644"},
				{Path: "plugin.json", Kind: "regular", Mode: "0644"},
			},
		}
	}
	return registryTemplatePolicyWire{
		Schema: registryTemplatePolicySchema, Registry: canonicalTemplateRegistryIdentity(),
		Roles: []registryTemplateRoleWire{
			role("fixture-a", "example/workflow-plugin-a", "workflow-plugin-a", "101"),
			role("fixture-b", "example/workflow-plugin-b", "workflow-plugin-b", "102"),
		},
	}
}

func registryTemplatePolicyBytes(t *testing.T, wire registryTemplatePolicyWire) []byte {
	t.Helper()
	raw, err := canonicalRegistryTemplatePolicyValue(wire)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func registryTemplatePolicyFixtureObservation(t *testing.T, raw []byte) registryTemplatePolicyObservation {
	t.Helper()
	blob := metadataFixtureSHA("blob", raw)
	blobBytes, err := hex.DecodeString(blob)
	if err != nil {
		t.Fatal(err)
	}
	tree := metadataFixtureSHA("tree", append([]byte("100644 "+registryTemplatePolicyPath+"\x00"), blobBytes...))
	return registryTemplatePolicyObservation{
		Registry: canonicalTemplateRegistryIdentity(), BaseCommit: strings.Repeat("a", 40), BaseTree: tree,
		RootTree:    map[string]any{"sha": tree, "truncated": false, "tree": []any{map[string]any{"path": registryTemplatePolicyPath, "mode": "100644", "type": "blob", "sha": blob}}},
		PolicyBytes: raw,
	}
}

func TestCanonicalRegistryTemplatePolicyRoles(t *testing.T) {
	wire := registryTemplatePolicyFixture()
	raw := registryTemplatePolicyBytes(t, wire)
	parsed, err := parseRegistryTemplateOwnerPolicy(raw)
	if err != nil || len(parsed.Roles) != 2 {
		t.Fatalf("parse exact two declared roles: %v", err)
	}
	for i, declaration := range parsed.Roles {
		role, err := declaration.typedRole()
		if err != nil || role.Repository != wire.Roles[i].PublisherRepository || role.CatalogProfile != "" ||
			len(role.VersionedPolicy.Platforms) != 2 || len(role.MemberPolicy.Executables) != 2 {
			t.Fatalf("typed policy role %d: %+v %v", i, role, err)
		}
		if _, ok := RegisteredTemplateOwner(role.Repository); ok {
			t.Fatal("parse registered a publisher")
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*registryTemplatePolicyWire)
	}{
		{"wrong schema", func(w *registryTemplatePolicyWire) { w.Schema = "unknown" }},
		{"foreign registry", func(w *registryTemplatePolicyWire) { w.Registry.Repository = "example/other" }},
		{"registry owner mismatch", func(w *registryTemplatePolicyWire) { w.Registry.OwnerID = "1" }},
		{"non-main", func(w *registryTemplatePolicyWire) { w.Registry.Ref = "refs/heads/other" }},
		{"wrong profile", func(w *registryTemplatePolicyWire) { w.Roles[0].CatalogProfile = "private-public-source" }},
		{"wrong metadata", func(w *registryTemplatePolicyWire) { w.Roles[0].MetadataFile = "other.json" }},
		{"wrong stamp", func(w *registryTemplatePolicyWire) { w.Roles[0].Stamp = "directory" }},
		{"noncanonical publisher ID", func(w *registryTemplatePolicyWire) { w.Roles[0].PublisherRepositoryID = "0101" }},
		{"duplicate publisher ID alias", func(w *registryTemplatePolicyWire) {
			w.Roles[1].PublisherRepositoryID = w.Roles[0].PublisherRepositoryID
		}},
		{"publisher name alias", func(w *registryTemplatePolicyWire) {
			w.Roles[1].PublisherRepository = strings.ToUpper(w.Roles[0].PublisherRepository)
		}},
		{"catalog duplicate", func(w *registryTemplatePolicyWire) { w.Roles[1].Catalog = w.Roles[0].Catalog }},
		{"catalog case alias", func(w *registryTemplatePolicyWire) { w.Roles[1].Catalog = strings.ToUpper(w.Roles[0].Catalog) }},
		{"legacy alias", func(w *registryTemplatePolicyWire) {
			w.Roles[0].PublisherRepository = "gocodealone/workflow-plugin-agent"
		}},
		{"unsorted roles", func(w *registryTemplatePolicyWire) { w.Roles[0], w.Roles[1] = w.Roles[1], w.Roles[0] }},
		{"empty platform", func(w *registryTemplatePolicyWire) { w.Roles[0].Platforms = nil }},
		{"duplicate platform", func(w *registryTemplatePolicyWire) { w.Roles[0].Platforms[1] = w.Roles[0].Platforms[0] }},
		{"missing members", func(w *registryTemplatePolicyWire) { w.Roles[0].RequiredMembers = nil }},
		{"missing plugin manifest", func(w *registryTemplatePolicyWire) { w.Roles[0].RequiredMembers = w.Roles[0].RequiredMembers[:1] }},
		{"invalid mode", func(w *registryTemplatePolicyWire) { w.Roles[0].Platforms[0].Executable.Mode = "755" }},
		{"wrong executable", func(w *registryTemplatePolicyWire) { w.Roles[0].Platforms[1].Executable.Path = "not-exe" }},
		{"unsafe member", func(w *registryTemplatePolicyWire) { w.Roles[0].RequiredMembers[0].Path = "../outside" }},
		{"unknown source baseline", func(w *registryTemplatePolicyWire) { w.Roles[0].SourceDownloadVersion = "latest" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := registryTemplatePolicyFixture()
			tc.change(&bad)
			if _, err := parseRegistryTemplateOwnerPolicy(registryTemplatePolicyBytes(t, bad)); err == nil {
				t.Fatal("invalid declaration accepted")
			}
		})
	}
	for name, bad := range map[string][]byte{
		"duplicate field":   bytes.Replace(raw, []byte(`"schema":`), []byte(`"Schema":"registry-template-owner-policy.v1","schema":`), 1),
		"single case alias": bytes.Replace(raw, []byte(`"schema":`), []byte(`"Schema":`), 1),
		"unknown field":     bytes.Replace(raw, []byte(`"schema":`), []byte(`"extra":"x","schema":`), 1),
		"missing field":     bytes.Replace(raw, []byte(`"metadata_file":"plugin.json",`), nil, 1),
		"number identity":   bytes.Replace(raw, []byte(`"publisher_repository_id":"101"`), []byte(`"publisher_repository_id":101`), 1),
		"noncanonical":      append([]byte(" "), raw...),
		"trailing data":     append(bytes.Clone(raw), []byte("{}")...),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseRegistryTemplateOwnerPolicy(bad); err == nil {
				t.Fatal("invalid wire declaration accepted")
			}
		})
	}
}

func TestRegistryTemplatePolicyCandidateExactTrackedBinding(t *testing.T) {
	wire := registryTemplatePolicyFixture()
	raw := registryTemplatePolicyBytes(t, wire)
	obs := registryTemplatePolicyFixtureObservation(t, raw)
	bound, err := bindRegistryTemplatePolicyCandidate(obs, "fixture-a")
	if err != nil || bound.binding.BaseCommit != obs.BaseCommit || bound.binding.BaseTree != obs.BaseTree ||
		bound.binding.Path != registryTemplatePolicyPath || bound.binding.Blob != metadataFixtureSHA("blob", raw) ||
		bound.binding.PolicyDigest != digest(raw) || bound.binding.PublisherRepositoryID != "101" ||
		bound.binding.RoleDigest != digest(registryTemplatePolicyBytesForRole(t, wire.Roles[0])) {
		t.Fatalf("exact candidate binding invalid: %+v %v", bound.binding, err)
	}
	second, err := bindRegistryTemplatePolicyCandidate(obs, "fixture-b")
	if err != nil || second.binding.RoleDigest == bound.binding.RoleDigest || second.binding.PolicyDigest != bound.binding.PolicyDigest {
		t.Fatal("role not independently bound")
	}
	// This inert consistency helper is not a remote signed-main observation.
	// A syntactically valid different commit is separately bound; it cannot
	// replay the earlier independently reviewed binding, even for the same tree.
	changedCommit := obs
	changedCommit.BaseCommit = strings.Repeat("b", 40)
	replayed, err := bindRegistryTemplatePolicyCandidate(changedCommit, "fixture-a")
	if err != nil || replayed.binding == bound.binding {
		t.Fatal("same tree under different commit replayed old binding")
	}
	if _, err := bindRegistryTemplatePolicyCandidate(obs, "Fixture-a"); err == nil {
		t.Fatal("catalog alias accepted")
	}
	for _, tc := range []struct {
		name   string
		change func(*registryTemplatePolicyObservation)
	}{
		{"foreign caller", func(o *registryTemplatePolicyObservation) { o.Registry.Repository = "example/fake" }},
		{"wrong owner", func(o *registryTemplatePolicyObservation) { o.Registry.OwnerID = "1" }},
		{"malformed commit", func(o *registryTemplatePolicyObservation) { o.BaseCommit = "HEAD" }},
		{"different base tree", func(o *registryTemplatePolicyObservation) { o.BaseTree = strings.Repeat("c", 40) }},
		{"forged policy bytes", func(o *registryTemplatePolicyObservation) {
			o.PolicyBytes = bytes.Replace(o.PolicyBytes, []byte("0.2.12"), []byte("0.2.13"), 1)
		}},
		{"untracked policy", func(o *registryTemplatePolicyObservation) { o.RootTree["tree"] = []any{} }},
		{"symlink policy", func(o *registryTemplatePolicyObservation) {
			o.RootTree["tree"].([]any)[0].(map[string]any)["mode"] = "120000"
		}},
		{"path alias", func(o *registryTemplatePolicyObservation) {
			o.RootTree["tree"].([]any)[0].(map[string]any)["path"] = "Registry-template-owners.json"
		}},
		{"truncated tree", func(o *registryTemplatePolicyObservation) { o.RootTree["truncated"] = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := registryTemplatePolicyFixtureObservation(t, raw)
			tc.change(&bad)
			if _, err := bindRegistryTemplatePolicyCandidate(bad, "fixture-a"); err == nil {
				t.Fatal("invalid tracked policy observation accepted")
			}
		})
	}
}

func registryTemplatePolicyBytesForRole(t *testing.T, role registryTemplateRoleWire) []byte {
	t.Helper()
	raw, err := canonicalRegistryTemplatePolicyValue(role)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
