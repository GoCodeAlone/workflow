// Package plugincustody verifies an already selected plugin archive without
// extraction or execution. It does not select the release role, authenticate
// a remote download, or authorize a registry mutation.
package plugincustody

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"path"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// TemplateStampMode is selected by the registered release owner. The zero
// value preserves the original directory-only stamp contract.
type TemplateStampMode uint8

const (
	TemplateStampDirectoryOnly TemplateStampMode = iota
	TemplateStampGoReleaserVersioned
	// Explicit declared directory stamp; unlike the legacy zero value, the
	// exact publisher platform, basename, and member policy is mandatory.
	TemplateStampGoReleaserDirectory
)

// TemplateArchive binds bytes to previously resolved exact source and asset
// identities. Callers must independently establish the full-plugin role,
// immutable tag/release/source and checksum/API metadata. A manifest can also
// occur in a standalone archive, so a successful Proof is not role authority.
type TemplateArchive struct {
	PluginName      string
	Repository      string // exact GitHub owner/repository
	Version         string // exact stable M.m.p, not a tag or alias
	Stamp           TemplateStampMode
	VersionedPolicy *VersionedTemplatePolicy
	Platform        TemplatePlatform
	MemberPolicy    *TemplateMemberPolicy
	SourceManifest  []byte
	ArchiveBytes    int64
	ArchiveSHA256   string // canonical sha256:<lowercase hex>
}

// Proof identifies the inspected bytes, not a registry authorization receipt.
type Proof struct {
	ArchiveBytes   int64
	ArchiveSHA256  string
	SourceSHA256   string
	ManifestSHA256 string
}

type archiveLimits struct {
	compressed, expanded, entry, metadata int64
	members                               int
}

// The first inert verifier is limited to a single gzip member containing
// USTAR regular files/directories, no archive extraction or extensions.
// Compatibility with real release archives must be separately qualified.
func VerifyTemplateArchive(ctx context.Context, target TemplateArchive, body io.Reader) (Proof, error) {
	return verifyTemplateArchive(ctx, target, body, archiveLimits{
		compressed: 64 << 20, expanded: 256 << 20, entry: 128 << 20,
		metadata: 1 << 20, members: 512,
	})
}

// Bound externally supplied identity text before regex evaluation or
// repeating the target version into every template download URL.
const (
	maxTemplateVersionBytes    = 64
	maxTemplateRepositoryBytes = 256
	maxTemplatePluginNameBytes = 256
)

var stableVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
var repoPart = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
var safeMember = regexp.MustCompile(`^[A-Za-z0-9_.\-/]+$`)

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func canonicalDigest(s string) bool {
	if !strings.HasPrefix(s, "sha256:") || len(s) != 71 {
		return false
	}
	raw, err := hex.DecodeString(s[7:])
	return err == nil && hex.EncodeToString(raw) == s[7:]
}

