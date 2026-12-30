package main

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/internal/plugincustody"
)

func registryTemplateReportFixture(t *testing.T) (registrySyncOperationV2, []byte) {
	t.Helper()
	m, bodies := templateFixtureMetadata(t)
	e, err := registrySyncVerifyTemplateRelease(t.Context(), fixtureTemplateRepo, fixtureTemplateCatalog, fixtureTemplateTag, true, true, true, false, func(context.Context, string, string, string) (registrySyncTemplateMetadata, error) { return m, nil }, func(_ context.Context, a plugincustody.PublicReleaseAsset) ([]byte, error) {
		return bodies[a.Name], nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s := e.Snapshot
	common := registrySyncOperation{
		Schema: registrySyncOperationSchemaV2, Plugin: fixtureTemplateCatalog, Repository: fixtureTemplateRepo, Source: "https://github.com/" + fixtureTemplateRepo, OldVersion: "1.2.2", NewVersion: "1.2.3", Tag: fixtureTemplateTag, TagObjects: s.TagObjects, SourceSHA: s.SourceSHA, SourceDigest: "sha256:" + registrySyncSHA256(s.PluginJSON), Release: registrySyncReportRelease{ID: strconv.FormatInt(s.Release.ID, 10), TagName: s.Release.TagName, TargetCommitish: s.Release.TargetCommitish, Immutable: s.Release.Immutable}, ChecksumsDigest: "sha256:" + s.ChecksumsSHA256, ChangedPaths: []string{"plugins/github/manifest.json"}, BaseTree: strings.Repeat("a", 40), ResultTree: strings.Repeat("b", 40), DiffDigest: "sha256:" + registrySyncSHA256([]byte("synthetic diff identity")),
	}
	for _, asset := range s.Release.Assets {
		common.Assets = append(common.Assets, registrySyncReportAsset{ID: strconv.FormatInt(asset.ID, 10), Name: asset.Name, Size: strconv.FormatInt(asset.Size, 10), URL: asset.BrowserDownloadURL, Digest: asset.Digest})
	}
	names := []string{}
	for k := range s.Checksums {
		names = append(names, k)
	}
	slices.Sort(names)
	for _, k := range names {
		common.Checksums = append(common.Checksums, registrySyncReportChecksum{Name: k, SHA256: s.Checksums[k]})
	}
	downloads := []map[string]any{}
	for _, a := range s.Downloads {
		downloads = append(downloads, map[string]any{"os": a.OS, "arch": a.Arch, "url": a.URL, "sha256": a.SHA256})
	}
	manifest := map[string]any{"name": "github", "type": "external", "repository": common.Source, "source": "github.com/" + fixtureTemplateRepo, "version": common.NewVersion, "downloads": downloads}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	return registrySyncOperationV2{registrySyncOperation: common, Artifact: e.Artifact, MetadataFile: e.MetadataFile, Selected: e.Selected, ManifestDigest: "sha256:" + registrySyncSHA256(raw)}, raw
}

func TestRegistryTemplateReportVersionedRoundTrip(t *testing.T) {
	o, manifest := registryTemplateReportFixture(t)
	raw, err := encodeRegistrySyncOperationV2(o)
	if err != nil {
		t.Fatal(err)
	}
	v, err := decodeRegistrySyncVersionedOperation(raw)
	if err != nil || v.V1 != nil || v.V2 == nil {
		t.Fatalf("v2 decode failed: %v", err)
	}
	if err := validateRegistrySyncOperationV2Manifest(*v.V2, manifest); err != nil {
		t.Fatal(err)
	}
	encoded, err := encodeRegistrySyncOperationV2(*v.V2)
	if err != nil || !bytes.Equal(raw, encoded) {
		t.Fatal("v2 bytes changed")
	}
	legacy := o.registrySyncOperation
	legacy.Schema = registrySyncOperationSchema
	old, err := encodeRegistrySyncOperation(legacy)
	if err != nil {
		t.Fatal(err)
	}
	v, err = decodeRegistrySyncVersionedOperation(old)
	if err != nil || v.V1 == nil || v.V2 != nil {
		t.Fatalf("legacy decode failed: %v", err)
	}
	encoded, err = encodeRegistrySyncOperation(*v.V1)
	if err != nil || !bytes.Equal(old, encoded) {
		t.Fatal("legacy bytes changed")
	}
	if _, err := decodeRegistrySyncOperation(raw); err == nil {
		t.Fatal("v1 parser accepted v2")
	}
	if _, err := decodeRegistrySyncOperationV2(old); err == nil {
		t.Fatal("v2 parser accepted v1")
	}
}
func TestRegistryTemplateReportRejectsBadBindings(t *testing.T) {
	for _, name := range []string{"unknown schema", "unknown role", "atlas metadata", "wrong artifact", "missing selected", "duplicate selected", "reordered selected", "wrong OS", "wrong arch", "wrong ID", "leading zero ID", "wrong size", "selected size zero", "wrong archive digest", "wrong source digest", "wrong manifest digest", "selected checksum mismatch", "checksum asset digest mismatch", "wrong release URL", "wrong catalog", "release ID overflow", "sibling ID overflow", "noncanonical size", "wrong source repository"} {
		t.Run(name, func(t *testing.T) {
			o, _ := registryTemplateReportFixture(t)
			switch name {
			case "unknown schema":
				o.Schema = "registry-sync-operation.v3"
			case "unknown role":
				o.Repository = "example/other"
				o.Source = "https://github.com/example/other"
			case "atlas metadata":
				o.MetadataFile = "plugin.atlas.json"
			case "wrong artifact":
				o.Artifact = "github"
			case "missing selected":
				o.Selected = o.Selected[:5]
			case "duplicate selected":
				o.Selected[1] = o.Selected[0]
			case "reordered selected":
				o.Selected[0], o.Selected[1] = o.Selected[1], o.Selected[0]
			case "wrong OS":
				o.Selected[0].OS = "linux"
			case "wrong arch":
				o.Selected[0].Arch = "arm64"
			case "wrong ID":
				o.Selected[0].ID = "999"
			case "leading zero ID":
				o.Selected[0].ID = "01"
			case "wrong size":
				o.Selected[0].Size = "999"
			case "selected size zero":
				o.Selected[0].Size = "0"
			case "wrong archive digest":
				o.Selected[0].ArchiveDigest = "sha256:" + strings.Repeat("b", 64)
			case "wrong source digest":
				o.Selected[0].SourceDigest = "sha256:" + strings.Repeat("b", 64)
			case "wrong manifest digest":
				o.Selected[0].ManifestDigest = "not-digest"
			case "selected checksum mismatch":
				for i := range o.Checksums {
					if o.Checksums[i].Name == o.Selected[0].Name {
						o.Checksums[i].SHA256 = strings.Repeat("b", 64)
					}
				}
			case "checksum asset digest mismatch":
				o.ChecksumsDigest = "sha256:" + strings.Repeat("b", 64)
			case "wrong release URL":
				o.Assets[0].URL = "http://ex.invalid/checksums.txt"
			case "wrong catalog":
				o.Plugin = "another"
			case "release ID overflow":
				o.Release.ID = "9223372036854775808"
			case "sibling ID overflow":
				o.Assets[1].ID = "9223372036854775808"
			case "noncanonical size":
				o.Assets[0].Size = "01"
			case "wrong source repository":
				o.Source = "https://github.com/example/other"
			}
			data, err := encodeRegistrySyncOperationV2(o)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := decodeRegistrySyncVersionedOperation(data); err == nil {
				t.Fatal("invalid v2 accepted")
			}
		})
	}
}
func TestRegistryTemplateReportRejectsNoncanonicalPayload(t *testing.T) {
	o, _ := registryTemplateReportFixture(t)
	data, err := encodeRegistrySyncOperationV2(o)
	if err != nil {
		t.Fatal(err)
	}
	legacy := o.registrySyncOperation
	legacy.Schema = registrySyncOperationSchema
	old, err := encodeRegistrySyncOperation(legacy)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string][]byte{
		"duplicate schema":        bytes.Replace(data, []byte(`"schema":"registry-sync-operation.v2"`), []byte(`"schema":"registry-sync-operation.v2","schema":"registry-sync-operation.v2"`), 1),
		"case alias":              bytes.Replace(data, []byte(`"artifact":`), []byte(`"Artifact":`), 1),
		"unknown field":           append([]byte(`{"unknown":true,`), data[1:]...),
		"cross-schema fields":     bytes.Replace(data, []byte(registrySyncOperationSchemaV2), []byte(registrySyncOperationSchema), 1),
		"duplicate v1 schema":     bytes.Replace(old, []byte(`"schema":"registry-sync-operation.v1"`), []byte(`"schema":"registry-sync-operation.v1","schema":"registry-sync-operation.v1"`), 1),
		"noncanonical whitespace": append(bytes.Clone(data), '\n'),
		"trailing object":         append(bytes.Clone(data), []byte("{}")...),
		"numeric release id":      bytes.Replace(data, []byte(`"id":"123"`), []byte(`"id":123`), 1),
		"duplicate nested field":  bytes.Replace(data, []byte(`"arch":"amd64"`), []byte(`"arch":"amd64","arch":"amd64"`), 1),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if bytes.Equal(raw, data) || bytes.Equal(raw, old) {
				t.Fatal("mutation not applied")
			}
			if _, err := decodeRegistrySyncVersionedOperation(raw); err == nil {
				t.Fatal("malformed report accepted")
			}
		})
	}
}
func TestRegistryTemplateReportRejectsPostimageMismatch(t *testing.T) {
	for _, name := range []string{"raw digest mismatch", "reordered downloads", "standalone substitution", "wrong checksum", "extra field in download", "wrong source", "wrong catalog name", "missing catalog name", "nonstring catalog name", "conflicting secondary source", "case alias", "duplicate raw version", "noncanonical whitespace"} {
		t.Run(name, func(t *testing.T) {
			o, raw := registryTemplateReportFixture(t)
			if name == "raw digest mismatch" {
				raw = append(raw, '\n')
			} else {
				var m map[string]any
				if err := registrySyncDecodeJSON(raw, &m); err != nil {
					t.Fatal(err)
				}
				d := m["downloads"].([]any)
				switch name {
				case "reordered downloads":
					d[0], d[1] = d[1], d[0]
				case "standalone substitution":
					d[0].(map[string]any)["url"] = "https://github.com/" + fixtureTemplateRepo + "/releases/download/" + fixtureTemplateTag + "/github-darwin-amd64.tar.gz"
				case "wrong checksum":
					d[0].(map[string]any)["sha256"] = strings.Repeat("b", 64)
				case "extra field in download":
					d[0].(map[string]any)["extra"] = "value"
				case "wrong source":
					m["repository"] = "https://github.com/example/other"
				case "wrong catalog name":
					m["name"] = "workflow-plugin-github"
				case "missing catalog name":
					delete(m, "name")
				case "nonstring catalog name":
					m["name"] = true
				case "conflicting secondary source":
					m["source"] = "github.com/example/other"
				case "case alias":
					m["Version"] = m["version"]
				}
				var err error
				raw, err = json.MarshalIndent(m, "", "  ")
				if err != nil {
					t.Fatal(err)
				}
				raw = append(raw, '\n')
				if name == "duplicate raw version" {
					raw = bytes.Replace(raw, []byte(`"version": "1.2.3"`), []byte(`"version": "1.2.3", "version": "1.2.3"`), 1)
				}
				if name == "noncanonical whitespace" {
					raw = append(raw, '\n')
				}
				o.ManifestDigest = "sha256:" + registrySyncSHA256(raw)
			}
			if err := validateRegistrySyncOperationV2Manifest(o, raw); err == nil {
				t.Fatal("invalid postimage accepted")
			}
		})
	}
}
