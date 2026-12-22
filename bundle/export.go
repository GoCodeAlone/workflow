package bundle

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/GoCodeAlone/workflow/config"
	"gopkg.in/yaml.v3"
)

// wellKnownDirs are directories that are always included in a bundle if they exist.
var wellKnownDirs = []string{"components", "spa", "seed", "plugins"}

// excludedDirs are directories that are never included in a bundle (runtime state).
var excludedDirs = []string{"data"}

// isExcluded returns true if the relative path falls under an excluded directory.
func isExcluded(relPath string) bool {
	first, _, _ := strings.Cut(relPath, "/")
	for _, dir := range excludedDirs {
		if strings.EqualFold(first, dir) {
			return true
		}
	}
	return false
}

// These archive members are generated from authoritative in-memory data.
// Treat case aliases of the names (including a directory with the same name)
// as reserved so an archive cannot overwrite them on a case-folding host.
func isGeneratedBundlePath(relPath string) bool {
	first, _, _ := strings.Cut(relPath, "/")
	return strings.EqualFold(first, "workflow.yaml") || strings.EqualFold(first, "manifest.json")
}

// Export creates a tar.gz bundle from workflow YAML and a trusted local
// operator-selected workspace directory. Use ExportRoot when the workspace
// has already been opened under an authoritative server data directory.
func Export(yamlContent string, workspaceDir string, w io.Writer) error {
	if workspaceDir == "" {
		return ExportRoot(yamlContent, nil, w)
	}
	root, err := os.OpenRoot(workspaceDir)
	if err != nil {
		return fmt.Errorf("open bundle workspace: %w", err)
	}
	defer root.Close()
	return ExportRoot(yamlContent, root, w)
}

// ExportRoot exports only regular files within an already opened workspace.
// A nil root exports workflow YAML alone. Validate and materialize files before
// writing so rejected paths cannot produce a partial manifest or archive.
// The existing import size limits also bound export memory.
func ExportRoot(yamlContent string, root *os.Root, w io.Writer) error {
	if len(yamlContent) > MaxFileSize {
		return fmt.Errorf("workflow YAML exceeds bundle file size limit")
	}
	cfg, _ := config.LoadFromString(yamlContent)
	files := make(map[string][]byte)
	prefixNames := make(map[string]string)
	totalSize := len(yamlContent)
	addFile := func(name string) error {
		if isExcluded(name) || isGeneratedBundlePath(name) {
			return nil
		}
		if _, exists := files[name]; exists {
			return nil
		}
		// Do not normalize case in actual file/manifest paths. Instead reject
		// distinct spellings that would alias on case-insensitive consumers.
		var prefix string
		parts := strings.Split(name, "/")
		for i, part := range parts {
			prefix = path.Join(prefix, part)
			folded := foldBundlePath(prefix)
			if previous, exists := prefixNames[folded]; exists {
				if previous != prefix || i == len(parts)-1 {
					return fmt.Errorf("bundle contains colliding archive paths")
				}
				if _, isFile := files[prefix]; isFile {
					return fmt.Errorf("bundle contains colliding archive paths")
				}
			}
			prefixNames[folded] = prefix
		}
		data, err := readBundleFile(root, name, MaxBundleSize-totalSize)
		if err != nil {
			return err
		}
		totalSize += len(data)
		files[name] = data
		return nil
	}
	collect := func(name string, wellKnown bool) error {
		if isExcluded(name) || isGeneratedBundlePath(name) {
			return nil
		}
		info, err := bundleLstat(root, name)
		if errors.Is(err, fs.ErrNotExist) {
			return nil // optional missing asset references are unchanged
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("bundle references a non-regular file")
			}
			if wellKnown {
				return nil // these have always been directory names
			}
			return addFile(name)
		}
		return fs.WalkDir(root.FS(), name, func(rel string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if isExcluded(rel) || isGeneratedBundlePath(rel) {
				if entry.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if entry.IsDir() {
				return nil
			}
			if !entry.Type().IsRegular() {
				return fmt.Errorf("bundle contains a non-regular file")
			}
			return addFile(rel)
		})
	}
	if root != nil {
		for _, dir := range wellKnownDirs {
			if err := collect(dir, true); err != nil {
				return err
			}
		}
		if cfg != nil {
			for _, reference := range ScanReferencedPaths(cfg) {
				name, err := bundleRelativePath(reference)
				if err != nil {
					return err
				}
				if err := collect(name, false); err != nil {
					return err
				}
			}
		}
	}

	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	manifest := Manifest{Version: BundleFormatVersion, Name: extractName(yamlContent)}
	if cfg != nil {
		manifest.Requires = cfg.Requires
	}
	manifest.Files = append([]string{"workflow.yaml"}, names...)
	manifestJSON, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal manifest: %w", err)
	}
	if len(manifestJSON) > MaxFileSize || len(manifestJSON) > MaxBundleSize-totalSize {
		return fmt.Errorf("bundle exceeds size limit")
	}

	gw := gzip.NewWriter(w)
	tw := tar.NewWriter(gw)
	if err := writeToTar(tw, "manifest.json", manifestJSON); err != nil {
		return err
	}
	if err := writeToTar(tw, "workflow.yaml", []byte(yamlContent)); err != nil {
		return err
	}
	for _, name := range names {
		if err := writeToTar(tw, name, files[name]); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gw.Close()
}

