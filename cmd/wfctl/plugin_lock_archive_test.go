package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"maps"
	"testing"

	"github.com/GoCodeAlone/workflow/config"
)

// These are inspector tests only. The 61 combined operation cases remain pending.
func TestInspectLockedArchives414(t *testing.T) {
	// The existing arm64 fixture has four ordinary USTAR members in each
	// archive, each with a single data block, then two end blocks.
	pre, pair := pair414(t, "linux-arm64", "retained-only", "exact")
	if err := pre.admit(); err != nil {
		t.Fatal(err)
	}
	a, b := pair["alpha"].archive, pair["beta"].archive
	data := map[string][]byte{"alpha": bytes.Clone(a), "beta": bytes.Clone(b)}
	limits := lockArchiveLimits{
		selections: 2, compressed: max(len(a), len(b)), compressedSet: len(a) + len(b),
		expanded: 5120, expandedSet: 10240, members: 4, membersSet: 8,
		pathBytes: len("alpha-linux-arm64/config/defaults.json"), components: 3,
	}
	got, err := inspectLockedArchives(pre.plan, data, limits)
	if err != nil || len(got) != 2 {
		t.Fatalf("inclusive limits: %v", err)
	}
	clear(data["alpha"])
	clear(data["beta"])
	for i, p := range pre.plan.Selections() {
		files := pair[p.Name].files
		x := got[i]
		if x.selection != p || x.compressed != string(pair[p.Name].archive) || len(x.inventory) != len(files)+2 {
			t.Fatal("expected ordered, detached buffers and complete inventories")
		}
		for path, hash := range files {
			member := x.inventory[path]
			if member.directory || member.digest != hash || member.executable != (path == p.Name) {
				t.Fatalf("wrong inventory for %s/%s", p.Name, path)
			}
		}
		if !x.inventory["ui"].directory || !x.inventory["config"].directory {
			t.Fatal("missing implied directory")
		}
	}
	data = map[string][]byte{"alpha": a, "beta": b}
	for _, tc := range []struct {
		id   string
		edit func(*lockArchiveLimits)
		want error
	}{
		{"selections", func(l *lockArchiveLimits) { l.selections-- }, errArchivePlan},
		{"compressed", func(l *lockArchiveLimits) { l.compressed-- }, errArchivePlan},
		{"compressed-set", func(l *lockArchiveLimits) { l.compressedSet-- }, errArchivePlan},
		{"expanded", func(l *lockArchiveLimits) { l.expanded-- }, errArchiveInventory},
		{"expanded-set", func(l *lockArchiveLimits) { l.expandedSet-- }, errArchiveInventory},
		{"members", func(l *lockArchiveLimits) { l.members-- }, errArchiveInventory},
		{"members-set", func(l *lockArchiveLimits) { l.membersSet-- }, errArchiveInventory},
		{"path-length", func(l *lockArchiveLimits) { l.pathBytes-- }, errArchiveInventory},
		{"path-depth", func(l *lockArchiveLimits) { l.components-- }, errArchiveInventory},
		{"unset", func(l *lockArchiveLimits) { l.components = 0 }, errArchivePlan},
	} {
		t.Run(tc.id, func(t *testing.T) {
			l := limits
			tc.edit(&l)
			if result, err := inspectLockedArchives(pre.plan, data, l); result != nil || !errors.Is(err, tc.want) {
				t.Fatalf("expected whole-set refusal: %v", err)
			}
		})
	}
	// If inspection started on alpha, even its first block would fail this
	// expansion budget. Beta delivery errors must take precedence.
	limits.expanded = 1
	for _, id := range []string{"missing", "extra", "short", "digest", "over-budget", "over-budget-set"} {
		t.Run(id, func(t *testing.T) {
			input := maps.Clone(data)
			l := limits
			want := errArchiveCapture
			switch id {
			case "missing":
				delete(input, "beta")
			case "extra":
				input["extra"] = a
			case "short":
				input["beta"] = b[:len(b)-1]
			case "digest":
				input["beta"] = make([]byte, len(b))
			case "over-budget":
				l.compressedSet = len(a) + l.compressed + 1
				input["beta"] = append(bytes.Clone(b), make([]byte, l.compressed+1-len(b))...)
				want = errArchiveOverrun
			case "over-budget-set":
				l.compressed++
				input["beta"] = append(bytes.Clone(b), 0)
				want = errArchiveOverrun
			}
			if result, err := inspectLockedArchives(pre.plan, input, l); result != nil || !errors.Is(err, want) {
				t.Fatalf("expected refusal before any expansion: %v", err)
			}
		})
	}
}

