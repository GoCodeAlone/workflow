package signing

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// TargetSpec defines an explicit release artifact entry in targets.json.
// Signer jobs never discover files by arbitrary directory scan alone.
type TargetSpec struct {
	ID              string         `json:"id"`
	TargetOS        string         `json:"target_os"`
	TargetArch      string         `json:"target_arch"`
	RawRelPath      string         `json:"raw_rel_path"`
	RawFormat       ArtifactFormat `json:"raw_format"`
	AssetRelPath    string         `json:"asset_rel_path"`
	ContainerFormat ArtifactFormat `json:"container_format,omitempty"` // "", tar.gz, zip, pkg, dmg, msi, msix
	Signer          SignerType     `json:"signer"`
	ArchiveMember   string         `json:"archive_member,omitempty"`
	Staple          bool           `json:"staple,omitempty"`
	PreSignSHA256   string         `json:"pre_sign_sha256,omitempty"`
}

// VerificationProbe records cryptographic evidence observed by a verifier
// over extracted final bytes.
type VerificationProbe struct {
	ObservedSHA256     string             `json:"observed_sha256"`
	SignerType         SignerType         `json:"signer_type"`
	TeamOrAccount      string             `json:"team_or_account"`
	Publisher          string             `json:"publisher"`
	HardenedRuntime    bool               `json:"hardened_runtime,omitempty"`
	TimestampAuthority string             `json:"timestamp_authority,omitempty"`
	Notarization       NotarizationStatus `json:"notarization,omitempty"`
	NotarizationTicket string             `json:"notarization_ticket,omitempty"`
}

// SignedAssetRecord captures final release asset custody.
type SignedAssetRecord struct {
	ID           string             `json:"id"`
	TargetOS     string             `json:"target_os"`
	TargetArch   string             `json:"target_arch"`
	AssetRelPath string             `json:"asset_rel_path"`
	RawSHA256    string             `json:"raw_sha256"`
	FinalSHA256  string             `json:"final_sha256"`
	Probe        *VerificationProbe `json:"probe,omitempty"`
}

// SigningRequest is the untrusted secret-free request emitted by the public workflow
// for independent verification by the central private signing authority.
type SigningRequest struct {
	Authority                CentralSignerAuthority `json:"authority,omitempty"`
	Repository               string                 `json:"repository"`
	RepositoryID             string                 `json:"repository_id"`
	WorkflowRef              string                 `json:"workflow_ref"`
	RunID                    string                 `json:"run_id"`
	RunAttempt               string                 `json:"run_attempt"`
	SourceRef                string                 `json:"source_ref"`
	SourceSHA                string                 `json:"source_sha"`
	InputArtifactID          string                 `json:"input_artifact_id,omitempty"`
	InputArchiveDigest       string                 `json:"input_archive_digest,omitempty"`
	ExtractedInventoryDigest string                 `json:"extracted_inventory_digest"`
	TargetManifestRelPath    string                 `json:"target_manifest_rel_path,omitempty"`
	PolicyMode               PolicyMode             `json:"policy_mode"`
	Targets                  []TargetSpec           `json:"targets"`
}

// ReleaseReceipt is returned by finalize after disjoint merge, re-extraction
// verification, and hashing of actual final files on disk.
type ReleaseReceipt struct {
	Repository   string              `json:"repository"`
	SourceRef    string              `json:"source_ref"`
	SourceSHA    string              `json:"source_sha"`
	PolicyMode   PolicyMode          `json:"policy_mode"`
	Assets       []SignedAssetRecord `json:"assets"`
	ChecksumsTxt string              `json:"checksums_txt"`
}

// BinarySigner applies native OS signing to a raw executable or outer container.
type BinarySigner interface {
	Sign(spec TargetSpec, insp ArtifactInspection, creds CredentialSet) error
}

// Notarizer submits a macOS binary wrapper (.zip) or outer installer (.pkg/.dmg)
// to notarytool --wait and validates ticket acceptance (plus stapling where supported).
type Notarizer interface {
	NotarizeAndStaple(spec TargetSpec, artifactPath string, creds CredentialSet) (NotarizationStatus, string, error)
}

// NativeVerifier inspects a raw or extracted executable/package and returns observed evidence.
type NativeVerifier interface {
	Verify(spec TargetSpec, insp ArtifactInspection) (VerificationProbe, error)
}

func validateLocalRelPath(p string) (string, error) {
	if strings.Contains(p, "..") {
		return "", fmt.Errorf("invalid non-local relative path %q", p)
	}
	return archivePath(p)
}

// archivePath accepts the same portable canonical relative namespace on all
// runner platforms. In particular Windows drive/ADS names and ambiguous path
// spellings must not be emitted into archives built on Unix.
func archivePath(name string) (string, error) {
	if !fs.ValidPath(name) || name == "." || path.Clean(name) != name || strings.ContainsAny(name, `\:"<>|?*`) {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	for _, c := range name {
		if c < 32 || c == 127 {
			return "", fmt.Errorf("unsafe archive path")
		}
	}
	for _, part := range strings.Split(name, "/") {
		// Windows reserved device names remain special even with extensions.
		stem := strings.ToUpper(strings.SplitN(part, ".", 2)[0])
		device := stem == "CON" || stem == "PRN" || stem == "AUX" || stem == "NUL" || stem == "CONIN$" || stem == "CONOUT$"
		if strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT") {
			suffix := stem[3:]
			device = device || (len(suffix) == 1 && suffix[0] >= '1' && suffix[0] <= '9') || suffix == "¹" || suffix == "²" || suffix == "³"
		}
		if strings.TrimSpace(part) != part || strings.HasSuffix(part, ".") || device {
			return "", fmt.Errorf("ambiguous archive path %q", name)
		}
	}
	if !filepath.IsLocal(filepath.FromSlash(name)) {
		return "", fmt.Errorf("nonlocal archive path %q", name)
	}
	return name, nil
}

func archiveMember(spec TargetSpec) (string, error) {
	name := spec.ArchiveMember
	if name == "" {
		name = path.Base(spec.RawRelPath)
	}
	return archivePath(name)
}

func validateArchiveMember(spec TargetSpec) error {
	if spec.ContainerFormat == FormatTarGz || spec.ContainerFormat == FormatZip {
		_, err := archiveMember(spec)
		return err
	}
	if spec.ArchiveMember != "" {
		return fmt.Errorf("target %s specifies archive_member without a wrapping archive", spec.ID)
	}
	return nil
}

