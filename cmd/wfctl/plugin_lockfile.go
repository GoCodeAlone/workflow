package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/GoCodeAlone/workflow/config"
	"gopkg.in/yaml.v3"
)

// wfctlLockPath is the canonical lockfile path.
// Historically the lockfile shared the same file as the registry config
// (.wfctl.yaml), which caused a collision: after the first plugin install wrote
// the lockfile, subsequent LoadRegistryConfig reads found no "registries:" section
// and fell back to zero sources.  The lockfile is now written to .wfctl-lock.yaml.
// Backward-compat: loadPluginLockfile falls back to .wfctl.yaml when the new path
// is absent, and migrates the plugins section on the first write.
const wfctlLockPath = ".wfctl-lock.yaml"

// wfctlYAMLPath is kept for backward-compat reads and for the project config
// (git connect, deploy defaults). It is no longer used as the lockfile write target.
const wfctlYAMLPath = ".wfctl.yaml"

// wfctlManifestPath is the canonical path for the human-editable plugin manifest.
const wfctlManifestPath = "wfctl.yaml"

// PluginLockEntry records a pinned plugin version in the lockfile.
type PluginLockEntry struct {
	Version    string `yaml:"version"`
	Repository string `yaml:"repository,omitempty"`
	SHA256     string `yaml:"sha256,omitempty"`
	Registry   string `yaml:"registry,omitempty"`
}

// PluginLockfile represents the plugins section of .wfctl.yaml.
// It preserves all other keys in the file for safe round-trip writes.
type PluginLockfile struct {
	Plugins map[string]PluginLockEntry
	raw     map[string]any // preserved for round-trip writes
}

// loadPluginLockfile reads path and returns the plugins section.
// If the file does not exist, an empty lockfile is returned without error.
// When path equals wfctlLockPath and the file does not exist, it falls back to
// wfctlYAMLPath for backward compatibility with repositories that predate the
// lockfile rename. Content read from the legacy path is transparently migrated
// on the next Save call (which writes to wfctlLockPath).
func loadPluginLockfile(path string) (*PluginLockfile, error) {
	lf := &PluginLockfile{
		Plugins: make(map[string]PluginLockEntry),
		raw:     make(map[string]any),
	}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) && path == wfctlLockPath {
		// New lockfile absent — try the legacy .wfctl.yaml for migration.
		data, err = os.ReadFile(wfctlYAMLPath)
		if os.IsNotExist(err) {
			return lf, nil
		}
	}
	if os.IsNotExist(err) {
		return lf, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if err := yaml.Unmarshal(data, &lf.raw); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	// Extract and parse the plugins section if present.
	if pluginsRaw, ok := lf.raw["plugins"]; ok && pluginsRaw != nil {
		pluginsData, err := yaml.Marshal(pluginsRaw)
		if err != nil {
			return nil, fmt.Errorf("re-marshal plugins section: %w", err)
		}
		if err := yaml.Unmarshal(pluginsData, &lf.Plugins); err != nil {
			return nil, fmt.Errorf("parse plugins section: %w", err)
		}
	}
	return lf, nil
}

// installFromLockfile reads .wfctl-lock.yaml and installs all plugins.
// If the lockfile is in the new config.WfctlLockfile format (has version field),
// it uses installFromWfctlLockfile which supports platform URLs and sha256 verification.
// Otherwise it falls back to the legacy PluginLockfile behavior.
func installFromLockfile(pluginDir, cfgPath string) error {
	return installFromLockfileWithOptions(pluginDir, cfgPath, wfctlLockPath, false)
}

