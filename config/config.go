package config

import (
	"fmt"
	"os"
	pathpkg "path/filepath"

	"gopkg.in/yaml.v3"
)

// WorkflowRef is a reference to a workflow config file within an application config.
type WorkflowRef struct {
	// File is the path to the workflow YAML config file (relative to the application config).
	File string `json:"file" yaml:"file"`
	// Name is an optional override for the workflow's name within the application namespace.
	// If empty, the filename stem (without extension) is used.
	Name string `json:"name,omitempty" yaml:"name,omitempty"`
}

// ApplicationInfo holds top-level metadata about a multi-workflow application.
type ApplicationInfo struct {
	// Name is the application name.
	Name string `json:"name" yaml:"name"`
	// Workflows lists the workflow config files that make up this application.
	Workflows []WorkflowRef `json:"workflows" yaml:"workflows"`
}

// ApplicationConfig is the top-level config for a multi-workflow application.
// It references multiple workflow config files that share a module registry.
type ApplicationConfig struct {
	// Application holds the application-level metadata and workflow references.
	Application ApplicationInfo `json:"application" yaml:"application"`
	// ConfigDir is the directory of the application config file, used for resolving relative paths.
	ConfigDir string `json:"-" yaml:"-"`
}

// LoadApplicationConfig loads an application config from a YAML file.
func LoadApplicationConfig(filepath string) (*ApplicationConfig, error) {
	data, err := os.ReadFile(filepath)
	if err != nil {
		return nil, fmt.Errorf("failed to read application config file: %w", err)
	}

	var cfg ApplicationConfig
	if err := decodeWorkflow(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse application config file: %w", err)
	}

	// Store the config file's directory for relative path resolution
	absPath, err := pathpkg.Abs(filepath)
	if err == nil {
		cfg.ConfigDir = pathpkg.Dir(absPath)
	}

	return &cfg, nil
}

// IsApplicationConfig returns true if the YAML data contains an application-level config
// (i.e., has an "application" key with a "workflows" section).
func IsApplicationConfig(data []byte) bool {
	var probe struct {
		Application *struct {
			Workflows []any `yaml:"workflows"`
		} `yaml:"application"`
	}
	if err := yaml.Unmarshal(data, &probe); err != nil {
		return false
	}
	return probe.Application != nil && len(probe.Application.Workflows) > 0
}

// ModuleConfig represents a single module configuration
type ModuleConfig struct {
	Name         string                                 `json:"name" yaml:"name"`
	Type         string                                 `json:"type" yaml:"type"`
	Satisfies    []string                               `json:"satisfies,omitempty" yaml:"satisfies,omitempty"`
	Protected    bool                                   `json:"protected,omitempty" yaml:"protected,omitempty"`
	Config       map[string]any                         `json:"config,omitempty" yaml:"config,omitempty"`
	DependsOn    []string                               `json:"dependsOn,omitempty" yaml:"dependsOn,omitempty"`
	Branches     map[string]string                      `json:"branches,omitempty" yaml:"branches,omitempty"`
	Environments map[string]*InfraEnvironmentResolution `json:"environments,omitempty" yaml:"environments,omitempty"`
}

// RequiresConfig declares what capabilities and plugins a workflow needs.
type RequiresConfig struct {
	Capabilities []string            `json:"capabilities,omitempty" yaml:"capabilities,omitempty"`
	Plugins      []PluginRequirement `json:"plugins,omitempty" yaml:"plugins,omitempty"`
}

// PluginRequirement specifies a required plugin with optional version constraint.
type PluginRequirement struct {
	Name    string                 `json:"name" yaml:"name"`
	Version string                 `json:"version,omitempty" yaml:"version,omitempty"`
	Source  string                 `json:"source,omitempty" yaml:"source,omitempty"`
	Auth    *PluginRequirementAuth `json:"auth,omitempty" yaml:"auth,omitempty"`
	Verify  *PluginVerifyConfig    `json:"verify,omitempty" yaml:"verify,omitempty"`
}

// PluginRequirementAuth holds credentials for fetching a private plugin.
type PluginRequirementAuth struct {
	Env string `json:"env,omitempty" yaml:"env,omitempty"`
}

