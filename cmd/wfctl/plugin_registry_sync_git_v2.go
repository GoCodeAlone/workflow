package main

import (
	"bytes"
	"context"
	"crypto/sha1" // #nosec G505 -- Raw Git object identifier compatibility, not byte authentication; archive/receipt custody uses SHA-256.
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoCodeAlone/workflow/internal/plugincustody"
)

// B2b binds the trusted, clean, single-owner checkout to actual raw Git
// objects. No git add/status, filters, hooks, checkout, branch/ref or normal
// index writes. The strict initial subset is regular SHA-1 tracked files,
// bounded to 2048 files, 1 MiB/file and 16 MiB total. No hostile writer claim.
type registrySyncV2Tracked struct{ mode, sha string }
type registrySyncV2GitOwner struct {
	root, gitDir, objects, gitBinary, manifestRel, tempRoot string
	dirs, tempDirs                                          []registrySyncV2Dir
	config, index                                           registrySyncV2File
	head, headTree, indexDigest                             string
	tracked                                                 map[string]registrySyncV2Tracked
}
type registrySyncV2GitPlan struct {
	ResultTree   string
	ChangedPaths []string
	DiffDigest   string
}

type registrySyncV2BoundedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *registrySyncV2BoundedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.Len() {
		return 0, fmt.Errorf("registry v2 Git output bound exceeded")
	}
	return b.Buffer.Write(p)
}

