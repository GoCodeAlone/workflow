package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"

	engineplugin "github.com/GoCodeAlone/workflow/plugin"
	"golang.org/x/mod/semver"
)

// The archive SHA authenticates the executable and its runtime manifest. Treat
// the archive as authoritative; the compact catalog is not a replacement for
// the richer runtime schema. Only the existing catalog projection may supply
// metadata absent from an exact-version archive.
func reconcileVerifiedInstalledManifest(path, pluginName string, manifest *RegistryManifest) error {
	if normalizePluginName(manifest.Name) != normalizePluginName(pluginName) {
		return fmt.Errorf("catalog plugin name does not match requested plugin")
	}
	raw, err := os.ReadFile(path)
	exact := manifest.catalogMetadataVersion == "" || samePluginVersion(manifest.catalogMetadataVersion, manifest.Version)
	// Catalog metadata is authoritative only for this release. Validate the
	// actual release tier/floor even for an older manifest-less package.
	if exact {
		// Validate the new typed projection even for a manifest-less archive:
		// decoding a JSON null member into []string yields an empty name.
		if manifest.Capabilities != nil {
			for _, name := range manifest.Capabilities.IaCStateBackends {
				if name == "" {
					return fmt.Errorf("empty or null catalog iacStateBackends name")
				}
			}
		}
		if tierErr := validateInstalledTier(manifest.Tier); tierErr != nil {
			return tierErr
		}
		if manifest.MinEngineVersion != "" {
			if _, floorErr := canonicalInstalledEngineFloor(manifest.MinEngineVersion); floorErr != nil {
				return floorErr
			}
		}
	}
	if os.IsNotExist(err) {
		if !exact {
			return fmt.Errorf("archive has no manifest and catalog metadata belongs to a different release")
		}
		return writeInstalledManifest(path, manifest)
	}
	if err != nil {
		return err
	}
	archive, err := rawManifestObject(raw)
	if err != nil {
		return fmt.Errorf("archive plugin.json: %w", err)
	}
	if err := checkArchiveIdentity(raw, pluginName, manifest.Version); err != nil {
		return err
	}
	if key := manifestKey(archive, "tier"); key != "" {
		var tier string
		if err := json.Unmarshal(archive[key], &tier); err != nil {
			return fmt.Errorf("invalid archive plugin tier: %w", err)
		}
		if err := validateInstalledTier(tier); err != nil {
			return err
		}
	}
	// Preserve the existing registry-installed version spelling after proving
	// exact semver identity (the only permitted difference is a leading v).
	archive[manifestKey(archive, "version")], err = json.Marshal(manifest.Version)
	if err != nil {
		return err
	}

	if exact {
		catalogRaw, err := json.Marshal(installedManifestProjection(manifest))
		if err != nil {
			return err
		}
		catalog, err := rawManifestObject(catalogRaw)
		if err != nil {
			return err
		}
		for key, value := range catalog {
			switch key {
			case "name", "version", "minEngineVersion":
				continue
			case "capabilities":
				if err := mergeCatalogCapabilities(archive, value); err != nil {
					return err
				}
			case "iacProvider":
				if err := mergeCatalogIaCProvider(archive, value); err != nil {
					return err
				}
			case "type", "tier", "required_secrets", "secret_targets", "required_config", "config_targets":
				if err := archiveField(archive, key, value, true); err != nil {
					return err
				}
			default:
				// Descriptive metadata is not an authority declaration: keep
				// exact archive text/keywords and supplement only absent fields.
				if key == "tags" && manifestKey(archive, "keywords") != "" {
					continue
				}
				if err := archiveField(archive, key, value, false); err != nil {
					return err
				}
			}
		}
	}
	// The resolved version index may carry a floor for a historical release,
	// but latest catalog metadata must not be inherited after a version pin.
	floor := manifest.selectedReleaseMinEngineVersion
	if exact {
		floor = manifest.MinEngineVersion
	}
	if err := preserveEngineFloor(archive, floor); err != nil {
		return err
	}
	if err := checkIaCAliases(archive); err != nil {
		return err
	}
	for _, key := range []string{"secret_targets", "config_targets"} {
		if actual := manifestKey(archive, key); actual != "" {
			if _, err := normalizedArchiveTargets(archive[actual]); err != nil {
				return err
			}
		}
	}
	// RawMessage values preserve arbitrary future package metadata, including
	// numbers outside the exact range of float64.
	out, err := json.MarshalIndent(archive, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0640) //nolint:gosec // G306: plugin.json is user-owned output
}

