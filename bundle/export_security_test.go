package bundle

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func exportWithRef(ref string) string {
	return fmt.Sprintf("name: synthetic\nmodules:\n  - name: asset\n    type: static.fileserver\n    config:\n      root: %q\nworkflows: {}\ntriggers: {}\n", ref)
}

func TestExportRejectsEscapingReferences(t *testing.T) {
	parent := t.TempDir()
	workspace := filepath.Join(parent, "workspace")
	if err := os.Mkdir(workspace, 0700); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(parent, "outside.txt")
	if err := os.WriteFile(external, []byte("synthetic-external-marker"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"../outside.txt", external, "C:/outside.txt", "../workspace/../outside.txt"} {
		t.Run(ref, func(t *testing.T) {
			var out bytes.Buffer
			if err := Export(exportWithRef(ref), workspace, &out); err == nil {
				t.Error("unsafe reference accepted")
			}
			if out.Len() != 0 {
				t.Error("failed validation must not write a partial archive")
			}
		})
	}
}

func TestExportRejectsSymlinkFilesAndDirectories(t *testing.T) {
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "outside.txt"), []byte("synthetic-external-marker"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, link, target, ref string }{
		{"explicit file", "linked.txt", filepath.Join(outside, "outside.txt"), "linked.txt"},
		{"directory", "linked", outside, "linked"},
		{"intermediate", "linked", outside, "linked/outside.txt"},
		{"implicit directory", "components", outside, "missing.txt"},
		{"implicit file", "components/linked.txt", filepath.Join(outside, "outside.txt"), "missing.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			link := filepath.Join(workspace, tc.link)
			if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tc.target, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			var out bytes.Buffer
			if err := Export(exportWithRef(tc.ref), workspace, &out); err == nil {
				t.Error("unsafe symlink accepted")
			}
			if out.Len() != 0 {
				t.Error("failed validation must not write archive bytes")
			}
		})
	}
}

