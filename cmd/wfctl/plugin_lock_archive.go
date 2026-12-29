package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/GoCodeAlone/workflow/config"
)

// Explicit inclusive limits for the in-memory fixture profile. No defaults.
type lockArchiveLimits struct {
	selections, compressed, compressedSet, expanded, expandedSet int
	members, membersSet, pathBytes, components                   int
}

var (
	errArchivePlan      = errors.New("missing lock plan or invalid archive budget")
	errArchiveCapture   = errors.New("archive delivery disagrees with approved set")
	errArchiveOverrun   = errors.New("delivered compressed bytes exceed archive budget")
	errArchiveInventory = errors.New("unsupported or incomplete locked archive")
)

type inspectedLockArchive struct {
	selection  config.WfctlLockSelection
	compressed string // immutable snapshot retained for the entire operation
	inventory  map[string]lockMember
}

type lockMember struct {
	directory, executable bool
	digest                string
}

// inspectLockedArchives has no installer or transport. Keep the supplied
// map and slices stable during the call. Refusal never returns a partial set.
func inspectLockedArchives(plan *config.WfctlLockPlan, delivered map[string][]byte, l lockArchiveLimits) ([]inspectedLockArchive, error) {
	if plan == nil || min(l.selections, l.compressed, l.compressedSet, l.expanded, l.expandedSet, l.members, l.membersSet, l.pathBytes, l.components) <= 0 {
		return nil, errArchivePlan
	}
	selected := plan.Selections()
	if len(selected) == 0 || len(selected) > l.selections {
		return nil, errArchivePlan
	}
	remaining := l.compressedSet
	for i := range selected {
		size, err := strconv.Atoi(selected[i].Asset.Size)
		if err != nil || size <= 0 || size > min(l.compressed, remaining) {
			return nil, errArchivePlan
		}
		remaining -= size
	}
	if len(delivered) != len(selected) {
		return nil, errArchiveCapture
	}
	out := make([]inspectedLockArchive, len(selected))
	remaining = l.compressedSet
	for i := range selected {
		p := &selected[i]
		data := delivered[p.Name]
		if len(data) > min(l.compressed, remaining) {
			return nil, errArchiveOverrun
		}
		if strconv.Itoa(len(data)) != p.Asset.Size {
			return nil, errArchiveCapture
		}
		remaining -= len(data)
		owned := string(data)
		if verifyChecksum([]byte(owned), p.Asset.SHA256) != nil {
			return nil, errArchiveCapture
		}
		out[i] = inspectedLockArchive{selection: *p, compressed: owned}
	}
	// Do not open even the first gzip stream until the last digest passes.
	for i := range out {
		x := &out[i]
		body, ok := expandLockArchive(x.compressed, min(l.expanded, l.expandedSet))
		if !ok {
			return nil, errArchiveInventory
		}
		l.expandedSet -= len(body)
		files, count, ok := inspectLockTar(body, x.selection, l)
		if !ok {
			return nil, errArchiveInventory
		}
		l.membersSet -= count
		x.inventory = files
	}
	return out, nil
}

func expandLockArchive(raw string, limit int) ([]byte, bool) {
	input := strings.NewReader(raw)
	gz, err := gzip.NewReader(input)
	if err != nil {
		return nil, false
	}
	defer gz.Close()
	gz.Multistream(false)
	body, err := io.ReadAll(io.LimitReader(gz, int64(limit)))
	if err != nil {
		return nil, false
	}
	// At an exact limit still force trailer validation. The underlying
	// ByteReader leaves any subsequent member or other suffix observable.
	var probe [1]byte
	n, err := gz.Read(probe[:])
	if n != 0 || err != io.EOF || input.Len() != 0 {
		return nil, false
	}
	return body, true
}

// Inspect one physical USTAR header at a time. Do not let tar.Next consume
// extensions or sparse metadata on behalf of a subsequent logical member.
func lockHeaderType(kind byte) bool {
	return kind == tar.TypeReg || kind == tar.TypeDir
}

// USTAR stores a 100-byte name and a separate optional 155-byte prefix.
// Require exact agreement with the decoded path, allowing only NUL padding.
func lockHeaderName(raw []byte) string {
	name := string(bytes.TrimRight(raw[:100], "\x00"))
	if prefix := bytes.TrimRight(raw[345:500], "\x00"); len(prefix) != 0 {
		return string(prefix) + "/" + name
	}
	return name
}

