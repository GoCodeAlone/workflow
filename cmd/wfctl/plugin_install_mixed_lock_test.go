package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/config"
)

// Exercise the same provenance-checked command implementation used by
// wfctl plugin install --locked with a real bounded loopback registry.
func TestMixedLockInstallPreservesPinnedClosure(t *testing.T) {
	for _, tc := range []struct {
		name, legacy, minimum, dependency string
		warm, badChecksum, fail           bool
		overlap, duplicate, wrongIdentity bool
		cycle, selfCycle                  bool
	}{
		{name: "warm-compatible", legacy: "beta", minimum: "1.0.0", dependency: "alpha", warm: true},
		{name: "cold-reverse-compatible", legacy: "aardvark", minimum: "1.0.0", dependency: "alpha"},
		{name: "warm-reverse-compatible", legacy: "aardvark", minimum: "1.0.0", dependency: "alpha", warm: true},
		{name: "warm-incompatible", legacy: "beta", minimum: "2.0.0", dependency: "alpha", warm: true, fail: true},
		{name: "cold-reverse-incompatible", legacy: "aardvark", minimum: "2.0.0", dependency: "alpha", fail: true},
		{name: "warm-normalized-dependency-conflict", legacy: "beta", minimum: "2.0.0", dependency: "workflow-plugin-alpha", warm: true, fail: true},
		{name: "warm-checksum-rollback", legacy: "beta", minimum: "1.0.0", dependency: "alpha", warm: true, badChecksum: true, fail: true},
		{name: "cold-checksum-rollback", legacy: "beta", minimum: "1.0.0", dependency: "alpha", badChecksum: true, fail: true},
		{name: "warm-overlapping-dependencies", legacy: "beta", minimum: "1.0.0", dependency: "alpha", warm: true, overlap: true},
		{name: "cold-overlapping-dependencies", legacy: "aardvark", minimum: "1.0.0", dependency: "workflow-plugin-alpha", overlap: true},
		{name: "warm-overlapping-conflict", legacy: "beta", minimum: "2.0.0", dependency: "alpha", warm: true, overlap: true, fail: true},
		{name: "duplicate-normalized-pin", legacy: "beta", minimum: "1.0.0", dependency: "alpha", duplicate: true, fail: true},
		{name: "wrong-archive-identity", legacy: "beta", minimum: "1.0.0", dependency: "alpha", wrongIdentity: true, fail: true},
		{name: "legacy-cycle", legacy: "beta", minimum: "1.0.0", dependency: "alpha", overlap: true, cycle: true, fail: true},
		{name: "legacy-self-cycle", legacy: "beta", minimum: "1.0.0", dependency: "alpha", selfCycle: true, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("WFCTL_PLUGIN_COMPAT_MODE", "warn")
			pluginDir := filepath.Join(t.TempDir(), "installed")
			if err := os.Mkdir(pluginDir, 0700); err != nil {
				t.Fatal(err)
			}
			// Unrelated content is not part of the install transaction.
			if err := os.WriteFile(filepath.Join(pluginDir, "sentinel"), []byte("unrelated"), 0600); err != nil {
				t.Fatal(err)
			}
			archive := func(name, version string) []byte {
				return buildPluginTarGz(t, name, []byte("#!/bin/sh\necho "+version+"\n"), minimalPluginJSON(name, version))
			}
			a1, a2, legacy := archive("alpha", "1.0.0"), archive("alpha", "2.0.0"), archive(tc.legacy, "1.0.0")
			gamma, zeta := archive("gamma", "1.0.0"), archive("zeta", "1.0.0")
			if tc.wrongIdentity {
				a1 = archive("gamma", "1.0.0")
			}
			sum := func(data []byte) string { h := sha256.Sum256(data); return hex.EncodeToString(h[:]) }
			var mu sync.Mutex
			var paths []string
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				paths = append(paths, r.URL.Path)
				mu.Unlock()
				switch r.URL.Path {
				case "/alpha1.tgz":
					_, _ = w.Write(a1)
				case "/alpha2.tgz":
					_, _ = w.Write(a2)
				case "/legacy.tgz":
					_, _ = w.Write(legacy)
				case "/gamma.tgz":
					_, _ = w.Write(gamma)
				case "/zeta.tgz":
					_, _ = w.Write(zeta)
				case "/plugins/zeta/manifest.json":
					m := makeTestManifestVersioned("zeta", "1.0.0", srv.URL+"/zeta.tgz", sum(zeta))
					m.Dependencies = []PluginDependency{{Name: "alpha", MinVersion: "1.0.0"}, {Name: "gamma", MinVersion: "1.0.0"}}
					if tc.cycle {
						m.Dependencies = append(m.Dependencies, PluginDependency{Name: "workflow-plugin-" + tc.legacy, MinVersion: "1.0.0"})
					}
					_ = json.NewEncoder(w).Encode(m)
				case "/plugins/alpha/manifest.json", "/plugins/workflow-plugin-alpha/manifest.json":
					_ = json.NewEncoder(w).Encode(makeTestManifestVersioned("alpha", "2.0.0", srv.URL+"/alpha2.tgz", sum(a2)))
				case "/plugins/" + tc.legacy + "/manifest.json", "/plugins/workflow-plugin-" + tc.legacy + "/manifest.json":
					digest := sum(legacy)
					if tc.badChecksum {
						digest = strings.Repeat("f", 64)
					}
					m := makeTestManifestVersioned(tc.legacy, "1.0.0", srv.URL+"/legacy.tgz", digest)
					m.Dependencies = []PluginDependency{{Name: tc.dependency, MinVersion: tc.minimum}}
					if tc.overlap {
						m.Dependencies = append(m.Dependencies, PluginDependency{Name: "gamma", MinVersion: "1.0.0"})
					}
					if tc.cycle {
						m.Dependencies = append(m.Dependencies, PluginDependency{Name: "zeta", MinVersion: "1.0.0"})
					}
					if tc.selfCycle {
						m.Dependencies = append(m.Dependencies, PluginDependency{Name: tc.legacy, MinVersion: "1.0.0"})
					}
					_ = json.NewEncoder(w).Encode(m)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			if err := os.WriteFile(".wfctl.yaml", []byte("registries:\n - name: test\n   type: static\n   url: "+srv.URL+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			exact := config.WfctlLockPluginEntry{Version: "1.0.0", Platforms: map[string]config.WfctlLockPlatform{currentPlatformKey(): {URL: srv.URL + "/alpha1.tgz", SHA256: sum(a1)}}}
			writeLock := func(mixed bool) {
				t.Helper()
				// Legacy entry first in the source manifest; persisted lock is canonical.
				m := &config.WfctlManifest{Version: 1, Plugins: []config.WfctlPluginEntry{{Name: "alpha", Version: "1.0.0"}}}
				lf := &config.WfctlLockfile{Version: 1, GeneratedAt: time.Unix(1, 0).UTC(), Plugins: map[string]config.WfctlLockPluginEntry{"alpha": exact}}
				if mixed {
					m.Plugins = append([]config.WfctlPluginEntry{{Name: tc.legacy, Version: "1.0.0"}}, m.Plugins...)
					lf.Plugins[tc.legacy] = config.WfctlLockPluginEntry{Version: "1.0.0"}
					if tc.overlap {
						m.Plugins = append(m.Plugins, config.WfctlPluginEntry{Name: "gamma", Version: "1.0.0"}, config.WfctlPluginEntry{Name: "zeta", Version: "1.0.0"})
						lf.Plugins["gamma"] = config.WfctlLockPluginEntry{Version: "1.0.0", Platforms: map[string]config.WfctlLockPlatform{currentPlatformKey(): {URL: srv.URL + "/gamma.tgz", SHA256: sum(gamma)}}}
						lf.Plugins["zeta"] = config.WfctlLockPluginEntry{Version: "1.0.0"}
					}
					if tc.duplicate {
						m.Plugins = append(m.Plugins, config.WfctlPluginEntry{Name: "workflow-plugin-alpha", Version: "1.0.0"})
						lf.Plugins["workflow-plugin-alpha"] = exact
					}
				}
				if err := config.SaveWfctlManifest("wfctl.yaml", m); err != nil {
					t.Fatal(err)
				}
				if err := config.PopulateWfctlLockfileProvenance(m, lf); err != nil {
					t.Fatal(err)
				}
				if err := config.SaveWfctlLockfile(".wfctl-lock.yaml", lf); err != nil {
					t.Fatal(err)
				}
			}
			args := []string{"--locked", "--plugin-dir", pluginDir}
			if tc.warm {
				writeLock(false)
				if err := runPluginInstall(args); err != nil {
					t.Fatal(err)
				}
			}
			before := mixedLockTree(t, pluginDir)
			mu.Lock()
			paths = nil
			mu.Unlock()
			writeLock(true)
			manifestBefore, err := os.ReadFile("wfctl.yaml")
			if err != nil {
				t.Fatal(err)
			}
			lockBefore, err := os.ReadFile(".wfctl-lock.yaml")
			if err != nil {
				t.Fatal(err)
			}
			err = runPluginInstall(args)
			after := mixedLockTree(t, pluginDir)
			manifestAfter, readErr := os.ReadFile("wfctl.yaml")
			if readErr != nil {
				t.Fatal(readErr)
			}
			lockAfter, readErr := os.ReadFile(".wfctl-lock.yaml")
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !bytes.Equal(manifestBefore, manifestAfter) || !bytes.Equal(lockBefore, lockAfter) {
				t.Fatal("locked files changed")
			}
			mu.Lock()
			observed := append([]string(nil), paths...)
			mu.Unlock()
			if tc.fail {
				if (tc.cycle || tc.selfCycle) && (err == nil || !strings.Contains(err.Error(), "circular dependency")) {
					t.Fatalf("expected explicit circular dependency error: %v", err)
				}
				if err == nil || !reflect.DeepEqual(before, after) {
					t.Fatalf("conflicting/corrupt mixed lock must refuse without changing prior tree: err=%v alpha=%s before=%v after=%v", err, readInstalledVersion(filepath.Join(pluginDir, "alpha")), before, after)
				}
			} else {
				if err != nil {
					t.Fatalf("compatible mixed lock: %v", err)
				}
				if got := readInstalledVersion(filepath.Join(pluginDir, "alpha")); got != "1.0.0" {
					t.Fatalf("locked alpha changed: %q", got)
				}
				alphaDir := filepath.Join(pluginDir, "alpha")
				for file, expected := range map[string][]byte{"alpha": []byte("#!/bin/sh\necho 1.0.0\n"), "plugin.json": minimalPluginJSON("alpha", "1.0.0")} {
					got, err := os.ReadFile(filepath.Join(alphaDir, file))
					if err != nil || !bytes.Equal(got, expected) {
						t.Fatalf("locked alpha %s byte mismatch: %v", file, err)
					}
				}
				metadataBytes, err := os.ReadFile(filepath.Join(alphaDir, lockfileInstallMetadataName))
				if err != nil {
					t.Fatal(err)
				}
				var meta lockfileInstallMetadata
				if err := json.Unmarshal(metadataBytes, &meta); err != nil {
					t.Fatal(err)
				}
				if meta.Version != "1.0.0" || meta.Platform != currentPlatformKey() || meta.URL != exact.Platforms[currentPlatformKey()].URL || meta.SHA256 != sum(a1) {
					t.Fatalf("locked alpha receipt mismatch: %+v", meta)
				}
				if !samePluginVersion(readInstalledVersion(filepath.Join(pluginDir, tc.legacy)), "1.0.0") {
					t.Fatal("legacy plugin not installed")
				}
				if tc.overlap && (!samePluginVersion(readInstalledVersion(filepath.Join(pluginDir, "zeta")), "1.0.0") || !samePluginVersion(readInstalledVersion(filepath.Join(pluginDir, "gamma")), "1.0.0")) {
					t.Fatal("overlapping pinned dependency and legacy root not installed")
				}
				for k, v := range before {
					if after[k] != v {
						t.Fatalf("existing path changed: %s", k)
					}
				}
			}
			for _, p := range observed {
				if p == "/alpha2.tgz" || (tc.warm && p == "/alpha1.tgz") {
					t.Fatal("resolver downloaded a replacement for immutable pin")
				}
			}
		})
	}
}

func mixedLockTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			out[rel] = "directory"
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		h := sha256.Sum256(b)
		out[rel] = hex.EncodeToString(h[:])
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// Final verification runs while rollback backups are still available.
func TestLockedPluginTransactionFinalVerificationRollback(t *testing.T) {
	root := t.TempDir()
	target, stage := filepath.Join(root, "installed"), filepath.Join(root, "staging")
	write := func(dir, name, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name, "value"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(target, "alpha", "old")
	write(target, "unrelated", "keep")
	write(stage, "alpha", "new")
	write(stage, "beta", "new")
	before := mixedLockTree(t, target)
	failure := errors.New("synthetic final custody failure")
	err := commitPluginTransaction(stage, target, func() error {
		if got, err := os.ReadFile(filepath.Join(target, "alpha", "value")); err != nil || string(got) != "new" {
			t.Fatalf("final verifier did not observe renamed candidate: %q %v", got, err)
		}
		return failure
	})
	if !errors.Is(err, failure) || !reflect.DeepEqual(before, mixedLockTree(t, target)) {
		t.Fatalf("final verification failure did not restore prior tree: %v", err)
	}
}