func TestExportManifestMatchesRegularNestedFiles(t *testing.T) {
	root := t.TempDir()
	for rel, content := range map[string]string{"assets/deep/site.txt": "nested", "components/comp.go": "component", "data/runtime.db": "runtime", "workflow.yaml": "old-in-file", "manifest.json": "old-manifest"} {
		f := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(f), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	yaml := exportWithRef(".")
	var out bytes.Buffer
	if err := Export(yaml, root, &out); err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(&out)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	files := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, exists := files[h.Name]; exists {
			t.Fatalf("duplicate archive member %s", h.Name)
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		files[h.Name] = string(b)
	}
	if files["workflow.yaml"] != yaml || files["assets/deep/site.txt"] != "nested" || files["components/comp.go"] != "component" {
		t.Fatalf("missing authorized nested content")
	}
	if _, exists := files["data/runtime.db"]; exists {
		t.Fatal("runtime data included")
	}
	var manifest Manifest
	if err := json.Unmarshal([]byte(files["manifest.json"]), &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Version != BundleFormatVersion {
		t.Fatal("manifest version changed")
	}
	if len(manifest.Files) != len(files)-1 {
		t.Fatal("manifest entries do not match archive")
	}
	for _, name := range manifest.Files {
		if _, exists := files[name]; !exists {
			t.Fatalf("manifest references missing member %q", name)
		}
	}
}

func TestExportRejectsOversizedFileBeforeWritingArchive(t *testing.T) {
	workspace := t.TempDir()
	file, err := os.Create(filepath.Join(workspace, "oversized"))
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(MaxFileSize + 1); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Export(exportWithRef("oversized"), workspace, &out); err == nil {
		t.Fatal("oversized file accepted")
	}
	if out.Len() != 0 {
		t.Fatal("oversized file produced archive bytes")
	}
}

func TestExportRejectsRuntimeAndReservedCaseAliases(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "data", "runtime.db"), []byte("synthetic-runtime-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	// Always create the uppercase spelling too, including on case-sensitive filesystems.
	if err := os.MkdirAll(filepath.Join(root, "DATA"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "DATA", "runtime.db"), []byte("synthetic-runtime-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "MANIFEST.JSON"), []byte("synthetic-reserved-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "Workflow.YAML"), []byte("synthetic-reserved-secret"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "MiXeD"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "MiXeD", "Site.TXT"), []byte("authorized"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"DATA/runtime.db", "MANIFEST.JSON", "Workflow.YAML", "."} {
		t.Run(ref, func(t *testing.T) {
			var out bytes.Buffer
			if err := Export(exportWithRef(ref), root, &out); err != nil {
				t.Fatal(err)
			}
			gz, err := gzip.NewReader(&out)
			if err != nil {
				t.Fatal(err)
			}
			defer gz.Close()
			tr := tar.NewReader(gz)
			mixed := false
			for {
				h, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				b, err := io.ReadAll(tr)
				if err != nil {
					t.Fatal(err)
				}
				if bytes.Contains(b, []byte("synthetic-runtime-secret")) || bytes.Contains(b, []byte("synthetic-reserved-secret")) {
					t.Fatal("case alias disclosed excluded content")
				}
				if h.Name == "MiXeD/Site.TXT" && string(b) == "authorized" {
					mixed = true
				}
			}
			if ref == "." && !mixed {
				t.Fatal("legitimate mixed-case path was altered or lost")
			}
		})
	}
}

func TestExportRejectsCaseFoldPathCollisionsAndWindowsAliases(t *testing.T) {
	root := t.TempDir()
	for _, rel := range []string{"A/x", "a/y", "same/File", "same/file"} {
		f := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(f), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("synthetic"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	twoRefs := func(a, b string) string {
		return fmt.Sprintf("modules:\n  - name: a\n    type: static.fileserver\n    config:\n      root: %q\n  - name: b\n    type: static.fileserver\n    config:\n      root: %q\nworkflows: {}\ntriggers: {}\n", a, b)
	}
	for _, tc := range []struct{ name, yaml string }{
		{"directory prefix", twoRefs("A/x", "a/y")},
		{"leaf", twoRefs("same/File", "same/file")},
		{"trailing dot", exportWithRef("A./x")},
		{"trailing space", exportWithRef("A /x")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			if err := Export(tc.yaml, root, &out); err == nil || out.Len() != 0 {
				t.Error("unsafe archive name or case-fold collision accepted")
			}
		})
	}
}

func TestExportRejectsInvalidWorkspaceAndOversizedYAML(t *testing.T) {
	for _, tc := range []struct{ name, yaml, workspace, want string }{
		{"missing workspace", exportWithRef("."), filepath.Join(t.TempDir(), "missing"), "open bundle workspace"},
		{"oversized workflow", strings.Repeat("x", MaxFileSize+1), "", "workflow YAML exceeds bundle file size limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			err := Export(tc.yaml, tc.workspace, &out)
			if err == nil || !strings.Contains(err.Error(), tc.want) || out.Len() != 0 {
				t.Fatalf("invalid export: err=%v archive bytes=%d", err, out.Len())
			}
		})
	}
}

func TestExportRejectsUnsafeNamesDiscoveredDuringWalk(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "components"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "components", "unsafe."), []byte("synthetic"), 0600); err != nil {
		t.Skipf("trailing dot fixture unavailable: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "components", "unsafe")); err == nil {
		t.Skip("filesystem normalized trailing dot")
	}
	var out bytes.Buffer
	err := Export(exportWithRef("missing"), root, &out)
	if err == nil || !strings.Contains(err.Error(), "invalid bundle archive name") || out.Len() != 0 {
		t.Fatalf("unsafe discovered name accepted: err=%v archive bytes=%d", err, out.Len())
	}
}

func TestReadBundleFileRejectsDisappearedOrInvalidMaterialization(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "regular"), []byte("four"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "directory"), 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for _, tc := range []struct {
		name, path string
		remaining  int
		want       string
	}{
		{"invalid directory", "regular/file", MaxFileSize, "invalid bundle directory"},
		{"removed leaf", "missing", MaxFileSize, ""},
		{"leaf no longer regular", "directory", MaxFileSize, "non-regular file"},
		{"remaining budget", "regular", 3, "bundle exceeds size limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := readBundleFile(root, tc.path, tc.remaining)
			if err == nil || (tc.want != "" && !strings.Contains(err.Error(), tc.want)) || len(data) != 0 {
				t.Fatalf("invalid materialization accepted: err=%v bytes=%d", err, len(data))
			}
		})
	}
	data, err := readBundleFile(root, "regular", 4)
	if err != nil || string(data) != "four" {
		t.Fatalf("exact remaining budget failed: %v", err)
	}
}
