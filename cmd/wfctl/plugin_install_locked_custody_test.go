package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/config"
)

func TestLockedWarmCacheRefusesSymlinkAliases(t *testing.T) {
	for _, alias := range []string{"root", "alpha", "alpha/alpha", "alpha/plugin.json", "alpha/" + lockfileInstallMetadataName} {
		t.Run(alias, func(t *testing.T) {
			t.Chdir(t.TempDir())
			root := t.TempDir()
			pluginDir := filepath.Join(root, "installed")
			archive := buildPluginTarGz(t, "alpha", []byte("#!/bin/sh\necho fixture\n"), minimalPluginJSON("alpha", "1.0.0"))
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(archive) }))
			defer srv.Close()
			manifest := &config.WfctlManifest{Version: 1, Plugins: []config.WfctlPluginEntry{{Name: "alpha", Version: "1.0.0"}}}
			lock := &config.WfctlLockfile{Version: 1, GeneratedAt: time.Unix(1, 0).UTC(), Plugins: map[string]config.WfctlLockPluginEntry{"alpha": {Version: "1.0.0", Platforms: map[string]config.WfctlLockPlatform{currentPlatformKey(): {URL: srv.URL + "/alpha.tgz", SHA256: sha256Hex(archive)}}}}}
			if err := config.SaveWfctlManifest("wfctl.yaml", manifest); err != nil {
				t.Fatal(err)
			}
			if err := config.PopulateWfctlLockfileProvenance(manifest, lock); err != nil {
				t.Fatal(err)
			}
			if err := config.SaveWfctlLockfile(".wfctl-lock.yaml", lock); err != nil {
				t.Fatal(err)
			}
			args := []string{"--locked", "--plugin-dir", pluginDir}
			if err := runPluginInstall(args); err != nil {
				t.Fatal(err)
			}
			path := pluginDir
			if alias != "root" {
				path = filepath.Join(pluginDir, alias)
			}
			holder := t.TempDir()
			external := filepath.Join(holder, "external")
			if err := os.Rename(path, external); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(external, path); err != nil {
				t.Skipf("cannot create fixture symlink: %v", err)
			}
			before := mixedLockTree(t, holder)
			err := runPluginInstall(args)
			if !reflect.DeepEqual(before, mixedLockTree(t, holder)) {
				t.Fatal("external alias target changed")
			}
			if err == nil {
				info, statErr := os.Lstat(path)
				if statErr != nil || info.Mode()&os.ModeSymlink != 0 {
					t.Fatalf("accepted a warm symlink alias: %s", alias)
				}
			}
		})
	}
}