// decodeInstalledPluginReadMetadata is for consumers of installed plugin.json,
// not the catalog writer. The legacy object/absent/null forms retain the
// existing typed projection. An archive declaration array is interpreted by
// the same engine manifest decoder used to verify the installed plugin, rather
// than being coerced into the unrelated catalog capabilities object.
func decodeInstalledPluginReadMetadata(data []byte, requestedName string) (installedPluginJSON, *engineplugin.PluginManifest, error) {
	raw, err := rawManifestObject(data)
	if err != nil {
		return installedPluginJSON{}, nil, err
	}
	key := manifestKey(raw, "capabilities")
	if key != "" && bytes.HasPrefix(bytes.TrimSpace(raw[key]), []byte("[")) {
		// Every declared relationship must be an unambiguous object. The
		// engine's array decoder would otherwise silently accept null members
		// and duplicate fields, producing blank or ambiguous display entries.
		var members []json.RawMessage
		if err := json.Unmarshal(raw[key], &members); err != nil {
			return installedPluginJSON{}, nil, err
		}
		for _, member := range members {
			if _, err := rawManifestObject(member); err != nil {
				return installedPluginJSON{}, nil, fmt.Errorf("invalid capability declaration: %w", err)
			}
		}
		// Shadow only the capabilities field; retain the existing typed checks
		// for all other projection fields (including repository and setup data).
		var projection struct {
			installedPluginJSON
			Capabilities json.RawMessage `json:"capabilities"`
		}
		if err := json.Unmarshal(data, &projection); err != nil {
			return installedPluginJSON{}, nil, err
		}
		var manifest engineplugin.PluginManifest
		if err := json.Unmarshal(data, &manifest); err != nil {
			return installedPluginJSON{}, nil, err
		}
		if err := manifest.Validate(); err != nil {
			return installedPluginJSON{}, nil, fmt.Errorf("invalid installed declaration manifest: %w", err)
		}
		// The newly supported repository fallback must originate from this
		// installed plugin, not an unrelated local declaration manifest.
		if normalizePluginName(manifest.Name) != normalizePluginName(requestedName) {
			return installedPluginJSON{}, nil, fmt.Errorf("installed declaration manifest name does not match requested plugin")
		}
		for _, declaration := range manifest.Capabilities {
			if strings.TrimSpace(declaration.Name) == "" || strings.TrimSpace(declaration.Role) == "" {
				return installedPluginJSON{}, nil, fmt.Errorf("capability declaration requires name and role")
			}
		}
		return projection.installedPluginJSON, &manifest, nil
	}
	var projection installedPluginJSON
	if err := json.Unmarshal(data, &projection); err != nil {
		return installedPluginJSON{}, nil, err
	}
	return projection, nil, nil
}

type installedPluginIdentity struct {
	Name, Version, Repository, Type, Description string
}

func checkArchiveIdentity(data []byte, name, version string) error {
	if _, err := rawManifestObject(data); err != nil {
		return err
	}
	var id installedPluginIdentity
	if err := json.Unmarshal(data, &id); err != nil {
		return err
	}
	if id.Name == "" || normalizePluginName(id.Name) != normalizePluginName(name) {
		return fmt.Errorf("archive plugin name does not match requested plugin")
	}
	if id.Version == "" || !samePluginVersion(id.Version, version) {
		return fmt.Errorf("archive plugin version does not match requested version")
	}
	return nil
}

