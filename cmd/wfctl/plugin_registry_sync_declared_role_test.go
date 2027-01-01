package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/internal/plugincustody"
)

func declaredTemplateRole() plugincustody.TemplateOwnerRole {
	role := plugincustody.TemplateOwnerRole{
		Repository: "example/workflow-plugin-fixture", Catalog: "fixture", Artifact: "workflow-plugin-fixture",
		Stamp: plugincustody.TemplateStampGoReleaserVersioned,
		VersionedPolicy: &plugincustody.VersionedTemplatePolicy{
			Platforms: []plugincustody.TemplatePlatform{
				{OS: "darwin", Arch: "amd64"}, {OS: "darwin", Arch: "arm64"},
				{OS: "linux", Arch: "amd64"}, {OS: "linux", Arch: "arm64"},
			},
			SourceDownloadVersion: "0.2.12",
		},
		MemberPolicy: &plugincustody.TemplateMemberPolicy{Required: []plugincustody.TemplateArchiveMember{
			{Name: "plugin.json", Mode: 0644}, {Name: "plugin.contracts.json", Mode: 0644}, {Name: "LICENSE", Mode: 0644},
		}},
	}
	for _, platform := range role.VersionedPolicy.Platforms {
		role.MemberPolicy.Executables = append(role.MemberPolicy.Executables, plugincustody.TemplateExecutableMember{Platform: platform, Name: role.Artifact, Mode: 0755})
	}
	return role
}

