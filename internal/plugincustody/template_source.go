package plugincustody

import "errors"

// ValidateTemplateSource preflights the exact template identity and projection
// before fetching any release asset. It reuses the same strict source parser
// as VerifyTemplateArchive; it makes no release or archive authority claim.
func ValidateTemplateSource(pluginName, repository, version string, raw []byte) error {
	if pluginName == "" || len(pluginName) > maxTemplatePluginNameBytes ||
		len(repository) > maxTemplateRepositoryBytes || len(version) > maxTemplateVersionBytes ||
		!validRepo(repository) || !stableVersion.MatchString(version) || version == "0.0.0" ||
		len(raw) > 1<<20 {
		return errors.New("invalid template source identity")
	}
	_, err := projectSource(raw, TemplateArchive{PluginName: pluginName, Repository: repository, Version: version})
	return err
}

// DecodeRegistryManifest applies the same bounded, duplicate- and case-fold
// rejecting parser as template custody without imposing upstream identity.
// The registry caller separately validates exact local identity fields.
func DecodeRegistryManifest(raw []byte) (map[string]any, error) {
	if len(raw) > 1<<20 {
		return nil, errors.New("registry manifest exceeds bound")
	}
	return decodeObject(raw)
}