// New output directories are never reused. Existing parent directories must
// be real (not symlink aliases); callers can resolve their own temp base first.
// The returned cleanup owns only the newly created directory, rooted at its
// checked parent, and removes partial output on failure.
func freshOutputRoot(dest string) (*os.Root, func(bool), error) {
	abs, err := filepath.Abs(dest)
	if err != nil {
		return nil, nil, err
	}
	parent, name := filepath.Dir(abs), filepath.Base(abs)
	real, err := filepath.EvalSymlinks(parent)
	if err != nil || real != parent || name == "." || name == string(filepath.Separator) {
		return nil, nil, fmt.Errorf("output parent must be an existing physical directory")
	}
	parentRoot, err := os.OpenRoot(parent)
	if err != nil {
		return nil, nil, err
	}
	if err = parentRoot.Mkdir(name, 0700); err != nil {
		_ = parentRoot.Close()
		return nil, nil, fmt.Errorf("output directory must be new: %w", err)
	}
	root, err := parentRoot.OpenRoot(name)
	if err != nil {
		_ = parentRoot.RemoveAll(name)
		_ = parentRoot.Close()
		return nil, nil, err
	}
	return root, func(keep bool) {
		_ = root.Close()
		if !keep {
			_ = parentRoot.RemoveAll(name)
		}
		_ = parentRoot.Close()
	}, nil
}

// ComputeExtractedInventoryDigest computes a deterministic SHA-256 digest over
// the canonical extracted target inventory (<pre_sign_sha256>  <raw_rel_path>\n).
func ComputeExtractedInventoryDigest(targets []TargetSpec) (string, error) {
	if len(targets) == 0 {
		return "", errors.New("cannot compute inventory digest over empty targets")
	}
	lines := make([]string, len(targets))
	for i := range targets {
		if _, err := validateLocalRelPath(targets[i].RawRelPath); err != nil {
			return "", err
		}
		if !sha256HexRe.MatchString(targets[i].PreSignSHA256) {
			return "", fmt.Errorf("target %s missing valid PreSignSHA256", targets[i].ID)
		}
		lines[i] = fmt.Sprintf("%s  %s\n", targets[i].PreSignSHA256, filepath.ToSlash(filepath.Clean(targets[i].RawRelPath)))
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "")))
	return hex.EncodeToString(sum[:]), nil
}

// ValidateTargetInventory checks exact completeness, opaque IDs, format/OS/arch/signer
// compatibility (in BOTH disabled and required modes), regular-file custody via os.OpenRoot,
// and unlisted-file rejection while permitting bounded manifestRelPath inside inputDir.
func ValidateTargetInventory(inputDir, manifestRelPath string, targets []TargetSpec, mode PolicyMode) ([]ArtifactInspection, error) {
	return validateTargetInventory(inputDir, manifestRelPath, targets, mode, nil)
}
func validateTargetInventory(inputDir, manifestRelPath string, targets []TargetSpec, mode PolicyMode, digests []string) ([]ArtifactInspection, error) {

	if len(targets) == 0 {
		return nil, errors.New("target inventory is empty")
	}
	root, err := os.OpenRoot(inputDir)
	if err != nil {
		return nil, fmt.Errorf("open input dir %q: %w", inputDir, err)
	}
	defer root.Close()

	allowedManifest := ""
	if strings.TrimSpace(manifestRelPath) != "" {
		cleanManifest, mErr := validateLocalRelPath(manifestRelPath)
		if mErr != nil {
			return nil, mErr
		}
		mfInfo, mfErr := root.Lstat(filepath.FromSlash(cleanManifest))
		if mfErr != nil {
			return nil, fmt.Errorf("stat manifest %q in input dir: %w", cleanManifest, mfErr)
		}
		if mfInfo.Mode()&os.ModeSymlink != 0 || !mfInfo.Mode().IsRegular() || mfInfo.Size() > maxSigningJSON {
			return nil, fmt.Errorf("manifest %q must be a bounded regular non-symlink file", cleanManifest)
		}
		allowedManifest = cleanManifest
	}

	seenIDs := make(map[string]struct{}, len(targets))
	seenRaw := make(map[string]struct{}, len(targets))
	seenAsset := make(map[string]struct{}, len(targets))
	expectedRaw := make(map[string]struct{}, len(targets))
	nativeTargets := 0

	inspections := make([]ArtifactInspection, len(targets))
	for i := range targets {
		spec := targets[i]
		if err := ValidateTargetID(spec.ID); err != nil {
			return nil, err
		}
		rawRel, rErr := validateLocalRelPath(spec.RawRelPath)
		if rErr != nil {
			return nil, fmt.Errorf("target %s raw_rel_path: %w", spec.ID, rErr)
		}
		assetRel, aErr := validateLocalRelPath(spec.AssetRelPath)
		if aErr != nil {
			return nil, fmt.Errorf("target %s asset_rel_path: %w", spec.ID, aErr)
		}
		if rawRel == allowedManifest || assetRel == allowedManifest {
			return nil, fmt.Errorf("target %s overlaps bounded manifest path %q", spec.ID, allowedManifest)
		}
		if _, dup := seenIDs[spec.ID]; dup {
			return nil, fmt.Errorf("duplicate target id %q", spec.ID)
		}
		seenIDs[spec.ID] = struct{}{}
		if _, dup := seenRaw[rawRel]; dup {
			return nil, fmt.Errorf("duplicate raw_rel_path %q", rawRel)
		}
		if _, dup := seenAsset[assetRel]; dup {
			return nil, fmt.Errorf("duplicate asset_rel_path %q", assetRel)
		}
		seenRaw[rawRel] = struct{}{}
		seenAsset[assetRel] = struct{}{}
		expectedRaw[rawRel] = struct{}{}

		info, statErr := root.Lstat(filepath.FromSlash(rawRel))
		if statErr != nil {
			return nil, fmt.Errorf("target %s: %w", spec.ID, statErr)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("target %s raw file %q is not a regular file", spec.ID, rawRel)
		}
		data, readErr := readRegularRoot(root, rawRel, maxArchiveEntry)
		if readErr != nil {
			return nil, fmt.Errorf("target %s read: %w", spec.ID, readErr)
		}
		fullPath := filepath.Join(inputDir, filepath.FromSlash(rawRel))
		insp, err := InspectArtifactBytes(fullPath, data)
		if err != nil {
			return nil, fmt.Errorf("target %s: %w", spec.ID, err)
		}
		if err := validateTargetSpecAgainstInspection(spec, insp); err != nil {
			return nil, err
		}
		if spec.PreSignSHA256 != "" || digests != nil {
			sum := sha256.Sum256(data)
			gotSHA := hex.EncodeToString(sum[:])
			if spec.PreSignSHA256 != "" && gotSHA != spec.PreSignSHA256 {
				return nil, fmt.Errorf("target %s pre-sign digest mismatch: got %q want %q", spec.ID, gotSHA, spec.PreSignSHA256)
			}
			if digests != nil {
				digests[i] = gotSHA
			}
		}
		if spec.TargetOS == "darwin" || spec.TargetOS == "windows" {
			nativeTargets++
		}
		inspections[i] = insp
	}

	if mode == ModeRequired && nativeTargets == 0 {
		return nil, errors.New("required signing mode rejects zero selected native platforms (darwin/windows)")
	}

	walkErr := filepath.WalkDir(inputDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink entry in input inventory: %s", path)
		}
		rel, relErr := filepath.Rel(inputDir, path)
		if relErr != nil {
			return relErr
		}
		relSlash := filepath.ToSlash(rel)
		if relSlash == allowedManifest {
			return nil
		}
		if _, listed := expectedRaw[relSlash]; !listed {
			return fmt.Errorf("unlisted file in input directory %q (refusing uninventoried artifact)", rel)
		}
		return nil
	})
	if walkErr != nil {
		return nil, walkErr
	}
	return inspections, nil
}

