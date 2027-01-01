package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestRegistryV2StageNativeAccessPreservesExistingAndPrivateFresh(t *testing.T) {
	parent := t.TempDir()
	target := filepath.Join(parent, "manifest.json")
	if err := os.WriteFile(target, []byte("original\n"), 0644); err != nil {
		t.Fatal(err)
	}
	pre, err := registrySyncV2ReadFile(target, false)
	if err != nil {
		t.Fatal(err)
	}
	stage, err := registrySyncV2Stage(target, []byte("replacement\n"), pre.info.Mode(), pre.security)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if !stage.cleanup(os.Remove) {
			t.Fatal("owned stage cleanup failed")
		}
	}()
	if !stage.unchanged() || stage.file.security != pre.security || !registrySyncV2StageModeMatches(stage.file.info.Mode(), pre.info.Mode()) {
		t.Fatal("tracked stage access contract changed")
	}
	original, err := registrySyncV2ReadFile(target, false)
	if err != nil || !registrySyncV2SameFile(pre, original) {
		t.Fatal("original file or access contract changed")
	}
	fresh, err := registrySyncV2Stage(filepath.Join(parent, "fresh-report.json"), []byte("report\n"), 0600, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if !fresh.cleanup(os.Remove) {
			t.Fatal("fresh stage cleanup failed")
		}
	}()
	f, err := os.Open(fresh.path)
	if err != nil {
		t.Fatal(err)
	}
	private := registrySyncV2PrivateStage(f)
	closeErr := f.Close()
	if !private || closeErr != nil || !fresh.unchanged() {
		t.Fatal("fresh report stage is not verified private")
	}
	if !bytes.Equal(fresh.file.data, []byte("report\n")) || !registrySyncV2StageModeMatches(fresh.file.info.Mode(), 0600) {
		t.Fatal("fresh stage bytes or native access mode changed")
	}
}

func TestRegistryV2StageModeNativeProjection(t *testing.T) {
	for _, mode := range []os.FileMode{0600, 0644, 0666, 0400, 0444} {
		t.Run(mode.String(), func(t *testing.T) {
			f, err := registrySyncV2CreatePrivateStage(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			name := f.Name()
			defer os.Remove(name)
			if !registrySyncV2PrivateStage(f) {
				_ = f.Close()
				t.Fatal("stage was not private at creation")
			}
			if err := f.Chmod(mode); err != nil {
				_ = f.Close()
				t.Fatal(err)
			}
			info, err := f.Stat()
			closeErr := f.Close()
			if err != nil || closeErr != nil || !registrySyncV2StageModeMatches(info.Mode(), mode) {
				t.Fatal("native mode projection refused")
			}
			if registrySyncV2StageModeMatches(info.Mode(), mode^0200) {
				t.Fatal("opposite native owner-write mode admitted")
			}
		})
	}
}
