# Plugin Manifest Reconciliation on Registry and Locked Installs

## Summary

Previously, `wfctl plugin install` (when installing via a registry manifest or registry-backed lockfile fallback) extracted the checksum-verified release archive and then blindly overwrote the extracted `plugin.json` with a compact subset serialized from `RegistryManifest`. That dropped runtime metadata declared in the archive's `plugin.json` (such as `iacServices`, `iacStateBackends`, `minEngineVersion`, `capabilities.iacProvider.configSchema`, `moduleInfraRequirementsV2`, `workflowTypes`, `wiringHooks`, `modernizeRules`, `stepSchemas`, and `grammar`).

`wfctl` now reconciles the verified archive's `plugin.json` with catalog metadata via `reconcileInstalledManifest`:

- **Archive runtime metadata is preserved:** When a checksum-verified archive contains a regular `plugin.json`, it is validated through `plugin.PluginManifest.Validate()` and all archive runtime fields are preserved verbatim.
- **Catalog-only metadata is explicitly reconciled:** Missing catalog fields (`capabilities.cliCommands`, `capabilities.buildHooks`, `required_secrets`, `secret_targets`, `required_config`, `config_targets`, `license`, `repository`, `homepage`, `tier`, `tags`, `type`, `minEngineVersion`, and missing capability lists) are merged without overwriting archive runtime declarations.
- **Legacy archives without `plugin.json`:** Archives that do not ship a `plugin.json` continue to fall back to `writeInstalledManifest`, which now also preserves `minEngineVersion`, `iacServices`, `iacStateBackends`, `homepage`, and full `capabilities` metadata.
- **Fail-closed conflict checks:** Installations now fail before committing staging (leaving any existing installation intact via atomic rollback) when an archive's `plugin.json`:
  - Is a symlink, non-regular file, oversized (>10 MiB), corrupt JSON, or fails `PluginManifest.Validate()`.
  - Declares a `name` or `version` (modulo `v` prefix) that conflicts with the expected catalog manifest.
  - Declares a `minEngineVersion`, `type`, `iacProvider.name`, or `iacProvider.computePlanVersion` that conflicts with a non-empty value in the catalog manifest.
  - Uses canonical array-format `capabilities` while the catalog attempts to inject object-only `cliCommands` or `buildHooks`.

## Migration / Action Required

- **Plugin authors:** Ensure release archives stamp the matching release `version` and consistent `name`, `minEngineVersion`, `type`, and `iacProvider` fields into `plugin.json` (matching the registry manifest when both specify them).
- **Consumers:** Re-running `wfctl plugin install` (or `wfctl plugin install --locked`) will now produce consistent runtime metadata across direct archive URL installs and registry-backed installs.
