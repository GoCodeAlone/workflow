package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	engineplugin "github.com/GoCodeAlone/workflow/plugin"
)

// Exercise the real registry decoder, verified archive installation and engine
// manifest reader. The catalog schema permits homepage and nested backend names,
// but not iacServices; serviceMethods are not a substitute for that declaration.
func TestVerifiedCatalogLegacyProjection(t *testing.T) {
	const name = "fixture"
	const legacy = `{"name":"fixture","version":"1.0.0","author":"test","description":"catalog","homepage":"https://example.invalid/docs","capabilities":{"iacStateBackends":["store-a","store-b"],"stepTypes":["fixture.step"]}}`
	const unsupported = `{"name":"fixture","version":"1.0.0","author":"test","description":"catalog","capabilities":{"serviceMethods":["workflow.plugin.external.iac.IaCStateBackend"],"iacServices":["unsupported-nested"]},"iacServices":["unsupported-root"]}`
	const backendOnly = `{"name":"fixture","version":"1.0.0","author":"test","description":"catalog","capabilities":{"iacStateBackends":["store-a","store-b"]}}`
	const nullBackend = `{"name":"fixture","version":"1.0.0","author":"test","description":"catalog","capabilities":{"iacStateBackends":[null]}}`
	const emptyBackend = `{"name":"fixture","version":"1.0.0","author":"test","description":"catalog","capabilities":{"iacStateBackends":[""]}}`
	const noMetadata = `{"name":"fixture","version":"1.0.0","author":"test","description":"catalog"}`
	cases := []struct {
		name, archive, catalog string
		wantHome               string
		wantBackends           []string
		reject, historical     bool
	}{
		{name: "legacy", catalog: legacy, wantHome: `"https://example.invalid/docs"`, wantBackends: []string{"store-a", "store-b"}},
		{name: "legacy-absent", catalog: noMetadata},
		{name: "legacy-null-backend-name", catalog: nullBackend, reject: true},
		{name: "legacy-empty-backend-name", catalog: emptyBackend, reject: true},
		{name: "array-root-agrees", archive: `{"iacStateBackends":["store-a","store-b"],"capabilities":[{"name":"fixture","role":"provider"}]}`, catalog: backendOnly, wantBackends: []string{"store-a", "store-b"}},
		{name: "null-root-agrees", archive: `{"iacStateBackends":["store-b","store-a"],"capabilities":null}`, catalog: backendOnly, wantBackends: []string{"store-b", "store-a"}},
		{name: "array-root-conflict", archive: `{"iacStateBackends":["store-a"],"capabilities":[{"name":"fixture","role":"provider"}]}`, catalog: backendOnly, reject: true},
		{name: "null-root-conflict", archive: `{"iacStateBackends":["store-a"],"capabilities":null}`, catalog: backendOnly, reject: true},
		{name: "array-root-absent", archive: `{"capabilities":[{"name":"fixture","role":"provider"}]}`, catalog: backendOnly, reject: true},
		{name: "null-root-absent", archive: `{"capabilities":null}`, catalog: backendOnly, reject: true},
		{name: "array-root-agrees-other-field", archive: `{"iacStateBackends":["store-a","store-b"],"capabilities":[{"name":"fixture","role":"provider"}]}`, catalog: legacy, reject: true},
		{name: "null-root-agrees-other-field", archive: `{"iacStateBackends":["store-a","store-b"],"capabilities":null}`, catalog: legacy, reject: true},
		{name: "legacy-unsupported-service-fields", catalog: unsupported},
		{name: "archive-absent", archive: `{}`, catalog: legacy, wantHome: `"https://example.invalid/docs"`, wantBackends: []string{"store-a", "store-b"}},
		{name: "root-agrees", archive: `{"homepage":"https://archive.invalid","iacStateBackends":["store-b","store-a"]}`, catalog: legacy, wantHome: `"https://archive.invalid"`, wantBackends: []string{"store-b", "store-a"}},
		{name: "nested-agrees", archive: `{"homepage":null,"capabilities":{"iacStateBackends":["store-a","store-b"]}}`, catalog: legacy, wantHome: "null", wantBackends: []string{"store-a", "store-b"}},
		{name: "split-agrees", archive: `{"homepage":"","iacStateBackends":["store-a"],"capabilities":{"iacStateBackends":["store-a","store-b"]}}`, catalog: legacy, wantHome: `""`, wantBackends: []string{"store-a", "store-b"}},
		{name: "root-conflict", archive: `{"iacStateBackends":["store-a"]}`, catalog: legacy, reject: true},
		{name: "nested-conflict", archive: `{"capabilities":{"iacStateBackends":["store-a","other"]}}`, catalog: legacy, reject: true},
		{name: "split-conflict", archive: `{"iacStateBackends":["store-a","other"],"capabilities":{"iacStateBackends":["store-b"]}}`, catalog: legacy, reject: true},
		{name: "root-empty", archive: `{"iacStateBackends":[]}`, catalog: legacy, reject: true},
		{name: "nested-null", archive: `{"capabilities":{"iacStateBackends":null}}`, catalog: legacy, reject: true},
		{name: "root-null", archive: `{"iacStateBackends":null}`, catalog: legacy, reject: true},
		{name: "wrong-member-type", archive: `{"iacStateBackends":[null,"store-a","store-b"]}`, catalog: legacy, reject: true},
		{name: "declaration-array", archive: `{"capabilities":[{"name":"fixture","role":"provider"}]}`, catalog: legacy, reject: true},
		{name: "null-capabilities", archive: `{"capabilities":null}`, catalog: legacy, reject: true},
		{name: "archive-only", archive: `{"homepage":"https://archive.invalid","iacServices":["archive-service"],"capabilities":{"iacStateBackends":["old"]}}`, catalog: noMetadata, wantHome: `"https://archive.invalid"`, wantBackends: []string{"old"}},
		{name: "historical-archive", archive: `{"homepage":"https://archive.invalid","iacServices":["archive-service"],"iacStateBackends":["old"]}`, catalog: legacy, historical: true, wantHome: `"https://archive.invalid"`, wantBackends: []string{"old"}},
		{name: "historical-no-manifest", catalog: legacy, historical: true, reject: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var archive []byte
			if tc.archive == "" {
				archive = buildTarGz(t, map[string][]byte{name + "/fixture": []byte("#!/bin/sh\nexit 0\n")}, 0755)
			} else {
				var obj map[string]json.RawMessage
				if err := json.Unmarshal([]byte(tc.archive), &obj); err != nil {
					t.Fatal(err)
				}
				for k, v := range map[string]string{"name": name, "version": "1.0.0", "author": "test", "description": "archive"} {
					obj[k], _ = json.Marshal(v)
				}
				raw, err := json.Marshal(obj)
				if err != nil {
					t.Fatal(err)
				}
				archive = buildPluginTarGz(t, name, []byte("#!/bin/sh\nexit 0\n"), raw)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
			t.Cleanup(srv.Close)
			var m RegistryManifest
			if err := json.Unmarshal([]byte(tc.catalog), &m); err != nil {
				t.Fatal(err)
			}
			m.Downloads = []PluginDownload{{OS: runtime.GOOS, Arch: runtime.GOARCH, URL: srv.URL, SHA256: sha256Hex(archive)}}
			if tc.historical {
				m.Version = "2.0.0"
				m = *manifestForCompatibilityVersion(&m, &PluginVersionIndex{Versions: []PluginVersionRecord{{Version: "1.0.0", Downloads: m.Downloads}}}, "1.0.0")
			}
			root := t.TempDir()
			dest := filepath.Join(root, name)
			path := filepath.Join(dest, "plugin.json")
			old := []byte(`{"name":"fixture","version":"0.9.0","author":"test","description":"old"}`)
			if err := os.MkdirAll(dest, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, old, 0600); err != nil {
				t.Fatal(err)
			}
			err := installPluginFromManifest(root, name, &m, nil, false)
			if tc.reject {
				if err == nil {
					t.Fatal("conflicting or unsupported catalog metadata accepted")
				}
				got, readErr := os.ReadFile(path)
				if readErr != nil || !bytes.Equal(got, old) {
					t.Fatalf("existing install changed: %v", readErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			obj, err := rawManifestObject(raw)
			if err != nil {
				t.Fatal(err)
			}
			if got := string(obj[manifestKey(obj, "homepage")]); got != tc.wantHome {
				t.Errorf("homepage=%q want %q", got, tc.wantHome)
			}
			loaded, err := engineplugin.LoadManifest(path)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(loaded.IaCStateBackends, tc.wantBackends) {
				t.Errorf("backends=%v want %v", loaded.IaCStateBackends, tc.wantBackends)
			}
			if tc.name == "archive-only" || tc.name == "historical-archive" {
				if !reflect.DeepEqual(loaded.IaCServices, []string{"archive-service"}) {
					t.Errorf("archive services lost: %v", loaded.IaCServices)
				}
			} else if len(loaded.IaCServices) != 0 {
				t.Errorf("unsupported catalog services promoted: %v", loaded.IaCServices)
			}
			if tc.name == "array-root-agrees" || tc.name == "null-root-agrees" {
				original, err := rawManifestObject([]byte(tc.archive))
				if err != nil {
					t.Fatal(err)
				}
				for _, field := range []string{"iacStateBackends", "capabilities"} {
					var before, after bytes.Buffer
					if err := json.Compact(&before, original[field]); err != nil {
						t.Fatal(err)
					}
					if err := json.Compact(&after, obj[manifestKey(obj, field)]); err != nil {
						t.Fatal(err)
					}
					if !bytes.Equal(before.Bytes(), after.Bytes()) {
						t.Errorf("original %s changed", field)
					}
				}
			}
			if tc.name == "root-agrees" || tc.name == "split-agrees" {
				caps, err := rawManifestObject(obj[manifestKey(obj, "capabilities")])
				if err != nil {
					t.Fatal(err)
				}
				if tc.name == "root-agrees" {
					if manifestKey(caps, "iacStateBackends") != "" {
						t.Fatal("root declaration copied into nested form")
					}
					return
				}
				if !catalogProjectionListEquals(obj[manifestKey(obj, "iacStateBackends")], []string{"store-a"}) {
					t.Fatal("root split changed")
				}
				if !catalogProjectionListEquals(caps[manifestKey(caps, "iacStateBackends")], []string{"store-a", "store-b"}) {
					t.Fatal("nested split changed")
				}
			}
		})
	}
}

func catalogProjectionListEquals(raw json.RawMessage, want []string) bool {
	var values []string
	return json.Unmarshal(raw, &values) == nil && reflect.DeepEqual(values, want)
}
