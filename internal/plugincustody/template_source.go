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