// Decode an object without converting values to float64 or accepting ambiguous
// case-insensitive duplicate keys at a manifest authority boundary.
func rawManifestObject(data []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	start, err := dec.Token()
	if err != nil || start != json.Delim('{') {
		return nil, fmt.Errorf("expected JSON object")
	}
	out := make(map[string]json.RawMessage)
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := token.(string)
		if !ok || key == "" || manifestKey(out, key) != "" {
			return nil, fmt.Errorf("duplicate or invalid manifest key")
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		out[key] = value
	}
	if end, err := dec.Token(); err != nil || end != json.Delim('}') {
		return nil, fmt.Errorf("invalid JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("trailing manifest JSON")
	}
	return out, nil
}

func manifestKey(obj map[string]json.RawMessage, key string) string {
	for actual := range obj {
		if strings.EqualFold(actual, key) {
			return actual
		}
	}
	return ""
}

func archiveField(archive map[string]json.RawMessage, key string, value json.RawMessage, authority bool) error {
	if actual := manifestKey(archive, key); actual != "" {
		if authority {
			agrees := false
			if key == "secret_targets" || key == "config_targets" {
				a, aerr := normalizedArchiveTargets(archive[actual])
				b, berr := normalizedArchiveTargets(value)
				agrees = aerr == nil && berr == nil && reflect.DeepEqual(a, b)
			} else {
				agrees = catalogMetadataAgrees(archive[actual], value)
			}
			if !agrees {
				return fmt.Errorf("archive and catalog disagree on %s", key)
			}
		}
		return nil
	}
	archive[key] = value
	return nil
}

// Match target aliases/scopes using the existing setup authorization model,
// without unioning entries or replacing the archive's original declarations.
func normalizedArchiveTargets(raw json.RawMessage) (map[string][]string, error) {
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	out := make(map[string][]string)
	for _, row := range rows {
		if _, err := rawManifestObject(row); err != nil {
			return nil, err
		}
		var target PluginSecretTarget
		if err := json.Unmarshal(row, &target); err != nil {
			return nil, err
		}
		provider := normalizedSecretTargetProvider(target.Provider)
		if _, exists := out[provider]; provider == "" || exists {
			return nil, fmt.Errorf("duplicate or empty manifest target provider")
		}
		out[provider] = normalizedSecretTargetScopes(target.Scopes)
	}
	return out, nil
}

// Catalog objects are projections: additional archive fields are not a
// conflict. Arrays are never unioned (notably hooks, secrets and scopes).
func catalogMetadataAgrees(archive, catalog json.RawMessage) bool {
	c := bytes.TrimSpace(catalog)
	if len(c) == 0 {
		return false
	}
	switch c[0] {
	case '{':
		a, err := rawManifestObject(archive)
		if err != nil {
			return false
		}
		b, err := rawManifestObject(catalog)
		if err != nil {
			return false
		}
		for k, v := range b {
			if k == "description" || k == "prompt" {
				continue
			}
			actual := manifestKey(a, k)
			if actual == "" {
				// A catalog description is cosmetic. An omitted false value
				// has the same typed meaning as explicit false.
				if bytes.Equal(v, []byte("false")) {
					continue
				}
				return false
			}
			if !catalogMetadataAgrees(a[actual], v) {
				return false
			}
		}
		return true
	case '[':
		var a, b []json.RawMessage
		if len(bytes.TrimSpace(archive)) == 0 || bytes.TrimSpace(archive)[0] != '[' ||
			json.Unmarshal(archive, &a) != nil || json.Unmarshal(catalog, &b) != nil || len(a) != len(b) {
			return false
		}
		for i := range a {
			if !catalogMetadataAgrees(a[i], b[i]) {
				return false
			}
		}
		return true
	default:
		var a, b any
		da, db := json.NewDecoder(bytes.NewReader(archive)), json.NewDecoder(bytes.NewReader(catalog))
		da.UseNumber()
		db.UseNumber()
		return da.Decode(&a) == nil && db.Decode(&b) == nil && reflect.DeepEqual(a, b)
	}
}

func mergeCatalogIaCProvider(obj map[string]json.RawMessage, raw json.RawMessage) error {
	key := manifestKey(obj, "iacProvider")
	if key == "" {
		obj["iacProvider"] = raw
		return nil
	}
	archive, err := rawManifestObject(obj[key])
	if err != nil {
		return err
	}
	catalog, err := rawManifestObject(raw)
	if err != nil {
		return err
	}
	for k, v := range catalog {
		if err := archiveField(archive, k, v, true); err != nil {
			return fmt.Errorf("iacProvider: %w", err)
		}
	}
	obj[key], err = json.Marshal(archive)
	return err
}

func mergeCatalogCapabilities(obj map[string]json.RawMessage, raw json.RawMessage) error {
	key := manifestKey(obj, "capabilities")
	catalog, err := rawManifestObject(raw)
	if err != nil {
		return err
	}
	// Compare the new backend declaration before requiring an object merge.
	// A matching root declaration does not need to change an existing array
	// or null capabilities value. Every remaining catalog field still uses
	// the original object-only merge rules.
	if value, ok := catalog["iacStateBackends"]; ok {
		var nested map[string]json.RawMessage
		if key != "" {
			shape := bytes.TrimSpace(obj[key])
			switch {
			case bytes.HasPrefix(shape, []byte("{")):
				nested, err = rawManifestObject(shape)
				if err != nil {
					return err
				}
			case bytes.HasPrefix(shape, []byte("[")), bytes.Equal(shape, []byte("null")):
				// Neither shape has a nested declaration.
			default:
				return fmt.Errorf("archive capability shape cannot carry catalog capability object")
			}
		}
		present, err := checkCatalogIaCStateBackends(obj, nested, value)
		if err != nil {
			return err
		}
		if present {
			delete(catalog, "iacStateBackends")
		}
	}
	if len(catalog) == 0 {
		return nil
	}
	if key == "" {
		key = "capabilities"
		obj[key] = json.RawMessage("{}")
	}
	archive, err := rawManifestObject(obj[key])
	if err != nil {
		// A capability declaration array is a different schema, not an
		// object that may be silently converted or overwritten.
		return fmt.Errorf("archive capability shape cannot carry catalog capability object")
	}
	for k, v := range catalog {
		if k == "iacProvider" {
			if err := mergeCatalogIaCProvider(archive, v); err != nil {
				return err
			}
			continue
		}
		if k == "moduleTypes" || k == "stepTypes" || k == "triggerTypes" {
			if top := manifestKey(obj, k); top != "" && manifestKey(archive, k) == "" && !catalogMetadataAgrees(obj[top], v) {
				return fmt.Errorf("archive and catalog disagree on %s", k)
			}
		}
		if err := archiveField(archive, k, v, true); err != nil {
			return fmt.Errorf("capabilities: %w", err)
		}
	}
	obj[key], err = json.Marshal(archive)
	return err
}

// Backend names are promoted by the engine from both root and nested forms
// using appendUnique. Compare the complete effective set, not each alias in
// isolation, and never add names to an explicit archive declaration.
func checkCatalogIaCStateBackends(root, caps map[string]json.RawMessage, catalog json.RawMessage) (bool, error) {
	want := make(map[string]struct{})
	if err := addDeclaredBackendNames(want, catalog); err != nil {
		return false, err
	}
	got := make(map[string]struct{})
	present := false
	for _, obj := range []map[string]json.RawMessage{root, caps} {
		if key := manifestKey(obj, "iacStateBackends"); key != "" {
			present = true
			if err := addDeclaredBackendNames(got, obj[key]); err != nil {
				return false, err
			}
		}
	}
	if present && !reflect.DeepEqual(got, want) {
		return false, fmt.Errorf("archive and catalog disagree on iacStateBackends")
	}
	return present, nil
}

func addDeclaredBackendNames(names map[string]struct{}, raw json.RawMessage) error {
	// Unmarshal into RawMessages so null members cannot silently become
	// empty strings. Match string identity exactly (no case folding).
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return fmt.Errorf("invalid iacStateBackends: %w", err)
	}
	if rows == nil {
		return fmt.Errorf("invalid null iacStateBackends")
	}
	for _, row := range rows {
		var name string
		if err := json.Unmarshal(row, &name); err != nil {
			return fmt.Errorf("invalid iacStateBackends name: %w", err)
		}
		if name == "" {
			return fmt.Errorf("empty or null iacStateBackends name")
		}
		names[name] = struct{}{}
	}
	return nil
}

