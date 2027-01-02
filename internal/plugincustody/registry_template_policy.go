package plugincustody

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	registryTemplatePolicySchema   = "registry-template-owner-policy.v1"
	registryTemplatePolicyPath     = "registry-template-owners.json"
	registryTemplatePolicyMaxBytes = 1 << 20
	registryTemplatePolicyMaxRoles = 128
)

// The initial declared role route is scoped to the existing canonical
// Registry owner. These constants constrain that trust boundary, not plugin
// providers. Legacy roles and their wire contracts are separate.
type registryTemplateIdentity struct {
	Repository   string `json:"repository"`
	RepositoryID string `json:"repository_id"`
	OwnerID      string `json:"owner_id"`
	Ref          string `json:"ref"`
}

func canonicalTemplateRegistryIdentity() registryTemplateIdentity {
	return registryTemplateIdentity{Repository: "GoCodeAlone/workflow-registry", RepositoryID: "1163950497", OwnerID: "66024440", Ref: "refs/heads/main"}
}

type registryTemplatePolicyWire struct {
	Schema   string                     `json:"schema"`
	Registry registryTemplateIdentity   `json:"registry"`
	Roles    []registryTemplateRoleWire `json:"roles"`
}
type registryTemplateRoleWire struct {
	Catalog               string                         `json:"catalog"`
	PublisherRepository   string                         `json:"publisher_repository"`
	PublisherRepositoryID string                         `json:"publisher_repository_id"`
	PublisherOwnerID      string                         `json:"publisher_owner_id"`
	Artifact              string                         `json:"artifact"`
	MetadataFile          string                         `json:"metadata_file"`
	CatalogProfile        string                         `json:"catalog_profile"`
	Stamp                 string                         `json:"stamp"`
	SourceDownloadVersion string                         `json:"source_download_version"`
	SourceManifestVersion string                         `json:"source_manifest_version,omitempty"`
	Platforms             []registryTemplatePlatformWire `json:"platforms"`
	RequiredMembers       []registryTemplateMemberWire   `json:"required_members"`
}
type registryTemplatePlatformWire struct {
	OS         string                         `json:"os"`
	Arch       string                         `json:"arch"`
	Executable registryTemplateExecutableWire `json:"executable"`
}
type registryTemplateExecutableWire struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
}
type registryTemplateMemberWire struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
	Mode string `json:"mode"`
}

