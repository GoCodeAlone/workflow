package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func registryV2CommitGitFixture(t *testing.T, f *registryV2LocalFixture) {
	t.Helper()
	registryReportGit(t, f.root, "init", "-q")
	registryV2FixtureWrite(t, filepath.Join(f.root, "README.md"), []byte("fixture README\n"))
	registryV2FixtureWrite(t, filepath.Join(f.root, ".gitignore"), []byte("ignored.txt\n"))
	registryReportGit(t, f.root, "add", "--", "plugins", "README.md", ".gitignore")
	registryReportGit(t, f.root, "-c", "user.name=Registry Fixture", "-c", "user.email=registry@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath="+os.DevNull, "commit", "-q", "-m", "fixture")
}
func registryV2GitFixtureEditCommit(t *testing.T, f *registryV2LocalFixture, name string, data []byte) {
	t.Helper()
	registryV2FixtureWrite(t, filepath.Join(f.root, name), data)
	registryReportGit(t, f.root, "add", "--", name)
	registryReportGit(t, f.root, "-c", "user.name=Registry Fixture", "-c", "user.email=registry@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath="+os.DevNull, "commit", "-q", "-m", "fixture edit")
}
func registryV2GitWithIndex(t *testing.T, root, index string, args ...string) []byte {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", root, "--literal-pathspecs"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_INDEX_FILE="+index, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_OPTIONAL_LOCKS=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("synthetic Git fixture %v: %v", args, err)
	}
	return out
}
func TestRegistryV2GitOwnerRealFileCustody(t *testing.T) {
	f := registryV2LocalFixtureNew(t, false, false)
	registryV2CommitGitFixture(t, f)
	g, err := captureRegistrySyncV2GitOwner(t.Context(), f.root, "github")
	if err != nil {
		t.Fatal(err)
	}
	indexBefore, err := os.ReadFile(filepath.Join(f.root, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(string(registryReportGit(t, f.root, "rev-parse", "HEAD^{tree}")))
	if g.headTree != base {
		t.Fatal("base mismatch")
	}
	plan, err := g.plannedTree(t.Context(), f.after)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.ChangedPaths) != 1 || plan.ChangedPaths[0] != "plugins/github/manifest.json" || plan.ResultTree == base {
		t.Fatal("invalid planned tree")
	}
	f.op.BaseTree = base
	f.op.ResultTree = plan.ResultTree
	f.op.ChangedPaths = plan.ChangedPaths
	f.op.DiffDigest = plan.DiffDigest
	f.receipt, err = encodeRegistrySyncOperationV2(f.op)
	if err != nil {
		t.Fatal(err)
	}
	c, err := captureRegistrySyncV2LocalFiles(t.Context(), f.root, "github", f.reportPath, g.observe)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.commit(t.Context(), f.after, f.receipt, os.Rename); err != nil {
		t.Fatal(err)
	}
	f.assertFiles(t, f.after, f.receipt)
	// Independently materialize a normal isolated index in this deliberately
	// filter-free synthetic Git fixture, without changing the real index.
	fixtureIndex := filepath.Join(t.TempDir(), "index")
	registryV2GitWithIndex(t, f.root, fixtureIndex, "read-tree", "HEAD")
	registryV2GitWithIndex(t, f.root, fixtureIndex, "add", "--", g.manifestRel)
	actual := strings.TrimSpace(string(registryV2GitWithIndex(t, f.root, fixtureIndex, "write-tree")))
	if actual != plan.ResultTree {
		t.Fatal("actual checkout result tree mismatch")
	}
	diff := registryReportGit(t, f.root, "diff-tree", "--no-commit-id", "-r", "-p", "--binary", "--full-index", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", base, actual, "--")
	if plan.DiffDigest != "sha256:"+registrySyncSHA256(diff) {
		t.Fatal("actual Git diff mismatch")
	}
	indexAfter, err := os.ReadFile(filepath.Join(f.root, ".git", "index"))
	if err != nil || !bytes.Equal(indexBefore, indexAfter) || strings.TrimSpace(string(registryReportGit(t, f.root, "rev-parse", "HEAD"))) != g.head {
		t.Fatal("real index/HEAD changed")
	}
}
func TestRegistryV2GitOwnerRefusesUnsafeCapture(t *testing.T) {
	for _, name := range []string{"dirty manifest", "dirty unrelated file", "ignored untracked file", "staged unrelated file", "manifest symlink", "manifest parent symlink", "filter driver", "filter attribute", "encoding attribute", "hidden index flag", "promisor config", "mixed-case promisor config", "partial clone filter config"} {
		t.Run(name, func(t *testing.T) {
			f := registryV2LocalFixtureNew(t, false, false)
			registryV2CommitGitFixture(t, f)
			marker := filepath.Join(t.TempDir(), "unexpected-filter")
			switch name {
			case "dirty manifest":
				registryV2FixtureWrite(t, f.manifestPath, f.after)
			case "dirty unrelated file":
				registryV2FixtureWrite(t, filepath.Join(f.root, "README.md"), []byte("changed README\n"))
			case "ignored untracked file":
				registryV2FixtureWrite(t, filepath.Join(f.root, "ignored.txt"), []byte("ignored"))
			case "staged unrelated file":
				registryV2FixtureWrite(t, filepath.Join(f.root, "README.md"), []byte("changed README\n"))
				registryReportGit(t, f.root, "add", "--", "README.md")
			case "manifest symlink":
				if err := os.Remove(f.manifestPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(f.root, "README.md"), f.manifestPath); err != nil {
					t.Fatal(err)
				}
			case "manifest parent symlink":
				dir := filepath.Dir(f.manifestPath)
				displaced := dir + ".displaced"
				if err := os.Rename(dir, displaced); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(displaced, dir); err != nil {
					t.Fatal(err)
				}
			case "filter driver":
				registryV2GitFixtureEditCommit(t, f, ".gitattributes", []byte("plugins/github/manifest.json filter=fixture\n"))
				registryReportGit(t, f.root, "config", "filter.fixture.clean", "touch "+marker+"; cat")
			case "filter attribute":
				registryV2GitFixtureEditCommit(t, f, ".gitattributes", []byte("plugins/github/manifest.json filter=fixture\n"))
			case "encoding attribute":
				registryV2GitFixtureEditCommit(t, f, ".gitattributes", []byte("plugins/github/manifest.json working-tree-encoding=UTF-16\n"))
			case "hidden index flag":
				registryReportGit(t, f.root, "update-index", "--assume-unchanged", "--", "README.md")
			case "promisor config":
				// Only inert local configuration, no remote URL or fetch.
				registryReportGit(t, f.root, "config", "remote.fixture.promisor", "true")
			case "mixed-case promisor config":
				registryReportGit(t, f.root, "config", "remote.Fixture.PrOmIsOr", "false")
			case "partial clone filter config":
				registryReportGit(t, f.root, "config", "remote.fixture.partialCloneFilter", "blob:none")
			}
			if _, err := captureRegistrySyncV2GitOwner(t.Context(), f.root, "github"); err == nil {
				t.Fatal("unsafe capture accepted")
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatal("filter marker unexpectedly created")
			}
		})
	}
}
func TestRegistryV2GitOwnerRefusesObservedDrift(t *testing.T) {
	for _, name := range []string{"HEAD", "index", "untracked", "unrelated raw file", "local config", "same-byte index replacement"} {
		t.Run(name, func(t *testing.T) {
			f := registryV2LocalFixtureNew(t, false, false)
			registryV2CommitGitFixture(t, f)
			g, err := captureRegistrySyncV2GitOwner(t.Context(), f.root, "github")
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "HEAD":
				registryV2GitFixtureEditCommit(t, f, "README.md", []byte("new head\n"))
			case "index":
				registryV2FixtureWrite(t, filepath.Join(f.root, "README.md"), []byte("staged drift\n"))
				registryReportGit(t, f.root, "add", "--", "README.md")
			case "untracked":
				registryV2FixtureWrite(t, filepath.Join(f.root, "unknown"), []byte("new"))
			case "unrelated raw file":
				registryV2FixtureWrite(t, filepath.Join(f.root, "README.md"), []byte("changed README\n"))
			case "local config":
				registryReportGit(t, f.root, "config", "user.name", "Other")
			case "same-byte index replacement":
				p := filepath.Join(f.root, ".git", "index")
				data, err := os.ReadFile(p)
				if err != nil {
					t.Fatal(err)
				}
				registryV2FixtureWrite(t, p+".replacement", data)
				if err := os.Rename(p+".replacement", p); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := g.observe(t.Context(), nil); err == nil {
				t.Fatal("actual observed Git drift accepted")
			}
		})
	}
}
func TestRegistryV2GitOwnerExactStageAllowlistAndEnvironment(t *testing.T) {
	f := registryV2LocalFixtureNew(t, false, false)
	registryV2CommitGitFixture(t, f)
	marker := filepath.Join(t.TempDir(), "marker")
	// Local fsmonitor is explicitly disabled by the observer; no Git hooks or
	// ambient env-supplied clean filters may execute.
	script := filepath.Join(t.TempDir(), "fsmonitor")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n: > \""+marker+"\"\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	registryReportGit(t, f.root, "config", "core.fsmonitor", script)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(t.TempDir(), "fake-index"))
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "filter.fixture.clean")
	t.Setenv("GIT_CONFIG_VALUE_0", "touch "+marker+"; cat")
	t.Setenv("GIT_NO_LAZY_FETCH", "0")
	t.Setenv("GIT_ALLOW_PROTOCOL", "file:https:ssh")
	environment := registrySyncV2GitEnvironment()
	seen := map[string]string{}
	counts := map[string]int{}
	for _, entry := range environment {
		key, value, ok := strings.Cut(entry, "=")
		if ok && strings.HasPrefix(strings.ToUpper(key), "GIT_") {
			seen[key] = value
			counts[key]++
		}
	}
	if seen["GIT_NO_LAZY_FETCH"] != "1" || counts["GIT_NO_LAZY_FETCH"] != 1 || seen["GIT_ALLOW_PROTOCOL"] != "" || counts["GIT_ALLOW_PROTOCOL"] != 1 ||
		counts["GIT_INDEX_FILE"] != 0 || counts["GIT_CONFIG_COUNT"] != 0 || counts["GIT_CONFIG_KEY_0"] != 0 || counts["GIT_CONFIG_VALUE_0"] != 0 {
		t.Fatal("Git subprocess environment did not deny ambient transport or config")
	}
	g, err := captureRegistrySyncV2GitOwner(t.Context(), f.root, "github")
	if err != nil {
		t.Fatal(err)
	}
	before, err := registrySyncV2ReadFile(f.manifestPath, false)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := registrySyncV2Stage(f.manifestPath, []byte("fixture staged bytes"), before.info.Mode(), before.security)
	if err != nil {
		t.Fatal(err)
	}
	defer stage.cleanup(os.Remove)
	if _, err := g.observe(t.Context(), []registrySyncV2Staged{stage}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.observe(t.Context(), nil); err == nil {
		t.Fatal("unowned untracked stage accepted")
	}
	if err := os.Rename(stage.path, stage.path+".displaced"); err != nil {
		t.Fatal(err)
	}
	registryV2FixtureWrite(t, stage.path, []byte("foreign stage"))
	if _, err := g.observe(t.Context(), []registrySyncV2Staged{stage}); err == nil {
		t.Fatal("foreign stage replacement accepted")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("ambient marker created")
	}
}

func TestRegistryV2GitOwnerParseCensusRefusesInvalid(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, raw := range []string{
		"100644 blob " + sha + "\t../escape\x00",
		"120000 blob " + sha + "\tsymlink\x00",
		"160000 commit " + sha + "\tsubmodule\x00",
		"100644 blob " + sha + "\tfile\x00100644 blob " + sha + "\tfile\x00",
		"100644 blob " + sha + "\tfile",
	} {
		if _, err := registrySyncV2ParseTracked([]byte(raw), false); err == nil {
			t.Fatal("invalid tracked census accepted")
		}
	}
	if _, err := registrySyncV2ParseTracked([]byte("100644 "+sha+" 1\tfile\x00"), true); err == nil {
		t.Fatal("unmerged index stage accepted")
	}
}

func TestRegistryV2GitScratchExactCleanup(t *testing.T) {
	for _, name := range []string{"clean removal", "replaced scratch", "replaced parent", "removal refusal", "not removed"} {
		t.Run(name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			parent := filepath.Join(root, "parent")
			if err := os.Mkdir(parent, 0700); err != nil {
				t.Fatal(err)
			}
			parents, err := registrySyncV2CaptureDirs(filepath.Join(parent, "placeholder"))
			if err != nil {
				t.Fatal(err)
			}
			scratch, err := newRegistrySyncV2GitScratch(parent, parents)
			if err != nil {
				t.Fatal(err)
			}
			owned := []byte("owned fixture bytes")
			registryV2FixtureWrite(t, filepath.Join(scratch.path, "payload"), owned)
			want := owned
			switch name {
			case "replaced scratch":
				if err := os.Rename(scratch.path, scratch.path+".displaced"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(scratch.path, 0700); err != nil {
					t.Fatal(err)
				}
				want = []byte("foreign scratch")
				registryV2FixtureWrite(t, filepath.Join(scratch.path, "payload"), want)
			case "replaced parent":
				if err := os.Rename(parent, parent+".displaced"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(parent, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(scratch.path, 0700); err != nil {
					t.Fatal(err)
				}
				want = []byte("foreign parent")
				registryV2FixtureWrite(t, filepath.Join(scratch.path, "payload"), want)
			}
			before, err := os.Stat(scratch.path)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			remove := func(p string) error {
				calls++
				if name == "removal refusal" {
					return errors.New("synthetic removal refusal")
				}
				if name == "not removed" {
					return nil
				}
				return os.RemoveAll(p)
			}
			err = scratch.cleanup(remove)
			if name == "clean removal" {
				if err != nil || calls != 1 {
					t.Fatalf("clean scratch removal failed: %v", err)
				}
				if _, err := os.Lstat(scratch.path); !os.IsNotExist(err) {
					t.Fatal("scratch still exists")
				}
			} else {
				wantCalls := 1
				if name == "replaced scratch" || name == "replaced parent" {
					wantCalls = 0
				}
				if !errors.Is(err, errRegistrySyncV2CustodyHold) || calls != wantCalls {
					t.Fatalf("unknown scratch custody not held: %v calls=%d", err, calls)
				}
				info, err := os.Stat(scratch.path)
				if err != nil || !os.SameFile(before, info) {
					t.Fatal("retained directory identity changed")
				}
				got, err := os.ReadFile(filepath.Join(scratch.path, "payload"))
				if err != nil || !bytes.Equal(got, want) {
					t.Fatal("retained scratch bytes changed")
				}
			}
			callsBefore := calls
			if err := scratch.cleanup(remove); !errors.Is(err, errRegistrySyncV2CustodyHold) || calls != callsBefore {
				t.Fatal("scratch removal retry allowed")
			}
		})
	}
}

// Exercise the exact private command allowlist without executing any refused
// command, including remote/ref, filter and normal-index write operations.
func TestRegistryV2GitCommandAllowlist(t *testing.T) {
	g := &registrySyncV2GitOwner{gitDir: "/fixture/.git", head: strings.Repeat("a", 40), headTree: strings.Repeat("b", 40), manifestRel: "plugins/github/manifest.json"}
	g.tracked = map[string]registrySyncV2Tracked{g.manifestRel: {mode: "100644", sha: strings.Repeat("c", 40)}}
	scratch := &registrySyncV2GitScratch{}
	result := strings.Repeat("d", 40)
	for _, c := range []struct {
		scratch *registrySyncV2GitScratch
		args    []string
	}{
		{nil, []string{"config", "--file", filepath.Join(g.gitDir, "config"), "--no-includes", "--null", "--name-only", "--list"}},
		{nil, []string{"rev-parse", "HEAD"}},
		{nil, []string{"rev-parse", g.head + "^{tree}"}},
		{nil, []string{"ls-tree", "-r", "-z", g.head}},
		{nil, []string{"ls-files", "--others", "-z"}},
		{nil, []string{"check-attr", "-z", "filter", "working-tree-encoding", "--", g.manifestRel}},
		{scratch, []string{"read-tree", g.head}},
		{scratch, []string{"hash-object", "-w", "--no-filters", "--stdin"}},
		{scratch, []string{"update-index", "--cacheinfo", "100644," + result + "," + g.manifestRel}},
		{scratch, []string{"write-tree"}},
		{scratch, []string{"diff-tree", "--no-commit-id", "-r", "--name-only", "-z", "--no-renames", g.headTree, result, "--"}},
		{scratch, []string{"diff-tree", "--no-commit-id", "-r", "-p", "--binary", "--full-index", "--no-renames", "--no-ext-diff", "--no-textconv", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", g.headTree, result, "--"}},
	} {
		if !g.allowedCommand(c.scratch, c.args) {
			t.Fatalf("required exact operation refused: %s", c.args[0])
		}
	}
	for _, c := range []struct {
		scratch *registrySyncV2GitScratch
		args    []string
	}{
		{nil, nil},
		{nil, []string{"push"}},
		{scratch, []string{"fetch"}},
		{scratch, []string{"tag", "v1.2.3"}},
		{nil, []string{"config", "--global", "user.name", "foreign"}},
		{nil, []string{"config", "--file", "/foreign/config", "--no-includes", "--null", "--name-only", "--list"}},
		{nil, []string{"rev-parse", "refs/heads/foreign"}},
		{nil, []string{"ls-files", "--others", "--exclude-standard", "-z"}},
		{nil, []string{"check-attr", "-z", "filter", "working-tree-encoding", "--", "foreign"}},
		{nil, []string{"read-tree", g.head}},
		{nil, []string{"hash-object", "-w", "--no-filters", "--stdin"}},
		{scratch, []string{"hash-object", "-w", "--path=" + g.manifestRel, "--stdin"}},
		{scratch, []string{"update-index", "--cacheinfo", "100644," + result + ",foreign"}},
		{scratch, []string{"update-index", "--cacheinfo", "100755," + result + "," + g.manifestRel}},
		{scratch, []string{"diff-tree", "--ext-diff", g.headTree, result, "--"}},
	} {
		if g.allowedCommand(c.scratch, c.args) {
			t.Fatal("untrusted Git command admitted")
		}
	}
}

func TestRegistryV2GitOwnerNativeTopLevelSpelling(t *testing.T) {
	f := registryV2LocalFixtureNew(t, false, false)
	registryV2CommitGitFixture(t, f)
	root, err := filepath.Abs(f.root)
	if err != nil {
		t.Fatal(err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	// Actual Git output on the host, not a fabricated alternative root.
	top := registryReportGit(t, f.root, "rev-parse", "--show-toplevel")
	if !registrySyncV2GitTopMatches(root, top) {
		t.Fatal("actual Git top-level is not the canonical checkout spelling")
	}
	g, err := captureRegistrySyncV2GitOwner(t.Context(), f.root, "github")
	if err != nil || g.root != root || !g.authorityMatches() {
		t.Fatalf("native Git root capture refused: %v", err)
	}
	if !registrySyncV2GitTopMatches(root, []byte(filepath.ToSlash(root)+"\n")) ||
		!registrySyncV2GitTopMatches(root, []byte(root+"\n")) {
		t.Fatal("separator-only conversion changed canonical root")
	}
	foreign, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if registrySyncV2GitTopMatches(root, []byte(filepath.ToSlash(foreign)+"\n")) ||
		registrySyncV2GitTopMatches(root, []byte(filepath.ToSlash(root)+"/.\n")) ||
		registrySyncV2GitTopMatches(root, []byte(filepath.ToSlash(root)+"/../"+filepath.Base(root)+"\n")) {
		t.Fatal("foreign or noncanonical root admitted")
	}
	// Preserve case-exact spelling even on a case-insensitive filesystem.
	if alias := strings.ToUpper(root); alias != root && registrySyncV2GitTopMatches(root, []byte(filepath.ToSlash(alias)+"\n")) {
		t.Fatal("case alias admitted")
	}
}