// PluginVerifyConfig controls supply-chain verification for a plugin install.
// Consumed by the install_verify hook handler in workflow-plugin-supply-chain.
type PluginVerifyConfig struct {
	// Signature controls cosign signature verification: required | allow-missing | off
	Signature string `json:"signature,omitempty" yaml:"signature,omitempty"`
	// SBOM controls SBOM presence check: required | allow-missing | off
	SBOM string `json:"sbom,omitempty" yaml:"sbom,omitempty"`
	// VulnPolicy controls OSV vulnerability scan policy: block-critical | warn | off
	VulnPolicy string `json:"vuln_policy,omitempty" yaml:"vuln_policy,omitempty"`
}

// SidecarConfig defines a sidecar container to run alongside the workflow application.
type SidecarConfig struct {
	Name      string         `json:"name" yaml:"name"`
	Type      string         `json:"type" yaml:"type"`
	Config    map[string]any `json:"config,omitempty" yaml:"config,omitempty"`
	DependsOn []string       `json:"dependsOn,omitempty" yaml:"dependsOn,omitempty"`
}

// ExternalPluginDecl declares an external plugin that the engine should load.
// When AutoFetch is true and the plugin is not found locally, the engine will
// call wfctl to download it from the registry before loading.
type ExternalPluginDecl struct {
	// Name is the plugin name as registered in the plugin registry.
	Name string `json:"name" yaml:"name"`
	// Version is an optional version specifier forwarded to wfctl plugin install
	// as name@version. Simple constraints (>=, ^, ~) are stripped to extract the
	// version; compound constraints fall back to installing the latest.
	// Used only when AutoFetch is true.
	Version string `json:"version,omitempty" yaml:"version,omitempty"`
	// AutoFetch controls whether the engine should download the plugin
	// automatically if it is not found in the local plugin directory.
	AutoFetch bool `json:"autoFetch,omitempty" yaml:"autoFetch,omitempty"`
}

// PluginsConfig holds the top-level plugins configuration section.
type PluginsConfig struct {
	// External lists external plugins that the engine should discover and load.
	External []ExternalPluginDecl `json:"external,omitempty" yaml:"external,omitempty"`
}

// WorkflowConfig represents the overall configuration for the workflow engine
type WorkflowConfig struct {
	Imports        []string                      `json:"imports,omitempty" yaml:"imports,omitempty"`
	ModuleGraph    *ModuleGraph                  `json:"moduleGraph,omitempty" yaml:"moduleGraph,omitempty"`
	Modules        []ModuleConfig                `json:"modules" yaml:"modules"`
	Workflows      map[string]any                `json:"workflows" yaml:"workflows"`
	Triggers       map[string]any                `json:"triggers" yaml:"triggers"`
	Pipelines      map[string]any                `json:"pipelines,omitempty" yaml:"pipelines,omitempty"`
	Platform       map[string]any                `json:"platform,omitempty" yaml:"platform,omitempty"`
	Requires       *RequiresConfig               `json:"requires,omitempty" yaml:"requires,omitempty"`
	Plugins        *PluginsConfig                `json:"plugins,omitempty" yaml:"plugins,omitempty"`
	Sidecars       []SidecarConfig               `json:"sidecars,omitempty" yaml:"sidecars,omitempty"`
	Infrastructure *InfrastructureConfig         `json:"infrastructure,omitempty" yaml:"infrastructure,omitempty"`
	Engine         *EngineConfig                 `json:"engine,omitempty" yaml:"engine,omitempty"`
	CI             *CIConfig                     `json:"ci,omitempty" yaml:"ci,omitempty"`
	Environments   map[string]*EnvironmentConfig `json:"environments,omitempty" yaml:"environments,omitempty"`
	Secrets        *SecretsConfig                `json:"secrets,omitempty" yaml:"secrets,omitempty"`
	Vars           *VariablesConfig              `json:"vars,omitempty" yaml:"vars,omitempty"`
	Variables      *VariablesConfig              `json:"variables,omitempty" yaml:"variables,omitempty"`
	Infra          *InfraConfig                  `json:"infra,omitempty" yaml:"infra,omitempty"`
	SecretStores   map[string]*SecretStoreConfig `json:"secretStores,omitempty" yaml:"secretStores,omitempty"`
	Services       map[string]*ServiceConfig     `json:"services,omitempty" yaml:"services,omitempty"`
	Mesh           *MeshConfig                   `json:"mesh,omitempty" yaml:"mesh,omitempty"`
	Networking     *NetworkingConfig             `json:"networking,omitempty" yaml:"networking,omitempty"`
	Security       *SecurityConfig               `json:"security,omitempty" yaml:"security,omitempty"`
	ConfigDir      string                        `json:"-" yaml:"-"` // directory containing the config file, used for relative path resolution
}

