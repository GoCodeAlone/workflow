package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/internal/plugincustody"
)

const fixtureTemplateRepo = "GoCodeAlone/workflow-plugin-github"
const fixtureTemplateCatalog = "github"
const fixtureTemplateTag = "v1.2.3"
const fixtureTemplateSource = `{"name":"workflow-plugin-github","repository":"https://github.com/GoCodeAlone/workflow-plugin-github","version":"0.0.0","capabilities":{"steps":["step.fixture"]},"downloads":[{"url":"https://github.com/GoCodeAlone/workflow-plugin-github/releases/download/v0.0.0/standalone.tar.gz"}]}`

func templateFixtureArchive(t *testing.T, manifest string) []byte {
	t.Helper()
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "plugin.json", Mode: 0644, Size: int64(len(manifest)), Format: tar.FormatUSTAR}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(manifest)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}
func templateFixtureMetadata(t *testing.T) (registrySyncTemplateMetadata, map[string][]byte) {
	t.Helper()
	sha := strings.Repeat("a", 40)
	m := registrySyncTemplateMetadata{Release: githubReleaseMetadata{ID: 123, TagName: fixtureTemplateTag, TargetCommitish: "main", Immutable: true}, TagObjects: []registrySyncGitObject{{Type: "commit", SHA: sha}}, SourceSHA: sha, SourceManifest: []byte(fixtureTemplateSource)}
	bodies := map[string][]byte{}
	archive := templateFixtureArchive(t, strings.ReplaceAll(fixtureTemplateSource, "0.0.0", "1.2.3"))
	var checks strings.Builder
	add := func(name string, body []byte, includeChecksum bool) {
		digest := registrySyncSHA256(body)
		m.Release.Assets = append(m.Release.Assets, githubReleaseAsset{ID: int64(len(m.Release.Assets) + 1), Name: name, Size: int64(len(body)), Digest: "sha256:" + digest, BrowserDownloadURL: "https://github.com/" + fixtureTemplateRepo + "/releases/download/" + fixtureTemplateTag + "/" + name})
		bodies[name] = body
		if includeChecksum {
			fmt.Fprintf(&checks, "%s  %s\n", digest, name)
		}
	}
	for _, goos := range []string{"linux", "windows", "darwin"} {
		for _, arch := range []string{"arm64", "amd64"} {
			add("workflow-plugin-github-"+goos+"-"+arch+".tar.gz", archive, true)
		}
	}
	add("github-linux-amd64.tar.gz", []byte("synthetic standalone never fetch"), true)
	add("checksums.txt", []byte(checks.String()), false)
	return m, bodies
}
func TestRegistryTemplateEvidenceSixArchives(t *testing.T) {
	m, bodies := templateFixtureMetadata(t)
	reads := 0
	fetches := []string{}
	read := func(_ context.Context, repo, tag, file string) (registrySyncTemplateMetadata, error) {
		if repo != fixtureTemplateRepo || tag != fixtureTemplateTag || file != "plugin.json" {
			t.Fatal("wrong metadata scope")
		}
		reads++
		out := m
		out.Release.Assets = slices.Clone(m.Release.Assets)
		if reads == 2 {
			slices.Reverse(out.Release.Assets)
		}
		return out, nil
	}
	fetch := func(_ context.Context, a plugincustody.PublicReleaseAsset) ([]byte, error) {
		fetches = append(fetches, a.Name)
		data := bodies[a.Name]
		if a.Repository != fixtureTemplateRepo || a.Version != "1.2.3" || a.URL != "https://github.com/"+fixtureTemplateRepo+"/releases/download/"+fixtureTemplateTag+"/"+a.Name || a.Size != int64(len(data)) || a.SHA256 != "sha256:"+registrySyncSHA256(data) {
			t.Fatal("wrong bound asset metadata")
		}
		return data, nil
	}
	got, err := registrySyncVerifyTemplateRelease(t.Context(), fixtureTemplateRepo, fixtureTemplateCatalog, fixtureTemplateTag, true, true, true, false, read, fetch)
	if err != nil {
		t.Fatal(err)
	}
	if reads != 2 || len(fetches) != 8 || fetches[0] != "checksums.txt" || fetches[7] != "checksums.txt" || len(got.Selected) != 6 || got.MetadataFile != "plugin.json" || got.Artifact != "workflow-plugin-github" || len(got.Snapshot.Release.Assets) != 8 {
		t.Fatalf("wrong evidence/read counts: reads=%d fetches=%v", reads, fetches)
	}
	for i, p := range got.Selected {
		if p.Name != fetches[i+1] || !strings.HasPrefix(p.Name, "workflow-plugin-github-") || p.ID == "" || p.Size == "" || p.SourceDigest != "sha256:"+registrySyncSHA256(m.SourceManifest) || p.ManifestDigest != "sha256:"+registrySyncSHA256([]byte(strings.ReplaceAll(fixtureTemplateSource, "0.0.0", "1.2.3"))) || p.ArchiveDigest != "sha256:"+registrySyncSHA256(bodies[p.Name]) {
			t.Fatalf("incorrect custody at %d: %+v", i, p)
		}
	}
}
func TestRegistryTemplateEvidenceRefusesBeforeFetch(t *testing.T) {
	for _, name := range []string{"implicit target", "no fix", "no report", "verify caps", "unknown role", "atlas role", "mutable release", "tag drift", "wrong source", "case alias", "duplicate source key", "non-template version", "duplicate ID", "missing selected asset", "selected digest absent", "checksum digest absent", "wrong checksum URL"} {
		t.Run(name, func(t *testing.T) {
			m, _ := templateFixtureMetadata(t)
			target, fix, report, caps := true, true, true, false
			repo, catalog := fixtureTemplateRepo, fixtureTemplateCatalog
			switch name {
			case "implicit target":
				target = false
			case "no fix":
				fix = false
			case "no report":
				report = false
			case "verify caps":
				caps = true
			case "unknown role":
				catalog = "unknown"
			case "atlas role":
				repo, catalog = "GoCodeAlone/workflow-plugin-migrations", "workflow-plugin-atlas-migrate"
			case "mutable release":
				m.Release.Immutable = false
			case "tag drift":
				m.TagObjects[0].SHA = strings.Repeat("b", 40)
			case "wrong source":
				m.SourceManifest = []byte(strings.ReplaceAll(fixtureTemplateSource, "workflow-plugin-github", "different"))
			case "case alias":
				m.SourceManifest = []byte(strings.Replace(fixtureTemplateSource, `"version"`, `"Version"`, 1))
			case "duplicate source key":
				m.SourceManifest = []byte(strings.Replace(fixtureTemplateSource, `"version":"0.0.0"`, `"version":"0.0.0","version":"0.0.0"`, 1))
			case "non-template version":
				m.SourceManifest = []byte(strings.Replace(fixtureTemplateSource, "0.0.0", "1.2.3", 1))
			case "duplicate ID":
				m.Release.Assets[1].ID = m.Release.Assets[0].ID
			case "missing selected asset":
				m.Release.Assets = m.Release.Assets[1:]
			case "selected digest absent":
				m.Release.Assets[0].Digest = ""
			case "checksum digest absent":
				m.Release.Assets[len(m.Release.Assets)-1].Digest = ""
			case "wrong checksum URL":
				m.Release.Assets[len(m.Release.Assets)-1].BrowserDownloadURL = "https://example.invalid/checksums.txt"
			}
			reads, fetches := 0, 0
			out, err := registrySyncVerifyTemplateRelease(t.Context(), repo, catalog, fixtureTemplateTag, target, fix, report, caps, func(context.Context, string, string, string) (registrySyncTemplateMetadata, error) {
				reads++
				return m, nil
			}, func(context.Context, plugincustody.PublicReleaseAsset) ([]byte, error) {
				fetches++
				return nil, errors.New("unexpected fetch")
			})
			if err == nil || out.Selected != nil || fetches != 0 || reads > 1 {
				t.Fatalf("refusal failed: reads=%d fetches=%d err=%v", reads, fetches, err)
			}
			if (!target || !fix || !report || caps || catalog != "github") && reads != 0 {
				t.Fatal("unsupported intent reached metadata reader")
			}
		})
	}
}
func TestRegistryTemplateEvidenceRefusesDriftOrBadBytes(t *testing.T) {
	for _, name := range []string{"checksum mismatch", "archive mismatch", "sibling checksum mismatch", "second source drift", "second release drift", "second checksum drift", "second read failure"} {
		t.Run(name, func(t *testing.T) {
			m, bodies := templateFixtureMetadata(t)
			reads, fetches := 0, 0
			read := func(context.Context, string, string, string) (registrySyncTemplateMetadata, error) {
				reads++
				out := m
				out.Release.Assets = slices.Clone(m.Release.Assets)
				if name == "sibling checksum mismatch" {
					out.Release.Assets[6].Digest = "sha256:" + strings.Repeat("b", 64)
				}
				if reads == 2 {
					switch name {
					case "second source drift":
						out.SourceManifest = append(bytes.Clone(m.SourceManifest), '\n')
					case "second release drift":
						out.Release.Assets[6].ID += 100
					case "second checksum drift":
						out.Release.Assets[7].Digest = "sha256:" + strings.Repeat("b", 64)
					case "second read failure":
						return registrySyncTemplateMetadata{}, errors.New("synthetic unavailable")
					}
				}
				return out, nil
			}
			fetch := func(_ context.Context, a plugincustody.PublicReleaseAsset) ([]byte, error) {
				fetches++
				b := bytes.Clone(bodies[a.Name])
				if (name == "checksum mismatch" && fetches == 1) || (name == "archive mismatch" && fetches == 2) {
					b[0] ^= 1
				}
				return b, nil
			}
			out, err := registrySyncVerifyTemplateRelease(t.Context(), fixtureTemplateRepo, fixtureTemplateCatalog, fixtureTemplateTag, true, true, true, false, read, fetch)
			if err == nil || out.Selected != nil {
				t.Fatalf("partial or invalid evidence admitted: reads=%d fetches=%d", reads, fetches)
			}
			wantReads, wantFetches := 1, 1
			if name == "archive mismatch" {
				wantFetches = 2
			}
			if strings.HasPrefix(name, "second ") {
				wantReads, wantFetches = 2, 8
				if name == "second read failure" {
					wantFetches = 7
				}
			}
			if reads != wantReads || fetches != wantFetches {
				t.Fatalf("wrong refusal stage: got %d,%d want %d,%d", reads, fetches, wantReads, wantFetches)
			}
		})
	}
}
