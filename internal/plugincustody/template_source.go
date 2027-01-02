package plugincustody

import (
	"errors"
	"strings"
)

// TemplateOwnerRole identifies a registered public source release contract,
// including its separate catalog distribution policy. Only these exact
// reviewed tuples may be used by the public metadata/registry assembly.
type TemplateOwnerRole struct {
	Repository      string
	Catalog         string
	Artifact        string
	Stamp           TemplateStampMode
	CatalogProfile  string
	VersionedPolicy *VersionedTemplatePolicy
	MemberPolicy    *TemplateMemberPolicy
}

const PrivatePublicSourceCatalogProfile = "private-public-source"

// ValidateTemplateOwnerRole checks the structural policy, not publisher
// authorization. The caller must resolve new declarations from independently
// reviewed, trusted catalog state before use. Existing registered roles
// preserve their exact legacy contract; they cannot be overridden by a caller.
func ValidateTemplateOwnerRole(role TemplateOwnerRole) error {
	for _, registered := range legacyRegisteredTemplateOwners() {
		if strings.EqualFold(role.Repository, registered.Repository) || strings.EqualFold(role.Catalog, registered.Catalog) {
			if role == registered {
				return nil
			}
			return errors.New("registered template owner policy mismatch")
		}
	}
	if !validRepo(role.Repository) || len(role.Repository) > maxTemplateRepositoryBytes ||
		!repoPart.MatchString(role.Catalog) || role.Catalog == "." || role.Catalog == ".." || len(role.Catalog) > maxTemplatePluginNameBytes ||
		!repoPart.MatchString(role.Artifact) || role.Artifact == "." || role.Artifact == ".." || len(role.Artifact) > maxTemplatePluginNameBytes ||
		(role.CatalogProfile != "" && role.CatalogProfile != PrivatePublicSourceCatalogProfile) ||
		(role.Stamp != TemplateStampGoReleaserVersioned && role.Stamp != TemplateStampGoReleaserDirectory) || role.VersionedPolicy == nil {
		return errors.New("invalid explicit template owner declaration")
	}
	if _, err := templateSourceManifestVersion(role.Stamp, role.VersionedPolicy); err != nil {
		return err
	}
	return validateTemplateMemberPolicy(role.MemberPolicy, role.VersionedPolicy)
}

// Keep the existing built-in legacy compatibility registrations in one place.
// New roles must be declarative catalog owner input, not additions here.
func legacyRegisteredTemplateOwners() []TemplateOwnerRole {
	return []TemplateOwnerRole{
		{Repository: "GoCodeAlone/workflow-plugin-github", Catalog: "github", Artifact: "workflow-plugin-github"},
		{Repository: "GoCodeAlone/workflow-plugin-agent", Catalog: "workflow-plugin-agent", Artifact: "workflow-plugin-agent", Stamp: TemplateStampGoReleaserVersioned, CatalogProfile: PrivatePublicSourceCatalogProfile},
	}
}

func RegisteredTemplateOwnerForCatalog(catalog string) (TemplateOwnerRole, bool) {
	for _, role := range legacyRegisteredTemplateOwners() {
		if role.Catalog == catalog {
			return role, true
		}
	}
	return TemplateOwnerRole{}, false
}

func RegisteredTemplateOwner(repo string) (TemplateOwnerRole, bool) {
	for _, role := range legacyRegisteredTemplateOwners() {
		if role.Repository == repo {
			return role, true
		}
	}
	return TemplateOwnerRole{}, false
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
	return ValidateTemplateSourceWithPolicy(pluginName, repository, version, stamp, nil, raw)
}

// ValidateTemplateSourceWithPolicy preflights the exact declared platform and
// URL stamp projection. It does not establish publisher or release authority.
func ValidateTemplateSourceWithPolicy(pluginName, repository, version string, stamp TemplateStampMode, policy *VersionedTemplatePolicy, raw []byte) error {
	if pluginName == "" || len(pluginName) > maxTemplatePluginNameBytes ||
		len(repository) > maxTemplateRepositoryBytes || len(version) > maxTemplateVersionBytes ||
		!validRepo(repository) || !stableVersion.MatchString(version) || version == "0.0.0" ||
		len(raw) > 1<<20 {
		return errors.New("invalid template source identity")
	}
	_, err := projectSource(raw, TemplateArchive{PluginName: pluginName, Repository: repository, Version: version, Stamp: stamp, VersionedPolicy: policy})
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