// EngineConfig holds engine-level runtime settings.
type EngineConfig struct {
	Validation *EngineValidationConfig `json:"validation,omitempty" yaml:"validation,omitempty"`
}

// EngineValidationConfig controls startup and execution-time validation behaviour.
type EngineValidationConfig struct {
	// TemplateRefs controls template cross-reference validation at startup.
	// Allowed values: "off" (skip), "warn" (log warnings, default), "error" (fail on any validation issues).
	TemplateRefs string `json:"templateRefs,omitempty" yaml:"templateRefs,omitempty"`
}

// InfrastructureConfig holds infrastructure resource declarations.
type InfrastructureConfig struct {
	Resources []InfraResourceConfig `json:"resources" yaml:"resources"`
}

// InfraResourceConfig describes a single infrastructure resource to provision.
type InfraResourceConfig struct {
	Name     string         `json:"name" yaml:"name"`
	Type     string         `json:"type" yaml:"type"`
	Provider string         `json:"provider,omitempty" yaml:"provider,omitempty"`
	Config   map[string]any `json:"config,omitempty" yaml:"config,omitempty"`
	// Environments maps environment names to per-environment resolution strategies.
	Environments map[string]*InfraEnvironmentResolution `json:"environments,omitempty" yaml:"environments,omitempty"`
}

// ResolveRelativePath resolves a path relative to the config file's directory.
// If the path is absolute, it is returned as-is.
func (c *WorkflowConfig) ResolveRelativePath(path string) string {
	if path == "" || c.ConfigDir == "" {
		return path
	}
	if pathpkg.IsAbs(path) {
		return path
	}
	return pathpkg.Join(c.ConfigDir, path)
}

// LoadFromFile loads a workflow configuration from a YAML file.
// If the config contains an "imports" field, referenced files are loaded
// recursively and merged. The importing file's definitions take precedence
// over imported ones for map-based fields (workflows, triggers, pipelines,
// platform). Modules are concatenated with the main file's modules first.
func LoadFromFile(filepath string) (*WorkflowConfig, error) {
	return loadFromFileWithImports(filepath, nil)
}

func loadFromFileWithImports(filepath string, seen map[string]bool) (*WorkflowConfig, error) {
	absPath, err := pathpkg.Abs(filepath)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve path %s: %w", filepath, err)
	}

	// Circular import detection
	if seen == nil {
		seen = make(map[string]bool)
	}
	if seen[absPath] {
		return nil, fmt.Errorf("circular import detected: %s", filepath)
	}
	seen[absPath] = true
	defer delete(seen, absPath)

	data, err := os.ReadFile(absPath)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	var cfg WorkflowConfig
	if err := decodeWorkflow(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}

	cfg.ConfigDir = pathpkg.Dir(absPath)

	// Process imports
	if len(cfg.Imports) > 0 {
		if err := cfg.processImports(seen); err != nil {
			return nil, err
		}
	}

	// Apply hardened defaults for ci.build.security after all merging is done.
	cfg.applyBuildDefaults()

	// Emit deprecation warning when inline plugin version/source fields are present.
	warnIfInlinePluginVersions(&cfg)

	return &cfg, nil
}

