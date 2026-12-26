package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func captureInstalledMetadataInfo(t *testing.T, args ...string) (string, error) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdout")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := os.Stdout
	os.Stdout = f
	defer func() { os.Stdout = old }()
	runErr := runPluginInfo(args)
	out, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(out), runErr
}

func TestPluginInfoVerifiedDeclarationArray(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	const name = "fixture"
	raw := []byte(`{"name":"fixture","version":"1.0.0","author":"test","description":"archive description","type":"external","repository":"https://github.com/fixture/metadata","moduleTypes":["fixture.module"],"stepTypes":["step.fixture"],"triggerTypes":["fixture.trigger"],"iacProvider":{"name":"fixture-provider"},"capabilities":[{"name":"fixture-capability","role":"provider","priority":4}]}`)
	archive := buildPluginTarGz(t, name, []byte("#!/bin/sh\nexit 0\n"), raw)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
	t.Cleanup(srv.Close)
	plugins := filepath.Join(root, "plugins")
	if err := installPluginFromManifest(plugins, name, makeTestManifest(name, srv.URL+"/archive", sha256Hex(archive)), nil, false); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(plugins, name, "plugin.json")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(before, []byte("fixture-capability")) {
		t.Fatal("verified installation lost declaration array")
	}
	out, err := captureInstalledMetadataInfo(t, "--plugin-dir", plugins, name)
	if err != nil {
		t.Fatalf("info rejected verified declaration array: %v", err)
	}
	for _, want := range []string{
		"Name:         fixture", "Version:      1.0.0", "Type:         external",
		"Description:  archive description", "Repository:   https://github.com/fixture/metadata",
		"Module Types: fixture.module", "Step Types:   step.fixture", "Trigger Types: fixture.trigger",
		"IaC Provider: fixture-provider", "Capability:   fixture-capability (provider, priority 4)",
		"Executable:   yes",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("info missing %q; got:\n%s", want, out)
		}
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("info modified installed manifest: %v", err)
	}
}

func installedMetadataConsumerFixture(caseName, fields string) []byte {
	name := `"name":"fixture",`
	version := "1.0.0"
	switch caseName {
	case "foreign-local-name", "legacy-foreign-local-name":
		name = `"name":"other",`
	case "missing-local-name":
		name = ""
	case "empty-local-name":
		name = `"name":"",`
	case "normalized-local-name":
		name = `"name":"workflow-plugin-fixture",`
	case "invalid-local-version":
		version = "invalid"
	}
	return []byte(`{` + name + `"version":"` + version + `","author":"test","description":"fixture","repository":"https://github.com/fixture/metadata"` + fields + "}")
}

func TestPluginInfoInstalledCapabilityShapes(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		want         []string
		bad          bool
	}{
		{"legacy-object", `,"capabilities":{"moduleTypes":["legacy.module"],"stepTypes":["legacy.step"],"triggerTypes":["legacy.trigger"],"iacProvider":{"name":"legacy-provider"}}`, []string{"Module Types: legacy.module", "Step Types:   legacy.step", "Trigger Types: legacy.trigger", "IaC Provider: legacy-provider"}, false},
		{"absent", "", nil, false},
		{"null", `,"capabilities":null`, nil, false},
		{"empty-array", `,"capabilities":[]`, nil, false},
		{"normalized-local-name", `,"capabilities":[{"name":"fixture-capability","role":"provider"}]`, nil, false},
		{"foreign-local-name", `,"capabilities":[]`, nil, true},
		{"missing-local-name", `,"capabilities":[]`, nil, true},
		{"empty-local-name", `,"capabilities":[]`, nil, true},
		{"invalid-local-version", `,"capabilities":[]`, nil, true},
		{"null-member", `,"capabilities":[null]`, nil, true},
		{"duplicate-member-name", `,"capabilities":[{"name":"a","Name":"b","role":"provider"}]`, nil, true},
		{"duplicate-member-role", `,"capabilities":[{"name":"a","role":"provider","Role":"consumer"}]`, nil, true},
		{"blank-member-name", `,"capabilities":[{"name":"","role":"provider"}]`, nil, true},
		{"blank-member-role", `,"capabilities":[{"name":"a","role":""}]`, nil, true},
		{"legacy-foreign-local-name", `,"capabilities":{"moduleTypes":["legacy.module"]}`, nil, false},
		{"malformed-array", `,"capabilities":[1]`, nil, true},
		{"wrong-shape", `,"capabilities":"bad"`, nil, true},
		{"malformed-object", `,"capabilities":{"moduleTypes":1}`, nil, true},
		{"duplicate-repository", `,"Repository":"https://github.com/other/other"`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "fixture")
			if err := os.Mkdir(dir, 0750); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "plugin.json")
			raw := installedMetadataConsumerFixture(tc.name, tc.fields)
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			out, err := captureInstalledMetadataInfo(t, "--plugin-dir", root, "fixture")
			if tc.bad {
				if err == nil {
					t.Fatal("invalid installed manifest accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range append([]string{"Repository:   https://github.com/fixture/metadata", "Binary:       NOT FOUND (WARNING)"}, tc.want...) {
				if !strings.Contains(out, want) {
					t.Errorf("info missing %q; got:\n%s", want, out)
				}
			}
		})
	}
}