// Only exact existing local Git queries and owned-scratch tree operations
// may be executed. No caller-controlled subcommand/options or shell are used.
func (g *registrySyncV2GitOwner) allowedCommand(scratch *registrySyncV2GitScratch, args []string) bool {
	if len(args) == 0 {
		return false
	}
	if scratch == nil {
		switch args[0] {
		case "config":
			return slices.Equal(args, []string{"config", "--file", filepath.Join(g.gitDir, "config"), "--no-includes", "--null", "--name-only", "--list"})
		case "rev-parse":
			return slices.Equal(args, []string{"rev-parse", "--show-toplevel"}) ||
				slices.Equal(args, []string{"rev-parse", "--show-object-format"}) ||
				slices.Equal(args, []string{"rev-parse", "HEAD"}) ||
				(registrySyncValidGitSHA(g.head) && slices.Equal(args, []string{"rev-parse", g.head + "^{tree}"}))
		case "ls-tree":
			return registrySyncValidGitSHA(g.head) && slices.Equal(args, []string{"ls-tree", "-r", "-z", g.head})
		case "ls-files":
			return slices.Equal(args, []string{"ls-files", "--stage", "-z"}) ||
				slices.Equal(args, []string{"ls-files", "-v", "-z"}) ||
				slices.Equal(args, []string{"ls-files", "--others", "-z"})
		case "check-attr":
			return registrySyncV2GitSafePath(g.manifestRel) && slices.Equal(args, []string{"check-attr", "-z", "filter", "working-tree-encoding", "--", g.manifestRel})
		}
		return false
	}
	switch args[0] {
	case "read-tree":
		return registrySyncValidGitSHA(g.head) && slices.Equal(args, []string{"read-tree", g.head})
	case "hash-object":
		return slices.Equal(args, []string{"hash-object", "-w", "--no-filters", "--stdin"})
	case "update-index":
		if len(args) != 3 || args[1] != "--cacheinfo" {
			return false
		}
		mode, tail, ok := strings.Cut(args[2], ",")
		sha, name, sep := strings.Cut(tail, ",")
		return ok && sep && (mode == "100644" || mode == "100755") && mode == g.tracked[g.manifestRel].mode && registrySyncValidGitSHA(sha) && name == g.manifestRel
	case "write-tree":
		return len(args) == 1
	case "diff-tree":
		if len(args) < 4 || args[len(args)-1] != "--" || args[len(args)-3] != g.headTree || !registrySyncValidGitSHA(g.headTree) || !registrySyncValidGitSHA(args[len(args)-2]) {
			return false
		}
		tree := args[len(args)-2]
		return slices.Equal(args, []string{"diff-tree", "--no-commit-id", "-r", "--name-only", "-z", "--no-renames", g.headTree, tree, "--"}) ||
			slices.Equal(args, []string{"diff-tree", "--no-commit-id", "-r", "-p", "--binary", "--full-index", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", g.headTree, tree, "--"})
	}
	return false
}

func (g *registrySyncV2GitOwner) command(ctx context.Context, scratch *registrySyncV2GitScratch, input []byte, args ...string) ([]byte, error) {
	if !g.allowedCommand(scratch, args) || !filepath.IsAbs(g.gitBinary) || len(input) > 1<<20 || (len(input) > 0 && args[0] != "hash-object") {
		return nil, fmt.Errorf("registry v2 Git operation not allowlisted")
	}
	var localEnv []string
	if scratch != nil {
		info, err := os.Lstat(scratch.path)
		if err != nil || !info.IsDir() || scratch.attempted || !os.SameFile(scratch.info, info) || filepath.Dir(scratch.path) != g.tempRoot || !registrySyncV2GitDirsMatch(scratch.parents) {
			return nil, errRegistrySyncV2CustodyHold
		}
		localEnv = []string{"GIT_INDEX_FILE=" + filepath.Join(scratch.path, "index"), "GIT_OBJECT_DIRECTORY=" + filepath.Join(scratch.path, "objects"), "GIT_ALTERNATE_OBJECT_DIRECTORIES=" + g.objects}
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	prefix := []string{"-C", g.root, "--literal-pathspecs", "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-c", "core.attributesFile=" + os.DevNull, "-c", "core.autocrlf=false", "-c", "core.safecrlf=false", "-c", "core.untrackedCache=false"}
	cmd := exec.CommandContext(ctx, g.gitBinary, append(prefix, args...)...) // #nosec G204 -- Exact allowlisted local Git arguments, captured absolute binary, no shell; writes only within owned scratch.
	cmd.Env = append(registrySyncV2GitEnvironment(), localEnv...)
	cmd.Stdin = bytes.NewReader(input)
	out := &registrySyncV2BoundedBuffer{limit: 16 << 20}
	cmd.Stdout = out
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("registry v2 bounded Git command failed: %s", args[0])
	}
	return out.Bytes(), nil
}

// A local read operation can otherwise contact a promisor remote on a
// missing object. Deny lazy fetch and all Git transport protocols even
// if an unexpected Git configuration survives the separate preflight.
func registrySyncV2GitEnvironment() []string {
	var env []string
	for _, v := range os.Environ() {
		k, _, _ := strings.Cut(v, "=")
		if !strings.HasPrefix(strings.ToUpper(k), "GIT_") {
			env = append(env, v)
		}
	}
	return append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_ATTR_NOSYSTEM=1", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_REPLACE_OBJECTS=1", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=")
}

func registrySyncV2GitRawSHA(data []byte) string {
	// SHA-1 is the Git repository object identifier, not an authenticity proof.
	h := sha1.New() // #nosec G401 -- Git blob identity only; source, archive, index, diff and manifest receipt byte evidence remains SHA-256.
	_, _ = io.WriteString(h, "blob "+strconv.Itoa(len(data))+"\x00")
	_, _ = h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}
func registrySyncV2GitSafePath(p string) bool {
	return p != "" && p != "." && utf8.ValidString(p) && filepath.IsLocal(p) && path.Clean(p) == p &&
		!strings.ContainsAny(p, "\\\x00\r\n") && p != ".git" && !strings.HasPrefix(p, ".git/")
}

func (g *registrySyncV2GitOwner) authorityMatches() bool {
	for _, d := range g.dirs {
		current, err := os.Lstat(d.path)
		if err != nil || !current.IsDir() || !os.SameFile(d.info, current) {
			return false
		}
	}
	for _, p := range []string{filepath.Join(g.gitDir, "objects", "info", "alternates"), filepath.Join(g.gitDir, "info", "attributes"), filepath.Join(g.gitDir, "commondir")} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			return false
		}
	}
	cfg, err := registrySyncV2ReadFile(filepath.Join(g.gitDir, "config"), false)
	if err != nil || !registrySyncV2SameFile(cfg, g.config) {
		return false
	}
	idx, err := registrySyncV2ReadFile(filepath.Join(g.gitDir, "index"), false)
	return err == nil && registrySyncV2SameFile(idx, g.index)
}