func validateTargetSpecAgainstInspection(spec TargetSpec, insp ArtifactInspection) error {
	if err := ValidateTargetID(spec.ID); err != nil {
		return err
	}
	if err := validateArchiveMember(spec); err != nil {
		return err
	}
	if insp.Format != spec.RawFormat {
		return fmt.Errorf("target %s format %s != declared %s", spec.ID, insp.Format, spec.RawFormat)
	}
	if insp.OSHint == "" || insp.OSHint != spec.TargetOS {
		return fmt.Errorf("target %s detected OS %q != declared target_os %q", spec.ID, insp.OSHint, spec.TargetOS)
	}
	if err := ValidateFormatSignerCompatibility(spec.TargetOS, insp.Format, spec.Signer, spec.Staple); err != nil {
		return fmt.Errorf("target %s: %w", spec.ID, err)
	}
	return validateTargetArch(spec, insp)
}

func validateTargetArch(spec TargetSpec, insp ArtifactInspection) error {
	wantArch := strings.TrimSpace(spec.TargetArch)
	if wantArch == "" {
		return fmt.Errorf("target %s missing target_arch", spec.ID)
	}
	switch insp.Format {
	case FormatMachO, FormatPEExecutable, FormatPEDLL, FormatELF:
		if insp.ArchHint == "" {
			return fmt.Errorf("target %s (%s) architecture could not be determined from bytes", spec.ID, insp.Format)
		}
		if insp.ArchHint != wantArch {
			return fmt.Errorf("target %s architecture %q != declared target_arch %q", spec.ID, insp.ArchHint, wantArch)
		}
	default:
		if insp.ArchHint != "" && insp.ArchHint != wantArch {
			return fmt.Errorf("target %s architecture %q != declared target_arch %q", spec.ID, insp.ArchHint, wantArch)
		}
	}
	return nil
}

// PrepareSigningRequest validates untrusted caller context and typed inventory,
// stamps per-target PreSignSHA256 + ExtractedInventoryDigest, and emits an
// untrusted secret-free SigningRequest.
func PrepareSigningRequest(ctx SigningContext, manifestRelPath string, mode PolicyMode, inputDir string, targets []TargetSpec) (*SigningRequest, []ArtifactInspection, error) {
	if err := ValidatePublicContext(ctx, mode); err != nil {
		return nil, nil, err
	}
	digests := make([]string, len(targets))
	inspections, err := validateTargetInventory(inputDir, manifestRelPath, targets, mode, digests)
	if err != nil {
		return nil, nil, err
	}
	stamped := make([]TargetSpec, len(targets))
	copy(stamped, targets)
	for i := range stamped {
		stamped[i].PreSignSHA256 = digests[i]
	}
	invDigest, err := ComputeExtractedInventoryDigest(stamped)
	if err != nil {
		return nil, nil, err
	}
	return &SigningRequest{
		Repository:               ctx.Repository,
		RepositoryID:             ctx.RepositoryID,
		WorkflowRef:              ctx.WorkflowRef,
		RunID:                    ctx.RunID,
		RunAttempt:               ctx.RunAttempt,
		SourceRef:                ctx.SourceRef,
		SourceSHA:                ctx.SourceSHA,
		InputArtifactID:          ctx.InputArtifactID,
		InputArchiveDigest:       ctx.InputArchiveDigest,
		ExtractedInventoryDigest: invDigest,
		TargetManifestRelPath:    filepath.ToSlash(filepath.Clean(manifestRelPath)),
		PolicyMode:               mode,
		Targets:                  stamped,
	}, inspections, nil
}

// CheckDisjointPlatformDirs enforces that per-platform job output directories
// share zero overlapping asset paths or symlinks and returns disk-verified relative paths.
func CheckDisjointPlatformDirs(platformDirs map[string]string) (map[string]string, error) {
	inventory, err := inspectPlatformDirs(platformDirs)
	if err != nil {
		return nil, err
	}
	defer inventory.close()
	paths := make(map[string]string, len(inventory.assets))
	for name, asset := range inventory.assets {
		paths[name] = asset.path
	}
	return paths, nil
}

type scannedAsset struct {
	path, owner string
	root        *os.Root
	info        os.FileInfo
}
type platformInventory struct {
	assets    map[string]scannedAsset
	roots     []*os.Root
	rootPaths []string
}

func (i *platformInventory) close() {
	for _, root := range i.roots {
		_ = root.Close()
	}
}

func (i *platformInventory) checkRoots() error {
	for j, root := range i.roots {
		initial, err := root.Stat(".")
		if err != nil {
			return err
		}
		named, err := os.Lstat(i.rootPaths[j])
		if err != nil {
			return err
		}
		if !named.IsDir() || !os.SameFile(initial, named) {
			return fmt.Errorf("platform root identity changed")
		}
	}
	return nil
}

