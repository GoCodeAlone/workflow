package plugincustody

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

// ReleasePlan is a caller-owned, quiescent local build/source byte comparison.
// It does not establish provenance, runtime capability or publication authority.
type ReleasePlan struct {
	Schema   string                `json:"schema"`
	Archives []ReleasePlanArchive  `json:"archives"`
	Metadata []ReleasePlanMetadata `json:"metadata"`
}

type ReleasePlanArchive struct {
	Target  string              `json:"target"`
	Path    string              `json:"path"`
	Bytes   int64               `json:"bytes"`
	SHA256  string              `json:"sha256"`
	Members []ReleasePlanMember `json:"members"`
}

type ReleasePlanMember struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Role string `json:"role"` // source or binary
	Mode int64  `json:"mode"`
}

// Metadata is a bounded exact JSON file supplied by the owner. Its byte
// identity and strict JSON framing are checked; its application schema is not.
type ReleasePlanMetadata struct {
	Path   string `json:"path"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

type ReleasePlanProof struct {
	Archives int `json:"archives"`
	Members  int `json:"members"`
	Metadata int `json:"metadata"`
}

const (
	releasePlanJSONMax       = 1 << 20
	releasePlanArchiveMax    = 16
	releasePlanMemberMax     = 128
	releasePlanMetadataMax   = 16
	releasePlanBinaryMax     = 256 << 20
	releasePlanCompressedMax = 1 << 30
	releasePlanExpandedMax   = 3 << 30
)

type releasePlanFile struct {
	f    *os.File
	info os.FileInfo
	name string
}

func releasePlanPath(name string) bool {
	if len(name) > 256 || !fs.ValidPath(name) || name == "." {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if !recordEntry(make(map[string]observedEntry), part, false) {
			return false
		}
	}
	_, err := filepath.Localize(name)
	return err == nil
}

func openReleasePlanFile(root *os.Root, name string, cap int64) (*releasePlanFile, error) {
	if !releasePlanPath(name) {
		return nil, errReleaseArchive
	}
	parent := root
	defer func() {
		if parent != root {
			_ = parent.Close()
		}
	}()
	parts := strings.Split(name, "/")
	for _, part := range parts[:len(parts)-1] {
		before, err := parent.Lstat(part)
		if err != nil || !before.IsDir() {
			return nil, errReleaseArchive
		}
		next, err := parent.OpenRoot(part)
		if err != nil {
			return nil, errReleaseArchive
		}
		after, err := next.Stat(".")
		if err != nil || !after.IsDir() || !os.SameFile(before, after) {
			_ = next.Close()
			return nil, errReleaseArchive
		}
		if parent != root {
			_ = parent.Close()
		}
		parent = next
	}
	leaf := parts[len(parts)-1]
	info, err := parent.Lstat(leaf)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > cap {
		return nil, errReleaseArchive
	}
	f, err := parent.Open(leaf)
	if err != nil {
		return nil, errReleaseArchive
	}
	r := &releasePlanFile{f: f, info: info, name: name}
	if !r.check(root) {
		_ = f.Close()
		return nil, errReleaseArchive
	}
	return r, nil
}

func (r *releasePlanFile) check(root *os.Root) bool {
	parts := strings.Split(r.name, "/")
	for i := 1; i < len(parts); i++ {
		info, err := root.Lstat(filepath.FromSlash(strings.Join(parts[:i], "/")))
		if err != nil || !info.IsDir() {
			return false
		}
	}
	named, err := root.Lstat(filepath.FromSlash(r.name))
	if err != nil {
		return false
	}
	held, err := r.f.Stat()
	if err != nil {
		return false
	}
	for _, current := range []os.FileInfo{named, held} {
		if !current.Mode().IsRegular() || !os.SameFile(r.info, current) ||
			current.Size() != r.info.Size() || !current.ModTime().Equal(r.info.ModTime()) {
			return false
		}
	}
	return true
}

func (r *releasePlanFile) read(ctx context.Context, out io.Writer) error {
	if _, err := r.f.Seek(0, io.SeekStart); err != nil {
		return errReleaseArchive
	}
	n, err := io.Copy(out, io.LimitReader(contextReader{ctx, r.f}, r.info.Size()+1))
	if err != nil || n != r.info.Size() || ctx.Err() != nil {
		return errReleaseArchive
	}
	return nil
}

func strictReleasePlanJSON(raw []byte) bool {
	if len(raw) == 0 || len(raw) > releasePlanJSONMax {
		return false
	}
	if !utf8.Valid(raw) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	value, err := decodeValue(d, 0)
	if err != nil {
		return false
	}
	switch value.(type) {
	case map[string]any, []any:
	default:
		return false
	}
	_, err = d.Token()
	return err == io.EOF
}

func releasePlanObject(value any, keys ...string) (map[string]any, bool) {
	obj, ok := value.(map[string]any)
	if !ok || len(obj) != len(keys) {
		return nil, false
	}
	for _, key := range keys {
		if _, found := obj[key]; !found {
			return nil, false
		}
	}
	return obj, true
}

func releasePlanShape(raw []byte) bool {
	value, err := decodeObject(raw)
	if err != nil {
		return false
	}
	p, ok := releasePlanObject(value, "schema", "archives", "metadata")
	if !ok {
		return false
	}
	archives, ok := p["archives"].([]any)
	if !ok || len(archives) == 0 || len(archives) > releasePlanArchiveMax {
		return false
	}
	for _, entry := range archives {
		a, ok := releasePlanObject(entry, "target", "path", "bytes", "sha256", "members")
		if !ok {
			return false
		}
		members, ok := a["members"].([]any)
		if !ok || len(members) == 0 || len(members) > releasePlanMemberMax {
			return false
		}
		for _, member := range members {
			if _, ok := releasePlanObject(member, "name", "path", "role", "mode"); !ok {
				return false
			}
		}
	}
	metadata, ok := p["metadata"].([]any)
	if !ok || len(metadata) > releasePlanMetadataMax {
		return false
	}
	for _, entry := range metadata {
		if _, ok := releasePlanObject(entry, "path", "bytes", "sha256"); !ok {
			return false
		}
	}
	return true
}

func validateReleasePlan(p ReleasePlan, planPath string) bool {
	if p.Schema != "workflow.release-archive-plan.v1" || len(p.Archives) == 0 ||
		len(p.Archives) > releasePlanArchiveMax || len(p.Metadata) > releasePlanMetadataMax {
		return false
	}
	paths := map[string]string{strings.ToLower(planPath): "plan:" + planPath}
	claim := func(name, role string, repeated bool) bool {
		if !releasePlanPath(name) {
			return false
		}
		key := strings.ToLower(name)
		value := role + ":" + name
		if old, ok := paths[key]; ok {
			return repeated && old == value
		}
		paths[key] = value
		return true
	}
	targets := map[string]bool{}
	var compressed int64
	count := 0
	for _, a := range p.Archives {
		if len(a.Target) > 64 || !releasePlanPath(a.Target) || strings.Contains(a.Target, "/") ||
			targets[strings.ToLower(a.Target)] || !strings.HasSuffix(a.Path, ".tar.gz") ||
			!claim(a.Path, "archive", false) || a.Bytes <= 0 || a.Bytes > releasePlanCompressedMax-compressed ||
			!canonicalDigest(a.SHA256) || len(a.Members) == 0 || len(a.Members) > releasePlanMemberMax-count {
			return false
		}
		targets[strings.ToLower(a.Target)] = true
		compressed += a.Bytes
		count += len(a.Members)
		seen := map[string]observedEntry{}
		memberPaths := map[string]bool{}
		binaries := 0
		for _, m := range a.Members {
			if len(m.Name) > 100 || strings.Contains(m.Name, "/") || !recordEntry(seen, m.Name, false) ||
				m.Mode <= 0 || m.Mode > 0777 || memberPaths[strings.ToLower(m.Path)] || (m.Role != "source" && m.Role != "binary") ||
				!claim(m.Path, m.Role, m.Role == "source") {
				return false
			}
			memberPaths[strings.ToLower(m.Path)] = true
			if m.Role == "binary" {
				binaries++
			}
		}
		if binaries != 1 {
			return false
		}
	}
	for _, m := range p.Metadata {
		if !claim(m.Path, "metadata", false) || m.Bytes <= 0 || m.Bytes > releasePlanJSONMax || !canonicalDigest(m.SHA256) {
			return false
		}
	}
	return true
}

// VerifyReleasePlan reads only an explicit local owned root and plan. It
// retains exact open file identities until all archive comparisons finish.
// Archive links, local symlinks and aliases among declared inputs are refused.
// A sole preexisting local hardlink to an otherwise unreferenced inode is not
// detected, and a hostile concurrent writer is outside this owned-root model.
// The CLI caller should impose a process deadline for stalled OS reads.
func VerifyReleasePlan(ctx context.Context, dir, planPath string) (ReleasePlanProof, error) {
	var zero ReleasePlanProof
	if ctx == nil || !releasePlanPath(planPath) {
		return zero, errReleaseArchive
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	visible, err := os.Lstat(dir)
	if err != nil || !visible.IsDir() {
		return zero, errReleaseArchive
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return zero, errReleaseArchive
	}
	defer root.Close()
	held, err := root.Stat(".")
	if err != nil || !held.IsDir() || !os.SameFile(visible, held) {
		return zero, errReleaseArchive
	}
	files := map[string]*releasePlanFile{}
	defer func() {
		for _, f := range files {
			_ = f.f.Close()
		}
	}()
	open := func(name string, cap int64) (*releasePlanFile, error) {
		if ctx.Err() != nil {
			return nil, errReleaseArchive
		}
		if f, ok := files[name]; ok {
			return f, nil
		}
		f, err := openReleasePlanFile(root, name, cap)
		if err != nil {
			return nil, errReleaseArchive
		}
		for _, other := range files {
			if os.SameFile(f.info, other.info) {
				_ = f.f.Close()
				return nil, errReleaseArchive
			}
		}
		files[name] = f
		return f, nil
	}
	planFile, err := open(planPath, releasePlanJSONMax)
	if err != nil {
		return zero, errReleaseArchive
	}
	var raw bytes.Buffer
	if planFile.read(ctx, &raw) != nil || !releasePlanShape(raw.Bytes()) {
		return zero, errReleaseArchive
	}
	var p ReleasePlan
	d := json.NewDecoder(bytes.NewReader(raw.Bytes()))
	d.DisallowUnknownFields()
	if d.Decode(&p) != nil || !validateReleasePlan(p, planPath) {
		return zero, errReleaseArchive
	}
	// Verify bounded metadata before reading any archives. Never select a
	// path or accept a source/member expectation from those JSON contents.
	for _, m := range p.Metadata {
		f, err := open(m.Path, releasePlanJSONMax)
		if err != nil || f.info.Size() != m.Bytes {
			return zero, errReleaseArchive
		}
		raw.Reset()
		if f.read(ctx, &raw) != nil || digest(raw.Bytes()) != m.SHA256 || !strictReleasePlanJSON(raw.Bytes()) {
			return zero, errReleaseArchive
		}
	}
	// Open every exact file and compute aggregate expanded cost before any
	// archive decoder runs. Read each shared expected source only once.
	type item struct {
		f      *releasePlanFile
		target ReleaseArchive
	}
	items := make([]item, 0, len(p.Archives))
	hashes := map[string]string{}
	var expanded int64
	var members int
	for _, a := range p.Archives {
		f, err := open(a.Path, a.Bytes)
		if err != nil || f.info.Size() != a.Bytes {
			return zero, errReleaseArchive
		}
		target := ReleaseArchive{Bytes: a.Bytes, SHA256: a.SHA256}
		archiveExpanded := int64(20 * 512) // 2 terminator + at most 18 extra
		for _, m := range a.Members {
			cap := int64(releasePlanJSONMax)
			if m.Role == "binary" {
				cap = releasePlanBinaryMax
			}
			expect, err := open(m.Path, cap)
			if err != nil || expect.info.Size() > cap {
				return zero, errReleaseArchive
			}
			size := expect.info.Size()
			archiveExpanded += 512 + size + (512-size%512)%512
			target.Members = append(target.Members, ReleaseMember{Name: m.Name, Bytes: size, Mode: m.Mode})
			members++
		}
		if archiveExpanded > 2<<30 || archiveExpanded > releasePlanExpandedMax-expanded {
			return zero, errReleaseArchive
		}
		expanded += archiveExpanded
		target.Limits = ReleaseArchiveLimits{a.Bytes, archiveExpanded, releasePlanBinaryMax, len(a.Members), 100}
		items = append(items, item{f, target})
	}
	for i, a := range p.Archives {
		for j, m := range a.Members {
			v, ok := hashes[m.Path]
			if !ok {
				h := sha256.New()
				if files[m.Path].read(ctx, h) != nil {
					return zero, errReleaseArchive
				}
				v = "sha256:" + hex.EncodeToString(h.Sum(nil))
				hashes[m.Path] = v
			}
			items[i].target.Members[j].SHA256 = v
		}
	}
	for _, item := range items {
		if VerifyReleaseArchive(ctx, item.target, item.f.f) != nil {
			return zero, errReleaseArchive
		}
	}
	for _, f := range files {
		if !f.check(root) {
			return zero, errReleaseArchive
		}
	}
	after, err := os.Lstat(dir)
	if err != nil || !after.IsDir() || !os.SameFile(visible, after) || ctx.Err() != nil {
		return zero, errReleaseArchive
	}
	return ReleasePlanProof{Archives: len(items), Members: members, Metadata: len(p.Metadata)}, nil
}
