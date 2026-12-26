package signing

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// PolicyMode controls whether native release signing is required or disabled (dev/CI).
type PolicyMode string

const (
	ModeDisabled PolicyMode = "disabled"
	ModeRequired PolicyMode = "required"
)

// RepoVisibility is owned solely by the central signer allowlist, never caller input.
type RepoVisibility string

const (
	VisibilityPublic  RepoVisibility = "public"
	VisibilityPrivate RepoVisibility = "private"
)

// SignerType identifies the native or provenance signing mechanism.
type SignerType string

const (
	SignerNone             SignerType = "none"
	SignerAppleDeveloperID SignerType = "apple-developer-id"
	SignerAuthenticode     SignerType = "authenticode"
)

// NotarizationStatus describes Apple notarization and stapling state.
type NotarizationStatus string

const (
	NotarizationNone         NotarizationStatus = ""
	NotarizationNotRequired  NotarizationStatus = "not_required"
	NotarizationAppleNotary  NotarizationStatus = "apple_notarized"
	NotarizationAppleStapled NotarizationStatus = "apple_notarized_stapled"
)

var (
	sha1HexRe   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	sha256HexRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	numericIDRe = regexp.MustCompile(`^[1-9][0-9]*$`)
	ownerRepoRe = regexp.MustCompile(`^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$`)
	targetIDRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// ValidateTargetID rejects empty, overlong, separator, or traversal target IDs.
func ValidateTargetID(id string) error {
	if id == "" || len(id) > 128 || strings.Contains(id, "..") || !targetIDRe.MatchString(id) {
		return fmt.Errorf("invalid target id %q: must be opaque [A-Za-z0-9._-] without '..' or path separators", id)
	}
	return nil
}

// CentralSignerAuthority binds the protected signing repo, environment, and workflow ref.
type CentralSignerAuthority struct {
	SignerRepository  string `json:"signer_repository"`
	SignerEnvironment string `json:"signer_environment"`
	SignerWorkflowRef string `json:"signer_workflow_ref"`
}

// ApprovedRepoPolicy is server-owned authorization and vendor profile binding.
// It lives strictly in the protected central signer phase, never in public preflight.
type ApprovedRepoPolicy struct {
	Repository               string
	RepositoryID             string
	Visibility               RepoVisibility
	Authorized               bool
	AllowedBuildWorkflowRefs []string
	AppleTeamID              string
	AzureEndpoint            string
	AzureSigningAccount      string
	AzureCertificateProfile  string
	EnableMacOS              bool
	EnableWindows            bool
}

// SigningContext holds untrusted GitHub Actions context plus separate custody identifiers.
type SigningContext struct {
	Repository         string
	RepositoryID       string
	WorkflowRef        string
	RunID              string
	RunAttempt         string
	SourceRef          string
	SourceSHA          string
	ResolvedTagSHA     string
	InputArtifactID    string
	InputArchiveDigest string
}

// FetchedCustodyEvidence holds independently fetched GitHub custody proofs:
// repository/tag/run identity, exact artifact ID + zip archive SHA-256,
// canonical extracted inventory digest, and per-file attestation subject digests.
type FetchedCustodyEvidence struct {
	Repository               string
	RepositoryID             string
	WorkflowRef              string
	RunID                    string
	RunAttempt               string
	SourceRef                string
	ResolvedTagSHA           string
	InputArtifactID          string
	InputArchiveDigest       string
	ExtractedInventoryDigest string
	TargetManifestRelPath    string
	Targets                  []TargetSpec // independently extracted manifest and computed per-target digests
	AttestedSubjectDigests   map[string]string
}

// AuthorityPolicy owns all release signing authorization decisions in the central signer phase.
type AuthorityPolicy struct {
	Authority CentralSignerAuthority
	Repos     map[string]ApprovedRepoPolicy
}

// ValidatePublicContext structurally validates untrusted GitHub context inputs
// during public preflight without claiming live signer authorization.
func ValidatePublicContext(ctx SigningContext, mode PolicyMode) error {
	if !ownerRepoRe.MatchString(strings.TrimSpace(ctx.Repository)) {
		return fmt.Errorf("invalid repository %q: expected OWNER/REPO", ctx.Repository)
	}
	if !numericIDRe.MatchString(strings.TrimSpace(ctx.RepositoryID)) {
		return fmt.Errorf("invalid repository_id %q: expected positive numeric ID", ctx.RepositoryID)
	}
	if strings.TrimSpace(ctx.WorkflowRef) == "" {
		return errors.New("workflow_ref is required")
	}
	if !numericIDRe.MatchString(strings.TrimSpace(ctx.RunID)) {
		return fmt.Errorf("invalid run_id %q: expected positive numeric ID", ctx.RunID)
	}
	if !numericIDRe.MatchString(strings.TrimSpace(ctx.RunAttempt)) {
		return fmt.Errorf("invalid run_attempt %q: expected positive numeric attempt", ctx.RunAttempt)
	}
	if !sha1HexRe.MatchString(ctx.SourceSHA) {
		return fmt.Errorf("source_sha %q must be a 40-char lowercase SHA", ctx.SourceSHA)
	}
	switch mode {
	case ModeDisabled:
		return nil
	case ModeRequired:
		if !strings.HasPrefix(ctx.SourceRef, "refs/tags/v") {
			return fmt.Errorf("required mode restricts source_ref to refs/tags/v* (got %q)", ctx.SourceRef)
		}
		if ctx.ResolvedTagSHA != ctx.SourceSHA {
			return fmt.Errorf("tag resolution mismatch: tag resolves to %q, context has %q", ctx.ResolvedTagSHA, ctx.SourceSHA)
		}
		if !numericIDRe.MatchString(strings.TrimSpace(ctx.InputArtifactID)) {
			return fmt.Errorf("required mode requires numeric input_artifact_id (got %q)", ctx.InputArtifactID)
		}
		if !sha256HexRe.MatchString(ctx.InputArchiveDigest) {
			return fmt.Errorf("required mode requires 64-char sha256 input_archive_digest (got %q)", ctx.InputArchiveDigest)
		}
		return nil
	default:
		return fmt.Errorf("unsupported policy mode %q", mode)
	}
}

// AuthorizeCentralRequest verifies an untrusted public SigningRequest against
// server-owned AuthorityPolicy and independently fetched GitHub custody evidence,
// checking archive digest, canonical extracted inventory digest, and individual
// attestation subject digests separately.
func AuthorizeCentralRequest(pol AuthorityPolicy, req SigningRequest, fetched FetchedCustodyEvidence) (ApprovedRepoPolicy, error) {
	if req.PolicyMode != ModeRequired {
		return ApprovedRepoPolicy{}, fmt.Errorf("central signer only accepts required signing requests (got %q)", req.PolicyMode)
	}
	if strings.TrimSpace(pol.Authority.SignerRepository) == "" ||
		strings.TrimSpace(pol.Authority.SignerEnvironment) == "" ||
		strings.TrimSpace(pol.Authority.SignerWorkflowRef) == "" {
		return ApprovedRepoPolicy{}, errors.New("central signer authority binding is incomplete")
	}
	if req.Authority != (CentralSignerAuthority{}) && req.Authority != pol.Authority {
		return ApprovedRepoPolicy{}, errors.New("signing request authority binding does not match central signer authority")
	}
	if fetched.Repository != req.Repository ||
		fetched.RepositoryID != req.RepositoryID ||
		fetched.WorkflowRef != req.WorkflowRef ||
		fetched.RunID != req.RunID ||
		fetched.RunAttempt != req.RunAttempt ||
		fetched.SourceRef != req.SourceRef ||
		fetched.ResolvedTagSHA != req.SourceSHA ||
		fetched.InputArtifactID != req.InputArtifactID ||
		!sha256HexRe.MatchString(fetched.InputArchiveDigest) ||
		fetched.InputArchiveDigest != req.InputArchiveDigest ||
		!sha256HexRe.MatchString(fetched.ExtractedInventoryDigest) ||
		fetched.ExtractedInventoryDigest != req.ExtractedInventoryDigest {
		return ApprovedRepoPolicy{}, errors.New("signing request custody fields do not match independently fetched GitHub archive/inventory evidence")
	}
	if !strings.HasPrefix(fetched.SourceRef, "refs/tags/v") {
		return ApprovedRepoPolicy{}, fmt.Errorf("signing restricted to refs/tags/v* (got %q)", fetched.SourceRef)
	}
	// The caller may copy the aggregate digest while presenting a subset
	// or altered target metadata. Recompute both inventory digests and
	// require exact independently fetched manifest and subject sets.
	if err := validateCentralInventory(req, fetched); err != nil {
		return ApprovedRepoPolicy{}, err
	}
	policy, ok := pol.Repos[fetched.Repository]
	if !ok || !policy.Authorized {
		return ApprovedRepoPolicy{}, fmt.Errorf("repository %q is not authorized in central signing allowlist", fetched.Repository)
	}
	if policy.RepositoryID != fetched.RepositoryID {
		return ApprovedRepoPolicy{}, fmt.Errorf("repository_id %q does not match allowlisted id %q for %s", fetched.RepositoryID, policy.RepositoryID, fetched.Repository)
	}
	wfBase, _, _ := strings.Cut(fetched.WorkflowRef, "@")
	if !slices.Contains(policy.AllowedBuildWorkflowRefs, wfBase) {
		return ApprovedRepoPolicy{}, fmt.Errorf("workflow %q is not permitted to request signing for %s", fetched.WorkflowRef, fetched.Repository)
	}
	return policy, nil
}

func validateCentralInventory(req SigningRequest, fetched FetchedCustodyEvidence) error {
	if len(req.Targets) == 0 || len(req.Targets) != len(fetched.Targets) || len(req.Targets) != len(fetched.AttestedSubjectDigests) {
		return errors.New("request, fetched target inventory and attested subject sets must have the same nonzero size")
	}
	// This field refers to the independently extracted typed manifest.
	if req.TargetManifestRelPath != fetched.TargetManifestRelPath {
		return errors.New("target manifest path does not match fetched evidence")
	}
	if _, err := archivePath(req.TargetManifestRelPath); err != nil {
		return err
	}
	requestDigest, err := ComputeExtractedInventoryDigest(req.Targets)
	if err != nil {
		return err
	}
	fetchedDigest, err := ComputeExtractedInventoryDigest(fetched.Targets)
	if err != nil {
		return err
	}
	if requestDigest != fetched.ExtractedInventoryDigest || fetchedDigest != fetched.ExtractedInventoryDigest {
		return errors.New("recomputed requested/fetched inventory digest does not match custody evidence")
	}
	byPath := make(map[string]*TargetSpec, len(fetched.Targets))
	ids, assets := make(map[string]struct{}), make(map[string]struct{})
	for i := range fetched.Targets {
		t := &fetched.Targets[i]
		if err := ValidateTargetID(t.ID); err != nil {
			return err
		}
		if _, err := validateLocalRelPath(t.RawRelPath); err != nil {
			return err
		}
		if _, err := validateLocalRelPath(t.AssetRelPath); err != nil {
			return err
		}
		if err := validateArchiveMember(*t); err != nil {
			return err
		}
		if err := ValidateFormatSignerCompatibility(t.TargetOS, t.RawFormat, t.Signer, t.Staple); err != nil {
			return err
		}
		if t.RawRelPath == fetched.TargetManifestRelPath || t.AssetRelPath == fetched.TargetManifestRelPath {
			return errors.New("target overlaps manifest")
		}
		if _, exists := byPath[t.RawRelPath]; exists {
			return errors.New("duplicate fetched raw target path")
		}
		if _, exists := ids[t.ID]; exists {
			return errors.New("duplicate fetched target ID")
		}
		if _, exists := assets[t.AssetRelPath]; exists {
			return errors.New("duplicate fetched asset path")
		}
		ids[t.ID] = struct{}{}
		assets[t.AssetRelPath] = struct{}{}
		byPath[t.RawRelPath] = t
		if attested, ok := fetched.AttestedSubjectDigests[t.RawRelPath]; !ok || !sha256HexRe.MatchString(attested) || attested != t.PreSignSHA256 {
			return fmt.Errorf("target %s lacks matching provenance attestation subject digest", t.ID)
		}
	}
	for i := range req.Targets {
		t := &req.Targets[i]
		expected, ok := byPath[t.RawRelPath]
		if !ok || *expected != *t {
			return fmt.Errorf("target %s does not match exact fetched manifest", t.ID)
		}
		delete(byPath, t.RawRelPath)
	}
	if len(byPath) != 0 {
		return errors.New("request omits fetched targets")
	}
	return nil
}

// CredentialSet represents presence of vendor signing credentials without embedding raw keys.
type CredentialSet struct {
	AppleTeamID              string
	AppleDeveloperIDAppCert  string
	AppleDeveloperIDInstCert string
	AppleASCKeyID            string
	AppleASCIssuerID         string
	AppleASCKeyPresent       bool
	AppleKeychainPassSet     bool
	AzureEndpoint            string
	AzureSigningAccountName  string
	AzureCertificateProfile  string
	AzureOIDCTokenAvailable  bool
}

// ValidateFor verifies credentials match server-owned repo policy.
func (c CredentialSet) ValidateFor(policy ApprovedRepoPolicy, specs []TargetSpec, mode PolicyMode) error {
	if mode == ModeDisabled {
		return nil
	}
	needsAppleApp, needsAppleInst, needsAzure := false, false, false
	for i := range specs {
		switch specs[i].RawFormat {
		case FormatMachO, FormatDMG:
			needsAppleApp = true
		case FormatPkg:
			needsAppleInst = true
		case FormatPEExecutable, FormatPEDLL, FormatMSI, FormatMSIX:
			needsAzure = true
		}
		switch specs[i].ContainerFormat {
		case FormatPkg:
			needsAppleInst = true
		case FormatDMG:
			needsAppleApp = true
		}
	}
	if needsAppleApp || needsAppleInst {
		if !policy.EnableMacOS {
			return fmt.Errorf("macOS signing not enabled for %s", policy.Repository)
		}
		if c.AppleTeamID != policy.AppleTeamID ||
			c.AppleASCKeyID == "" || c.AppleASCIssuerID == "" ||
			!c.AppleASCKeyPresent || !c.AppleKeychainPassSet {
			return errors.New("missing or mismatched Apple Developer ID / App Store Connect credentials")
		}
		if needsAppleApp && c.AppleDeveloperIDAppCert == "" {
			return errors.New("missing Developer ID Application certificate")
		}
		if needsAppleInst && c.AppleDeveloperIDInstCert == "" {
			return errors.New("missing Developer ID Installer certificate")
		}
	}
	if needsAzure {
		if !policy.EnableWindows {
			return fmt.Errorf("windows signing not enabled for %s", policy.Repository)
		}
		if !c.AzureOIDCTokenAvailable ||
			c.AzureEndpoint != policy.AzureEndpoint ||
			c.AzureSigningAccountName != policy.AzureSigningAccount ||
			c.AzureCertificateProfile != policy.AzureCertificateProfile {
			return errors.New("missing or mismatched Azure Artifact Signing OIDC/profile configuration")
		}
	}
	return nil
}

// ValidateFormatSignerCompatibility enforces platform/format/signer boundaries.
func ValidateFormatSignerCompatibility(targetOS string, format ArtifactFormat, signer SignerType, stapleRequested bool) error {
	if stapleRequested && format != FormatPkg && format != FormatDMG {
		return fmt.Errorf("macOS stapler supports only .pkg or .dmg containers, not %s", format)
	}
	switch format {
	case FormatMachO, FormatPkg, FormatDMG:
		if targetOS != "darwin" || signer != SignerAppleDeveloperID {
			return fmt.Errorf("%s requires target_os=darwin and signer=%s", format, SignerAppleDeveloperID)
		}
	case FormatPEExecutable, FormatPEDLL, FormatMSI, FormatMSIX:
		if targetOS != "windows" || signer != SignerAuthenticode {
			return fmt.Errorf("%s requires target_os=windows and signer=%s", format, SignerAuthenticode)
		}
	case FormatELF:
		if targetOS != "linux" || (signer != SignerNone && signer != "") {
			return fmt.Errorf("ELF requires target_os=linux and signer=none, got os=%q signer=%q", targetOS, signer)
		}
	default:
		return fmt.Errorf("unsupported raw executable/package format %q", format)
	}
	return nil
}

// ParseSignToolOutput verifies Windows signtool output requires BOTH valid signature
// and actual RFC 3161 timestamp verification (rejecting timestamp warnings).
func ParseSignToolOutput(output, expectedSigner string) (timestampAuthority string, err error) {
	lower := strings.ToLower(output)
	if strings.Contains(lower, "warning:") || strings.Contains(lower, "no timestamp") || strings.Contains(lower, "not timestamped") {
		return "", fmt.Errorf("signtool output indicates missing or warned timestamp: %s", strings.TrimSpace(output))
	}
	if !strings.Contains(output, "Successfully verified") {
		return "", errors.New("signtool output missing 'Successfully verified'")
	}
	if expectedSigner != "" && !strings.Contains(output, expectedSigner) {
		return "", fmt.Errorf("signtool signer does not match expected publisher %q", expectedSigner)
	}
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, "Timestamped by:") || strings.Contains(line, "timestamp.acs.microsoft.com") {
			timestampAuthority = strings.TrimSpace(line)
			break
		}
	}
	if timestampAuthority == "" {
		return "", errors.New("signtool output missing verified RFC 3161 timestamp authority")
	}
	return timestampAuthority, nil
}