// processImports loads all imported config files and merges them into this config.
// Imported definitions provide defaults — the importing file's own definitions take
// precedence for map-based fields (workflows, triggers, pipelines, platform).
// Modules are appended after the main file's modules.
//
// Import order follows depth-first traversal: if main.yaml imports [A, B] and A
// imports C, the final module order is: main's modules, A's modules, C's modules,
// B's modules. Diamond imports (multiple files importing a shared dependency) are
// allowed — the shared file is loaded each time but only non-duplicate map keys
// are added (main-file-wins semantics).
func (cfg *WorkflowConfig) processImports(seen map[string]bool) error {
	for _, imp := range cfg.Imports {
		impPath := imp
		if !pathpkg.IsAbs(impPath) {
			impPath = pathpkg.Join(cfg.ConfigDir, impPath)
		}

		impCfg, err := loadFromFileWithImports(impPath, seen)
		if err != nil {
			return fmt.Errorf("import %q: %w", imp, err)
		}

		// Merge imported modules — deduplicate by name (first definition wins)
		existingModules := make(map[string]struct{}, len(cfg.Modules))
		for _, m := range cfg.Modules {
			existingModules[m.Name] = struct{}{}
		}
		for _, m := range impCfg.Modules {
			if _, exists := existingModules[m.Name]; exists {
				continue
			}
			cfg.Modules = append(cfg.Modules, m)
			existingModules[m.Name] = struct{}{}
		}

		// Merge maps — imported values only added if not already defined in main file
		if cfg.Workflows == nil {
			cfg.Workflows = make(map[string]any)
		}
		for k, v := range impCfg.Workflows {
			if _, exists := cfg.Workflows[k]; !exists {
				cfg.Workflows[k] = v
			}
		}

		if cfg.Triggers == nil {
			cfg.Triggers = make(map[string]any)
		}
		for k, v := range impCfg.Triggers {
			if _, exists := cfg.Triggers[k]; !exists {
				cfg.Triggers[k] = v
			}
		}

		if cfg.Pipelines == nil {
			cfg.Pipelines = make(map[string]any)
		}
		for k, v := range impCfg.Pipelines {
			if _, exists := cfg.Pipelines[k]; !exists {
				cfg.Pipelines[k] = v
			}
		}

		if impCfg.Platform != nil {
			if cfg.Platform == nil {
				cfg.Platform = make(map[string]any)
			}
			for k, v := range impCfg.Platform {
				if _, exists := cfg.Platform[k]; !exists {
					cfg.Platform[k] = v
				}
			}
		}

		mergeImportedCI(cfg, impCfg.CI)

		// Merge external plugin declarations — deduplicate by name (first definition wins)
		if impCfg.Plugins != nil && len(impCfg.Plugins.External) > 0 {
			if cfg.Plugins == nil {
				cfg.Plugins = &PluginsConfig{}
			}
			existingPlugins := make(map[string]struct{}, len(cfg.Plugins.External))
			for _, ep := range cfg.Plugins.External {
				existingPlugins[ep.Name] = struct{}{}
			}
			for _, ep := range impCfg.Plugins.External {
				if _, exists := existingPlugins[ep.Name]; exists {
					continue
				}
				cfg.Plugins.External = append(cfg.Plugins.External, ep)
				existingPlugins[ep.Name] = struct{}{}
			}
		}

		// Merge sidecars — deduplicate by name (first definition wins)
		existingSidecars := make(map[string]struct{}, len(cfg.Sidecars))
		for _, sc := range cfg.Sidecars {
			existingSidecars[sc.Name] = struct{}{}
		}
		for _, sc := range impCfg.Sidecars {
			if _, exists := existingSidecars[sc.Name]; exists {
				continue
			}
			cfg.Sidecars = append(cfg.Sidecars, sc)
			existingSidecars[sc.Name] = struct{}{}
		}

		// Merge SecretStores — per-store dedupe by name (parent wins).
		// SecretsConfig.DefaultStore + SecretEntry.Store reference these by
		// name via ResolveSecretStore / getProviderForStore, so the import
		// merge must include the store map; otherwise an imported store name
		// is later treated as a raw provider and provider construction fails.
		if len(impCfg.SecretStores) > 0 {
			if cfg.SecretStores == nil {
				cfg.SecretStores = make(map[string]*SecretStoreConfig, len(impCfg.SecretStores))
			}
			for k, v := range impCfg.SecretStores {
				if _, exists := cfg.SecretStores[k]; !exists {
					cfg.SecretStores[k] = v
				}
			}
		}

		// Merge Environments — per-env dedupe by name (parent wins).
		// ResolveSecretStore consults Environments[env].SecretsStoreOverride
		// to route secrets to a specific store for a given environment. A
		// shared imported file commonly defines per-env overrides while the
		// main file only redeclares envs it customizes; without merging,
		// imported overrides are dropped and secrets fall back to
		// defaultStore/provider — silently fetching from the wrong backend.
		if len(impCfg.Environments) > 0 {
			if cfg.Environments == nil {
				cfg.Environments = make(map[string]*EnvironmentConfig, len(impCfg.Environments))
			}
			for k, v := range impCfg.Environments {
				if _, exists := cfg.Environments[k]; !exists {
					cfg.Environments[k] = v
				}
			}
		}

		// Merge top-level secrets. Generate (dedupe by Key) and Entries
		// (dedupe by Name) are appended. Scalar fields follow parent-wins.
		// `Config` is a map[string]any: per-key merge so an imported "shared
		// defaults" config can survive a partial main-file override (e.g.
		// import provides {repo, token_env}; main only sets {token_env}).
		if impCfg.Secrets != nil {
			if cfg.Secrets == nil {
				cfg.Secrets = &SecretsConfig{}
			}
			// Scalar fields: parent wins; only adopt if unset on parent.
			if cfg.Secrets.DefaultStore == "" {
				cfg.Secrets.DefaultStore = impCfg.Secrets.DefaultStore
			}
			if cfg.Secrets.Provider == "" {
				cfg.Secrets.Provider = impCfg.Secrets.Provider
			}
			// Config map: per-key merge — main wins on conflicts, imported
			// keys not present in main are preserved (shared-defaults pattern).
			if len(impCfg.Secrets.Config) > 0 {
				if cfg.Secrets.Config == nil {
					cfg.Secrets.Config = make(map[string]any, len(impCfg.Secrets.Config))
				}
				for k, v := range impCfg.Secrets.Config {
					if _, exists := cfg.Secrets.Config[k]; !exists {
						cfg.Secrets.Config[k] = v
					}
				}
			}
			if cfg.Secrets.Rotation == nil {
				cfg.Secrets.Rotation = impCfg.Secrets.Rotation
			}
			// Generate slice — dedupe by Key (first definition wins).
			existingGen := make(map[string]struct{}, len(cfg.Secrets.Generate))
			for _, g := range cfg.Secrets.Generate {
				existingGen[g.Key] = struct{}{}
			}
			for _, g := range impCfg.Secrets.Generate {
				if _, exists := existingGen[g.Key]; exists {
					continue
				}
				cfg.Secrets.Generate = append(cfg.Secrets.Generate, g)
				existingGen[g.Key] = struct{}{}
			}
			// Entries slice — dedupe by Name (first definition wins).
			existingEntries := make(map[string]struct{}, len(cfg.Secrets.Entries))
			for _, e := range cfg.Secrets.Entries {
				existingEntries[e.Name] = struct{}{}
			}
			for _, e := range impCfg.Secrets.Entries {
				if _, exists := existingEntries[e.Name]; exists {
					continue
				}
				cfg.Secrets.Entries = append(cfg.Secrets.Entries, e)
				existingEntries[e.Name] = struct{}{}
			}
		}
		mergeImportedVariables(&cfg.Vars, impCfg.Vars)
		mergeImportedVariables(&cfg.Variables, impCfg.Variables)
	}

	cfg.Imports = nil // clear after processing
	return nil
}