func validRepo(repo string) bool {
	parts := strings.Split(repo, "/")
	if len(parts) != 2 {
		return false
	}
	for _, part := range parts {
		if !repoPart.MatchString(part) || part == "." || part == ".." {
			return false
		}
	}
	return true
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

func verifyTemplateArchive(ctx context.Context, target TemplateArchive, body io.Reader, l archiveLimits) (Proof, error) {
	if err := ctx.Err(); err != nil {
		return Proof{}, err
	}
	if body == nil || target.ArchiveBytes <= 0 || target.ArchiveBytes > l.compressed || !canonicalDigest(target.ArchiveSHA256) ||
		target.PluginName == "" || len(target.PluginName) > maxTemplatePluginNameBytes ||
		len(target.Repository) > maxTemplateRepositoryBytes || len(target.Version) > maxTemplateVersionBytes ||
		!validRepo(target.Repository) || !stableVersion.MatchString(target.Version) ||
		target.Version == "0.0.0" || int64(len(target.SourceManifest)) > l.metadata {
		return Proof{}, errors.New("invalid template archive target")
	}
	// Copy source before projection so the evidence digest identifies the
	// actual parsed bytes. Callers own and may not mutate input concurrently.
	source := bytes.Clone(target.SourceManifest)
	expected, err := projectSource(source, target)
	if err != nil {
		return Proof{}, err
	}
	var members map[string]templateMemberExpectation
	if target.Stamp == TemplateStampGoReleaserDirectory && target.MemberPolicy == nil {
		return Proof{}, errors.New("declared directory stamp requires member policy")
	}
	if target.MemberPolicy != nil {
		if (target.Stamp != TemplateStampGoReleaserVersioned && target.Stamp != TemplateStampGoReleaserDirectory) || target.VersionedPolicy == nil {
			return Proof{}, errors.New("declared member policy requires explicit versioned platform policy")
		}
		members, err = expectedTemplateArchiveMembers(target.MemberPolicy, target.VersionedPolicy, target.Platform)
		if err != nil {
			return Proof{}, err
		}
	}
	// Snapshot compressed bytes once into verifier-owned bounded memory,
	// then verify exact length and digest BEFORE inspecting that same image.
	// The caller must separately bound underlying blocking I/O and validate\n    // final response close (e.g. HTTPS).
	compressed, err := readOwnedArchive(contextReader{ctx, body}, target.ArchiveBytes)
	if err != nil {
		return Proof{}, err
	}
	if digest(compressed) != target.ArchiveSHA256 {
		return Proof{}, errors.New("archive digest mismatch")
	}
	if err := ctx.Err(); err != nil {
		return Proof{}, err
	}
	manifest, err := inspectArchiveForMembers(ctx, compressed, l, members)
	if err != nil {
		return Proof{}, err
	}
	actual, err := decodeObject(manifest)
	if err != nil || !reflect.DeepEqual(actual, expected) {
		return Proof{}, errors.New("archive manifest differs from pinned template projection")
	}
	if err := ctx.Err(); err != nil {
		return Proof{}, err
	}
	return Proof{target.ArchiveBytes, target.ArchiveSHA256, digest(source), digest(manifest)}, nil
}

// io.ReadFull discards a non-EOF error when its final read supplies every
// requested byte. Preserve that terminal transport failure even if the bytes
// happen to match the expected digest. An exact final read with EOF is valid.
func readOwnedArchive(r io.Reader, size int64) ([]byte, error) {
	data := make([]byte, size)
	for offset := 0; offset < len(data); {
		n, err := r.Read(data[offset:])
		if n < 0 || n > len(data)-offset {
			return nil, errors.New("invalid archive read count")
		}
		offset += n
		if err != nil {
			if err == io.EOF && offset == len(data) {
				return data, nil
			}
			return nil, errors.New("archive read incomplete or failed")
		}
		if n == 0 {
			return nil, errors.New("archive read made no progress")
		}
	}
	var extra [1]byte
	if n, err := r.Read(extra[:]); n != 0 || err != io.EOF {
		return nil, errors.New("archive length or read status mismatch")
	}
	return data, nil
}

// Strict recursive token decoding: normal map unmarshal loses duplicate keys
// and float64 can alias distinct numbers. Keep exact json.Number spellings;
// reject case aliases and non-ASCII keys in this initial strict subset.
func decodeObject(raw []byte) (map[string]any, error) {
	if !utf8.Valid(raw) {
		return nil, errors.New("invalid manifest UTF-8")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	value, err := decodeValue(d, 0)
	if err != nil {
		return nil, err
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, errors.New("trailing manifest input")
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("manifest object required")
	}
	return object, nil
}

func decodeValue(d *json.Decoder, depth int) (any, error) {
	if depth > 32 {
		return nil, errors.New("manifest depth exceeded")
	}
	token, err := d.Token()
	if err != nil {
		return nil, errors.New("invalid manifest JSON")
	}
	switch token {
	case json.Delim('{'):
		result := make(map[string]any)
		seen := make(map[string]bool)
		for d.More() {
			k, err := d.Token()
			key, ok := k.(string)
			if err != nil || !ok || key == "" {
				return nil, errors.New("invalid manifest key")
			}
			for _, c := range key {
				if c < 32 || c > 126 {
					return nil, errors.New("unsupported manifest key")
				}
			}
			fold := strings.ToLower(key)
			if seen[fold] {
				return nil, errors.New("duplicate manifest key")
			}
			seen[fold] = true
			value, err := decodeValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			result[key] = value
		}
		end, err := d.Token()
		if err != nil || end != json.Delim('}') {
			return nil, errors.New("manifest object incomplete")
		}
		return result, nil
	case json.Delim('['):
		result := []any{}
		for d.More() {
			value, err := decodeValue(d, depth+1)
			if err != nil {
				return nil, err
			}
			result = append(result, value)
		}
		end, err := d.Token()
		if err != nil || end != json.Delim(']') {
			return nil, errors.New("manifest array incomplete")
		}
		return result, nil
	case json.Delim('}'), json.Delim(']'):
		return nil, errors.New("unexpected manifest delimiter")
	default:
		if s, ok := token.(string); ok && strings.ContainsRune(s, utf8.RuneError) {
			// encoding/json substitutes malformed escaped surrogates.
			return nil, errors.New("ambiguous manifest string")
		}
		return token, nil
	}
}

func projectSource(raw []byte, target TemplateArchive) (map[string]any, error) {
	source, err := decodeObject(raw)
	if err != nil {
		return nil, err
	}
	origin := "https://github.com/" + target.Repository
	sourceManifestVersion, err := templateSourceManifestVersion(target.Stamp, target.VersionedPolicy)
	if err != nil {
		return nil, err
	}
	if source["name"] != target.PluginName || source["version"] != sourceManifestVersion || source["repository"] != origin {
		return nil, errors.New("source template identity mismatch")
	}
	// Reserved single case aliases are not valid even without duplicates.
	for key := range source {
		switch strings.ToLower(key) {
		case "name", "version", "repository", "downloads":
			if key != strings.ToLower(key) {
				return nil, errors.New("source template field alias")
			}
		}
	}
	source["version"] = target.Version
	switch target.Stamp {
	case TemplateStampDirectoryOnly:
		if target.VersionedPolicy != nil {
			return nil, errors.New("versioned template policy requires a versioned stamp")
		}
		// Preserve the original source template projection exactly.
	case TemplateStampGoReleaserVersioned, TemplateStampGoReleaserDirectory:
		if target.Stamp == TemplateStampGoReleaserDirectory && target.VersionedPolicy == nil {
			return nil, errors.New("declared directory stamp requires platform policy")
		}
		if err := projectVersionedTemplateDownloads(source, target, origin); err != nil {
			return nil, err
		}
		return source, nil
	default:
		return nil, errors.New("unknown template stamp mode")
	}
	if rawDownloads, exists := source["downloads"]; exists {
		downloads, ok := rawDownloads.([]any)
		if !ok {
			return nil, errors.New("source template downloads must be an array")
		}
		prefix := origin + "/releases/download/v0.0.0/"
		for _, rawDownload := range downloads {
			download, ok := rawDownload.(map[string]any)
			if !ok {
				return nil, errors.New("invalid source template download")
			}
			old, ok := download["url"].(string)
			if !ok || old == "" {
				return nil, errors.New("source template download URL required")
			}
			if suffix, ok := strings.CutPrefix(old, prefix); ok {
				if !repoPart.MatchString(suffix) || suffix == "." || suffix == ".." {
					return nil, errors.New("invalid template download asset name")
				}
				download["url"] = origin + "/releases/download/v" + target.Version + "/" + suffix
			}
		}
	}
	return source, nil
}

// VersionedTemplateArchiveName defines the closed GoReleaser full-plugin
// archive name. It is not a repository or release-role authorization.
func VersionedTemplateArchiveName(pluginName, version, os, arch string) (string, bool) {
	if !repoPart.MatchString(pluginName) || pluginName == "." || pluginName == ".." ||
		len(pluginName) > maxTemplatePluginNameBytes || len(version) > maxTemplateVersionBytes || !stableVersion.MatchString(version) ||
		(os != "linux" && os != "darwin" && os != "windows") || (arch != "amd64" && arch != "arm64") {
		return "", false
	}
	return pluginName + "_" + version + "_" + os + "_" + arch + ".tar.gz", true
}

// TemplateArchiveNameForStamp selects a closed, exact archive naming rule.
// It conveys no publisher authority. The legacy directory-only stamp uses
// its separate existing catalog role selector, never this function.
func TemplateArchiveNameForStamp(stamp TemplateStampMode, pluginName, version, os, arch string) (string, bool) {
	name, ok := VersionedTemplateArchiveName(pluginName, version, os, arch)
	if !ok {
		return "", false
	}
	switch stamp {
	case TemplateStampGoReleaserVersioned:
		return name, true
	case TemplateStampGoReleaserDirectory:
		return pluginName + "-" + os + "-" + arch + ".tar.gz", true
	default:
		return "", false
	}
}

func projectVersionedTemplateDownloads(source map[string]any, target TemplateArchive, origin string) error {
	platforms, sourceVersion, err := versionedTemplatePlatformSet(target.VersionedPolicy)
	if err != nil {
		return err
	}
	downloads, ok := source["downloads"].([]any)
	if !ok || len(downloads) != len(platforms) {
		return errors.New("versioned template downloads differ from declared platforms")
	}
	seen := make(map[TemplatePlatform]bool, len(platforms))
	for _, raw := range downloads {
		download, ok := raw.(map[string]any)
		if !ok {
			return errors.New("invalid versioned template download")
		}
		os, _ := download["os"].(string)
		arch, _ := download["arch"].(string)
		oldName, ok := TemplateArchiveNameForStamp(target.Stamp, target.PluginName, sourceVersion, os, arch)
		newName, valid := TemplateArchiveNameForStamp(target.Stamp, target.PluginName, target.Version, os, arch)
		platform := TemplatePlatform{OS: os, Arch: arch}
		if !ok || !valid || !platforms[platform] || seen[platform] || download["url"] != origin+"/releases/download/v"+sourceVersion+"/"+oldName {
			return errors.New("versioned template platform or source URL mismatch")
		}
		seen[platform] = true
		download["url"] = origin + "/releases/download/v" + target.Version + "/" + newName
	}
	return nil
}

type observedEntry struct {
	name                string
	directory, explicit bool
}

func recordEntry(seen map[string]observedEntry, name string, directory bool) bool {
	if directory {
		name = strings.TrimSuffix(name, "/")
	}
	if !safeMember.MatchString(name) || path.Clean(name) != name || path.IsAbs(name) ||
		name == "." || name == ".." || strings.HasPrefix(name, "../") {
		return false
	}
	if strings.EqualFold(path.Base(name), "plugin.json") && (name != "plugin.json" || directory) {
		return false
	}
	parts := strings.Split(name, "/")
	for _, part := range parts {
		// Windows strips trailing dots and treats these stems as devices.
		// Reject aliases even though this verifier never extracts files.
		if strings.HasSuffix(part, ".") {
			return false
		}
		stem, _, _ := strings.Cut(strings.ToUpper(part), ".")
		if stem == "CON" || stem == "PRN" || stem == "AUX" || stem == "NUL" ||
			(len(stem) == 4 && (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) && stem[3] >= '1' && stem[3] <= '9') {
			return false
		}
	}
	for i := range parts {
		prefix := strings.Join(parts[:i+1], "/")
		fold := strings.ToLower(prefix)
		last := i == len(parts)-1
		prior, ok := seen[fold]
		if !last {
			if ok && (prior.name != prefix || !prior.directory) {
				return false
			}
			if !ok {
				seen[fold] = observedEntry{name: prefix, directory: true}
			}
			continue
		}
		if ok && (prior.explicit || prior.name != prefix || !prior.directory || !directory) {
			return false
		}
		seen[fold] = observedEntry{name: prefix, directory: directory, explicit: true}
	}
	return true
}

func canonicalTarString(field []byte) bool {
	if n := bytes.IndexByte(field, 0); n >= 0 {
		for _, b := range field[n:] {
			if b != 0 {
				return false
			}
		}
	}
	return true
}

// Validate the raw contiguous octal representation before archive/tar
// interprets it. Leading ASCII spaces, zero digits, and trailing NUL/space
// padding are supported; a NUL must not hide later numeric/nonpadding bytes.
// Only unused device fields of the regular/directory subset may be blank.
func rawUSTAROctal(field []byte, unused bool) (uint64, bool) {
	if unused {
		blank := true
		for _, b := range field {
			if b != 0 && b != ' ' {
				blank = false
				break
			}
		}
		if blank {
			return 0, true
		}
	}
	start := 0
	for start < len(field) && field[start] == ' ' {
		start++
	}
	end := start
	for end < len(field) && field[end] >= '0' && field[end] <= '7' {
		end++
	}
	if end == start {
		return 0, false
	}
	for _, b := range field[end:] {
		if b != 0 && b != ' ' {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(string(field[start:end]), 8, 64)
	return v, err == nil
}

func strictUSTARHeader(block *[512]byte) bool {
	if string(block[257:263]) != "ustar\x00" || string(block[263:265]) != "00" {
		return false
	}
	for _, b := range block[500:] {
		if b != 0 {
			return false
		}
	}
	for _, field := range [][]byte{block[100:108], block[108:116], block[116:124], block[124:136], block[136:148]} {
		if _, ok := rawUSTAROctal(field, false); !ok {
			return false
		}
	}
	for _, field := range [][]byte{block[329:337], block[337:345]} {
		if _, ok := rawUSTAROctal(field, true); !ok {
			return false
		}
	}
	stored, ok := rawUSTAROctal(block[148:156], false)
	if !ok {
		return false
	}
	// USTAR defines an unsigned byte checksum with this field treated as
	// ASCII spaces; do not accept the historic signed-byte fallback.
	var actual uint64
	for i, b := range block {
		if i >= 148 && i < 156 {
			b = ' '
		}
		actual += uint64(b)
	}
	return stored == actual
}

// Only a previously authenticated compressed image is inspected. A declared
// inventory requires exact regular/directory identity and header mode without
// extraction, executable parsing, or execution. The nil legacy path is unchanged.
func inspectArchiveForMembers(ctx context.Context, compressed []byte, l archiveLimits, expectedMembers map[string]templateMemberExpectation) ([]byte, error) {
	input := bytes.NewReader(compressed) // implements io.ByteReader; no speculative member read
	gz, err := gzip.NewReader(input)
	if err != nil {
		return nil, errors.New("invalid gzip archive")
	}
	defer gz.Close()
	gz.Multistream(false)
	lim := &io.LimitedReader{R: contextReader{ctx, gz}, N: l.expanded + 1}
	var manifest []byte
	seen := make(map[string]observedEntry)
	var block [512]byte
	zero := [512]byte{}
	members := 0
	for {
		if _, err := io.ReadFull(lim, block[:]); err != nil {
			return nil, errors.New("truncated tar header")
		}
		if block == zero {
			if _, err := io.ReadFull(lim, block[:]); err != nil || block != zero {
				return nil, errors.New("invalid tar terminator")
			}
			break
		}
		// Use archive/tar to parse/validate the raw header, but give it
		// exactly one block: its stream API can consume hidden PAX/GNU
		// extension records and accepts EOF without a complete terminator.
		// This initial strict subset refuses those features explicitly.
		if !strictUSTARHeader(&block) {
			return nil, errors.New("invalid raw USTAR header")
		}
		header, err := tar.NewReader(bytes.NewReader(block[:])).Next()
		members++
		if err != nil || header.Format != tar.FormatUSTAR || header.Linkname != "" ||
			members > l.members || header.Size < 0 || header.Size > l.entry || header.Size > lim.N-1 ||
			!canonicalTarString(block[:100]) || !canonicalTarString(block[157:257]) || !canonicalTarString(block[345:500]) ||
			(block[156] != tar.TypeReg && block[156] != tar.TypeDir) ||
			(header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeDir) {
			return nil, errors.New("unsupported tar entry")
		}
		directory := header.Typeflag == tar.TypeDir
		if (directory && header.Size != 0) || !recordEntry(seen, header.Name, directory) {
			return nil, errors.New("unsafe or duplicate tar member")
		}
		if expectedMembers != nil {
			name := header.Name
			if directory {
				name = strings.TrimSuffix(name, "/")
			}
			expected, ok := expectedMembers[name]
			if !ok || expected.member.Directory != directory || expected.member.Mode != header.Mode ||
				(expected.executable && header.Size <= 0) {
				return nil, errors.New("archive member differs from declared inventory")
			}
			delete(expectedMembers, name)
		}
		if header.Name == "plugin.json" {
			if directory || header.Size <= 0 || header.Size > l.metadata {
				return nil, errors.New("invalid archive manifest size")
			}
			manifest = make([]byte, header.Size)
			if _, err := io.ReadFull(lim, manifest); err != nil {
				return nil, errors.New("archive manifest truncated")
			}
		} else if _, err := io.CopyN(io.Discard, lim, header.Size); err != nil {
			return nil, errors.New("archive member truncated")
		}
		pad := (512 - header.Size%512) % 512
		if _, err := io.ReadFull(lim, block[:pad]); err != nil || !bytes.Equal(block[:pad], zero[:pad]) {
			return nil, errors.New("invalid tar member padding")
		}
	}
	// Permit only bounded whole additional zero blocks (tar record padding).
	// Reading through gzip EOF validates CRC/length; a second gzip member or
	// any trailing compressed bytes remain unread and are refused.
	for padding := 0; ; padding++ {
		n, err := io.ReadFull(lim, block[:])
		if n == 0 && err == io.EOF {
			break
		}
		if padding >= 18 || err != nil || block != zero {
			return nil, errors.New("invalid trailing tar padding")
		}
	}
	if len(expectedMembers) != 0 {
		return nil, errors.New("archive missing declared members")
	}
	if lim.N <= 0 || input.Len() != 0 || len(manifest) == 0 {
		return nil, errors.New("archive expanded limit, trailing gzip, or missing manifest")
	}
	return manifest, nil
}
