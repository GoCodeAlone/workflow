package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/GoCodeAlone/workflow/config"
)

// installLockedWfctlPlugins stages the requested lock closure as one transaction.
// Legacy registry dependencies may resolve unpinned plugins, but cannot replace
// or select an alternative version of any normalized lock identity.
func installLockedWfctlPlugins(pluginDir, cfgPath string, lf *config.WfctlLockfile) error {
	if lf.Version != 1 {
		return fmt.Errorf("unsupported lockfile version %d; locked installs require version 1", lf.Version)
	}
	if len(lf.Plugins) == 0 {
		fmt.Println("No plugins pinned in .wfctl-lock.yaml.")
		return nil
	}
	platform := currentPlatformKey()
	pins := &lockedDependencyPins{versions: make(map[string]string, len(lf.Plugins)), edges: make(map[string][]string)}
	names := make([]string, 0, len(lf.Plugins))
	for name, entry := range lf.Plugins {
		normalized := normalizePluginName(name)
		if !validLockedPluginName(normalized) || strings.TrimSpace(entry.Version) == "" {
			return fmt.Errorf("invalid locked plugin identity %q@%s", name, entry.Version)
		}
		if _, exists := pins.versions[normalized]; exists {
			return fmt.Errorf("ambiguous normalized lock identity %q", normalized)
		}
		pins.versions[normalized] = entry.Version
		if len(entry.Platforms) > 0 {
			plat, ok := entry.Platforms[platform]
			if !ok || plat.URL == "" {
				return fmt.Errorf("locked plugin %q missing URL for current platform %s", name, platform)
			}
			if err := validateSHA256Hex(plat.SHA256); err != nil {
				return fmt.Errorf("locked plugin %q missing valid archive SHA256: %w", name, err)
			}
		}
		names = append(names, name)
	}
	sort.Strings(names)

	pluginDir = filepath.Clean(pluginDir)
	if info, err := os.Lstat(pluginDir); err == nil {
		if !info.IsDir() {
			return fmt.Errorf("locked plugin root %q must be a real directory", pluginDir)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	parentDir := filepath.Dir(pluginDir)
	if err := os.MkdirAll(parentDir, 0750); err != nil {
		return err
	}
	stagingRoot, err := os.MkdirTemp(parentDir, ".wfctl-locked-install-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stagingRoot) //nolint:errcheck

	previousSkip := installSkipLockfileUpdate
	installSkipLockfileUpdate = true
	defer func() { installSkipLockfileUpdate = previousSkip }()

	// Materialize exact archives first; verified warm entries stay untouched.
	cached := make(map[string]bool, len(names))
	content := make(map[string][3]string, len(names))
	for _, name := range names {
		entry := lf.Plugins[name]
		if len(entry.Platforms) == 0 {
			continue
		}
		plat := entry.Platforms[platform]
		root := stagingRoot
		if verifyLockedPluginIdentity(pluginDir, name, entry.Version) == nil && verifyLockedArchiveReceipt(pluginDir, name, entry, platform, plat) == nil {
			cached[name] = true
			root = pluginDir
		} else {
			if err := installFromURLWithIdentity(plat.URL, stagingRoot, plat.SHA256, false, normalizePluginName(name), entry.Version); err != nil {
				return fmt.Errorf("install locked plugin %q: %w", name, err)
			}
			if err := writeLockfileInstallMetadata(stagingRoot, name, entry, platform, plat); err != nil {
				return fmt.Errorf("record locked plugin %q metadata: %w", name, err)
			}
		}
		hashes, err := lockedPluginContent(root, name)
		if err != nil {
			return fmt.Errorf("capture locked plugin %q: %w", name, err)
		}
		content[name] = hashes
	}
	for _, name := range names {
		entry := lf.Plugins[name]
		if len(entry.Platforms) > 0 {
			continue
		}
		args := []string{"--plugin-dir", stagingRoot}
		if cfgPath != "" {
			args = append(args, "--config", cfgPath)
		}
		args = append(args, name+"@"+entry.Version)
		if err := runPluginInstallWithPins(args, pins); err != nil {
			return fmt.Errorf("install legacy locked plugin %q: %w", name, err)
		}
	}

	if err := pins.checkCycles(); err != nil {
		return err
	}

	verify := func(final bool) error {
		for _, name := range names {
			entry := lf.Plugins[name]
			root := stagingRoot
			if cached[name] || final {
				root = pluginDir
			}
			if err := verifyLockedPluginIdentity(root, name, entry.Version); err != nil {
				return err
			}
			if len(entry.Platforms) > 0 {
				if err := verifyLockedArchiveReceipt(root, name, entry, platform, entry.Platforms[platform]); err != nil {
					return err
				}
				if hashes, err := lockedPluginContent(root, name); err != nil || hashes != content[name] {
					return fmt.Errorf("locked plugin %q byte custody verification failed: %v", name, err)
				}
			}
		}
		return nil
	}
	if err := verify(false); err != nil {
		return err
	}
	return commitPluginTransaction(stagingRoot, pluginDir, func() error { return verify(true) })
}

// Match the installed manifest's lowercase identifier domain, rejecting path
// separators, aliases that normalize to empty, and case-folding collisions.
func validLockedPluginName(name string) bool {
	if name == "" || name[0] < 'a' || name[0] > 'z' || name[len(name)-1] == '-' || !filepath.IsLocal(name) {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' {
			return false
		}
	}
	return true
}

func verifyLockedPluginIdentity(root, name, version string) error {
	normalized := normalizePluginName(name)
	dir := filepath.Join(root, normalized)
	if err := lockedRealDirectory(root); err != nil {
		return err
	}
	if err := lockedRealDirectory(dir); err != nil {
		return err
	}
	for _, file := range []string{normalized, "plugin.json"} {
		if err := lockedRealFile(filepath.Join(dir, file)); err != nil {
			return err
		}
	}
	if err := verifyInstalledPlugin(dir, normalized); err != nil {
		return fmt.Errorf("verify locked plugin %q: %w", name, err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "plugin.json"))
	if err != nil {
		return err
	}
	var identity installedPluginJSON
	if err := json.Unmarshal(data, &identity); err != nil {
		return err
	}
	if normalizePluginName(identity.Name) != normalized || !samePluginVersion(identity.Version, version) {
		return fmt.Errorf("installed identity %q@%s does not match locked %q@%s", identity.Name, identity.Version, name, version)
	}
	return nil
}

// Bind the installed executable, manifest and archive receipt to this invocation.
// For an existing warm cache this proves preservation, not fresh archive attestation.
func lockedPluginContent(root, name string) ([3]string, error) {
	var hashes [3]string
	normalized := normalizePluginName(name)
	dir := filepath.Join(root, normalized)
	if err := lockedRealDirectory(root); err != nil {
		return hashes, err
	}
	if err := lockedRealDirectory(dir); err != nil {
		return hashes, err
	}
	for i, file := range []string{normalized, "plugin.json", lockfileInstallMetadataName} {
		path := filepath.Join(dir, file)
		if err := lockedRealFile(path); err != nil {
			return hashes, err
		}
		digest, err := hashFileSHA256(path)
		if err != nil {
			return hashes, err
		}
		hashes[i] = digest
	}
	return hashes, nil
}

// Direct cache aliases are not an installed lock closure. This is not a
// filesystem sandbox against a host administrator racing local path changes.
func lockedRealDirectory(path string) error {
	info, err := os.Lstat(filepath.Clean(path))
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("locked plugin directory %q is not a real directory", path)
	}
	return nil
}

func lockedRealFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("locked plugin file %q is not a regular file", path)
	}
	return nil
}

