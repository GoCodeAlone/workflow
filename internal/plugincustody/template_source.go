package plugincustody

import "errors"

// TemplateOwnerRole identifies a registered public source release contract,
// including its separate catalog distribution policy. Only these exact
// reviewed tuples may be used by the public metadata/registry assembly.
type TemplateOwnerRole struct {
	Repository     string
	Catalog        string
	Artifact       string
	Stamp          TemplateStampMode
	CatalogProfile string
}

const PrivatePublicSourceCatalogProfile = "private-public-source"

func RegisteredTemplateOwnerForCatalog(catalog string) (TemplateOwnerRole, bool) {
	switch catalog {
	case "github":
		return RegisteredTemplateOwner("GoCodeAlone/workflow-plugin-github")
	case "workflow-plugin-agent":
		return RegisteredTemplateOwner("GoCodeAlone/workflow-plugin-agent")
	default:
		return TemplateOwnerRole{}, false
	}
}

func RegisteredTemplateOwner(repo string) (TemplateOwnerRole, bool) {
	switch repo {
	case "GoCodeAlone/workflow-plugin-github":
		return TemplateOwnerRole{Repository: repo, Catalog: "github", Artifact: "workflow-plugin-github"}, true
	case "GoCodeAlone/workflow-plugin-agent":
		return TemplateOwnerRole{Repository: repo, Catalog: "workflow-plugin-agent", Artifact: "workflow-plugin-agent", Stamp: TemplateStampGoReleaserVersioned, CatalogProfile: PrivatePublicSourceCatalogProfile}, true
	default:
		return TemplateOwnerRole{}, false
	}
}

// ValidateTemplateSource preflights the exact template identity and projection
// before fetching any release asset. It reuses the same strict source parser
// as VerifyTemplateArchive; it makes no release or archive authority claim.
func ValidateTemplateSource(pluginName, repository, version string, raw []byte) error {
	return ValidateTemplateSourceWithStamp(pluginName, repository, version, TemplateStampDirectoryOnly, raw)
}

// ValidateTemplateSourceWithStamp applies the registered owner's closed
// stamp projection, without asserting release or archive authority.
func ValidateTemplateSourceWithStamp(pluginName, repository, version string, stamp TemplateStampMode, raw []byte) error {
	if pluginName == "" || len(pluginName) > maxTemplatePluginNameBytes ||
		len(repository) > maxTemplateRepositoryBytes || len(version) > maxTemplateVersionBytes ||
		!validRepo(repository) || !stableVersion.MatchString(version) || version == "0.0.0" ||
		len(raw) > 1<<20 {
		return errors.New("invalid template source identity")
	}
	_, err := projectSource(raw, TemplateArchive{PluginName: pluginName, Repository: repository, Version: version, Stamp: stamp})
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