func mergeImportedVariables(dst **VariablesConfig, imported *VariablesConfig) {
	if imported == nil {
		return
	}
	if *dst == nil {
		*dst = &VariablesConfig{}
	}
	existing := make(map[string]struct{}, len((*dst).Entries))
	for _, entry := range (*dst).Entries {
		existing[entry.Name] = struct{}{}
	}
	for _, entry := range imported.Entries {
		if _, exists := existing[entry.Name]; exists {
			continue
		}
		(*dst).Entries = append((*dst).Entries, entry)
		existing[entry.Name] = struct{}{}
	}
}

func mergeImportedCI(cfg *WorkflowConfig, imported *CIConfig) {
	if imported == nil {
		return
	}
	if cfg.CI == nil {
		cfg.CI = imported
		return
	}
	mergeImportedCIBuild(cfg.CI.Build, imported.Build, func(build *CIBuildConfig) {
		cfg.CI.Build = build
	})
	mergeImportedCITest(cfg.CI.Test, imported.Test, func(test *CITestConfig) {
		cfg.CI.Test = test
	})
	if cfg.CI.Deploy == nil {
		cfg.CI.Deploy = imported.Deploy
	} else if imported.Deploy != nil {
		if cfg.CI.Deploy.Environments == nil {
			cfg.CI.Deploy.Environments = make(map[string]*CIDeployEnvironment, len(imported.Deploy.Environments))
		}
		for k, v := range imported.Deploy.Environments {
			if _, exists := cfg.CI.Deploy.Environments[k]; !exists {
				cfg.CI.Deploy.Environments[k] = v
			}
		}
	}
	if cfg.CI.Infra == nil {
		cfg.CI.Infra = imported.Infra
	}
	if len(imported.Registries) > 0 {
		existing := make(map[string]struct{}, len(cfg.CI.Registries))
		for _, registry := range cfg.CI.Registries {
			existing[registry.Name] = struct{}{}
		}
		for _, registry := range imported.Registries {
			if _, exists := existing[registry.Name]; exists {
				continue
			}
			cfg.CI.Registries = append(cfg.CI.Registries, registry)
			existing[registry.Name] = struct{}{}
		}
	}
	if len(imported.Migrations) > 0 {
		existing := make(map[string]struct{}, len(cfg.CI.Migrations))
		for i := range cfg.CI.Migrations {
			migration := &cfg.CI.Migrations[i]
			existing[migration.Name] = struct{}{}
		}
		for i := range imported.Migrations {
			migration := &imported.Migrations[i]
			if _, exists := existing[migration.Name]; exists {
				continue
			}
			cfg.CI.Migrations = append(cfg.CI.Migrations, *migration)
			existing[migration.Name] = struct{}{}
		}
	}
}