func verifyLockedArchiveReceipt(root, name string, entry config.WfctlLockPluginEntry, platform string, plat config.WfctlLockPlatform) error {
	if err := lockedRealFile(filepath.Join(root, normalizePluginName(name), lockfileInstallMetadataName)); err != nil {
		return err
	}
	ok, err := installedPluginSatisfiesLock(root, name, entry, platform, plat)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("locked plugin %q archive custody verification failed", name)
	}
	return nil
}

// Edges are observed only from manifests the existing legacy resolver already
// reads. Exact archive-only entries are never rediscovered or given invented
// dependencies. Validate cycles skipped when the resolver encounters a pin.
type lockedDependencyPins struct {
	versions map[string]string
	edges    map[string][]string
}

func (p *lockedDependencyPins) checkCycles() error {
	visiting, done := make(map[string]bool), make(map[string]bool)
	var path []string
	var visit func(string) error
	visit = func(name string) error {
		if visiting[name] {
			return fmt.Errorf("circular dependency detected: %s", strings.Join(append(path, name), " → "))
		}
		if done[name] {
			return nil
		}
		visiting[name] = true
		path = append(path, name)
		for _, child := range p.edges[name] {
			if err := visit(child); err != nil {
				return err
			}
		}
		path = path[:len(path)-1]
		visiting[name] = false
		done[name] = true
		return nil
	}
	names := make([]string, 0, len(p.edges))
	for name := range p.edges {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := visit(name); err != nil {
			return err
		}
	}
	return nil
}