// Inject deterministic failures in either rollback mutation and preserve the
// sole prior copy alongside the original validation and rollback errors.
func TestLockedRollbackRetainsBackupOnRestoreFailure(t *testing.T) {
	for _, phase := range []string{"remove", "rename"} {
		t.Run(phase, func(t *testing.T) {
			root := t.TempDir()
			target, stage := filepath.Join(root, "installed"), filepath.Join(root, "staging")
			for _, dir := range []string{target, stage} {
				for _, name := range []string{"alpha", "beta"} {
					if err := os.MkdirAll(filepath.Join(dir, name), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, name, "value"), []byte(filepath.Base(dir)), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			failure, rollbackFailure := errors.New("synthetic final failure"), errors.New("synthetic rollback failure")
			alpha := filepath.Join(target, "alpha")
			ops := pluginTransactionOps{
				removeAll: func(path string) error {
					if phase == "remove" && path == alpha {
						return rollbackFailure
					}
					return os.RemoveAll(path)
				},
				rename: func(oldPath, newPath string) error {
					if phase == "rename" && newPath == alpha && strings.HasPrefix(filepath.Base(filepath.Dir(oldPath)), ".wfctl-global-backup-") {
						return rollbackFailure
					}
					return os.Rename(oldPath, newPath)
				},
			}
			err := commitPluginTransactionWithOps(stage, target, func() error { return failure }, ops)
			backups, globErr := filepath.Glob(filepath.Join(root, ".wfctl-global-backup-*", "alpha", "value"))
			if globErr != nil || len(backups) != 1 {
				t.Fatalf("failed rollback deleted backup: %v %v err=%v", backups, globErr, err)
			}
			data, readErr := os.ReadFile(backups[0])
			if readErr != nil || string(data) != "installed" || !errors.Is(err, failure) || !errors.Is(err, rollbackFailure) || !strings.Contains(err.Error(), "rollback incomplete") {
				t.Fatalf("failed rollback custody not retained: %s %v %v", data, readErr, err)
			}
			if beta, err := os.ReadFile(filepath.Join(target, "beta", "value")); err != nil || string(beta) != "installed" {
				t.Fatalf("unaffected rollback did not restore beta: %q %v", beta, err)
			}
		})
	}
}

// Matching provenance hashes are not authorization to process an unsupported
// schema or fall back to an older non-transactional installer.
func TestLockedInstallRejectsUnsupportedSchemaBeforeIO(t *testing.T) {
	for _, version := range []int{-1, 0, 2} {
		for _, ci := range []bool{false, true} {
			t.Run(fmt.Sprintf("version-%d/ci-%t", version, ci), func(t *testing.T) {
				t.Chdir(t.TempDir())
				t.Setenv("WFCTL_PLUGIN_COMPAT_MODE", "warn")
				pluginDir := filepath.Join(t.TempDir(), "installed")
				if err := os.MkdirAll(pluginDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(pluginDir, "sentinel"), []byte("prior contents"), 0600); err != nil {
					t.Fatal(err)
				}
				before := mixedLockTree(t, pluginDir)
				archive := buildPluginTarGz(t, "alpha", []byte("#!/bin/sh\necho fixture\n"), minimalPluginJSON("alpha", "1.0.0"))
				var requests atomic.Int64
				var srv *httptest.Server
				srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					switch r.URL.Path {
					case "/plugins/alpha/manifest.json":
						_ = json.NewEncoder(w).Encode(makeTestManifestVersioned("alpha", "1.0.0", srv.URL+"/alpha.tgz", sha256Hex(archive)))
					case "/alpha.tgz":
						_, _ = w.Write(archive)
					default:
						http.NotFound(w, r)
					}
				}))
				defer srv.Close()
				if err := os.WriteFile(".wfctl.yaml", []byte("registries:\n - name: test\n   type: static\n   url: "+srv.URL+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				manifest := &config.WfctlManifest{Version: 1, Plugins: []config.WfctlPluginEntry{{Name: "alpha", Version: "1.0.0"}}}
				lock := &config.WfctlLockfile{Version: version, GeneratedAt: time.Unix(1, 0).UTC(), Plugins: map[string]config.WfctlLockPluginEntry{"alpha": {Version: "1.0.0", Platforms: map[string]config.WfctlLockPlatform{currentPlatformKey(): {URL: srv.URL + "/alpha.tgz", SHA256: sha256Hex(archive)}}}}}
				if err := config.SaveWfctlManifest("wfctl.yaml", manifest); err != nil {
					t.Fatal(err)
				}
				if err := config.PopulateWfctlLockfileProvenance(manifest, lock); err != nil {
					t.Fatal(err)
				}
				if err := config.SaveWfctlLockfile(".wfctl-lock.yaml", lock); err != nil {
					t.Fatal(err)
				}
				if err := config.ValidateWfctlLockfileProvenance(manifest, lock); err != nil {
					t.Fatalf("fixture provenance not self-consistent: %v", err)
				}
				manifestBefore, err := os.ReadFile("wfctl.yaml")
				if err != nil {
					t.Fatal(err)
				}
				lockBefore, err := os.ReadFile(".wfctl-lock.yaml")
				if err != nil {
					t.Fatal(err)
				}
				if ci {
					err = runPluginCI([]string{"--plugin-dir", pluginDir})
				} else {
					err = runPluginInstall([]string{"--locked", "--plugin-dir", pluginDir})
				}
				if err == nil || !strings.Contains(err.Error(), "unsupported lockfile version") || requests.Load() != 0 || !reflect.DeepEqual(before, mixedLockTree(t, pluginDir)) {
					t.Fatalf("unsupported schema did not refuse before I/O: err=%v requests=%d", err, requests.Load())
				}
				manifestAfter, err := os.ReadFile("wfctl.yaml")
				if err != nil {
					t.Fatal(err)
				}
				lockAfter, err := os.ReadFile(".wfctl-lock.yaml")
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(manifestBefore, manifestAfter) || !bytes.Equal(lockBefore, lockAfter) {
					t.Fatal("locked project files mutated")
				}
			})
		}
	}
}