// All fields are required except the stamp-specific source manifest version,
// which is required for directory roles and absent for legacy versioned roles.
// Canonical JSON is the sorted-key, number-free
// typed value plus one LF. Re-encoding the typed shape rejects omitted fields,
// unknown/case-alias keys, alternate representations and duplicate keys.
func canonicalRegistryTemplatePolicyValue(value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	object, err := decodeObject(raw)
	if err != nil {
		return nil, err
	}
	out, err := json.Marshal(object)
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

func registryTemplatePositiveID(s string) bool {
	id, err := strconv.ParseInt(s, 10, 64)
	return err == nil && id > 0 && strconv.FormatInt(id, 10) == s
}

func registryTemplateMode(s string) (int64, bool) {
	mode, err := strconv.ParseInt(s, 8, 64)
	return mode, err == nil && mode >= 0 && mode <= 0777 && len(s) == 4 && fmt.Sprintf("%04o", mode) == s
}

func (wire registryTemplateRoleWire) typedRole() (TemplateOwnerRole, error) {
	var role TemplateOwnerRole
	var stamp TemplateStampMode
	switch wire.Stamp {
	case "goreleaser-versioned":
		stamp = TemplateStampGoReleaserVersioned
	case "goreleaser-directory":
		stamp = TemplateStampGoReleaserDirectory
	default:
		return role, errors.New("invalid declared public template role")
	}
	if wire.CatalogProfile != "public" || wire.MetadataFile != "plugin.json" ||
		!registryTemplatePositiveID(wire.PublisherRepositoryID) || !registryTemplatePositiveID(wire.PublisherOwnerID) ||
		len(wire.Platforms) == 0 || len(wire.Platforms) > 6 || len(wire.RequiredMembers) == 0 || len(wire.RequiredMembers) >= 512 {
		return role, errors.New("invalid declared public template role")
	}
	// Map the declared public profile to the existing empty internal public
	// value once. Private-source metadata is not supported by this route.
	role = TemplateOwnerRole{
		Repository: wire.PublisherRepository, Catalog: wire.Catalog, Artifact: wire.Artifact,
		Stamp:           stamp,
		VersionedPolicy: &VersionedTemplatePolicy{SourceDownloadVersion: wire.SourceDownloadVersion, SourceManifestVersion: wire.SourceManifestVersion},
		MemberPolicy:    &TemplateMemberPolicy{},
	}
	prior := ""
	for _, p := range wire.Platforms {
		platform := TemplatePlatform{OS: p.OS, Arch: p.Arch}
		key := p.OS + "/" + p.Arch
		mode, ok := registryTemplateMode(p.Executable.Mode)
		if !ok || key <= prior {
			return TemplateOwnerRole{}, errors.New("invalid or unordered platform declaration")
		}
		prior = key
		role.VersionedPolicy.Platforms = append(role.VersionedPolicy.Platforms, platform)
		role.MemberPolicy.Executables = append(role.MemberPolicy.Executables, TemplateExecutableMember{Platform: platform, Name: p.Executable.Path, Mode: mode})
	}
	prior = ""
	for _, m := range wire.RequiredMembers {
		mode, ok := registryTemplateMode(m.Mode)
		if !ok || m.Path <= prior || (m.Kind != "regular" && m.Kind != "directory") {
			return TemplateOwnerRole{}, errors.New("invalid or unordered member declaration")
		}
		prior = m.Path
		role.MemberPolicy.Required = append(role.MemberPolicy.Required, TemplateArchiveMember{Name: m.Path, Mode: mode, Directory: m.Kind == "directory"})
	}
	if err := ValidateTemplateOwnerRole(role); err != nil {
		return TemplateOwnerRole{}, err
	}
	return role, nil
}

// Parse is intentionally inert: syntactically valid policy bytes do not
// authenticate a Registry checkout or authorize using a publisher.
func parseRegistryTemplateOwnerPolicy(raw []byte) (registryTemplatePolicyWire, error) {
	var wire registryTemplatePolicyWire
	invalid := errors.New("invalid canonical Registry template owner policy")
	if len(raw) == 0 || len(raw) > registryTemplatePolicyMaxBytes {
		return wire, invalid
	}
	if _, err := decodeObject(raw); err != nil {
		return wire, invalid
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return registryTemplatePolicyWire{}, invalid
	}
	canonical, err := canonicalRegistryTemplatePolicyValue(wire)
	if err != nil || !bytes.Equal(canonical, raw) || wire.Schema != registryTemplatePolicySchema ||
		wire.Registry != canonicalTemplateRegistryIdentity() || len(wire.Roles) == 0 || len(wire.Roles) > registryTemplatePolicyMaxRoles {
		return registryTemplatePolicyWire{}, invalid
	}
	catalogs := map[string]bool{}
	artifacts := map[string]bool{}
	publishers := map[string]registryTemplateRoleWire{}
	publisherIDs := map[string]string{}
	prior := ""
	for i := range wire.Roles {
		r := &wire.Roles[i]
		if _, err := r.typedRole(); err != nil {
			return registryTemplatePolicyWire{}, invalid
		}
		catalog := strings.ToLower(r.Catalog)
		repo := strings.ToLower(r.PublisherRepository)
		artifact := repo + "/" + strings.ToLower(r.Artifact)
		if r.Catalog <= prior || catalogs[catalog] || artifacts[artifact] {
			return registryTemplatePolicyWire{}, invalid
		}
		if other, ok := publisherIDs[r.PublisherRepositoryID]; ok && other != r.PublisherRepository {
			return registryTemplatePolicyWire{}, invalid
		}
		if seen, ok := publishers[repo]; ok && (seen.PublisherRepository != r.PublisherRepository ||
			seen.PublisherRepositoryID != r.PublisherRepositoryID || seen.PublisherOwnerID != r.PublisherOwnerID) {
			return registryTemplatePolicyWire{}, invalid
		}
		prior = r.Catalog
		catalogs[catalog], artifacts[artifact], publishers[repo], publisherIDs[r.PublisherRepositoryID] = true, true, *r, r.PublisherRepository
	}
	return wire, nil
}

// registryTemplatePolicyObservation is an inert input, NOT a verified token.
// A future production resolver must construct it only from independent
// canonical Registry signed-main and clean local Git observations. No caller
// environment, flag, candidate report or arbitrary path may authorize it.
type registryTemplatePolicyObservation struct {
	Registry    registryTemplateIdentity
	BaseCommit  string
	BaseTree    string
	RootTree    map[string]any
	PolicyBytes []byte
}

type registryTemplatePolicyBinding struct {
	Registry              registryTemplateIdentity
	BaseCommit            string
	BaseTree              string
	Path                  string
	Blob                  string
	PolicyDigest          string
	RoleDigest            string
	PublisherRepositoryID string
	PublisherOwnerID      string
}

// A locally consistent candidate binding carries no publisher authorization and
// is not exported or accepted by the production CLI/report path.
type registryTemplatePolicyCandidate struct {
	binding registryTemplatePolicyBinding
	role    TemplateOwnerRole
}

func bindRegistryTemplatePolicyCandidate(observation registryTemplatePolicyObservation, catalog string) (registryTemplatePolicyCandidate, error) {
	var out registryTemplatePolicyCandidate
	invalid := errors.New("invalid Registry template policy observation")
	if observation.Registry != canonicalTemplateRegistryIdentity() || !metadataGitSHA(observation.BaseCommit) || !metadataGitSHA(observation.BaseTree) ||
		len(observation.PolicyBytes) == 0 || len(observation.PolicyBytes) > registryTemplatePolicyMaxBytes {
		return out, invalid
	}
	blob, ok := metadataRootTrackedRegular(observation.RootTree, observation.BaseTree, registryTemplatePolicyPath)
	raw := bytes.Clone(observation.PolicyBytes)
	if !ok || metadataGitHash("blob", raw) != blob {
		return out, invalid
	}
	policy, err := parseRegistryTemplateOwnerPolicy(raw)
	if err != nil || policy.Registry != observation.Registry {
		return out, invalid
	}
	for i := range policy.Roles {
		declaration := &policy.Roles[i]
		if declaration.Catalog != catalog {
			continue
		}
		role, err := declaration.typedRole()
		if err != nil {
			return out, invalid
		}
		canonical, err := canonicalRegistryTemplatePolicyValue(*declaration)
		if err != nil {
			return out, invalid
		}
		out.binding = registryTemplatePolicyBinding{
			Registry: observation.Registry, BaseCommit: observation.BaseCommit, BaseTree: observation.BaseTree,
			Path: registryTemplatePolicyPath, Blob: blob, PolicyDigest: digest(raw), RoleDigest: digest(canonical),
			PublisherRepositoryID: declaration.PublisherRepositoryID, PublisherOwnerID: declaration.PublisherOwnerID,
		}
		out.role = role
		return out, nil
	}
	return out, invalid
}