func inspectLockTar(data []byte, p config.WfctlLockSelection, l lockArchiveLimits) (map[string]lockMember, int, bool) {
	const block = 512
	if len(data)%block != 0 {
		return nil, 0, false
	}
	root, _, _ := strings.Cut(p.ExecutableMember, "/")
	idx := newLockInventory()
	count := 0
	rootSeen := false
	for len(data) >= 2*block {
		raw := data[:block]
		if len(bytes.Trim(raw, "\x00")) == 0 {
			if len(bytes.Trim(data, "\x00")) != 0 || !idx.files[p.InstalledName].executable || idx.files["plugin.json"].digest == "" {
				break
			}
			return idx.files, count, true
		}
		if count >= min(l.members, l.membersSet) || !lockHeaderType(raw[156]) {
			break
		}
		count++
		h, err := tar.NewReader(bytes.NewReader(raw)).Next()
		if err != nil || h.Format != tar.FormatUSTAR || h.Name != lockHeaderName(raw) || h.Linkname != "" ||
			h.Size < 0 || h.Size > int64(len(data)-block) || h.Mode < 0 || h.Mode > 0o777 {
			break
		}
		data = data[block:]
		n := int(h.Size)
		span := n + (block-n%block)%block
		if len(bytes.Trim(data[n:span], "\x00")) != 0 {
			break
		}
		body := data[:n]
		data = data[span:]
		dir := h.Typeflag == tar.TypeDir
		name := h.Name
		if dir {
			if n != 0 {
				break
			}
			name = strings.TrimSuffix(name, "/")
		}
		if len(h.Name) > l.pathBytes || strings.Count(name, "/") >= l.components || !portableLockPath(name) {
			break
		}
		// stripTopDir skips root/ but preserves a bare root as a destination.
		if h.Name == root+"/" && dir && !rootSeen {
			rootSeen = true
			continue
		}
		rel, ok := strings.CutPrefix(name, root+"/")
		if !ok {
			break
		}
		member := lockMember{directory: dir}
		if !dir {
			member.executable = h.Mode&0o111 != 0
			if member.executable != (name == p.ExecutableMember) || (rel == "plugin.json" && !lockManifestMatches(body, p)) {
				break
			}
			digest := sha256.Sum256(body)
			member.digest = hex.EncodeToString(digest[:])
		}
		if !idx.add(rel, member) {
			break
		}
	}
	return nil, 0, false
}

func lockManifestMatches(data []byte, p config.WfctlLockSelection) bool {
	if !utf8.Valid(data) {
		return false
	}
	fields, err := rawManifestObject(data)
	var name, version string
	return err == nil && json.Unmarshal(fields["name"], &name) == nil && name == p.Name &&
		json.Unmarshal(fields["version"], &version) == nil && version == p.Version
}

// This profile uses portable ASCII components even on Unix hosts.
var lockComponent = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
var lockDevice = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com[0-9]|lpt[0-9])$`)

func portableLockPath(path string) bool {
	for part := range strings.SplitSeq(path, "/") {
		base, _, _ := strings.Cut(part, ".")
		if !lockComponent.MatchString(part) || strings.HasSuffix(part, ".") || lockDevice.MatchString(base) {
			return false
		}
	}
	return true
}

type lockInventory struct {
	files    map[string]lockMember
	spelling map[string]string
	explicit map[string]bool
}

func newLockInventory() lockInventory {
	return lockInventory{make(map[string]lockMember), make(map[string]string), make(map[string]bool)}
}

// Register each parent to catch file/directory and spelling conflicts in
// either order. An implicit directory can be declared explicitly only once.
func (idx lockInventory) add(name string, item lockMember) bool {
	for path := name; path != ""; {
		key := strings.ToLower(path)
		if key == lockfileInstallMetadataName || (idx.spelling[key] != "" && idx.spelling[key] != path) {
			return false
		}
		old, exists := idx.files[path]
		if exists && !old.directory {
			return false
		}
		if path == name {
			if idx.explicit[path] || (exists && !item.directory) {
				return false
			}
			idx.files[path] = item
			idx.explicit[path] = true
		} else if !exists {
			idx.files[path] = lockMember{directory: true}
		}
		idx.spelling[key] = path
		i := strings.LastIndexByte(path, '/')
		if i < 0 {
			break
		}
		path = path[:i]
	}
	return true
}
