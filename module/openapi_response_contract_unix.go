//go:build unix

package module

import (
	"fmt"
	"os"
	"syscall"
)

// openRegularResponseContractFile opens path without blocking on nonregular
// files such as FIFOs with no writer, then validates the opened descriptor.
func openRegularResponseContractFile(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("response contract: %w", err)
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, fmt.Errorf("response contract: %w", err)
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("response contract must be a regular file")
	}
	return f, info, nil
}
