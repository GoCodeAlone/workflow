//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSigningJSONRefusesBeforeParsing(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "malformed.json")
	if err := os.WriteFile(file, []byte("malformed"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "alias.json")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		call func() error
	}{
		{"manifest", func() error { return runPreflight([]string{"--input-dir", root, "--manifest-rel", "alias.json"}) }},
		{"request", func() error { return runFinalizeDisabled([]string{"--request", link}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); err == nil || !strings.Contains(err.Error(), "regular") {
				t.Fatalf("read through symlink before classifying: %v", err)
			}
		})
	}
	large := filepath.Join(root, "oversize.json")
	f, err := os.Create(large)
	if err != nil {
		t.Fatal(err)
	}
	if err = f.Truncate((4 << 20) + 1); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := runPreflight([]string{"--input-dir", root, "--manifest-rel", "oversize.json"}); err == nil || !strings.Contains(err.Error(), "size") {
		t.Fatalf("oversize manifest reached JSON parser: %v", err)
	}
	if err := runFinalizeDisabled([]string{"--request", large}); err == nil || !strings.Contains(err.Error(), "size") {
		t.Fatalf("oversize request reached JSON parser: %v", err)
	}
}
