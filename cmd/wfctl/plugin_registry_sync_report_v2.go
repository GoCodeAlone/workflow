package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/GoCodeAlone/workflow/internal/plugincustody"
)

const registrySyncOperationSchemaV2 = "registry-sync-operation.v2"

// V2 retains all V1 evidence fields, and adds a positively identified archive
// role, exact per-platform custody and the raw planned registry postimage hash.
// V1 encoding, validation and writes remain unchanged.
type registrySyncOperationV2 struct {
	registrySyncOperation
	Artifact       string                          `json:"artifact"`
	MetadataFile   string                          `json:"metadata_file"`
	Selected       []registrySyncTemplateSelection `json:"selected"`
	CatalogProfile string                          `json:"catalog_profile,omitempty"`
	ManifestDigest string                          `json:"manifest_digest"`
}

type registrySyncDecodedOperation struct {
	V1 *registrySyncOperation
	V2 *registrySyncOperationV2
}

func decodeRegistrySyncVersionedOperation(data []byte) (registrySyncDecodedOperation, error) {
	var out registrySyncDecodedOperation
	if len(data) > 1<<20 || !utf8.Valid(data) {
		return out, fmt.Errorf("invalid operation report size or UTF-8")
	}
	var discriminator struct {
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal(data, &discriminator); err != nil {
		return out, fmt.Errorf("invalid operation report discriminator")
	}
	switch discriminator.Schema {
	case registrySyncOperationSchema:
		operation, err := decodeRegistrySyncOperation(data)
		if err != nil {
			return out, err
		}
		out.V1 = &operation
	case registrySyncOperationSchemaV2:
		operation, err := decodeRegistrySyncOperationV2(data)
		if err != nil {
			return out, err
		}
		out.V2 = &operation
	default:
		return out, fmt.Errorf("unsupported operation report schema")
	}
	return out, nil
}

func encodeRegistrySyncOperationV2(o registrySyncOperationV2) ([]byte, error) {
	data, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	var value any
	if err := registrySyncDecodeJSON(data, &value); err != nil {
		return nil, err
	}
	return workflowCanonicalJSONV1(value)
}

func decodeRegistrySyncOperationV2(data []byte) (registrySyncOperationV2, error) {
	var o registrySyncOperationV2
	if len(data) > 1<<20 || !utf8.Valid(data) {
		return o, fmt.Errorf("invalid v2 operation size or UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	decoder.UseNumber()
	if err := decoder.Decode(&o); err != nil {
		return registrySyncOperationV2{}, fmt.Errorf("invalid v2 operation report")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return registrySyncOperationV2{}, fmt.Errorf("v2 report contains trailing data")
	}
	if err := validateRegistrySyncOperationV2(o); err != nil {
		return registrySyncOperationV2{}, err
	}
	canonical, err := encodeRegistrySyncOperationV2(o)
	// Exact round trip also rejects duplicate fields, case aliases, omitted
	// required keys, alternate numeric spellings and noncanonical payloads.
	if err != nil || !bytes.Equal(data, canonical) {
		return registrySyncOperationV2{}, fmt.Errorf("v2 report must contain exact number-free canonical JSON")
	}
	return o, nil
}

var registrySyncV2Name = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func registrySyncV2PositiveDecimal(s string, max int64) bool {
	n, err := strconv.ParseInt(s, 10, 64)
	return err == nil && n > 0 && n <= max && strconv.FormatInt(n, 10) == s
}

func validateRegistrySyncOperationV2(o registrySyncOperationV2) error {
	role, registered := plugincustody.RegisteredTemplateOwner(o.Repository)
	if !registered {
		return fmt.Errorf("unsupported registered template owner")
	}
	return validateRegistrySyncOperationV2ForRole(o, role)
}

// Validate against a separately supplied, reviewed role, never infer authority
// from the operation itself. Existing public decode uses only legacy roles.
func validateRegistrySyncOperationV2ForRole(o registrySyncOperationV2, role plugincustody.TemplateOwnerRole) error {
	invalid := func() error { return fmt.Errorf("invalid %s report bindings", registrySyncOperationSchemaV2) }
	if o.Schema != registrySyncOperationSchemaV2 || len(o.NewVersion) > 64 || len(o.Repository) > 256 ||
		len(o.Plugin) > 256 || !registrySyncV2Name.MatchString(o.Plugin) || o.NewVersion == "0.0.0" ||
		!registryReportDigest(o.ManifestDigest) || len(o.Assets) > 512 || len(o.Checksums) > 512 {
		return invalid()
	}
	common := o.registrySyncOperation
	common.Schema = registrySyncOperationSchema
	if err := validateRegistrySyncOperation(common); err != nil {
		return invalid()
	}
	if plugincustody.ValidateTemplateOwnerRole(role) != nil || role.Repository != o.Repository || role.Catalog != o.Plugin || role.Artifact != o.Artifact || o.MetadataFile != "plugin.json" || o.CatalogProfile != role.CatalogProfile ||
		!registrySyncV2PositiveDecimal(o.Release.ID, 1<<63-1) {
		return invalid()
	}
	assets := map[string]registrySyncReportAsset{}
	checksums := map[string]string{}
	var platforms []releaseAsset
	for _, a := range o.Assets {
		// Strict public release URL for each advertised asset; sibling contents
		// were not fetched, and their optional API digest is not a byte proof.
		if !registrySyncV2Name.MatchString(a.Name) || len(a.Name) > 256 ||
			!registrySyncV2PositiveDecimal(a.ID, 1<<63-1) ||
			!registrySyncV2PositiveDecimal(a.Size, 1<<63-1) ||
			a.URL != "https://github.com/"+o.Repository+"/releases/download/"+o.Tag+"/"+a.Name {
			return invalid()
		}
		assets[a.Name] = a
		goos, goarch, ok, err := registrySyncTemplateAssetPlatform(role, o.NewVersion, a.Name)
		if err != nil {
			return invalid()
		}
		if ok {
			platforms = append(platforms, releaseAsset{Name: a.Name, OS: goos, Arch: goarch, URL: a.URL})
		}
	}
	for _, c := range o.Checksums {
		if len(c.Name) > 256 || !registrySyncV2Name.MatchString(c.Name) {
			return invalid()
		}
		checksums[c.Name] = c.SHA256
	}
	checksum, ok := assets["checksums.txt"]
	if !ok || !registrySyncV2PositiveDecimal(checksum.Size, 1<<20) || checksum.Digest != o.ChecksumsDigest {
		return invalid()
	}
	selected, err := registrySyncTemplateDownloads(role, o.NewVersion, platforms)
	if err != nil || len(selected) == 0 || len(o.Selected) != len(selected) {
		return invalid()
	}
	for i := range o.Selected {
		p := &o.Selected[i]
		// The shared role selector preserves sorted asset-name order. Match
		// one exact expected entry, never accept an unordered or partial set.
		want := selected[i]
		a := assets[want.Name]
		if p.Name != want.Name || p.OS != want.OS || p.Arch != want.Arch ||
			p.ID != a.ID || p.Size != a.Size || !registrySyncV2PositiveDecimal(p.Size, 64<<20) ||
			!registryReportDigest(p.ArchiveDigest) || p.ArchiveDigest != a.Digest || p.ArchiveDigest != "sha256:"+checksums[p.Name] ||
			p.SourceDigest != o.SourceDigest || !registryReportDigest(p.ManifestDigest) {
			return invalid()
		}
	}
	return nil
}

// Check the exact proposed/realized registry manifest against the receipt.
// V2 uses the generator's deterministic two-space JSON postimage. Unlike V1,
// noncanonical existing files are rewritten with --fix before issuing V2;
// alternate encodings, duplicated fields and ambiguous aliases cannot stand in
// for the generated postimage. This checks bindings, not authenticity.
func validateRegistrySyncOperationV2Manifest(o registrySyncOperationV2, data []byte) error {
	role, registered := plugincustody.RegisteredTemplateOwner(o.Repository)
	if !registered {
		return fmt.Errorf("unsupported registered template owner")
	}
	return validateRegistrySyncOperationV2ManifestForRole(o, data, role)
}

// The trusted caller supplies the exact reviewed role used for archive proof.
func validateRegistrySyncOperationV2ManifestForRole(o registrySyncOperationV2, data []byte, role plugincustody.TemplateOwnerRole) error {
	invalid := func() error { return fmt.Errorf("v2 registry postimage does not match receipt") }
	if err := validateRegistrySyncOperationV2ForRole(o, role); err != nil {
		return err
	}
	if len(data) > 1<<20 || !utf8.Valid(data) || "sha256:"+registrySyncSHA256(data) != o.ManifestDigest {
		return invalid()
	}
	m, err := plugincustody.DecodeRegistryManifest(data)
	if err != nil || !registrySyncV2ManifestIdentityKeysForProfile(m, o.CatalogProfile) {
		return invalid()
	}
	formatted, err := json.MarshalIndent(m, "", "  ")
	if err != nil || !bytes.Equal(append(formatted, '\n'), data) {
		return invalid()
	}
	source, _ := m["repository"].(string)
	if source == "" {
		source, _ = m["source"].(string)
	}
	for _, key := range []string{"source", "repository"} {
		if raw, exists := m[key]; exists {
			value, ok := raw.(string)
			repo, err := registrySyncRepository(value)
			if !ok || err != nil || repo != o.Repository {
				return invalid()
			}
		}
	}
	typ, _ := m["type"].(string)
	name, ok := m["name"].(string)
	if !ok || name == "" || name != o.Plugin || source != o.Source || m["version"] != o.NewVersion || !registryAllowedTypes[typ] || isCoreRegistryManifestType(typ) {
		return invalid()
	}
	downloads, ok := m["downloads"].([]any)
	if !ok || len(downloads) != len(o.Selected) {
		return invalid()
	}
	for i, raw := range downloads {
		dl, ok := raw.(map[string]any)
		p := o.Selected[i]
		if !ok || len(dl) != 4 || dl["os"] != p.OS || dl["arch"] != p.Arch ||
			dl["url"] != "https://github.com/"+o.Repository+"/releases/download/"+o.Tag+"/"+p.Name ||
			dl["sha256"] != strings.TrimPrefix(p.ArchiveDigest, "sha256:") {
			return invalid()
		}
	}
	return nil
}

// V2 identity and custody fields are exact lower-case keys. A single case
// alias is ambiguous even when there is no second key to trigger duplicate
// rejection. The same guard applies before public reads and at postimage.
func registrySyncV2ManifestIdentityKeysForProfile(m map[string]any, profile string) bool {
	for key := range m {
		switch strings.ToLower(key) {
		case "name", "version", "repository", "source", "downloads", "type", "private":
			if key != strings.ToLower(key) {
				return false
			}
		}
	}
	private, exists := m["private"]
	switch profile {
	case "":
		return !exists || private == false
	case plugincustody.PrivatePublicSourceCatalogProfile:
		license, ok := m["license"].(string)
		return exists && private == true && ok && license != ""
	default:
		return false
	}
}
