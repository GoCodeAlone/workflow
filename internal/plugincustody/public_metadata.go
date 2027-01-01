package plugincustody

import (
	"bytes"
	"context"
	"crypto/sha1" // #nosec G505 -- Git tree/blob object identifiers, not authentication. TLS and SHA-256 custody remain independent.
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// PublicTemplateMetadata is exact observed public GitHub metadata, not release
// authorization. Git object IDs verify the root tree and blob serialization;
// the ref/commit/tag links themselves are authenticated GitHub TLS observations.
// It does not fetch archives, execute code, or confer registry write authority.
type PublicTemplateMetadata struct {
	Release                                   PublicTemplateRelease
	TagObjects                                []PublicTemplateGitObject
	SourceSHA, TreeSHA, BlobSHA, SourceDigest string
	SourceManifest                            []byte
}
type PublicTemplateGitObject struct{ Type, SHA string }
type PublicTemplateRelease struct {
	ID                           int64
	TagName, TargetCommitish     string
	Draft, Prerelease, Immutable bool
	Assets                       []PublicTemplateReleaseAsset
}
type PublicTemplateReleaseAsset struct {
	ID, Size                         int64
	Name, Digest, BrowserDownloadURL string
}

const publicMetadataHost = "https://api.github.com"
const publicMetadataMaxBody = 4 << 20
const publicMetadataMaxTotal = 32 << 20
const publicMetadataMaxAssets = 512
const publicMetadataPageSize = 100
const publicMetadataMaxRootEntries = 1024
const publicMetadataTimeout = 45 * time.Second

var errPublicMetadata = errors.New("invalid or unavailable public template metadata")

// ReadPublicTemplateMetadata is deliberately fixed to registered public source
// full plugin roles. Only an exact stable tag is accepted; callers cannot supply an
// API base URL, transport, credentials, metadata filename, or arbitrary path.
// Trusted system DNS/CA premise is the same as FetchPublicReleaseAsset.
func ReadPublicTemplateMetadata(ctx context.Context, repo, tag string) (PublicTemplateMetadata, error) {
	tr := newPublicAssetTransport()
	defer tr.CloseIdleConnections()
	return readPublicTemplateMetadata(ctx, repo, tag, tr)
}

// Test-only round tripper seam. Production uses a fresh direct verified TLS
// transport, bypassing ambient proxies, credentials, cookies and redirects.
func readPublicTemplateMetadata(ctx context.Context, repo, tag string, tr http.RoundTripper) (out PublicTemplateMetadata, result error) {
	if err := ctx.Err(); err != nil {
		return out, err
	}
	role, registered := RegisteredTemplateOwner(repo)
	if !registered {
		return out, errPublicMetadata
	}
	return readPublicTemplateMetadataForRole(ctx, role, tag, tr)
}

// This seam is intentionally not exposed by the production public reader.
// A later trusted catalog owner resolver may pass reviewed declarations here.
func readPublicTemplateMetadataForRole(ctx context.Context, role TemplateOwnerRole, tag string, tr http.RoundTripper) (out PublicTemplateMetadata, result error) {
	if err := ctx.Err(); err != nil {
		return out, err
	}
	repo := role.Repository
	version := strings.TrimPrefix(tag, "v")
	if ValidateTemplateOwnerRole(role) != nil || len(version) > maxTemplateVersionBytes || tag != "v"+version || !stableVersion.MatchString(version) || version == "0.0.0" || tr == nil {
		return out, errPublicMetadata
	}
	ctx, cancel := context.WithTimeout(ctx, publicMetadataTimeout)
	defer cancel()
	// Never return partially observed metadata, including on a canceled read.
	defer func() {
		if result != nil {
			out = PublicTemplateMetadata{}
		}
	}()
	r := publicMetadataReader{ctx: ctx, client: &http.Client{Transport: tr, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, remaining: publicMetadataMaxTotal}
	prefix := "/repos/" + repo
	ref, err := r.object(prefix + "/git/ref/tags/" + tag)
	if err != nil {
		return out, err
	}
	if ref["ref"] != "refs/tags/"+tag {
		return out, errPublicMetadata
	}
	obj, ok := metadataGitObject(ref["object"])
	if !ok {
		return out, errPublicMetadata
	}
	seen := map[string]bool{}
	for {
		if seen[obj.SHA] || len(out.TagObjects) >= 9 {
			return out, errPublicMetadata
		}
		seen[obj.SHA] = true
		out.TagObjects = append(out.TagObjects, obj)
		if obj.Type == "commit" {
			break
		}
		if obj.Type != "tag" || len(out.TagObjects) > 8 {
			return out, errPublicMetadata
		}
		linked, err := r.object(prefix + "/git/tags/" + obj.SHA)
		if err != nil {
			return out, err
		}
		if linked["sha"] != obj.SHA {
			return out, errPublicMetadata
		}
		obj, ok = metadataGitObject(linked["object"])
		if !ok {
			return out, errPublicMetadata
		}
	}
	out.SourceSHA = obj.SHA
	commit, err := r.object(prefix + "/git/commits/" + out.SourceSHA)
	if err != nil {
		return out, err
	}
	verification, ok := commit["verification"].(map[string]any)
	if commit["sha"] != out.SourceSHA || !ok || verification["verified"] != true || verification["reason"] != "valid" {
		return out, errPublicMetadata
	}
	treeRef, ok := commit["tree"].(map[string]any)
	if !ok {
		return out, errPublicMetadata
	}
	out.TreeSHA, ok = treeRef["sha"].(string)
	if !ok || !metadataGitSHA(out.TreeSHA) {
		return out, errPublicMetadata
	}
	tree, err := r.object(prefix + "/git/trees/" + out.TreeSHA)
	if err != nil {
		return out, err
	}
	out.BlobSHA, ok = metadataRootManifest(tree, out.TreeSHA)
	if !ok {
		return out, errPublicMetadata
	}
	blob, err := r.object(prefix + "/git/blobs/" + out.BlobSHA)
	if err != nil {
		return out, err
	}
	out.SourceManifest, ok = metadataManifestBlob(blob, out.BlobSHA)
	if !ok {
		return out, errPublicMetadata
	}
	out.SourceDigest = digest(out.SourceManifest)
	if err := ValidateTemplateSourceWithPolicy(role.Artifact, repo, version, role.Stamp, role.VersionedPolicy, out.SourceManifest); err != nil {
		return out, errPublicMetadata
	}
	release, err := r.object(prefix + "/releases/tags/" + tag)
	if err != nil {
		return out, err
	}
	out.Release, ok = metadataReleaseHeader(release, tag)
	if !ok {
		return out, errPublicMetadata
	}
	// The embedded assets must agree with the full endpoint census, but are
	// never used as proof of completeness. Construct the page number locally;
	// ignore Link URLs and require a short/empty terminal page.
	embedded, ok := metadataAssets(release["assets"], repo, tag)
	if !ok {
		return out, errPublicMetadata
	}
	byID := map[int64]PublicTemplateReleaseAsset{}
	names := map[string]bool{}
	for page := 1; ; page++ {
		if page > publicMetadataMaxAssets/publicMetadataPageSize+1 {
			return out, errPublicMetadata
		}
		values, err := r.value(prefix + "/releases/" + strconv.FormatInt(out.Release.ID, 10) + "/assets?per_page=100&page=" + strconv.Itoa(page))
		if err != nil {
			return out, err
		}
		rows, ok := metadataAssets(values, repo, tag)
		if !ok || len(rows) > publicMetadataPageSize || len(out.Release.Assets)+len(rows) > publicMetadataMaxAssets {
			return out, errPublicMetadata
		}
		for _, a := range rows {
			fold := strings.ToLower(a.Name)
			if _, dup := byID[a.ID]; dup || names[fold] {
				return out, errPublicMetadata
			}
			byID[a.ID] = a
			names[fold] = true
			out.Release.Assets = append(out.Release.Assets, a)
		}
		if len(rows) < publicMetadataPageSize {
			break
		}
	}
	if len(out.Release.Assets) == 0 {
		return out, errPublicMetadata
	}
	for _, a := range embedded {
		if byID[a.ID] != a {
			return out, errPublicMetadata
		}
	}
	slices.SortFunc(out.Release.Assets, func(a, b PublicTemplateReleaseAsset) int { return strings.Compare(a.Name, b.Name) })
	if err := ctx.Err(); err != nil {
		return out, err
	}
	return out, nil
}

type publicMetadataReader struct {
	ctx       context.Context
	client    *http.Client
	remaining int64
}

func (r *publicMetadataReader) object(endpoint string) (map[string]any, error) {
	v, err := r.value(endpoint)
	if err != nil {
		return nil, err
	}
	o, ok := v.(map[string]any)
	if !ok {
		return nil, errPublicMetadata
	}
	return o, nil
}
func (r *publicMetadataReader) value(endpoint string) (any, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if r.remaining <= 0 {
		return nil, errPublicMetadata
	}
	req, err := http.NewRequestWithContext(r.ctx, http.MethodGet, publicMetadataHost+endpoint, nil)
	if err != nil {
		return nil, errPublicMetadata
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Accept-Encoding", "identity")
	// Ask the API to revalidate each observed view; this is not an atomic snapshot.
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := r.client.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if r.ctx.Err() != nil {
			return nil, r.ctx.Err()
		}
		return nil, errPublicMetadata
	}
	if resp.Body == nil {
		return nil, errPublicMetadata
	}
	enc := resp.Header.Values("Content-Encoding")
	limit := min(int64(publicMetadataMaxBody), r.remaining)
	if resp.StatusCode != http.StatusOK || resp.Uncompressed || (len(enc) > 0 && (len(enc) != 1 || enc[0] != "identity")) || resp.ContentLength < -1 || resp.ContentLength > limit {
		_ = resp.Body.Close()
		return nil, errPublicMetadata
	}
	raw, readErr := io.ReadAll(io.LimitReader(contextReader{r.ctx, resp.Body}, limit+1))
	closeErr := resp.Body.Close()
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if readErr != nil || closeErr != nil || int64(len(raw)) > limit || (resp.ContentLength >= 0 && resp.ContentLength != int64(len(raw))) || !utf8.Valid(raw) {
		return nil, errPublicMetadata
	}
	r.remaining -= int64(len(raw))
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	v, err := decodeValue(decoder, 0)
	if err != nil {
		return nil, errPublicMetadata
	}
	if _, err = decoder.Token(); err != io.EOF {
		return nil, errPublicMetadata
	}
	return v, nil
}
func metadataGitSHA(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 20 && strings.ToLower(value) == value
}
func metadataGitObject(value any) (PublicTemplateGitObject, bool) {
	obj, ok := value.(map[string]any)
	if !ok {
		return PublicTemplateGitObject{}, false
	}
	typ, tok := obj["type"].(string)
	sha, sok := obj["sha"].(string)
	return PublicTemplateGitObject{Type: typ, SHA: sha}, tok && sok && (typ == "tag" || typ == "commit") && metadataGitSHA(sha)
}
func metadataInt(value any) (int64, bool) {
	n, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	i, err := n.Int64()
	return i, err == nil && i >= 0 && strconv.FormatInt(i, 10) == string(n)
}
func metadataGitHash(kind string, raw []byte) string {
	h := sha1.New() // #nosec G401 -- Git object format compatibility only; source bytes additionally SHA-256 verified by custody.
	_, _ = fmt.Fprintf(h, "%s %d\x00", kind, len(raw))
	_, _ = h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}

type metadataTreeEntry struct {
	name, mode, sha string
	directory       bool
}

func metadataRootManifest(value map[string]any, want string) (string, bool) {
	return metadataRootTrackedRegular(value, want, "plugin.json")
}

// Validate an exact tracked regular root file while reconstructing the complete
// Git tree identity. Callers select fixed contract paths, not arbitrary files.
func metadataRootTrackedRegular(value map[string]any, want, required string) (string, bool) {
	if value["sha"] != want || value["truncated"] != false {
		return "", false
	}
	rows, ok := value["tree"].([]any)
	if !ok || len(rows) == 0 || len(rows) > publicMetadataMaxRootEntries {
		return "", false
	}
	seen := map[string]bool{}
	entries := make([]metadataTreeEntry, 0, len(rows))
	blob := ""
	for _, row := range rows {
		item, ok := row.(map[string]any)
		if !ok {
			return "", false
		}
		name, nok := item["path"].(string)
		mode, mok := item["mode"].(string)
		typ, tok := item["type"].(string)
		sha, sok := item["sha"].(string)
		if !nok || !mok || !tok || !sok || !metadataGitSHA(sha) || name == "" || len(name) > 256 || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00\r\n") || seen[strings.ToLower(name)] {
			return "", false
		}
		seen[strings.ToLower(name)] = true
		switch {
		case mode == "040000" && typ == "tree":
			mode = "40000"
		case (mode == "100644" || mode == "100755" || mode == "120000") && typ == "blob":
		case mode == "160000" && typ == "commit":
		default:
			return "", false
		}
		if strings.EqualFold(name, required) {
			if name != required || mode != "100644" || typ != "blob" || blob != "" {
				return "", false
			}
			blob = sha
		}
		entries = append(entries, metadataTreeEntry{name: name, mode: mode, sha: sha, directory: mode == "40000"})
	}
	if blob == "" {
		return "", false
	}
	sortName := func(e metadataTreeEntry) string {
		if e.directory {
			return e.name + "/"
		}
		return e.name
	}
	slices.SortFunc(entries, func(a, b metadataTreeEntry) int { return strings.Compare(sortName(a), sortName(b)) })
	var raw bytes.Buffer
	for _, entry := range entries {
		decoded, _ := hex.DecodeString(entry.sha)
		_, _ = fmt.Fprintf(&raw, "%s %s\x00", entry.mode, entry.name)
		_, _ = raw.Write(decoded)
	}
	return blob, metadataGitHash("tree", raw.Bytes()) == want
}
func metadataManifestBlob(value map[string]any, want string) ([]byte, bool) {
	if value["sha"] != want || value["encoding"] != "base64" {
		return nil, false
	}
	size, ok := metadataInt(value["size"])
	encoded, sok := value["content"].(string)
	if !ok || !sok || size <= 0 || size > 1<<20 || len(encoded) > 2<<20 || strings.ContainsRune(encoded, '\r') {
		return nil, false
	}
	canonical := strings.ReplaceAll(encoded, "\n", "")
	raw, err := base64.StdEncoding.Strict().DecodeString(canonical)
	if err != nil || int64(len(raw)) != size || base64.StdEncoding.EncodeToString(raw) != canonical || metadataGitHash("blob", raw) != want {
		return nil, false
	}
	return raw, true
}
func metadataReleaseHeader(value map[string]any, tag string) (out PublicTemplateRelease, ok bool) {
	out.ID, ok = metadataInt(value["id"])
	if !ok || out.ID == 0 {
		return out, false
	}
	out.TagName, ok = value["tag_name"].(string)
	if !ok || out.TagName != tag {
		return out, false
	}
	out.TargetCommitish, ok = value["target_commitish"].(string)
	if !ok || out.TargetCommitish == "" || len(out.TargetCommitish) > 256 {
		return out, false
	}
	out.Draft, ok = value["draft"].(bool)
	if !ok || out.Draft {
		return out, false
	}
	out.Prerelease, ok = value["prerelease"].(bool)
	if !ok || out.Prerelease {
		return out, false
	}
	out.Immutable, ok = value["immutable"].(bool)
	return out, ok && out.Immutable
}
func metadataAssets(value any, repo, tag string) ([]PublicTemplateReleaseAsset, bool) {
	rows, ok := value.([]any)
	if !ok || len(rows) > publicMetadataMaxAssets {
		return nil, false
	}
	out := make([]PublicTemplateReleaseAsset, 0, len(rows))
	seenIDs := map[int64]bool{}
	seenNames := map[string]bool{}
	for _, row := range rows {
		obj, ok := row.(map[string]any)
		if !ok {
			return nil, false
		}
		id, iok := metadataInt(obj["id"])
		size, sok := metadataInt(obj["size"])
		name, nok := obj["name"].(string)
		url, uok := obj["browser_download_url"].(string)
		digestValue, present := obj["digest"]
		d, dok := digestValue.(string)
		if present && digestValue == nil {
			dok = true
		}
		fold := strings.ToLower(name)
		if !iok || !sok || !nok || !uok || !dok || id <= 0 || seenIDs[id] || seenNames[fold] || len(name) > publicAssetNameMaxBytes || !repoPart.MatchString(name) || name == "." || name == ".." || (d != "" && !canonicalDigest(d)) || url != "https://github.com/"+repo+"/releases/download/"+tag+"/"+name {
			return nil, false
		}
		seenIDs[id] = true
		seenNames[fold] = true
		out = append(out, PublicTemplateReleaseAsset{ID: id, Size: size, Name: name, Digest: d, BrowserDownloadURL: url})
	}
	return out, true
}