func TestPluginUpdateInstalledCapabilityRepositoryFallback(t *testing.T) {
	for _, tc := range []struct {
		name, fields, remoteName string
		wantFallback, wantError  bool
	}{
		{"declaration-array", `,"capabilities":[{"name":"fixture-capability","role":"provider"}]`, "fixture", true, false},
		{"empty-array", `,"capabilities":[]`, "fixture", true, false},
		{"normalized-local-name", `,"capabilities":[{"name":"fixture-capability","role":"provider"}]`, "fixture", true, false},
		{"foreign-local-name", `,"capabilities":[]`, "fixture", false, true},
		{"missing-local-name", `,"capabilities":[]`, "fixture", false, true},
		{"empty-local-name", `,"capabilities":[]`, "fixture", false, true},
		{"invalid-local-version", `,"capabilities":[]`, "fixture", false, true},
		{"null-member", `,"capabilities":[null]`, "fixture", false, true},
		{"duplicate-member-name", `,"capabilities":[{"name":"a","Name":"b","role":"provider"}]`, "fixture", false, true},
		{"duplicate-member-role", `,"capabilities":[{"name":"a","role":"provider","Role":"consumer"}]`, "fixture", false, true},
		{"blank-member-name", `,"capabilities":[{"name":"","role":"provider"}]`, "fixture", false, true},
		{"blank-member-role", `,"capabilities":[{"name":"a","role":""}]`, "fixture", false, true},
		{"legacy-foreign-local-name", `,"capabilities":{"moduleTypes":["legacy.module"]}`, "fixture", true, false},
		{"legacy-object", `,"capabilities":{"moduleTypes":["legacy.module"]}`, "fixture", true, false},
		{"absent", "", "fixture", true, false},
		{"null", `,"capabilities":null`, "fixture", true, false},
		{"malformed-array", `,"capabilities":[1]`, "fixture", false, true},
		{"wrong-shape", `,"capabilities":true`, "fixture", false, true},
		{"malformed-object", `,"capabilities":{"moduleTypes":1}`, "fixture", false, true},
		{"duplicate-repository", `,"Repository":"https://github.com/fixture/metadata"`, "fixture", false, true},
		{"wrong-remote-identity", `,"capabilities":[{"name":"fixture-capability","role":"provider"}]`, "other", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			t.Chdir(root)
			t.Setenv("HOME", t.TempDir())
			t.Setenv("GITHUB_TOKEN", "")
			t.Setenv("GH_TOKEN", "")
			plugins := filepath.Join(root, "plugins")
			dir := filepath.Join(plugins, "fixture")
			if err := os.MkdirAll(dir, 0750); err != nil {
				t.Fatal(err)
			}
			raw := installedMetadataConsumerFixture(tc.name, tc.fields)
			path := filepath.Join(dir, "plugin.json")
			if err := os.WriteFile(path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			var fallbackCalls, registryCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/fixture/metadata/main/manifest.json":
					fallbackCalls.Add(1)
					_, _ = fmt.Fprintf(w, `{"name":%q,"version":"1.0.0"}`, tc.remoteName)
				default:
					registryCalls.Add(1)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			oldBase := rawGitHubContentBaseURL
			rawGitHubContentBaseURL = srv.URL
			t.Cleanup(func() { rawGitHubContentBaseURL = oldBase })
			cfg := filepath.Join(root, "registry.yaml")
			if err := os.WriteFile(cfg, []byte("registries:\n  - name: fixture\n    type: static\n    url: "+srv.URL+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			err := runPluginUpdate([]string{"--config", cfg, "--plugin-dir", plugins, "fixture"})
			if (err != nil) != tc.wantError {
				t.Errorf("update error = %v, want error %v", err, tc.wantError)
			}
			wantCalls := int32(0)
			if tc.wantFallback {
				wantCalls = 1
			}
			if got := fallbackCalls.Load(); got != wantCalls {
				t.Errorf("repository fallback requests = %d, want %d", got, wantCalls)
			}
			if registryCalls.Load() == 0 {
				t.Error("registry lookup was bypassed")
			}
			if tc.name == "wrong-remote-identity" && (err == nil || !strings.Contains(err.Error(), "refusing to update")) {
				t.Errorf("remote identity refusal missing: %v", err)
			}
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, raw) {
				t.Fatalf("same-version/refused update modified installed manifest: %v", err)
			}
		})
	}
}
