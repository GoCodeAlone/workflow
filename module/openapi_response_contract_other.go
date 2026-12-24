//go:build !unix

package module

import (
	"fmt"
	"os"
)

// openRegularResponseContractFile rejects nonregular paths before opening and
// revalidates the opened descriptor.
func openRegularResponseContractFile(path string) (*os.File, os.FileInfo, error) {
	preInfo, err := os.Stat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("response contract: %w", err)
	}
	if !preInfo.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("response contract must be a regular file")
	}
	f, err := os.Open(path)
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