// bundleRelativePath requires relative, portable archive names; reject a
// parent component before cleaning so it cannot disguise an excluded path.
func bundleRelativePath(reference string) (string, error) {
	name := filepath.ToSlash(reference)
	if !filepath.IsLocal(reference) || strings.ContainsAny(name, "\\:") {
		return "", fmt.Errorf("bundle requires relative workspace paths")
	}
	for _, segment := range strings.Split(name, "/") {
		if segment == ".." || (segment != "." && strings.HasSuffix(segment, ".")) || strings.HasSuffix(segment, " ") {
			return "", fmt.Errorf("bundle requires relative workspace paths")
		}
	}
	return path.Clean(name), nil
}

// foldBundlePath canonicalizes Unicode simple-fold equivalence only for
// collision detection. Actual archive entries retain their original spelling.
func foldBundlePath(name string) string {
	return strings.Map(func(r rune) rune {
		folded := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			folded = min(folded, next)
		}
		return folded
	}, name)
}

// bundleLstat rejects symlinks in configured path components. All subsequent
// opens are also descriptor-relative, which prevents an escaping symlink
// introduced concurrently from resolving outside the workspace.
func bundleLstat(root *os.Root, name string) (fs.FileInfo, error) {
	var prefix string
	var info fs.FileInfo
	for _, segment := range strings.Split(name, "/") {
		prefix = path.Join(prefix, segment)
		var err error
		info, err = root.Lstat(prefix)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("bundle does not include symlinks")
		}
	}
	return info, nil
}

func readBundleFile(root *os.Root, name string, remaining int) ([]byte, error) {
	// Revalidate names yielded by the directory traversal for portability.
	normalized, err := bundleRelativePath(name)
	if err != nil || normalized != name {
		return nil, fmt.Errorf("invalid bundle archive name")
	}
	// Pin each parent directory by descriptor and compare its identity with
	// the original lstat result. Checking only the final path would permit
	// an internal symlink substitution between checks (e.g. into data/).
	parent := root
	defer func() {
		// The caller owns root. Close only the descriptor opened here.
		if parent != root {
			parent.Close()
		}
	}()
	segments := strings.Split(name, "/")
	for _, component := range segments[:len(segments)-1] {
		dirInfo, err := parent.Lstat(component)
		if err != nil || !dirInfo.IsDir() {
			return nil, fmt.Errorf("invalid bundle directory")
		}
		child, err := parent.OpenRoot(component)
		if err != nil {
			return nil, err
		}
		actualDir, err := child.Stat(".")
		if err != nil || !actualDir.IsDir() || !os.SameFile(dirInfo, actualDir) {
			child.Close()
			return nil, fmt.Errorf("bundle directory changed during export")
		}
		// The verified child remains pinned independently of its parent.
		if parent != root {
			parent.Close()
		}
		parent = child
	}
	leaf := segments[len(segments)-1]
	info, err := parent.Lstat(leaf)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("bundle contains a non-regular file")
	}
	limit := min(MaxFileSize, remaining)
	if info.Size() > int64(limit) {
		return nil, fmt.Errorf("bundle exceeds size limit")
	}
	f, err := openBundleFile(parent, leaf)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	actual, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !actual.Mode().IsRegular() || !os.SameFile(info, actual) {
		return nil, fmt.Errorf("bundle file changed during export")
	}
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, fmt.Errorf("bundle exceeds size limit")
	}
	return data, nil
}

// extractName attempts to pull a workflow name from the YAML content.
// It checks for a top-level "name" field first, then falls back to parsing
// the first comment line (e.g., "# Chat Platform - Monolith Configuration").
func extractName(yamlContent string) string {
	var raw map[string]any
	if err := yaml.Unmarshal([]byte(yamlContent), &raw); err == nil {
		if name, ok := raw["name"].(string); ok && name != "" {
			return name
		}
	}

	// Try to extract from first comment line
	for _, line := range strings.Split(yamlContent, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			comment := strings.TrimSpace(strings.TrimPrefix(line, "#"))
			// Strip common suffixes like " - Configuration", " - Monolith Configuration"
			if idx := strings.Index(comment, " - "); idx > 0 {
				comment = comment[:idx]
			}
			if comment != "" {
				return comment
			}
		}
		if line != "" && !strings.HasPrefix(line, "#") {
			break // stop at first non-comment, non-empty line
		}
	}

	return "workflow"
}

func writeToTar(tw *tar.Writer, name string, data []byte) error {
	hdr := &tar.Header{
		Name: name,
		Mode: 0644,
		Size: int64(len(data)),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("write tar header for %s: %w", name, err)
	}
	if _, err := tw.Write(data); err != nil {
		return fmt.Errorf("write tar data for %s: %w", name, err)
	}
	return nil
}
