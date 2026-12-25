//go:build unix

package module

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestOpenAPIResponseContractRejectsFIFOWithoutBlocking(t *testing.T) {
	const cfgYAML = `
workflows:
  http:
    routes:
      - method: GET
        path: /health
`
	gen, cfg := buildModuleResponseContractTestGen(t, cfgYAML)
	dir := t.TempDir()
	fifoPath := filepath.Join(dir, "contract.fifo")
	if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	outputPath := filepath.Join(dir, "existing.json")
	if err := os.WriteFile(outputPath, []byte("preserve\n"), 0600); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- gen.ApplyResponseContractFile(cfg, fifoPath, outputPath)
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected FIFO response contract input to be rejected")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ApplyResponseContractFile blocked on FIFO input without writer")
	}

	got, err := os.ReadFile(outputPath)
	if err != nil || string(got) != "preserve\n" {
		t.Fatalf("existing output changed after FIFO rejection: %q err=%v", got, err)
	}
}