// Retain the physical roots and identity observed during the complete inventory
// for final descriptor reads. Never reopen an asset by a free-standing path.
func inspectPlatformDirs(platformDirs map[string]string) (*platformInventory, error) {
	inventory := &platformInventory{assets: make(map[string]scannedAsset)}
	ok := false
	defer func() {
		if !ok {
			inventory.close()
		}
	}()
	keys := make([]string, 0, len(platformDirs))
	for k := range platformDirs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, plat := range keys {
		dir := platformDirs[plat]
		if dir == "" {
			continue
		}
		root, err := openPhysicalRoot(dir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		inventory.roots = append(inventory.roots, root)
		inventory.rootPaths = append(inventory.rootPaths, dir)
		err = fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if rel == "." {
				return nil
			}
			if _, err := validateLocalRelPath(rel); err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			info, err := root.Lstat(filepath.FromSlash(rel))
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > maxArchiveTotal {
				return fmt.Errorf("refusing nonregular or oversized output entry %s", rel)
			}
			if prev, exists := inventory.assets[rel]; exists {
				return fmt.Errorf("mixed-platform collision: %q emitted by both %s and %s", rel, prev.owner, plat)
			}
			inventory.assets[rel] = scannedAsset{path: filepath.Join(dir, filepath.FromSlash(rel)), owner: plat, root: root, info: info}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	ok = true
	return inventory, nil
}

// PackageAndVerifyPlatform enforces identical strict target ID, OS/arch/format/signer,
// and PreSignSHA256 validation in BOTH disabled and required modes (disabled bypasses
// signing/notary/verifier execution only), copying via os.OpenRoot into an owned
// temporary workspace rather than constructing paths from spec.ID inside outDir.
func PackageAndVerifyPlatform(
	policy ApprovedRepoPolicy,
	mode PolicyMode,
	creds CredentialSet,
	targetOS string,
	targets []TargetSpec,
	inputDir string,
	outDir string,
	signer BinarySigner,
	notarizer Notarizer,
	verifier NativeVerifier,
) ([]SignedAssetRecord, error) {
	platTargets := make([]TargetSpec, 0)
	for i := range targets {
		if err := ValidateTargetID(targets[i].ID); err != nil {
			return nil, err
		}
		if targets[i].TargetOS == targetOS {
			if err := validateArchiveMember(targets[i]); err != nil {
				return nil, err
			}
			platTargets = append(platTargets, targets[i])
		}
	}
	if len(platTargets) == 0 {
		return nil, nil
	}
	needsNativeSigner := false
	for i := range platTargets {
		if platTargets[i].Signer != SignerNone && platTargets[i].Signer != "" {
			needsNativeSigner = true
			break
		}
	}
	if mode == ModeRequired && needsNativeSigner {
		if err := creds.ValidateFor(policy, platTargets, mode); err != nil {
			return nil, err
		}
		if signer == nil || verifier == nil {
			return nil, errors.New("required signing requires non-nil signer and verifier")
		}
		if targetOS == "darwin" && notarizer == nil {
			return nil, errors.New("macOS signing requires non-nil notarizer")
		}
	}
	inRoot, err := os.OpenRoot(inputDir)
	if err != nil {
		return nil, fmt.Errorf("open input dir %q: %w", inputDir, err)
	}
	defer inRoot.Close()

	outRoot, cleanup, err := freshOutputRoot(outDir)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() { cleanup(keep) }()

	records := make([]SignedAssetRecord, 0, len(platTargets))
	for i := range platTargets {
		rec, err := processPlatformTarget(policy, mode, creds, platTargets[i], inputDir, inRoot, outRoot, signer, notarizer, verifier)
		if err != nil {
			return nil, err
		}
		records = append(records, rec)
	}
	keep = true
	return records, nil
}

func processPlatformTarget(
	policy ApprovedRepoPolicy,
	mode PolicyMode,
	creds CredentialSet,
	spec TargetSpec,
	inputDir string,
	inRoot *os.Root,
	outRoot *os.Root,
	signer BinarySigner,
	notarizer Notarizer,
	verifier NativeVerifier,
) (SignedAssetRecord, error) {
	if err := ValidateTargetID(spec.ID); err != nil {
		return SignedAssetRecord{}, err
	}
	rawRel, err := validateLocalRelPath(spec.RawRelPath)
	if err != nil {
		return SignedAssetRecord{}, fmt.Errorf("target %s: %w", spec.ID, err)
	}
	assetRel, err := validateLocalRelPath(spec.AssetRelPath)
	if err != nil {
		return SignedAssetRecord{}, fmt.Errorf("target %s: %w", spec.ID, err)
	}
	if !sha256HexRe.MatchString(spec.PreSignSHA256) {
		return SignedAssetRecord{}, fmt.Errorf("target %s missing valid PreSignSHA256", spec.ID)
	}

	rawInfo, statErr := inRoot.Lstat(filepath.FromSlash(rawRel))
	if statErr != nil {
		return SignedAssetRecord{}, fmt.Errorf("target %s: %w", spec.ID, statErr)
	}
	if rawInfo.Mode()&os.ModeSymlink != 0 || !rawInfo.Mode().IsRegular() {
		return SignedAssetRecord{}, fmt.Errorf("target %s input %q must be a regular non-symlink file", spec.ID, rawRel)
	}
	srcBytes, readErr := readRegularRoot(inRoot, rawRel, maxArchiveEntry)
	if readErr != nil {
		return SignedAssetRecord{}, fmt.Errorf("target %s read input: %w", spec.ID, readErr)
	}
	srcSum := sha256.Sum256(srcBytes)
	if actualPreSHA := hex.EncodeToString(srcSum[:]); actualPreSHA != spec.PreSignSHA256 {
		return SignedAssetRecord{}, fmt.Errorf("target %s pre-sign digest mismatch: got %q want %q", spec.ID, actualPreSHA, spec.PreSignSHA256)
	}

	insp, inspErr := InspectArtifactBytes(filepath.Join(inputDir, filepath.FromSlash(rawRel)), srcBytes)
	if inspErr != nil {
		return SignedAssetRecord{}, fmt.Errorf("target %s: %w", spec.ID, inspErr)
	}
	if err := validateTargetSpecAgainstInspection(spec, insp); err != nil {
		return SignedAssetRecord{}, err
	}

	// Isolate working copy inside an owned MkdirTemp; never derive temp paths from spec.ID inside outDir.
	workDir, mkErr := os.MkdirTemp("", "release-sign-work-*")
	if mkErr != nil {
		return SignedAssetRecord{}, mkErr
	}
	defer os.RemoveAll(workDir) //nolint:errcheck

	workBin := filepath.Join(workDir, filepath.Base(rawRel))
	if writeErr := os.WriteFile(workBin, srcBytes, 0o600); writeErr != nil {
		return SignedAssetRecord{}, writeErr
	}
	copiedSHA, copySHAErr := sha256FileHex(workBin)
	if copySHAErr != nil || copiedSHA != spec.PreSignSHA256 {
		return SignedAssetRecord{}, fmt.Errorf("target %s copied bytes verification failed", spec.ID)
	}

	nativeSign := mode == ModeRequired && spec.Signer != SignerNone && spec.Signer != ""
	if nativeSign {
		workSpec := spec
		workSpec.RawRelPath = workBin
		workInsp := insp
		workInsp.Path = workBin
		if err := signer.Sign(workSpec, workInsp, creds); err != nil {
			return SignedAssetRecord{}, fmt.Errorf("sign raw %s: %w", spec.ID, err)
		}
	}
	rawSHA, err := sha256FileHex(workBin)
	if err != nil {
		return SignedAssetRecord{}, err
	}

	var rawProbe *VerificationProbe
	if nativeSign {
		postInsp, postErr := InspectArtifactFile(workBin)
		if postErr != nil {
			return SignedAssetRecord{}, postErr
		}
		p, verErr := verifier.Verify(spec, postInsp)
		if verErr != nil {
			return SignedAssetRecord{}, fmt.Errorf("verify raw %s: %w", spec.ID, verErr)
		}
		if valErr := validateProbe(policy, spec, rawSHA, postInsp.Format, p, NotarizationNotRequired); valErr != nil {
			return SignedAssetRecord{}, valErr
		}
		rawProbe = &p
	}

	// Construct and verify the final asset in the owned workspace before
	// publishing the exact verified bytes with exclusive rooted creation.
	finalDir := filepath.Join(workDir, "final")
	if err := os.Mkdir(finalDir, 0700); err != nil {
		return SignedAssetRecord{}, err
	}
	finalPath := filepath.Join(finalDir, filepath.Base(assetRel))
	switch spec.ContainerFormat {
	case "":
		if err := copyRegularFile(workBin, finalPath, 0o755); err != nil {
			return SignedAssetRecord{}, err
		}
	case FormatTarGz:
		member, err := archiveMember(spec)
		if err != nil {
			return SignedAssetRecord{}, err
		}
		if err := writeTarGzAsset(finalPath, workBin, member); err != nil {
			return SignedAssetRecord{}, err
		}
	case FormatZip:
		member, err := archiveMember(spec)
		if err != nil {
			return SignedAssetRecord{}, err
		}
		if err := writeZipAsset(finalPath, workBin, member); err != nil {
			return SignedAssetRecord{}, err
		}
	case FormatPkg, FormatDMG, FormatMSI, FormatMSIX:
		if err := copyRegularFile(workBin, finalPath, 0o600); err != nil {
			return SignedAssetRecord{}, err
		}
	default:
		return SignedAssetRecord{}, fmt.Errorf("unsupported container format %q", spec.ContainerFormat)
	}

	finalProbe := rawProbe
	if nativeSign && spec.TargetOS == "darwin" {
		submitPath := finalPath
		if spec.ContainerFormat == "" || spec.ContainerFormat == FormatTarGz {
			tmpZip := filepath.Join(workDir, "notary-submit.zip")
			if zipErr := writeZipAsset(tmpZip, workBin, filepath.Base(rawRel)); zipErr != nil {
				return SignedAssetRecord{}, zipErr
			}
			submitPath = tmpZip
		}
		status, ticket, notErr := notarizer.NotarizeAndStaple(spec, submitPath, creds)
		if notErr != nil {
			return SignedAssetRecord{}, fmt.Errorf("notarize %s: %w", spec.ID, notErr)
		}
		wantNotary := NotarizationAppleNotary
		if spec.ContainerFormat == FormatPkg || spec.ContainerFormat == FormatDMG {
			wantNotary = NotarizationAppleStapled
		}
		if status != wantNotary || strings.TrimSpace(ticket) == "" {
			return SignedAssetRecord{}, fmt.Errorf("%s: invalid notarization status %q (want %q with ticket)", spec.ID, status, wantNotary)
		}
		if finalProbe != nil {
			finalProbe.Notarization = status
			finalProbe.NotarizationTicket = ticket
		}
		if spec.ContainerFormat == FormatPkg || spec.ContainerFormat == FormatDMG {
			pkgInsp, pkgInspErr := InspectArtifactFile(finalPath)
			if pkgInspErr != nil {
				return SignedAssetRecord{}, pkgInspErr
			}
			pkgSHA, pkgSHAErr := sha256FileHex(finalPath)
			if pkgSHAErr != nil {
				return SignedAssetRecord{}, pkgSHAErr
			}
			pkgSpec := spec
			pkgSpec.RawRelPath = finalPath
			pkgProbe, verErr := verifier.Verify(pkgSpec, pkgInsp)
			if verErr != nil {
				return SignedAssetRecord{}, fmt.Errorf("verify stapled container %s: %w", spec.ID, verErr)
			}
			if valErr := validateProbe(policy, spec, pkgSHA, pkgInsp.Format, pkgProbe, NotarizationAppleStapled); valErr != nil {
				return SignedAssetRecord{}, valErr
			}
			finalProbe = &pkgProbe
		}
	}

	if spec.ContainerFormat == FormatTarGz || spec.ContainerFormat == FormatZip {
		var memberVerifier NativeVerifier
		if nativeSign {
			memberVerifier = verifier
		}
		if err := verifyPackagedArchiveMember(policy, spec, finalPath, rawSHA, memberVerifier); err != nil {
			return SignedAssetRecord{}, err
		}
	}

	finalSHA, err := sha256FileHex(finalPath)
	if err != nil {
		return SignedAssetRecord{}, err
	}
	if err := publishAsset(outRoot, assetRel, finalPath, finalSHA); err != nil {
		return SignedAssetRecord{}, err
	}
	return SignedAssetRecord{
		ID:           spec.ID,
		TargetOS:     spec.TargetOS,
		TargetArch:   spec.TargetArch,
		AssetRelPath: assetRel,
		RawSHA256:    rawSHA,
		FinalSHA256:  finalSHA,
		Probe:        finalProbe,
	}, nil
}

func validateProbe(policy ApprovedRepoPolicy, spec TargetSpec, expectedSHA string, format ArtifactFormat, p VerificationProbe, minNotary NotarizationStatus) error {
	if !sha256HexRe.MatchString(p.ObservedSHA256) || p.ObservedSHA256 != expectedSHA {
		return fmt.Errorf("%s: verifier observed digest %q != actual %q", spec.ID, p.ObservedSHA256, expectedSHA)
	}
	if p.SignerType != spec.Signer {
		return fmt.Errorf("%s: probe signer %s != required %s", spec.ID, p.SignerType, spec.Signer)
	}
	if strings.TrimSpace(p.Publisher) == "" {
		return fmt.Errorf("%s: empty publisher identity in verification probe", spec.ID)
	}
	switch spec.Signer {
	case SignerAppleDeveloperID:
		if p.TeamOrAccount != policy.AppleTeamID {
			return fmt.Errorf("%s: wrong Apple Team ID %q (expected %q)", spec.ID, p.TeamOrAccount, policy.AppleTeamID)
		}
		if strings.TrimSpace(p.TimestampAuthority) == "" {
			return fmt.Errorf("%s: macOS signature missing verified secure timestamp", spec.ID)
		}
		if format == FormatMachO && !p.HardenedRuntime {
			return fmt.Errorf("%s: macOS Mach-O missing hardened runtime", spec.ID)
		}
		if minNotary == NotarizationAppleStapled && p.Notarization != NotarizationAppleStapled {
			return fmt.Errorf("%s: missing notarized+stapled ticket (got %q)", spec.ID, p.Notarization)
		}
	case SignerAuthenticode:
		if p.TeamOrAccount != policy.AzureSigningAccount {
			return fmt.Errorf("%s: wrong Azure signing account %q (expected %q)", spec.ID, p.TeamOrAccount, policy.AzureSigningAccount)
		}
		if strings.TrimSpace(p.TimestampAuthority) == "" {
			return fmt.Errorf("%s: Windows signature missing RFC 3161 timestamp", spec.ID)
		}
	}
	return nil
}

func verifyPackagedArchiveMember(policy ApprovedRepoPolicy, spec TargetSpec, archivePath, expectedRawSHA string, verifier NativeVerifier) error {
	r, closeInput, err := openPathRegular(archivePath, maxArchiveTotal)
	if err != nil {
		return err
	}
	defer closeInput()
	return verifyPackagedArchiveMemberOpen(policy, spec, r, expectedRawSHA, verifier)
}
func verifyPackagedArchiveMemberOpen(policy ApprovedRepoPolicy, spec TargetSpec, r regularInput, expectedRawSHA string, verifier NativeVerifier) error {

	tmpDir, err := os.MkdirTemp("", "signing-reextract-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir) //nolint:errcheck

	wantMember, err := archiveMember(spec)
	if err != nil {
		return err
	}
	extracted, err := extractArchiveExecutableOpen(r, spec.ContainerFormat, wantMember, tmpDir)
	if err != nil {
		return fmt.Errorf("re-extract %s: %w", spec.AssetRelPath, err)
	}
	gotSHA, err := sha256FileHex(extracted)
	if err != nil {
		return err
	}
	if gotSHA != expectedRawSHA {
		return fmt.Errorf("%s: extracted binary SHA %q != signed raw SHA %q (mixed overlay or unsigned repackage)", spec.AssetRelPath, gotSHA, expectedRawSHA)
	}
	if verifier == nil {
		return nil
	}
	insp, err := InspectArtifactFile(extracted)
	if err != nil {
		return err
	}
	probe, err := verifier.Verify(spec, insp)
	if err != nil {
		return fmt.Errorf("%s: verify extracted executable: %w", spec.AssetRelPath, err)
	}
	return validateProbe(policy, spec, gotSHA, insp.Format, probe, NotarizationNotRequired)
}

// FinalizeReleaseChecksums enforces strict 1-to-1 file matching against req.Targets,
// validates matching record ID/OS/Arch and non-empty digests, rejects extras and
// collisions, and hashes actual final files on disk.
func FinalizeReleaseChecksums(req SigningRequest, platformDirs map[string]string, records []SignedAssetRecord) (*ReleaseReceipt, error) {
	inventory, err := inspectPlatformDirs(platformDirs)
	if err != nil {
		return nil, err
	}
	defer inventory.close()
	expectedTargets := make(map[string]*TargetSpec, len(req.Targets))
	for i := range req.Targets {
		t := &req.Targets[i]
		if err := ValidateTargetID(t.ID); err != nil {
			return nil, err
		}
		if !sha256HexRe.MatchString(t.PreSignSHA256) {
			return nil, fmt.Errorf("target %s missing valid PreSignSHA256", t.ID)
		}
		want, pErr := validateLocalRelPath(t.AssetRelPath)
		if pErr != nil {
			return nil, fmt.Errorf("target %s: %w", t.ID, pErr)
		}
		if _, dup := expectedTargets[want]; dup {
			return nil, fmt.Errorf("duplicate target asset_rel_path %q", want)
		}
		expectedTargets[want] = t
	}
	for diskRel := range inventory.assets {
		if _, expected := expectedTargets[diskRel]; !expected {
			return nil, fmt.Errorf("unlisted extra file in output directory: %q", diskRel)
		}
	}

	byRel := make(map[string]SignedAssetRecord, len(records))
	for _, r := range records {
		if err := ValidateTargetID(r.ID); err != nil {
			return nil, fmt.Errorf("record invalid id: %w", err)
		}
		if !sha256HexRe.MatchString(r.RawSHA256) || !sha256HexRe.MatchString(r.FinalSHA256) {
			return nil, fmt.Errorf("record %s missing valid RawSHA256 or FinalSHA256", r.ID)
		}
		if _, dup := byRel[r.AssetRelPath]; dup {
			return nil, fmt.Errorf("duplicate asset path in checksum set: %q", r.AssetRelPath)
		}
		byRel[r.AssetRelPath] = r
	}
	if len(byRel) != len(expectedTargets) {
		return nil, fmt.Errorf("record count %d != expected targets count %d", len(byRel), len(expectedTargets))
	}
	for want, spec := range expectedTargets {
		rec, ok := byRel[want]
		if !ok {
			return nil, fmt.Errorf("missing expected release asset %q", want)
		}
		if rec.ID != spec.ID || rec.TargetOS != spec.TargetOS || rec.TargetArch != spec.TargetArch {
			return nil, fmt.Errorf("record identity/platform mismatch for %q: got (%s,%s,%s) want (%s,%s,%s)", want, rec.ID, rec.TargetOS, rec.TargetArch, spec.ID, spec.TargetOS, spec.TargetArch)
		}
		if (req.PolicyMode == ModeDisabled || spec.Signer == SignerNone) && rec.RawSHA256 != spec.PreSignSHA256 {
			return nil, fmt.Errorf("unsigned record %s RawSHA256 %q != PreSignSHA256 %q", rec.ID, rec.RawSHA256, spec.PreSignSHA256)
		}
		asset, onDisk := inventory.assets[want]
		if !onDisk {
			return nil, fmt.Errorf("missing expected release file on disk for %q", want)
		}
		if asset.owner != spec.TargetOS {
			return nil, fmt.Errorf("release asset %q found in platform %q, expected %q", want, asset.owner, spec.TargetOS)
		}
		if err := verifyFinalAsset(req.PolicyMode, *spec, rec, asset); err != nil {
			return nil, err
		}
	}

	if err := inventory.checkRoots(); err != nil {
		return nil, err
	}

	keys := make([]string, 0, len(byRel))
	for k := range byRel {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	var b strings.Builder
	ordered := make([]SignedAssetRecord, 0, len(keys))
	for _, k := range keys {
		rec := byRel[k]
		fmt.Fprintf(&b, "%s  %s\n", rec.FinalSHA256, k)
		ordered = append(ordered, rec)
	}
	return &ReleaseReceipt{
		Repository:   req.Repository,
		SourceRef:    req.SourceRef,
		SourceSHA:    req.SourceSHA,
		PolicyMode:   req.PolicyMode,
		Assets:       ordered,
		ChecksumsTxt: b.String(),
	}, nil
}

// Bind the final digest and any embedded member check to one retained inode.
// Rehash after extraction to reject drift; the caller owns a quiescent root.
func verifyFinalAsset(mode PolicyMode, spec TargetSpec, rec SignedAssetRecord, asset scannedAsset) error {
	r, err := openRegularInput(asset.root, spec.AssetRelPath, maxArchiveTotal, asset.info)
	if err != nil {
		return err
	}
	defer r.file.Close()
	actualSHA, err := r.hash()
	if err != nil {
		return err
	}
	if actualSHA != rec.FinalSHA256 {
		return fmt.Errorf("on-disk digest mismatch for %q: disk=%s record=%s", spec.AssetRelPath, actualSHA, rec.FinalSHA256)
	}
	if spec.ContainerFormat == FormatZip || spec.ContainerFormat == FormatTarGz {
		if err := verifyPackagedArchiveMemberOpen(ApprovedRepoPolicy{}, spec, r, rec.RawSHA256, nil); err != nil {
			return err
		}
		after, err := r.hash()
		if err != nil {
			return err
		}
		if after != actualSHA {
			return fmt.Errorf("final archive changed during verification")
		}
	} else if (mode == ModeDisabled || spec.Signer == SignerNone) && actualSHA != rec.RawSHA256 {
		return fmt.Errorf("unsigned release asset %q differs from verified raw digest", spec.AssetRelPath)
	}
	return r.check()
}

const (
	maxArchiveEntry   = 512 << 20
	maxArchiveTotal   = 2 << 30
	maxArchiveEntries = 4096
)

type zipExtractionEntry struct {
	file *zip.File
	name string
	dir  bool
	size int64
}

// validateZipInventory rejects duplicate or colliding paths before creating
// any output. Explicit directories and implicit parent directories may agree,
// but case aliases, repeated entries and file/directory conflicts cannot.
func validateZipInventory(zr *zip.Reader) ([]zipExtractionEntry, error) {
	if len(zr.File) == 0 || len(zr.File) > maxArchiveEntries {
		return nil, fmt.Errorf("artifact zip entry count outside allowed bounds")
	}
	type entryKind struct {
		name          string
		dir, explicit bool
	}
	seen := make(map[string]entryKind)
	var entries []zipExtractionEntry
	var total uint64
	register := func(name string, dir, explicit bool) error {
		key := strings.ToLower(name)
		if old, ok := seen[key]; ok {
			if old.name != name || old.dir != dir || (old.explicit && explicit) {
				return fmt.Errorf("duplicate or colliding zip entry %q", name)
			}
			explicit = old.explicit || explicit
		}
		seen[key] = entryKind{name, dir, explicit}
		return nil
	}
	for _, m := range zr.File {
		dir := m.FileInfo().IsDir()
		name := m.Name
		if dir {
			name = strings.TrimSuffix(name, "/")
		}
		name, err := archivePath(name)
		if err != nil {
			return nil, err
		}
		if m.UncompressedSize64 > maxArchiveEntry {
			return nil, fmt.Errorf("zip entry size exceeds allowed bounds")
		}
		if dir {
			if m.UncompressedSize64 != 0 {
				return nil, fmt.Errorf("zip directory has data")
			}
		} else if !m.Mode().IsRegular() || m.UncompressedSize64 > maxArchiveTotal-total {
			return nil, fmt.Errorf("zip entry type or size exceeds allowed bounds")
		}
		total += m.UncompressedSize64
		for parent := path.Dir(name); parent != "."; parent = path.Dir(parent) {
			if err := register(parent, true, false); err != nil {
				return nil, err
			}
		}
		if err := register(name, dir, true); err != nil {
			return nil, err
		}
		entries = append(entries, zipExtractionEntry{file: m, name: name, dir: dir, size: int64(m.UncompressedSize64)})
	}
	return entries, nil
}

// ExtractVerifiedArtifactZip binds hashing and zip.NewReader to the same
// opened regular archive, extracts only a bounded complete unique inventory
// into a new owned output directory, and rejects partial reads/truncation.
func ExtractVerifiedArtifactZip(zipPath, destDir string) (string, error) {
	r, closeInput, err := openPathRegular(zipPath, maxArchiveTotal)
	if err != nil {
		return "", err
	}
	defer closeInput()
	f, opened := r.file, r.info

	digest, err := r.hash()
	if err != nil {
		return "", err
	}
	zr, err := zip.NewReader(f, opened.Size())
	if err != nil {
		return "", err
	}
	entries, err := validateZipInventory(zr)
	if err != nil {
		return "", err
	}
	root, cleanup, err := freshOutputRoot(destDir)
	if err != nil {
		return "", err
	}
	keep := false
	defer func() { cleanup(keep) }()
	for _, entry := range entries {
		if entry.dir {
			if err := root.MkdirAll(filepath.FromSlash(entry.name), 0700); err != nil {
				return "", err
			}
			continue
		}
		if err := root.MkdirAll(filepath.FromSlash(path.Dir(entry.name)), 0700); err != nil {
			return "", err
		}
		rc, err := entry.file.Open()
		if err != nil {
			return "", err
		}
		err = writeRootBoundedFile(root, entry.name, rc, entry.size, 0600)
		closeErr := rc.Close()
		if err != nil {
			return "", err
		}
		if closeErr != nil {
			return "", closeErr
		}
	}
	after, err := r.hash()
	if err != nil {
		return "", err
	}
	if err := r.check(); err != nil {
		return "", err
	}
	if digest != after {
		return "", fmt.Errorf("archive changed during extraction")
	}
	keep = true
	return digest, nil
}

func extractArchiveExecutableOpen(r regularInput, format ArtifactFormat, wantMember, destDir string) (string, error) {

	wantMember, err := archivePath(wantMember)
	if err != nil {
		return "", err
	}
	root, err := os.OpenRoot(destDir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	outName := path.Base(wantMember)
	out := filepath.Join(destDir, outName)
	switch format {
	case FormatTarGz:
		if _, err := r.file.Seek(0, io.SeekStart); err != nil {
			return "", err
		}
		gz, err := gzip.NewReader(r.file)
		if err != nil {
			return "", err
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		h, err := tr.Next()
		if err != nil {
			return "", err
		}
		if h.Name != wantMember || h.Typeflag != tar.TypeReg || h.Size < 0 || h.Size > maxArchiveEntry {
			return "", fmt.Errorf("tar does not contain the exact expected regular member %q", wantMember)
		}
		if err := writeRootBoundedFile(root, outName, tr, h.Size, 0600); err != nil {
			return "", err
		}
		if _, err = tr.Next(); !errors.Is(err, io.EOF) {
			return "", fmt.Errorf("tar contains an additional or invalid member")
		}
		var trailing [1]byte
		if n, err := gz.Read(trailing[:]); n != 0 || !errors.Is(err, io.EOF) {
			return "", fmt.Errorf("tar contains unexpected trailing data")
		}
		return out, nil
	case FormatZip:
		zr, err := zip.NewReader(r.file, r.info.Size())
		if err != nil {
			return "", err
		}
		entries, err := validateZipInventory(zr)
		if err != nil {
			return "", err
		}
		if len(entries) != 1 || entries[0].dir || entries[0].name != wantMember {
			return "", fmt.Errorf("zip does not contain the exact expected regular member %q", wantMember)
		}
		m := entries[0].file
		rc, err := m.Open()
		if err != nil {
			return "", err
		}
		err = writeRootBoundedFile(root, outName, rc, entries[0].size, 0600)
		closeErr := rc.Close()
		if err != nil {
			return "", err
		}
		if closeErr != nil {
			return "", closeErr
		}
		return out, nil
	default:
		return "", fmt.Errorf("cannot extract %s", format)
	}
}

func writeRootBoundedFile(root *os.Root, name string, r io.Reader, size int64, mode os.FileMode) error {
	if size > maxArchiveEntry {
		return fmt.Errorf("file size outside extraction bounds")
	}
	return writeRootExactFile(root, name, r, size, mode)
}

func writeRootExactFile(root *os.Root, name string, r io.Reader, size int64, mode os.FileMode) error {
	if size < 0 || size > maxArchiveTotal {
		return fmt.Errorf("file size outside extraction bounds")
	}
	f, err := root.OpenFile(filepath.FromSlash(name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(r, size+1))
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if n != size {
		return fmt.Errorf("file size mismatch: got %d want %d", n, size)
	}
	return nil
}

func publishAsset(root *os.Root, name, src, wantSHA string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("asset is not regular")
	}
	if err := root.MkdirAll(filepath.Dir(filepath.FromSlash(name)), 0700); err != nil {
		return err
	}
	// Asset publication uses the existing format mode, unlike extraction.
	if err := writeRootExactFile(root, name, f, info.Size(), info.Mode().Perm()); err != nil {
		return err
	}
	published, err := openRegularInput(root, name, maxArchiveTotal, nil)
	if err != nil {
		return err
	}
	defer published.file.Close()
	got, err := published.hash()
	if err != nil {
		return err
	}
	if got != wantSHA {
		return fmt.Errorf("published asset digest mismatch")
	}
	return nil
}

func writeTarGzAsset(outPath, rawPath, memberName string) error {
	if _, err := archivePath(memberName); err != nil {
		return err
	}
	data, err := os.ReadFile(rawPath)
	if err != nil {
		return err
	}
	f, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{Name: memberName, Mode: 0o755, Size: int64(len(data))}); err != nil {
		return err
	}
	if _, err := tw.Write(data); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gw.Close()
}

func writeZipAsset(outPath, rawPath, memberName string) error {
	if _, err := archivePath(memberName); err != nil {
		return err
	}
	data, err := os.ReadFile(rawPath)
	if err != nil {
		return err
	}
	f, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	w, err := zw.Create(memberName)
	if err != nil {
		return err
	}
	if _, err := w.Write(data); err != nil {
		return err
	}
	return zw.Close()
}

func copyRegularFile(src, dst string, mode os.FileMode) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, mode)
}

func sha256FileHex(path string) (string, error) {
	r, closeInput, err := openPathRegular(path, maxArchiveTotal)
	if err != nil {
		return "", fmt.Errorf("hash %s: %w", path, err)
	}
	defer closeInput()
	return r.hash()
}
