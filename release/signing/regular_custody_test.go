//go:build unix

package signing

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestSigningHashRefusesSymlinks(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "actual")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "alias")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	if _, err := sha256FileHex(link); err == nil {
		t.Fatal("hash accepted symlink")
	}
	dir := filepath.Join(root, "alias-dir")
	if err := os.Symlink(root, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckDisjointPlatformDirs(map[string]string{"linux": dir}); err == nil {
		t.Fatal("inventory accepted platform symlink")
	}
}

func TestSigningInventoryRefusesInvalidPath(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "CON"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckDisjointPlatformDirs(map[string]string{"linux": root}); err == nil {
		t.Fatal("inventory accepted nonportable device path")
	}
}

func TestSigningHashKeepsExactBytes(t *testing.T) {
	file := filepath.Join(t.TempDir(), "actual")
	if err := os.WriteFile(file, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := sha256FileHex(file)
	if err != nil || got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("regular file digest: %q %v", got, err)
	}
	if _, err := sha256FileHex(filepath.Dir(file)); err == nil || !strings.Contains(err.Error(), "regular") {
		t.Fatalf("expected early regular-file refusal: %v", err)
	}
}

// Test only owned synthetic special files. Never attempt an unbounded FIFO read.
func TestSigningDescriptorCustody(t *testing.T) {
	base := t.TempDir()
	root, err := openPhysicalRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Mkdir(filepath.Join(base, "nested"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(base, "nested", "file")
	if err := os.WriteFile(path, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "nested"), filepath.Join(base, "alias")); err != nil {
		t.Fatal(err)
	}
	if _, err := readRegularRoot(root, "alias/file", 5); err == nil {
		t.Fatal("symlink parent accepted")
	}
	if _, err := readRegularRoot(root, "nested/file", 2); err == nil || !strings.Contains(err.Error(), "size") {
		t.Fatalf("small bound refused incorrectly: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	r, err := openRegularInput(root, "nested/file", 5, info)
	if err != nil {
		t.Fatal(err)
	}
	defer r.file.Close()
	if got, err := r.hash(); err != nil || got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("initial same descriptor hash %s %v", got, err)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.hash(); err == nil {
		t.Fatal("same bytes at substituted path accepted")
	}
	if replacement, err := openRegularInput(root, "nested/file", 5, info); err == nil {
		replacement.file.Close()
		t.Fatal("stale census accepted replacement")
	}
}

func TestSigningFIFORejectedBeforeReadAndInventory(t *testing.T) {
	base := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(base, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := CheckDisjointPlatformDirs(map[string]string{"linux": base}); err == nil {
		t.Fatal("FIFO accepted in census")
	}
	root, err := openPhysicalRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if r, err := openRegularInput(root, "pipe", 16, nil); err == nil {
		r.file.Close()
		t.Fatal("FIFO opened as regular")
	}
}

// The walker may close each intermediate directory root as it advances. The
// independently opened leaf and the caller's original root must remain usable
// after both successful multi-level traversal and a later missing leaf.
func TestSigningNestedRootTraversal(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "a", "b", "c"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "a", "b", "c", "file"), []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := openPhysicalRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	r, err := openRegularInput(root, "a/b/c/file", 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.file.Close()
	if got, err := r.hash(); err != nil || got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("nested accessible descriptor: %s %v", got, err)
	}
	if missing, err := openRegularInput(root, "a/b/c/missing", 3, nil); err == nil {
		_ = missing.file.Close()
		t.Fatal("missing leaf accepted")
	}
	if got, err := readRegularRoot(root, "a/b/c/file", 3); err != nil || string(got) != "abc" {
		t.Fatalf("caller root lost custody: %q %v", got, err)
	}
}
