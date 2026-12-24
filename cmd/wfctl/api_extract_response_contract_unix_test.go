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

func TestRunAPIExtractResponseContractOutputPermissions(t *testing.T) {
	contract := responseContractTestDocument("/fixtures/extract/early-error", "post", "200", responseContractSuccess)

	t.Run("preserves_existing_0600_output_mode", func(t *testing.T) {
		dir := t.TempDir()
		fixture := responseContractWrite(t, dir, "config.yaml", []byte(responseContractFixture))
		contractPath := responseContractWrite(t, dir, "contract.json", contract)
		output := responseContractWrite(t, dir, "openapi.json", []byte("prior private output\n"))
		if err := os.Chmod(output, 0600); err != nil {
			t.Fatalf("chmod preexisting output: %v", err)
		}

		if err := runAPIExtract([]string{"-response-contract", contractPath, "-output", output, fixture}); err != nil {
			t.Fatalf("runAPIExtract: %v", err)
		}
		info, err := os.Stat(output)
		if err != nil {
			t.Fatalf("stat output: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0600 {
			t.Fatalf("expected existing private output mode 0600 to be preserved without widening, got %04o", perm)
		}
	})

	t.Run("respects_restrictive_umask_0077_for_new_output", func(t *testing.T) {
		dir := t.TempDir()
		fixture := responseContractWrite(t, dir, "config.yaml", []byte(responseContractFixture))
		contractPath := responseContractWrite(t, dir, "contract.json", contract)
		output := filepath.Join(dir, "openapi.json")

		oldUmask := syscall.Umask(0077)
		defer syscall.Umask(oldUmask)

		if err := runAPIExtract([]string{"-response-contract", contractPath, "-output", output, fixture}); err != nil {
			t.Fatalf("runAPIExtract: %v", err)
		}
		info, err := os.Stat(output)
		if err != nil {
			t.Fatalf("stat output: %v", err)
		}
		perm := info.Mode().Perm()
		if perm&0077 != 0 {
			t.Fatalf("expected new authored output under umask 0077 to have no group/other permissions, got %04o", perm)
		}
		if perm != 0600 {
			t.Fatalf("expected private mode 0600 under umask 0077, got %04o", perm)
		}
	})
}
