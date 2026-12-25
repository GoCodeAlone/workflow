//go:build linux || darwin

package bundle

import (
	"bytes"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestExportRejectsFIFOWithoutOpeningItForRead(t *testing.T) {
	workspace := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(workspace, "pipe"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Export(exportWithRef("pipe"), workspace, &out); err == nil {
		t.Fatal("FIFO was accepted")
	}
	if out.Len() != 0 {
		t.Fatal("rejected FIFO produced archive bytes")
	}

	// Even a FIFO substituted at the open boundary must not block: the
	// non-blocking descriptor returns and the caller checks regular mode.
	root, err := os.OpenRoot(workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	f, err := openBundleFile(root, "pipe")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().IsRegular() {
		t.Fatal("FIFO unexpectedly reported regular")
	}
}