// IaC provider metadata can be split between the root and nested object.
// Compare overlapping declarations, never copy a conflicting alias into an
// existing verified package.
func checkIaCAliases(obj map[string]json.RawMessage) error {
	topKey, capKey := manifestKey(obj, "iacProvider"), manifestKey(obj, "capabilities")
	if topKey == "" || capKey == "" || !bytes.HasPrefix(bytes.TrimSpace(obj[capKey]), []byte("{")) {
		return nil
	}
	caps, err := rawManifestObject(obj[capKey])
	if err != nil {
		return err
	}
	nestedKey := manifestKey(caps, "iacProvider")
	if nestedKey == "" {
		return nil
	}
	top, err := rawManifestObject(obj[topKey])
	if err != nil {
		return err
	}
	nested, err := rawManifestObject(caps[nestedKey])
	if err != nil {
		return err
	}
	for _, k := range []string{"name", "resourceTypes", "computePlanVersion"} {
		a, b := manifestKey(top, k), manifestKey(nested, k)
		if a != "" && b != "" && !catalogMetadataAgrees(top[a], nested[b]) {
			return fmt.Errorf("conflicting iacProvider %s declarations", k)
		}
	}
	return nil
}

// The tier controls the engine's license and signature policy. The empty
// legacy tier is permitted by that policy, but an unknown tier is not.
func validateInstalledTier(tier string) error {
	switch engineplugin.PluginTier(tier) {
	case "", engineplugin.TierCore, engineplugin.TierCommunity, engineplugin.TierPremium:
		return nil
	default:
		return fmt.Errorf("unknown plugin tier %q", tier)
	}
}