func declaredTemplateFullArchive(t *testing.T, role plugincustody.TemplateOwnerRole, manifest []byte, omitBinary bool) []byte {
	t.Helper()
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	for _, member := range role.MemberPolicy.Required {
		body := []byte("synthetic ordinary bytes")
		if member.Name == "plugin.json" {
			body = manifest
		}
		if err := tw.WriteHeader(&tar.Header{Name: member.Name, Mode: member.Mode, Size: int64(len(body)), Format: tar.FormatUSTAR}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if !omitBinary {
		body := []byte("synthetic nonexecuted bytes")
		executable := role.MemberPolicy.Executables[0]
		if err := tw.WriteHeader(&tar.Header{Name: executable.Name, Mode: executable.Mode, Size: int64(len(body)), Format: tar.FormatUSTAR}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func declaredTemplateFixture(t *testing.T, role plugincustody.TemplateOwnerRole, change string) (registrySyncTemplateMetadata, map[string][]byte) {
	t.Helper()
	const target = "1.2.3"
	origin := "https://github.com/" + role.Repository
	manifest := func(version, downloadVersion string) []byte {
		rows := []map[string]string{}
		for _, p := range role.VersionedPolicy.Platforms {
			name, ok := plugincustody.VersionedTemplateArchiveName(role.Artifact, downloadVersion, p.OS, p.Arch)
			if !ok {
				t.Fatal("invalid fixture platform")
			}
			rows = append(rows, map[string]string{"os": p.OS, "arch": p.Arch, "url": origin + "/releases/download/v" + downloadVersion + "/" + name})
		}
		raw, err := json.Marshal(map[string]any{"name": role.Artifact, "repository": origin, "version": version, "type": "external", "downloads": rows})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	source := manifest("0.0.0", role.VersionedPolicy.SourceDownloadVersion)
	stamped := manifest(target, target)
	sha := strings.Repeat("a", 40)
	m := registrySyncTemplateMetadata{Release: githubReleaseMetadata{ID: 123, TagName: "v" + target, TargetCommitish: "main", Immutable: true}, TagObjects: []registrySyncGitObject{{Type: "commit", SHA: sha}}, SourceSHA: sha, SourceManifest: source}
	bodies := map[string][]byte{}
	archive := declaredTemplateFullArchive(t, role, stamped, change == "missing_member")
	var checks strings.Builder
	add := func(name string, body []byte, checksum bool) {
		digest := registrySyncSHA256(body)
		m.Release.Assets = append(m.Release.Assets, githubReleaseAsset{ID: int64(len(m.Release.Assets) + 1), Name: name, Size: int64(len(body)), Digest: "sha256:" + digest, BrowserDownloadURL: origin + "/releases/download/v" + target + "/" + name})
		bodies[name] = body
		if checksum {
			fmt.Fprintf(&checks, "%s  %s\n", digest, name)
		}
	}
	for i, p := range role.VersionedPolicy.Platforms {
		if change == "missing" && i == 0 {
			continue
		}
		name, _ := plugincustody.VersionedTemplateArchiveName(role.Artifact, target, p.OS, p.Arch)
		add(name, archive, true)
	}
	switch change {
	case "extra":
		add(role.Artifact+"_"+target+"_windows_amd64.tar.gz", archive, true)
	case "unsupported":
		add(role.Artifact+"_"+target+"_freebsd_amd64.tar.gz", archive, true)
	case "wrong_stamp":
		add(role.Artifact+"_1.2.2_linux_amd64.tar.gz", archive, true)
	}
	add("fixture-tool-linux-amd64.tar.gz", []byte("synthetic sibling never fetched"), true)
	add("checksums.txt", []byte(checks.String()), false)
	return m, bodies
}

func TestRegistryDeclaredTemplateRoleAssemblyAndReport(t *testing.T) {
	role := declaredTemplateRole()
	for _, change := range []string{"exact", "missing", "extra", "unsupported", "wrong_stamp", "missing_member"} {
		t.Run(change, func(t *testing.T) {
			m, bodies := declaredTemplateFixture(t, role, change)
			reads, fetches := 0, 0
			read := func(_ context.Context, repo, tag, file string) (registrySyncTemplateMetadata, error) {
				if repo != role.Repository || tag != "v1.2.3" || file != "plugin.json" {
					t.Fatal("wrong metadata scope")
				}
				reads++
				return m, nil
			}
			fetch := func(_ context.Context, a plugincustody.PublicReleaseAsset) ([]byte, error) {
				fetches++
				if strings.Contains(a.Name, "fixture-tool") {
					t.Fatal("non-role sibling fetched")
				}
				return bodies[a.Name], nil
			}
			// The existing public/CLI route cannot activate an unregistered role.
			if _, err := registrySyncVerifyTemplateRelease(t.Context(), role.Repository, role.Catalog, "v1.2.3", true, true, true, false, read, fetch); err == nil || reads != 0 || fetches != 0 {
				t.Fatal("legacy route unexpectedly admitted declaration")
			}
			e, err := registrySyncVerifyTemplateReleaseForRole(t.Context(), role, "v1.2.3", true, true, true, false, read, fetch)
			if change == "missing_member" {
				if err == nil || e.Selected != nil || reads != 1 || fetches != 2 {
					t.Fatalf("archive without required executable admitted: reads=%d fetches=%d err=%v", reads, fetches, err)
				}
				return
			}
			if change != "exact" {
				if err == nil || e.Selected != nil || reads != 1 || fetches != 0 {
					t.Fatalf("invalid declaration selection not refused before fetch: reads=%d fetches=%d err=%v", reads, fetches, err)
				}
				return
			}
			if err != nil || reads != 2 || fetches != 6 || len(e.Selected) != 4 {
				t.Fatalf("declared four-platform proof: reads=%d fetches=%d selected=%d err=%v", reads, fetches, len(e.Selected), err)
			}
			s := e.Snapshot
			common := registrySyncOperation{
				Schema: registrySyncOperationSchemaV2, Plugin: role.Catalog, Repository: role.Repository, Source: "https://github.com/" + role.Repository,
				OldVersion: "1.2.2", NewVersion: "1.2.3", Tag: "v1.2.3", TagObjects: s.TagObjects, SourceSHA: s.SourceSHA, SourceDigest: "sha256:" + registrySyncSHA256(s.PluginJSON),
				Release:         registrySyncReportRelease{ID: strconv.FormatInt(s.Release.ID, 10), TagName: s.Release.TagName, TargetCommitish: s.Release.TargetCommitish, Immutable: s.Release.Immutable},
				ChecksumsDigest: "sha256:" + s.ChecksumsSHA256, ChangedPaths: []string{"plugins/" + role.Catalog + "/manifest.json"}, BaseTree: strings.Repeat("a", 40), ResultTree: strings.Repeat("b", 40), DiffDigest: "sha256:" + registrySyncSHA256([]byte("synthetic diff identity")),
			}
			for _, asset := range s.Release.Assets {
				common.Assets = append(common.Assets, registrySyncReportAsset{ID: strconv.FormatInt(asset.ID, 10), Name: asset.Name, Size: strconv.FormatInt(asset.Size, 10), URL: asset.BrowserDownloadURL, Digest: asset.Digest})
			}
			var names []string
			for name := range s.Checksums {
				names = append(names, name)
			}
			slices.Sort(names)
			for _, name := range names {
				common.Checksums = append(common.Checksums, registrySyncReportChecksum{Name: name, SHA256: s.Checksums[name]})
			}
			var downloads []map[string]any
			for _, a := range s.Downloads {
				downloads = append(downloads, map[string]any{"os": a.OS, "arch": a.Arch, "url": a.URL, "sha256": a.SHA256})
			}
			raw, err := json.MarshalIndent(map[string]any{"name": role.Catalog, "type": "external", "repository": common.Source, "version": common.NewVersion, "downloads": downloads}, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			raw = append(raw, '\n')
			op := registrySyncOperationV2{registrySyncOperation: common, Artifact: e.Artifact, MetadataFile: e.MetadataFile, Selected: e.Selected, ManifestDigest: "sha256:" + registrySyncSHA256(raw)}
			if err := validateRegistrySyncOperationV2ManifestForRole(op, raw, role); err != nil {
				t.Fatal(err)
			}
			encoded, err := encodeRegistrySyncOperationV2(op)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeRegistrySyncOperationV2(encoded); err == nil {
				t.Fatal("untrusted report self-authorized explicit role")
			}
			bad := op
			bad.Selected = slices.Clone(op.Selected[:3])
			if err := validateRegistrySyncOperationV2ManifestForRole(bad, raw, role); err == nil {
				t.Fatal("partial selected report admitted")
			}
			bad = op
			bad.Selected = slices.Clone(op.Selected)
			bad.Selected[0].Arch = "wrong"
			if err := validateRegistrySyncOperationV2ManifestForRole(bad, raw, role); err == nil {
				t.Fatal("wrong platform admitted")
			}
			if err := validateRegistrySyncOperationV2ManifestForRole(op, bytes.Replace(raw, []byte("1.2.3"), []byte("1.2.4"), 1), role); err == nil {
				t.Fatal("wrong postimage admitted")
			}
		})
	}
}