func TestLockArchiveExplicitRoot414(t *testing.T) {
	const root = "alpha-linux-amd64"
	p := config.WfctlLockSelection{
		Name: "alpha", InstalledName: "alpha", Version: "1.0.0",
		Role: "plugin", ExecutableMember: root + "/alpha",
	}
	payload := []byte("inert fixture\n")
	manifest := minimalPluginJSON(p.Name, p.Version)
	limits := lockArchiveLimits{members: 3, membersSet: 3, pathBytes: 128, components: 2}
	for _, tc := range []struct {
		id, directory string
		accept        bool
	}{
		{"slash", root + "/", true},
		{"bare", root, false},
	} {
		t.Run(tc.id, func(t *testing.T) {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			if err := tw.WriteHeader(&tar.Header{Name: tc.directory, Typeflag: tar.TypeDir, Mode: 0o755, Format: tar.FormatUSTAR}); err != nil {
				t.Fatal(err)
			}
			addTestTarFile(t, tw, p.ExecutableMember, 0o755, payload)
			addTestTarFile(t, tw, root+"/plugin.json", 0o644, manifest)
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			raw := buf.Bytes()
			if raw[156] != tar.TypeDir || string(bytes.TrimRight(raw[:100], "\x00")) != tc.directory {
				t.Fatal("fixture changed the explicit root header")
			}
			files, count, ok := inspectLockTar(raw, p, limits)
			if !tc.accept {
				if ok || files != nil {
					t.Fatal("bare root directory must refuse the whole archive")
				}
				return
			}
			want := map[string]lockMember{
				p.InstalledName: {executable: true, digest: sha256Hex(payload)},
				"plugin.json":   {digest: sha256Hex(manifest)},
			}
			if !ok || count != 3 || !maps.Equal(files, want) {
				t.Fatal("expected three headers and only the two installed files")
			}
		})
	}
}

func TestLockArchiveProfile414(t *testing.T) {
	for _, path := range []string{"CON", "NUL.txt", "aux", "PRN", "com1", "lpt9.txt", "name:part", "dot.", "space ", "a\\b", ".", "..", "/abs", "a//b", "short~1", "a/COM4", "a/../b"} {
		if portableLockPath(path) {
			t.Errorf("unexpected portable path %q", path)
		}
	}
	for _, kind := range []byte{tar.TypeXHeader, tar.TypeXGlobalHeader, tar.TypeGNULongName, tar.TypeGNULongLink, tar.TypeGNUSparse, tar.TypeSymlink, tar.TypeLink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo} {
		if lockHeaderType(kind) {
			t.Errorf("unsupported raw record %q", kind)
		}
	}
	p := config.WfctlLockSelection{Name: "alpha", Version: "1.0.0"}
	if !lockManifestMatches(minimalPluginJSON(p.Name, p.Version), p) {
		t.Fatal("ordinary fixture manifest refused")
	}
	for _, body := range []string{
		`{"name":"alpha","name":"alpha","version":"1.0.0"}`,
		`{"name":"alpha","Name":"alpha","version":"1.0.0"}`,
		`{"Name":"alpha","version":"1.0.0"}`,
		`{"name":"beta","version":"1.0.0"}`,
		`{"name":"alpha","version":"v1.0.0"}`,
		`{"name":"alpha","version":"1.0.0"} {}`,
	} {
		if lockManifestMatches([]byte(body), p) {
			t.Error("expected exact, unambiguous manifest identity")
		}
	}
}

func TestLockArchiveDestinations414(t *testing.T) {
	for _, pair := range [][2]string{{"ui/a", "ui/a"}, {"ui/a", "UI/b"}, {"ui", "ui/a"}, {"ui/a", "ui"}, {"ui/a", ".WFCTL-INSTALL.JSON"}} {
		index := newLockInventory()
		if !index.add(pair[0], lockMember{}) || index.add(pair[1], lockMember{}) {
			t.Errorf("expected second destination refused for %v", pair)
		}
	}
}

func TestLockArchiveGzip414(t *testing.T) {
	raw := string(loadRetained414(t).Archive)
	for _, data := range []string{raw[:len(raw)-1], raw + " ", raw + raw} {
		if _, ok := expandLockArchive(data, 65536); ok {
			t.Error("expected exactly one complete gzip stream")
		}
	}
}