func installFromLockfileWithOptions(pluginDir, cfgPath, lockPath string, noWrite bool) error {
	// Locked installs must never fall back to a non-transactional legacy path.
	newLF, loadErr := config.LoadWfctlLockfile(lockPath)
	if noWrite {
		if loadErr != nil {
			return fmt.Errorf("load versioned lockfile: %w", loadErr)
		}
		return installLockedWfctlPlugins(pluginDir, cfgPath, newLF)
	}
	// Keep the historical new-format/legacy fallback for non-locked installs.
	if loadErr == nil && newLF.Version > 0 {
		return installFromWfctlLockfileWithOptions(pluginDir, lockPath, newLF, false)
	}

	// Legacy path.
	lf, err := loadPluginLockfile(lockPath)
	if err != nil {
		return fmt.Errorf("load lockfile: %w", err)
	}
	if len(lf.Plugins) == 0 {
		fmt.Println("No plugins pinned in .wfctl-lock.yaml.")
		fmt.Println("Run 'wfctl plugin install <name>@<version>' to install and pin a plugin.")
		return nil
	}
	// Function-scope guard (workflow#771 Task 3): suppress lockfile writes from
	// inner runPluginInstall during the loop, so the on-disk pinned entries are
	// not clobbered before checksum verification completes.
	installSkipLockfileUpdate = true
	defer func() { installSkipLockfileUpdate = false }()
	var failed []string
	for name, entry := range lf.Plugins {
		fmt.Fprintf(os.Stderr, "Installing %s %s...\n", name, entry.Version)
		installArgs := []string{"--plugin-dir", pluginDir}
		if cfgPath != "" {
			installArgs = append(installArgs, "--config", cfgPath)
		}
		if entry.Registry != "" {
			installArgs = append(installArgs, "--registry", entry.Registry)
		}
		// Pass just the name (no @version) so runPluginInstall does not
		// trigger lockfile updates that would overwrite the pinned entry
		// before we verify the checksum.
		installArgs = append(installArgs, name)
		if err := runPluginInstall(installArgs); err != nil {
			fmt.Fprintf(os.Stderr, "error installing %s: %v\n", name, err)
			failed = append(failed, name)
			continue
		}
		if entry.SHA256 != "" {
			pluginInstallDir := filepath.Join(pluginDir, name)
			if verifyErr := verifyInstalledChecksum(pluginInstallDir, name, entry.SHA256); verifyErr != nil {
				fmt.Fprintf(os.Stderr, "CHECKSUM MISMATCH for %s: %v\n", name, verifyErr)
				if removeErr := os.RemoveAll(pluginInstallDir); removeErr != nil {
					fmt.Fprintf(os.Stderr, "warning: could not remove plugin dir: %v\n", removeErr)
				}
				failed = append(failed, name)
				continue
			}
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("failed to install: %s", strings.Join(failed, ", "))
	}
	return nil
}

// mergeIntoNewFormatLockfile updates the new-format .wfctl-lock.yaml's
// Plugins[name] entry, preserving Platforms / Compatibility data while
// refreshing Version + Source. Returns true iff lockfile is v1 format
// (so caller can skip the legacy write path).
//
// name passed in normalized form. Helper handles existing entries keyed
// by long-form (e.g. "workflow-plugin-auth") by scanning for any key
// matching normalizePluginName.
func mergeIntoNewFormatLockfile(name, version, source string) bool {
	lf, err := config.LoadWfctlLockfile(wfctlLockPath)
	if err != nil || lf == nil || lf.Version == 0 {
		return false
	}
	if lf.Plugins == nil {
		lf.Plugins = make(map[string]config.WfctlLockPluginEntry)
	}
	// Lookup: exact match first, else scan for normalized-equivalent key.
	key := name
	if _, ok := lf.Plugins[name]; !ok {
		for existingKey := range lf.Plugins {
			if normalizePluginName(existingKey) == name {
				key = existingKey
				break
			}
		}
	}
	existing := lf.Plugins[key]
	existing.Version = version
	if source != "" {
		existing.Source = source
	}
	lf.Plugins[key] = existing
	_ = config.SaveWfctlLockfile(wfctlLockPath, lf)
	return true
}

// updateLockfileWithChecksum adds or updates a plugin entry in .wfctl-lock.yaml
// with SHA-256 checksum. The sha256Hash must be the hash of the installed binary,
// not the download archive.
// Silently no-ops if the lockfile cannot be read or written (install still succeeds).
func updateLockfileWithChecksum(pluginName, version, repository, registry, sha256Hash string) {
	if installSkipLockfileUpdate {
		return
	}
	// V1 format takes precedence: if .wfctl-lock.yaml exists with version: 1,
	// write ONLY to that path (preserves Platforms). Skip legacy save entirely.
	if mergeIntoNewFormatLockfile(pluginName, version, repository) {
		return
	}
	// Legacy fallback: no v1 lockfile present; write to legacy .wfctl.yaml plugins block.
	lf, err := loadPluginLockfile(wfctlLockPath)
	if err != nil {
		return
	}
	if lf.Plugins == nil {
		lf.Plugins = make(map[string]PluginLockEntry)
	}
	lf.Plugins[pluginName] = PluginLockEntry{
		Version:    version,
		Repository: repository,
		Registry:   registry,
		SHA256:     sha256Hash,
	}
	_ = lf.Save(wfctlLockPath)
}

// Save writes the lockfile back to path, updating the plugins section while
// preserving all other fields (project, git, deploy, etc.).
func (lf *PluginLockfile) Save(path string) error {
	if lf.raw == nil {
		lf.raw = make(map[string]any)
	}
	// Re-encode the typed plugins map into a yaml-compatible representation.
	pluginsData, err := yaml.Marshal(lf.Plugins)
	if err != nil {
		return fmt.Errorf("marshal plugins: %w", err)
	}
	var pluginsRaw any
	if err := yaml.Unmarshal(pluginsData, &pluginsRaw); err != nil {
		return fmt.Errorf("re-unmarshal plugins: %w", err)
	}
	lf.raw["plugins"] = pluginsRaw

	data, err := yaml.Marshal(lf.raw)
	if err != nil {
		return fmt.Errorf("marshal lockfile: %w", err)
	}
	return os.WriteFile(path, data, 0600) //nolint:gosec // G306: .wfctl.yaml is user-owned project config
}
