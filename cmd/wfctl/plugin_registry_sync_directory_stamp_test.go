package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/internal/plugincustody"
)

func TestRegistryDeclaredDirectoryStampArchiveCustody(t *testing.T) {
	for _, tc := range []struct {
		name, sourceVersion, sourceDirectory, target string
		windows                                      bool
	}{
		{"existing_six", "0.0.0", "1.0.2", "1.1.7", true},
		{"nonzero_four", "0.1.0", "0.1.0", "0.1.4", false},
		{"sentinel_four", "0.0.0", "0.0.0", "0.6.1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testRegistryDeclaredDirectoryStampArchiveCustody(t, tc.sourceVersion, tc.sourceDirectory, tc.target, tc.windows)
		})
	}
}

func testRegistryDeclaredDirectoryStampArchiveCustody(t *testing.T, sourceVersion, sourceDirectory, target string, windows bool) {
	t.Helper()
	role := declaredTemplateRole()
	role.Stamp = plugincustody.TemplateStampGoReleaserDirectory
	role.VersionedPolicy.SourceDownloadVersion, role.VersionedPolicy.SourceManifestVersion = sourceDirectory, sourceVersion
	if windows {
		role.VersionedPolicy.Platforms = append(role.VersionedPolicy.Platforms,
			plugincustody.TemplatePlatform{OS: "windows", Arch: "amd64"},
			plugincustody.TemplatePlatform{OS: "windows", Arch: "arm64"})
		for _, platform := range role.VersionedPolicy.Platforms[4:] {
			role.MemberPolicy.Executables = append(role.MemberPolicy.Executables,
				plugincustody.TemplateExecutableMember{Platform: platform, Name: role.Artifact + ".exe", Mode: 0755})
		}
	}
	origin := "https://github.com/" + role.Repository
	name := func(p plugincustody.TemplatePlatform) string {
		return role.Artifact + "-" + p.OS + "-" + p.Arch + ".tar.gz"
	}
	manifest := func(version, directory string) []byte {
		rows := []map[string]string{}
		for _, p := range role.VersionedPolicy.Platforms {
			rows = append(rows, map[string]string{"os": p.OS, "arch": p.Arch, "url": origin + "/releases/download/v" + directory + "/" + name(p)})
		}
		raw, err := json.Marshal(map[string]any{"name": role.Artifact, "repository": origin, "version": version, "type": "external", "downloads": rows})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	source, stamped := manifest(sourceVersion, sourceDirectory), manifest(target, target)
	for _, change := range []string{"exact", "missing", "duplicate", "unsupported", "wrong_stamp", "alias", "raw_binary", "wrong_extension", "raw_exe", "uppercase_raw", "unknown_extension", "wrong_source_dir", "wrong_source_version", "missing_member", "wrong_checksum"} {
		t.Run(change, func(t *testing.T) {
			sha := strings.Repeat("a", 40)
			m := registrySyncTemplateMetadata{Release: githubReleaseMetadata{ID: 123, TagName: "v" + target, TargetCommitish: "main", Immutable: true},
				TagObjects: []registrySyncGitObject{{Type: "commit", SHA: sha}}, SourceSHA: sha, SourceManifest: source}
			if change == "wrong_source_dir" {
				m.SourceManifest = manifest(sourceVersion, "9.9.9")
			}
			if change == "wrong_source_version" {
				m.SourceManifest = manifest("9.9.9", sourceDirectory)
			}
			bodies := map[string][]byte{}
			var sums strings.Builder
			add := func(assetName string, body []byte, checksum bool) {
				digest := registrySyncSHA256(body)
				m.Release.Assets = append(m.Release.Assets, githubReleaseAsset{
					ID: int64(len(m.Release.Assets) + 1), Name: assetName, Size: int64(len(body)),
					Digest: "sha256:" + digest, BrowserDownloadURL: origin + "/releases/download/v" + target + "/" + assetName,
				})
				bodies[assetName] = body
				if checksum {
					if change == "wrong_checksum" && len(m.Release.Assets) == 1 {
						digest = strings.Repeat("f", 64)
					}
					fmt.Fprintf(&sums, "%s  %s\n", digest, assetName)
				}
			}
			for i, p := range role.VersionedPolicy.Platforms {
				if change == "missing" && i == 0 {
					continue
				}
				copyRole := role
				memberPolicy := *role.MemberPolicy
				memberPolicy.Executables = []plugincustody.TemplateExecutableMember{role.MemberPolicy.Executables[i]}
				copyRole.MemberPolicy = &memberPolicy
				archive := declaredTemplateFullArchive(t, copyRole, stamped, change == "missing_member" && i == 0)
				add(name(p), archive, true)
			}
			extra := map[string]string{
				"duplicate":         name(role.VersionedPolicy.Platforms[0]),
				"unsupported":       role.Artifact + "-freebsd-amd64.tar.gz",
				"wrong_stamp":       role.Artifact + "_" + target + "_linux_amd64.tar.gz",
				"alias":             strings.ToUpper(name(role.VersionedPolicy.Platforms[0])),
				"raw_binary":        role.Artifact + "-linux-amd64",
				"wrong_extension":   role.Artifact + "-linux-amd64.tgz",
				"raw_exe":           role.Artifact + "-windows-amd64.exe",
				"uppercase_raw":     strings.ToUpper(role.Artifact + "-linux-amd64"),
				"unknown_extension": role.Artifact + "-linux-amd64.tar.zst",
			}
			if suffix := extra[change]; suffix != "" {
				add(suffix, []byte("not selected"), true)
			}
			add("fixture-tool-linux-amd64.tar.gz", []byte("separate sibling never fetched"), true)
			add("checksums.txt", []byte(sums.String()), false)
			reads, fetches := 0, 0
			read := func(_ context.Context, repo, tag, metadata string) (registrySyncTemplateMetadata, error) {
				if repo != role.Repository || tag != "v"+target || metadata != "plugin.json" {
					t.Fatal("unexpected owner scope")
				}
				reads++
				return m, nil
			}
			fetch := func(_ context.Context, a plugincustody.PublicReleaseAsset) ([]byte, error) {
				if strings.HasPrefix(a.Name, "fixture-tool") {
					t.Fatal("standalone sibling fetched")
				}
				fetches++
				return bodies[a.Name], nil
			}
			if _, err := registrySyncVerifyTemplateRelease(t.Context(), role.Repository, role.Catalog, "v"+target, true, true, true, false, read, fetch); err == nil || reads != 0 || fetches != 0 {
				t.Fatal("unregistered declaration admitted through legacy role path")
			}
			proof, err := registrySyncVerifyTemplateReleaseForRole(t.Context(), role, "v"+target, true, true, true, false, read, fetch)
			switch change {
			case "exact":
				if err != nil || len(proof.Selected) != len(role.VersionedPolicy.Platforms) || reads != 2 || fetches != len(role.VersionedPolicy.Platforms)+2 {
					t.Fatalf("complete directory stamp custody: selected=%d reads=%d fetches=%d err=%v", len(proof.Selected), reads, fetches, err)
				}
				for _, p := range proof.Selected {
					if p.Name != name(plugincustody.TemplatePlatform{OS: p.OS, Arch: p.Arch}) || p.ManifestDigest != "sha256:"+registrySyncSHA256(stamped) {
						t.Fatal("selected basename or manifest proof changed")
					}
				}
			case "missing_member":
				if err == nil || len(proof.Selected) != 0 || reads != 1 || fetches != 2 {
					t.Fatalf("incomplete archive admitted or fetched further: reads=%d fetches=%d err=%v", reads, fetches, err)
				}
			case "wrong_checksum":
				if err == nil || len(proof.Selected) != 0 || reads != 1 || fetches != 1 {
					t.Fatalf("checksum mismatch admitted or archive fetched: reads=%d fetches=%d err=%v", reads, fetches, err)
				}
			default:
				if err == nil || len(proof.Selected) != 0 || reads != 1 || fetches != 0 {
					t.Fatalf("invalid directory declaration admitted or fetched: reads=%d fetches=%d err=%v", reads, fetches, err)
				}
			}
		})
	}
}