func mergeImportedCIBuild(current, imported *CIBuildConfig, set func(*CIBuildConfig)) {
	if imported == nil {
		return
	}
	if current == nil {
		set(imported)
		return
	}
	current.Targets = appendMissingCITargets(current.Targets, imported.Targets)
	current.Containers = appendMissingCIContainers(current.Containers, imported.Containers)
	current.Assets = appendMissingCIAssets(current.Assets, imported.Assets)
	mergeImportedCIBuildSecurity(current.Security, imported.Security, func(security *CIBuildSecurity) {
		current.Security = security
	})
}

func mergeImportedCITest(current, imported *CITestConfig, set func(*CITestConfig)) {
	if imported == nil {
		return
	}
	if current == nil {
		set(imported)
		return
	}
	if current.Unit == nil {
		current.Unit = imported.Unit
	}
	if current.Integration == nil {
		current.Integration = imported.Integration
	}
	if current.E2E == nil {
		current.E2E = imported.E2E
	}
}

func mergeImportedCIBuildSecurity(current, imported *CIBuildSecurity, set func(*CIBuildSecurity)) {
	if imported == nil {
		return
	}
	if current == nil {
		set(imported)
		return
	}
	fillBoolSecurityField(current, imported, "hardened", &current.Hardened, imported.Hardened)
	fillBoolSecurityField(current, imported, "sbom", &current.SBOM, imported.SBOM)
	fillStringSecurityField(current, imported, "provenance", &current.Provenance, imported.Provenance)
	fillBoolSecurityField(current, imported, "sign", &current.Sign, imported.Sign)
	fillBoolSecurityField(current, imported, "non_root", &current.NonRoot, imported.NonRoot)
	if !securityFieldSet(current, "base_image_policy") && securityFieldAvailable(imported, "base_image_policy") {
		current.BaseImagePolicy = imported.BaseImagePolicy
		markSecurityFieldSet(current, "base_image_policy")
	}
}

func fillBoolSecurityField(current, imported *CIBuildSecurity, field string, target *bool, importedValue bool) {
	if securityFieldSet(current, field) || !securityFieldAvailable(imported, field) {
		return
	}
	*target = importedValue
	markSecurityFieldSet(current, field)
}

func fillStringSecurityField(current, imported *CIBuildSecurity, field string, target *string, importedValue string) {
	if securityFieldSet(current, field) || !securityFieldAvailable(imported, field) {
		return
	}
	*target = importedValue
	markSecurityFieldSet(current, field)
}

func securityFieldSet(security *CIBuildSecurity, field string) bool {
	if security == nil {
		return false
	}
	if len(security.set) > 0 {
		return security.set[field]
	}
	switch field {
	case "hardened":
		return security.Hardened
	case "sbom":
		return security.SBOM
	case "provenance":
		return security.Provenance != ""
	case "sign":
		return security.Sign
	case "non_root":
		return security.NonRoot
	case "base_image_policy":
		return security.BaseImagePolicy != nil
	default:
		return false
	}
}

func securityFieldAvailable(security *CIBuildSecurity, field string) bool {
	if security == nil {
		return false
	}
	if len(security.set) > 0 {
		return security.set[field]
	}
	return securityFieldSet(security, field)
}