// Git can emit slash-separated paths even when the host's canonical
// filesystem spelling uses another separator. Convert only that separator;
// do not clean, resolve aliases, or fold case in an untrusted Git response.
func registrySyncV2GitTopMatches(root string, top []byte) bool {
	return filepath.FromSlash(strings.TrimSpace(string(top))) == root
}

func captureRegistrySyncV2GitOwner(ctx context.Context, root, plugin string) (*registrySyncV2GitOwner, error) {
	if !validRegistryReportPlugin(plugin) {
		return nil, fmt.Errorf("invalid v2 Git catalog")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	root, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	gitBinary, err := exec.LookPath("git")
	if err != nil || !filepath.IsAbs(gitBinary) {
		return nil, fmt.Errorf("no trusted Git executable on PATH")
	}
	tempRoot, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return nil, err
	}
	rel, err := filepath.Rel(root, tempRoot)
	if err != nil || filepath.IsLocal(rel) {
		return nil, fmt.Errorf("v2 Git scratch must be outside checkout")
	}
	g := &registrySyncV2GitOwner{root: root, gitDir: filepath.Join(root, ".git"), gitBinary: gitBinary, manifestRel: "plugins/" + plugin + "/manifest.json", tempRoot: tempRoot}
	g.objects = filepath.Join(g.gitDir, "objects")
	if strings.ContainsRune(g.objects, os.PathListSeparator) {
		return nil, fmt.Errorf("unsupported v2 Git alternate path")
	}
	dirs, err := registrySyncV2CaptureDirs(filepath.Join(g.objects, "placeholder"))
	if err != nil {
		return nil, err
	}
	g.dirs = dirs
	g.tempDirs, err = registrySyncV2CaptureDirs(filepath.Join(g.tempRoot, "placeholder"))
	if err != nil {
		return nil, err
	}
	g.config, err = registrySyncV2ReadFile(filepath.Join(g.gitDir, "config"), false)
	if err != nil {
		return nil, err
	}
	g.index, err = registrySyncV2ReadFile(filepath.Join(g.gitDir, "index"), false)
	if err != nil {
		return nil, err
	}
	g.indexDigest = "sha256:" + registrySyncSHA256(g.index.data)
	if !g.authorityMatches() {
		return nil, fmt.Errorf("v2 Git local authority changed")
	}
	// Read the exact local config without includes to refuse executable filter
	// drivers and alternate/worktree/sparse configuration before any tree use.
	keys, err := g.command(ctx, nil, nil, "config", "--file", filepath.Join(g.gitDir, "config"), "--no-includes", "--null", "--name-only", "--list")
	if err != nil {
		return nil, err
	}
	for k := range strings.SplitSeq(string(keys), "\x00") {
		k = strings.ToLower(k)
		promisor := strings.HasPrefix(k, "remote.") && (strings.HasSuffix(k, ".promisor") || strings.HasSuffix(k, ".partialclonefilter"))
		if promisor || strings.HasPrefix(k, "filter.") || strings.HasPrefix(k, "include.") || strings.HasPrefix(k, "includeif.") ||
			strings.HasPrefix(k, "extensions.") || k == "core.worktree" || k == "core.sparsecheckout" ||
			k == "core.sparsecheckoutcone" || k == "core.splitindex" || k == "index.sparse" {
			return nil, fmt.Errorf("unsupported v2 Git local configuration")
		}
	}
	top, err := g.command(ctx, nil, nil, "rev-parse", "--show-toplevel")
	if err != nil || !registrySyncV2GitTopMatches(g.root, top) {
		return nil, fmt.Errorf("v2 Git checkout root mismatch")
	}
	format, err := g.command(ctx, nil, nil, "rev-parse", "--show-object-format")
	if err != nil || strings.TrimSpace(string(format)) != "sha1" {
		return nil, fmt.Errorf("v2 Git requires SHA-1 checkout")
	}
	head, err := g.command(ctx, nil, nil, "rev-parse", "HEAD")
	if err != nil {
		return nil, err
	}
	g.head = strings.TrimSpace(string(head))
	base, err := g.command(ctx, nil, nil, "rev-parse", g.head+"^{tree}")
	if err != nil {
		return nil, err
	}
	g.headTree = strings.TrimSpace(string(base))
	if !registrySyncValidGitSHA(g.head) || !registrySyncValidGitSHA(g.headTree) {
		return nil, fmt.Errorf("invalid v2 Git commit/tree identity")
	}
	tree, err := g.command(ctx, nil, nil, "ls-tree", "-r", "-z", g.head)
	if err != nil {
		return nil, err
	}
	g.tracked, err = registrySyncV2ParseTracked(tree, false)
	if err != nil {
		return nil, err
	}
	index, err := g.command(ctx, nil, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	staged, err := registrySyncV2ParseTracked(index, true)
	if err != nil || len(staged) != len(g.tracked) {
		return nil, fmt.Errorf("v2 Git index differs from HEAD")
	}
	for p, want := range g.tracked {
		if staged[p] != want {
			return nil, fmt.Errorf("v2 Git index differs from HEAD")
		}
	}
	if _, ok := g.tracked[g.manifestRel]; !ok {
		return nil, fmt.Errorf("v2 catalog manifest must be committed")
	}
	flags, err := g.command(ctx, nil, nil, "ls-files", "-v", "-z")
	if err != nil {
		return nil, err
	}
	n := 0
	for f := range strings.SplitSeq(string(flags), "\x00") {
		if f == "" {
			continue
		}
		if !strings.HasPrefix(f, "H ") || g.tracked[f[2:]].sha == "" {
			return nil, fmt.Errorf("v2 Git hidden or untracked index flag")
		}
		n++
	}
	if n != len(g.tracked) {
		return nil, fmt.Errorf("invalid v2 Git index flag census")
	}
	attr, err := g.command(ctx, nil, nil, "check-attr", "-z", "filter", "working-tree-encoding", "--", g.manifestRel)
	if err != nil {
		return nil, err
	}
	want := []string{g.manifestRel, "filter", "unspecified", g.manifestRel, "working-tree-encoding", "unspecified", ""}
	fields := strings.Split(string(attr), "\x00")
	if len(fields) != len(want) {
		return nil, fmt.Errorf("unsupported v2 manifest Git attributes")
	}
	for i, v := range fields {
		if v != want[i] {
			return nil, fmt.Errorf("unsupported v2 manifest Git attributes")
		}
	}
	initial, err := g.observe(ctx, nil)
	if err != nil || initial.Tree != g.headTree {
		return nil, fmt.Errorf("v2 Git requires exact clean isolated checkout")
	}
	return g, nil
}

func registrySyncV2ParseTracked(raw []byte, index bool) (map[string]registrySyncV2Tracked, error) {
	out := map[string]registrySyncV2Tracked{}
	if len(raw) == 0 || raw[len(raw)-1] != 0 {
		return nil, fmt.Errorf("empty or malformed v2 Git tracked census")
	}
	for rec := range strings.SplitSeq(string(raw), "\x00") {
		if rec == "" {
			continue
		}
		header, p, ok := strings.Cut(rec, "\t")
		f := strings.Fields(header)
		if !ok || len(f) != 3 || !registrySyncV2GitSafePath(p) || out[p].sha != "" ||
			(f[0] != "100644" && f[0] != "100755") || len(out) >= 2048 {
			return nil, fmt.Errorf("unsupported v2 tracked Git entry")
		}
		sha := f[2]
		if index {
			if f[2] != "0" {
				return nil, fmt.Errorf("v2 Git index has unresolved stage")
			}
			sha = f[1]
		} else if f[1] != "blob" {
			return nil, fmt.Errorf("v2 Git tree contains unsupported entry")
		}
		if !registrySyncValidGitSHA(sha) {
			return nil, fmt.Errorf("invalid v2 tracked Git object identity")
		}
		out[p] = registrySyncV2Tracked{f[0], sha}
	}
	return out, nil
}

func (g *registrySyncV2GitOwner) currentRaw(ctx context.Context, stages []registrySyncV2Staged) ([]byte, error) {
	if !g.authorityMatches() {
		return nil, fmt.Errorf("v2 Git authority changed")
	}
	h, err := g.command(ctx, nil, nil, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(string(h)) != g.head {
		return nil, fmt.Errorf("v2 Git HEAD changed")
	}
	allowed := map[string]bool{}
	for _, s := range stages {
		rel, err := filepath.Rel(g.root, s.path)
		if err != nil {
			return nil, err
		}
		if !filepath.IsLocal(rel) {
			continue
		}
		rel = filepath.ToSlash(rel)
		if path.Dir(rel) != path.Dir(g.manifestRel) || !strings.HasPrefix(path.Base(rel), ".registry-v2-owned-") || g.tracked[rel].sha != "" {
			return nil, fmt.Errorf("unexpected v2 staged path")
		}
		if _, err := os.Lstat(s.path); os.IsNotExist(err) {
			continue
		} else if err != nil || !s.unchanged() {
			return nil, fmt.Errorf("v2 staged owner changed")
		}
		allowed[rel] = true
	}
	untracked, err := g.command(ctx, nil, nil, "ls-files", "--others", "-z")
	if err != nil {
		return nil, err
	}
	for p := range strings.SplitSeq(string(untracked), "\x00") {
		if p == "" {
			continue
		}
		if !allowed[p] {
			return nil, fmt.Errorf("unexpected untracked v2 path")
		}
		delete(allowed, p)
	}
	if len(allowed) != 0 {
		return nil, fmt.Errorf("v2 staged path not in Git census")
	}
	var manifest []byte
	var total int64
	for p, want := range g.tracked {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		full := filepath.Join(g.root, filepath.FromSlash(p))
		if _, err := registrySyncV2CaptureDirs(full); err != nil {
			return nil, err
		}
		file, err := registrySyncV2ReadFile(full, false)
		if err != nil {
			return nil, err
		}
		total += int64(len(file.data))
		if total > 16<<20 || (file.info.Mode().Perm()&0100 != 0) != (want.mode == "100755") {
			return nil, fmt.Errorf("v2 Git raw checkout bound or mode mismatch")
		}
		if p == g.manifestRel {
			manifest = file.data
			continue
		}
		if registrySyncV2GitRawSHA(file.data) != want.sha {
			return nil, fmt.Errorf("unrelated v2 tracked file differs")
		}
	}
	if manifest == nil || !g.authorityMatches() {
		return nil, fmt.Errorf("v2 Git authority changed during read")
	}
	tail, err := g.command(ctx, nil, nil, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(string(tail)) != g.head {
		return nil, fmt.Errorf("v2 Git HEAD changed")
	}
	return manifest, nil
}

type registrySyncV2GitScratch struct {
	path      string
	info      os.FileInfo
	parents   []registrySyncV2Dir
	attempted bool
}

func registrySyncV2GitDirsMatch(dirs []registrySyncV2Dir) bool {
	if len(dirs) == 0 {
		return false
	}
	for _, d := range dirs {
		info, err := os.Lstat(d.path)
		if err != nil || !info.IsDir() || !os.SameFile(info, d.info) {
			return false
		}
	}
	return true
}

func newRegistrySyncV2GitScratch(parent string, parents []registrySyncV2Dir) (*registrySyncV2GitScratch, error) {
	if !filepath.IsAbs(parent) || filepath.Clean(parent) != parent || len(parents) == 0 || parents[0].path != parent || !registrySyncV2GitDirsMatch(parents) {
		return nil, errRegistrySyncV2CustodyHold
	}
	p, err := os.MkdirTemp(parent, "wfctl-registry-v2-index-*")
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(p)
	// Unknown identity after creation or parent drift is not removal authority.
	if err != nil || !info.IsDir() || !registrySyncV2GitDirsMatch(parents) {
		return nil, errRegistrySyncV2CustodyHold
	}
	return &registrySyncV2GitScratch{path: p, info: info, parents: parents}, nil
}

func (s *registrySyncV2GitScratch) cleanup(remove func(string) error) error {
	if s == nil || s.attempted || remove == nil {
		return errRegistrySyncV2CustodyHold
	}
	s.attempted = true
	if !registrySyncV2GitDirsMatch(s.parents) {
		return errRegistrySyncV2CustodyHold
	}
	info, err := os.Lstat(s.path)
	if err != nil || !info.IsDir() || !os.SameFile(s.info, info) {
		return errRegistrySyncV2CustodyHold
	}
	// Trusted single-owner scratch only; no guarantee against adversarial
	// concurrent replacement between the identity check and RemoveAll.
	if err := remove(s.path); err != nil {
		return errRegistrySyncV2CustodyHold
	}
	if _, err := os.Lstat(s.path); !os.IsNotExist(err) || !registrySyncV2GitDirsMatch(s.parents) {
		return errRegistrySyncV2CustodyHold
	}
	return nil
}

// Compute an exact prospective raw tree/diff in owned scratch, without
// touching the checkout index/object database or invoking clean filters.
func (g *registrySyncV2GitOwner) plannedTree(ctx context.Context, manifest []byte) (out registrySyncV2GitPlan, result error) {
	if len(manifest) > 1<<20 || !g.authorityMatches() {
		return out, fmt.Errorf("invalid v2 Git prospective input")
	}
	original := g.tracked[g.manifestRel]
	sha := registrySyncV2GitRawSHA(manifest)
	if sha == original.sha {
		return registrySyncV2GitPlan{ResultTree: g.headTree, ChangedPaths: []string{}, DiffDigest: "sha256:" + registrySyncSHA256(nil)}, nil
	}
	scratch, err := newRegistrySyncV2GitScratch(g.tempRoot, g.tempDirs)
	if err != nil {
		return out, err
	}
	defer func() {
		if err := scratch.cleanup(os.RemoveAll); err != nil {
			out = registrySyncV2GitPlan{}
			result = errRegistrySyncV2CustodyHold
		}
	}()
	objects := filepath.Join(scratch.path, "objects")
	if err := os.Mkdir(objects, 0700); err != nil {
		return out, err
	}
	if _, err := g.command(ctx, scratch, nil, "read-tree", g.head); err != nil {
		return out, err
	}
	blob, err := g.command(ctx, scratch, manifest, "hash-object", "-w", "--no-filters", "--stdin")
	if err != nil || strings.TrimSpace(string(blob)) != sha {
		return out, fmt.Errorf("v2 Git planned blob mismatch")
	}
	if _, err := g.command(ctx, scratch, nil, "update-index", "--cacheinfo", original.mode+","+sha+","+g.manifestRel); err != nil {
		return out, err
	}
	tree, err := g.command(ctx, scratch, nil, "write-tree")
	if err != nil {
		return out, err
	}
	resultTree := strings.TrimSpace(string(tree))
	if !registrySyncValidGitSHA(resultTree) || resultTree == g.headTree {
		return out, fmt.Errorf("v2 Git planned result tree mismatch")
	}
	paths, err := g.command(ctx, scratch, nil, "diff-tree", "--no-commit-id", "-r", "--name-only", "-z", "--no-renames", g.headTree, resultTree, "--")
	if err != nil || string(paths) != g.manifestRel+"\x00" {
		return out, fmt.Errorf("v2 Git planned changed paths mismatch")
	}
	diff, err := g.command(ctx, scratch, nil, "diff-tree", "--no-commit-id", "-r", "-p", "--binary", "--full-index", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", g.headTree, resultTree, "--")
	if err != nil || len(diff) == 0 {
		return out, fmt.Errorf("missing v2 Git planned diff")
	}
	if !g.authorityMatches() {
		return out, fmt.Errorf("v2 Git authority changed during plan")
	}
	return registrySyncV2GitPlan{ResultTree: resultTree, ChangedPaths: []string{g.manifestRel}, DiffDigest: "sha256:" + registrySyncSHA256(diff)}, nil
}
func (g *registrySyncV2GitOwner) observe(ctx context.Context, stages []registrySyncV2Staged) (registrySyncV2GitState, error) {
	manifest, err := g.currentRaw(ctx, stages)
	if err != nil {
		return registrySyncV2GitState{}, err
	}
	plan, err := g.plannedTree(ctx, manifest)
	if err != nil {
		return registrySyncV2GitState{}, err
	}
	head, err := g.command(ctx, nil, nil, "rev-parse", "HEAD")
	if err != nil || strings.TrimSpace(string(head)) != g.head || !g.authorityMatches() {
		return registrySyncV2GitState{}, fmt.Errorf("v2 Git authority changed after tree observation")
	}
	return registrySyncV2GitState{Head: g.head, IndexDigest: g.indexDigest, Tree: plan.ResultTree}, nil
}

// captureTemplatePolicyBase uses the same trusted raw checkout and tracked
// object observation as V2, with a fixed ordinary root policy path. Owned
// staged files are permitted only through the existing exact stage census.
func (g *registrySyncV2GitOwner) captureTemplatePolicyBase(ctx context.Context, stages []registrySyncV2Staged) (plugincustody.RegistryTemplateLocalBase, error) {
	var out plugincustody.RegistryTemplateLocalBase
	tracked, ok := g.tracked[plugincustody.RegistryTemplatePolicyPath]
	if !ok || tracked.mode != "100644" {
		return out, fmt.Errorf("declared template policy must be a tracked regular root file")
	}
	state, err := g.observe(ctx, stages)
	if err != nil || state.Head != g.head || state.Tree != g.headTree || state.IndexDigest != g.indexDigest {
		return out, fmt.Errorf("declared template policy requires exact clean captured Git base")
	}
	policyPath := filepath.Join(g.root, plugincustody.RegistryTemplatePolicyPath)
	if _, err := registrySyncV2CaptureDirs(policyPath); err != nil {
		return out, err
	}
	policy, err := registrySyncV2ReadFile(policyPath, false)
	if err != nil || registrySyncV2GitRawSHA(policy.data) != tracked.sha {
		return out, fmt.Errorf("declared template policy differs from tracked blob")
	}
	state, err = g.observe(ctx, stages)
	if err != nil || state.Head != g.head || state.Tree != g.headTree || state.IndexDigest != g.indexDigest {
		return out, fmt.Errorf("declared template policy Git authority changed")
	}
	again, err := registrySyncV2ReadFile(policyPath, false)
	if err != nil || !registrySyncV2SameFile(again, policy) {
		return out, fmt.Errorf("declared template policy file changed")
	}
	return plugincustody.RegistryTemplateLocalBase{Commit: g.head, Tree: g.headTree, PolicyBlob: tracked.sha, PolicyBytes: bytes.Clone(policy.data)}, nil
}
