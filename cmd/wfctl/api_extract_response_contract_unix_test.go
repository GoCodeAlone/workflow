//go:build unix

package main

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestRunAPIExtractResponseContractRejectsFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	fixture := responseContractWrite(t, dir, "config.yaml", []byte(responseContractFixture))
	output := responseContractWrite(t, dir, "openapi.json", []byte("preserve existing output\n"))
	fifoPath := filepath.Join(dir, "contract.fifo")
	if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		done <- runAPIExtract([]string{"-response-contract", fifoPath, "-output", output, fixture})
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected FIFO response contract input to be rejected")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runAPIExtract blocked on FIFO input without writer")
	}

	got, err := os.ReadFile(output)
	if err != nil || string(got) != "preserve existing output\n" {
		t.Fatalf("existing output changed after FIFO rejection: %q err=%v", got, err)
	}
}