func markSecurityFieldSet(security *CIBuildSecurity, field string) {
	if security.set == nil {
		security.set = make(map[string]bool)
	}
	security.set[field] = true
}

func appendMissingCITargets(current, imported []CITarget) []CITarget {
	existing := make(map[string]struct{}, len(current))
	for i := range current {
		target := &current[i]
		existing[target.Name] = struct{}{}
	}
	for i := range imported {
		target := &imported[i]
		if _, exists := existing[target.Name]; exists {
			continue
		}
		current = append(current, *target)
		existing[target.Name] = struct{}{}
	}
	return current
}

func appendMissingCIContainers(current, imported []CIContainerTarget) []CIContainerTarget {
	existing := make(map[string]struct{}, len(current))
	for i := range current {
		target := &current[i]
		existing[target.Name] = struct{}{}
	}
	for i := range imported {
		target := &imported[i]
		if _, exists := existing[target.Name]; exists {
			continue
		}
		current = append(current, *target)
		existing[target.Name] = struct{}{}
	}
	return current
}

func appendMissingCIAssets(current, imported []CIAssetTarget) []CIAssetTarget {
	existing := make(map[string]struct{}, len(current))
	for _, target := range current {
		existing[target.Name] = struct{}{}
	}
	for _, target := range imported {
		if _, exists := existing[target.Name]; exists {
			continue
		}
		current = append(current, target)
		existing[target.Name] = struct{}{}
	}
	return current
}

// LoadFromBytes loads a workflow configuration from a YAML byte slice.
// This is useful for loading embedded configs (e.g. via //go:embed).
// Note: imports are NOT processed because there is no file path context
// to resolve relative import paths against.
func LoadFromBytes(data []byte) (*WorkflowConfig, error) {
	var cfg WorkflowConfig
	if err := decodeWorkflow(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config bytes: %w", err)
	}
	warnIfInlinePluginVersions(&cfg)
	return &cfg, nil
}

// LoadFromString loads a workflow configuration from a YAML string.
// Note: imports are NOT processed when loading from a string because there is
// no file path context to resolve relative import paths against.
func LoadFromString(yamlContent string) (*WorkflowConfig, error) {
	var cfg WorkflowConfig
	if err := decodeWorkflow([]byte(yamlContent), &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config string: %w", err)
	}
	warnIfInlinePluginVersions(&cfg)
	return &cfg, nil
}

// ResolvePathInConfig resolves a path relative to the _config_dir stored in
// a module's config map. If the path is already absolute or no _config_dir
// is present, the original path is returned.
func ResolvePathInConfig(cfg map[string]any, path string) string {
	if path == "" {
		return path
	}
	if pathpkg.IsAbs(path) {
		return path
	}
	if dir, ok := cfg["_config_dir"].(string); ok && dir != "" {
		return pathpkg.Join(dir, path)
	}
	return path
}

