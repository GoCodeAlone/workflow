package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"unicode/utf8"

	"github.com/GoCodeAlone/workflow/internal/plugincustody"
)

const registrySyncOperationSchemaV3 = "registry-sync-operation.v3"

// A distinct report version binds the authenticated Registry declaration.
// The report is evidence, not a policy source or independently reviewed pins.
// Legacy V1 and V2 encoders and their public decoders are unchanged.
type registrySyncV3PolicyBinding struct {
	RegistryRepository    string `json:"registry_repository"`
	RegistryRepositoryID  string `json:"registry_repository_id"`
	RegistryOwnerID       string `json:"registry_owner_id"`
	RegistryRef           string `json:"registry_ref"`
	BaseCommit            string `json:"base_commit"`
	BaseTree              string `json:"base_tree"`
	Path                  string `json:"path"`
	Blob                  string `json:"blob"`
	PolicyDigest          string `json:"policy_digest"`
	RoleDigest            string `json:"role_digest"`
	PublisherRepositoryID string `json:"publisher_repository_id"`
	PublisherOwnerID      string `json:"publisher_owner_id"`
}

type registrySyncOperationV3 struct {
	registrySyncOperationV2
	RegistryPolicy registrySyncV3PolicyBinding `json:"registry_policy"`
}

func registrySyncBindingFromVerified(verified plugincustody.VerifiedRegistryTemplateRole) (plugincustody.TemplateOwnerRole, registrySyncV3PolicyBinding, error) {
	role, ok := verified.Role()
	b, bound := verified.Binding()
	if !ok || !bound {
		return plugincustody.TemplateOwnerRole{}, registrySyncV3PolicyBinding{}, fmt.Errorf("missing authenticated Registry template role")
	}
	return role, registrySyncV3PolicyBinding{
		RegistryRepository: b.Registry.Repository, RegistryRepositoryID: b.Registry.RepositoryID, RegistryOwnerID: b.Registry.OwnerID, RegistryRef: b.Registry.Ref,
		BaseCommit: b.BaseCommit, BaseTree: b.BaseTree, Path: b.Path, Blob: b.Blob, PolicyDigest: b.PolicyDigest, RoleDigest: b.RoleDigest,
		PublisherRepositoryID: b.PublisherRepositoryID, PublisherOwnerID: b.PublisherOwnerID,
	}, nil
}

func encodeRegistrySyncOperationV3(o registrySyncOperationV3) ([]byte, error) {
	raw, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	var value any
	if err := registrySyncDecodeJSON(raw, &value); err != nil {
		return nil, err
	}
	return workflowCanonicalJSONV1(value)
}

// The expected role and binding come from a previously authenticated opaque
// observation, never the report. This private decoder is not a fallback route
// for unreviewed caller policy or old reports.
func decodeRegistrySyncOperationV3(data []byte, role plugincustody.TemplateOwnerRole, expected registrySyncV3PolicyBinding) (registrySyncOperationV3, error) {
	var o registrySyncOperationV3
	invalid := fmt.Errorf("invalid declared Registry template v3 operation")
	if len(data) > 1<<20 || !utf8.Valid(data) {
		return o, invalid
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err := decoder.Decode(&o); err != nil {
		return registrySyncOperationV3{}, invalid
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return registrySyncOperationV3{}, invalid
	}
	if err := validateRegistrySyncOperationV3(o, role, expected); err != nil {
		return registrySyncOperationV3{}, err
	}
	canonical, err := encodeRegistrySyncOperationV3(o)
	if err != nil || !bytes.Equal(data, canonical) {
		return registrySyncOperationV3{}, invalid
	}
	return o, nil
}

func validateRegistrySyncOperationV3(o registrySyncOperationV3, role plugincustody.TemplateOwnerRole, expected registrySyncV3PolicyBinding) error {
	if o.Schema != registrySyncOperationSchemaV3 || o.RegistryPolicy != expected ||
		o.BaseTree != expected.BaseTree || expected.Path != plugincustody.RegistryTemplatePolicyPath ||
		!registrySyncValidGitSHA(expected.BaseCommit) || !registrySyncValidGitSHA(expected.BaseTree) || !registrySyncValidGitSHA(expected.Blob) ||
		!registryReportDigest(expected.PolicyDigest) || !registryReportDigest(expected.RoleDigest) ||
		!registrySyncV2PositiveDecimal(expected.RegistryRepositoryID, 1<<63-1) || !registrySyncV2PositiveDecimal(expected.RegistryOwnerID, 1<<63-1) ||
		!registrySyncV2PositiveDecimal(expected.PublisherRepositoryID, 1<<63-1) || !registrySyncV2PositiveDecimal(expected.PublisherOwnerID, 1<<63-1) ||
		expected.RegistryRepository == "" || expected.RegistryRef != "refs/heads/main" || role.VersionedPolicy == nil || role.MemberPolicy == nil || role.CatalogProfile != "" {
		return fmt.Errorf("invalid declared Registry template v3 bindings")
	}
	legacyShape := o.registrySyncOperationV2
	legacyShape.Schema = registrySyncOperationSchemaV2
	return validateRegistrySyncOperationV2ForRole(legacyShape, role)
}

func validateRegistrySyncOperationV3Manifest(o registrySyncOperationV3, data []byte, role plugincustody.TemplateOwnerRole, expected registrySyncV3PolicyBinding) error {
	if err := validateRegistrySyncOperationV3(o, role, expected); err != nil {
		return err
	}
	legacyShape := o.registrySyncOperationV2
	legacyShape.Schema = registrySyncOperationSchemaV2
	return validateRegistrySyncOperationV2ManifestForRole(legacyShape, data, role)
}