// Use the existing resolver syntax and the actual engine parser, which must
// both accept a persisted declaration. In particular the engine does not
// trim whitespace or support components beyond its integer range.
func canonicalInstalledEngineFloor(value string) (string, error) {
	canonical, err := CanonicalEngineVersion(value)
	if err != nil {
		return "", err
	}
	if _, err := engineplugin.ParseSemver(value); err != nil {
		return "", fmt.Errorf("invalid installed minimum engine version: %w", err)
	}
	return canonical, nil
}

func preserveEngineFloor(obj map[string]json.RawMessage, catalog string) error {
	key := manifestKey(obj, "minEngineVersion")
	archiveFloor := ""
	if key != "" {
		var value string
		if err := json.Unmarshal(obj[key], &value); err != nil {
			return err
		}
		if value != "" {
			var err error
			archiveFloor, err = canonicalInstalledEngineFloor(value)
			if err != nil {
				return err
			}
		}
	} else {
		key = "minEngineVersion"
	}
	// An explicit archive floor must be valid even when the selected release
	// has no catalog floor. This is preservation/validation, not a new resolver
	// decision or an engine compatibility enforcement policy.
	if catalog == "" {
		return nil
	}
	c, err := canonicalInstalledEngineFloor(catalog)
	if err != nil {
		return err
	}
	if archiveFloor != "" && semver.Compare(archiveFloor, c) >= 0 {
		return nil
	}
	obj[key], err = json.Marshal(strings.TrimPrefix(c, "v"))
	return err
}