// MergeApplicationConfig loads all workflow config files referenced by an
// ApplicationConfig and merges them into a single WorkflowConfig. This is
// useful for callers that need a single combined config (e.g., the server's
// admin merge step) before passing it to the engine.
//
// Module name conflicts across files are reported as errors.
func MergeApplicationConfig(appCfg *ApplicationConfig) (*WorkflowConfig, error) {
	if appCfg == nil {
		return nil, fmt.Errorf("application config is nil")
	}

	combined := NewEmptyWorkflowConfig()
	combined.ConfigDir = appCfg.ConfigDir
	seenModules := make(map[string]string)
	seenTriggers := make(map[string]string)
	seenPipelines := make(map[string]string)

	for _, ref := range appCfg.Application.Workflows {
		if ref.File == "" {
			return nil, fmt.Errorf("application %q: workflow reference has no 'file' field", appCfg.Application.Name)
		}

		filePath := ref.File
		if !pathpkg.IsAbs(filePath) && appCfg.ConfigDir != "" {
			filePath = pathpkg.Join(appCfg.ConfigDir, filePath)
		}

		wfCfg, err := LoadFromFile(filePath)
		if err != nil {
			return nil, fmt.Errorf("application %q: failed to load workflow file %q: %w", appCfg.Application.Name, ref.File, err)
		}

		// Derive a name for error messages
		wfName := ref.Name
		if wfName == "" {
			base := pathpkg.Base(filePath)
			wfName = base[:len(base)-len(pathpkg.Ext(base))]
		}

		for _, modCfg := range wfCfg.Modules {
			if existing, conflict := seenModules[modCfg.Name]; conflict {
				return nil, fmt.Errorf("application %q: module name conflict: module %q is defined in both %q and %q",
					appCfg.Application.Name, modCfg.Name, existing, wfName)
			}
			seenModules[modCfg.Name] = wfName
		}

		for k := range wfCfg.Triggers {
			if existing, conflict := seenTriggers[k]; conflict {
				return nil, fmt.Errorf("application %q: trigger name conflict: trigger %q is defined in both %q and %q",
					appCfg.Application.Name, k, existing, wfName)
			}
			seenTriggers[k] = wfName
		}
		for k := range wfCfg.Pipelines {
			if existing, conflict := seenPipelines[k]; conflict {
				return nil, fmt.Errorf("application %q: pipeline name conflict: pipeline %q is defined in both %q and %q",
					appCfg.Application.Name, k, existing, wfName)
			}
			seenPipelines[k] = wfName
		}

		combined.Modules = append(combined.Modules, wfCfg.Modules...)

		// Merge external plugin declarations — deduplicate by name (first definition wins).
		if wfCfg.Plugins != nil && len(wfCfg.Plugins.External) > 0 {
			if combined.Plugins == nil {
				combined.Plugins = &PluginsConfig{}
			}
			existingPlugins := make(map[string]struct{}, len(combined.Plugins.External))
			for _, ep := range combined.Plugins.External {
				existingPlugins[ep.Name] = struct{}{}
			}
			for _, ep := range wfCfg.Plugins.External {
				if _, exists := existingPlugins[ep.Name]; exists {
					continue
				}
				combined.Plugins.External = append(combined.Plugins.External, ep)
				existingPlugins[ep.Name] = struct{}{}
			}
		}

		for k, v := range wfCfg.Workflows {
			if existing, exists := combined.Workflows[k]; exists {
				// If the existing value is nil (e.g. `http:` with no body in YAML),
				// treat it as absent and use the incoming value so data is not lost.
				if existing == nil {
					combined.Workflows[k] = v
					continue
				}
				dstMap, dstOk := existing.(map[string]any)
				srcMap, srcOk := v.(map[string]any)
				if dstOk && srcOk {
					mergeWorkflowSection(dstMap, srcMap)
					continue
				}
				// Cannot deep-merge (not both maps) — first definition wins.
				continue
			}
			combined.Workflows[k] = v
		}
		for k, v := range wfCfg.Triggers {
			combined.Triggers[k] = v
		}
		for k, v := range wfCfg.Pipelines {
			combined.Pipelines[k] = v
		}
		// Fall back to first workflow file's directory if application config
		// directory was not set.
		if combined.ConfigDir == "" {
			combined.ConfigDir = wfCfg.ConfigDir
		}
	}

	return combined, nil
}

// mergeWorkflowSection merges src workflow section fields into dst in-place.
// For known list-bearing keys (routes, subscriptions, producers, definitions),
// the source list is appended to the destination list so that routes/topics from
// multiple workflow files are all preserved. For all other keys, the first
// definition wins (dst is left unchanged).
func mergeWorkflowSection(dst, src map[string]any) {
	listKeys := map[string]bool{
		"routes":        true,
		"subscriptions": true,
		"producers":     true,
		"definitions":   true,
	}
	for k, srcVal := range src {
		if listKeys[k] {
			srcList, ok := srcVal.([]any)
			if !ok {
				continue
			}
			switch existing := dst[k].(type) {
			case []any:
				// Append src items to the existing list.
				dst[k] = append(existing, srcList...)
			case nil:
				// Key absent or explicitly null — use the src list.
				dst[k] = srcVal
			default:
				// Key exists with a non-list value (unexpected YAML shape).
				// Treat it as empty and replace so src items are not lost.
				dst[k] = srcVal
			}
		} else if _, exists := dst[k]; !exists {
			dst[k] = srcVal
		}
	}
}

// NewEmptyWorkflowConfig creates a new empty workflow configuration
func NewEmptyWorkflowConfig() *WorkflowConfig {
	return &WorkflowConfig{
		Modules:   make([]ModuleConfig, 0),
		Workflows: make(map[string]any),
		Triggers:  make(map[string]any),
		Pipelines: make(map[string]any),
	}
}
