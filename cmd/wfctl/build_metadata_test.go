package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/config"
)

func metadataFixture(t *testing.T) (string, string) {
	t.Helper()
	t.Setenv("WFCTL_BUILD_DRY_RUN", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "ci.yaml")
	data := `ci:
  build:
    security:
      hardened: true
    containers:
      - name: server
        push_to: [example.invalid/team]
        platforms: [linux/amd64]
      - name: worker
        push_to: [example.invalid/team]
        platforms: [linux/amd64]
`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, filepath.Join(dir, "metadata")
}

func validMetadata(letter string) []byte {
	digest := "sha256:" + strings.Repeat(letter, 64)
	return []byte(fmt.Sprintf(`{"containerimage.digest":%q,"containerimage.descriptor":{"digest":%q,"mediaType":"application/vnd.oci.image.index.v1+json","size":123},"buildx.build.ref":"inert","buildx.build.provenance":{"private":"not in completion"}}`, digest, digest))
}

func metadataSymlink(t *testing.T, old, new string) error {
	t.Helper()
	err := os.Symlink(old, new)
	if runtime.GOOS == "windows" && errors.Is(err, os.ErrPermission) {
		t.Skip("creating a test-owned symlink requires Windows permission")
	}
	return err
}

func metadataArgument(cmd *exec.Cmd) string {
	for i, arg := range cmd.Args {
		if arg == "--metadata-file" && i+1 < len(cmd.Args) {
			return cmd.Args[i+1]
		}
	}
	return ""
}

func requireNoMetadataReceipt(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, "builds.json")); !os.IsNotExist(err) {
		t.Fatalf("unexpected completion file: %v", err)
	}
}

func TestBuildMetadataSelectedCompletion(t *testing.T) {
	cfg, dir := metadataFixture(t)
	calls, builds := 0, 0
	run := func(cmd *exec.Cmd) error {
		calls++
		if reflect.DeepEqual(cmd.Args[1:], []string{"buildx", "inspect", "--bootstrap"}) {
			return nil
		}
		builds++
		path := metadataArgument(cmd)
		if path != filepath.Join(dir, fmt.Sprintf("build-%04d.json", builds)) || cmd.Args[len(cmd.Args)-1] != "." {
			t.Fatal("metadata destination or build context changed")
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatal("metadata path is not fresh")
		}
		requireNoMetadataReceipt(t, dir)
		return os.WriteFile(path, validMetadata(fmt.Sprint(builds)), 0o600)
	}
	if err := runBuildImageWithRunner([]string{"--config", cfg, "--metadata-dir", dir, "--tag", "approved", "--push"}, io.Discard, run); err != nil {
		t.Fatal(err)
	}
	if calls != 4 || builds != 2 {
		t.Fatalf("commands/builds = %d/%d", calls, builds)
	}
	data, err := os.ReadFile(filepath.Join(dir, "builds.json"))
	if err != nil {
		t.Fatal(err)
	}
	var receipt struct {
		Version  int
		Complete bool
		Targets  []buildMetadataTarget
	}
	if json.Unmarshal(data, &receipt) != nil || !receipt.Complete || receipt.Version != 1 || len(receipt.Targets) != 2 {
		t.Fatal("incomplete aggregate receipt")
	}
	for i, name := range []string{"server", "worker"} {
		got := receipt.Targets[i]
		if got.Name != name || !reflect.DeepEqual(got.Tags, []string{"example.invalid/team/" + name + ":approved"}) ||
			got.Descriptor.Digest != "sha256:"+strings.Repeat(fmt.Sprint(i+1), 64) || got.File != fmt.Sprintf("build-%04d.json", i+1) {
			t.Fatal("target identity changed")
		}
	}
	if bytes.Contains(data, []byte("private")) || bytes.Contains(data, []byte("provenance")) {
		t.Fatal("raw metadata leaked into completion record")
	}
	if stat, err := os.Stat(dir); err != nil || (runtime.GOOS != "windows" && stat.Mode().Perm()&0o077 != 0) {
		t.Fatal("metadata directory is missing or Unix permissions are not private")
	}
}

func TestBuildMetadataFinalFailureHasNoCompletion(t *testing.T) {
	for _, mode := range []string{"inspect", "command", "missing", "empty", "malformed", "mismatch", "symlink", "oversize", "stale"} {
		t.Run(mode, func(t *testing.T) {
			cfg, dir := metadataFixture(t)
			builds, inspections := 0, 0
			failure := errors.New("inert command refusal")
			err := runBuildImageWithRunner([]string{"--config", cfg, "--metadata-dir", dir}, io.Discard, func(cmd *exec.Cmd) error {
				if len(cmd.Args) > 2 && cmd.Args[2] == "inspect" {
					inspections++
					if inspections == 2 && mode == "inspect" {
						return failure
					}
					if inspections == 2 && mode == "stale" {
						return os.WriteFile(filepath.Join(dir, "build-0002.json"), validMetadata("1"), 0o600)
					}
					return nil
				}
				builds++
				path := metadataArgument(cmd)
				if builds == 1 {
					return os.WriteFile(path, validMetadata("1"), 0o600)
				}
				switch mode {
				case "command":
					if err := os.WriteFile(path, validMetadata("2"), 0o600); err != nil {
						return err
					}
					return failure
				case "missing":
					return nil
				case "empty":
					return os.WriteFile(path, nil, 0o600)
				case "malformed":
					return os.WriteFile(path, []byte("private malformed metadata"), 0o600)
				case "mismatch":
					return os.WriteFile(path, bytes.Replace(validMetadata("2"), []byte(strings.Repeat("2", 64)), []byte(strings.Repeat("3", 64)), 1), 0o600)
				case "oversize":
					return os.WriteFile(path, bytes.Repeat([]byte("x"), maxBuildMetadataBytes+1), 0o600)
				case "symlink":
					return metadataSymlink(t, filepath.Join(dir, "build-0001.json"), path)
				}
				t.Fatal("unexpected command after stale file")
				return nil
			})
			if err == nil || strings.Contains(err.Error(), "private malformed") {
				t.Fatal("final failure accepted or raw contents exposed")
			}
			if builds < 1 || (mode != "inspect" && mode != "stale" && builds != 2) {
				t.Fatal("fixture did not exercise a partial final build")
			}
			requireNoMetadataReceipt(t, dir)
		})
	}
}

func TestBuildMetadataGrammar(t *testing.T) {
	for _, mode := range []string{"valid", "duplicate", "escaped_duplicate", "descriptor_duplicate", "trailing", "null", "missing", "wrong_case", "size", "media", "digest", "depth"} {
		t.Run(mode, func(t *testing.T) {
			data := validMetadata("a")
			switch mode {
			case "duplicate":
				data = append([]byte(`{"containerimage.digest":"inert",`), data[1:]...)
			case "escaped_duplicate":
				data = append([]byte(`{"containerimage.\u0064igest":"inert",`), data[1:]...)
			case "descriptor_duplicate":
				data = bytes.Replace(data, []byte(`"size":123`), []byte(`"size":123,"size":456`), 1)
			case "trailing":
				data = append(data, []byte(" {}")...)
			case "null":
				data = []byte("null")
			case "missing":
				data = []byte(`{"containerimage.digest":"sha256:aaa"}`)
			case "wrong_case":
				data = bytes.Replace(data, []byte("containerimage.digest"), []byte("Containerimage.digest"), 1)
			case "size":
				data = bytes.Replace(data, []byte(`"size":123`), []byte(`"size":0`), 1)
			case "media":
				data = bytes.Replace(data, []byte("application/vnd.oci.image.index.v1+json"), []byte("text/plain"), 1)
			case "digest":
				data = validMetadata("A")
			case "depth":
				data = []byte(strings.Repeat("[", 34) + "0" + strings.Repeat("]", 34))
			}
			_, err := parseBuildMetadata(data)
			if (err == nil) != (mode == "valid") {
				t.Fatalf("metadata grammar: %v", err)
			}
		})
	}
}

func TestBuildMetadataPreflightAndDryRun(t *testing.T) {
	for _, mode := range []string{"existing", "missing-parent", "inside", "symlink_parent", "symlink_target", "ko", "external", "unknown", "nonhardened", "duplicate", "unnamed", "empty-config", "empty", "dry-run", "env-dry-run"} {
		t.Run(mode, func(t *testing.T) {
			path, dir := metadataFixture(t)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			args := []string{"--config", path}
			switch mode {
			case "existing":
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			case "missing-parent":
				dir = filepath.Join(dir, "child")
			case "inside":
				cwd, _ := os.Getwd()
				dir = filepath.Join(cwd, "metadata-must-not-create")
			case "symlink_parent":
				cwd, _ := os.Getwd()
				alias := filepath.Join(filepath.Dir(dir), "alias")
				if err := metadataSymlink(t, cwd, alias); err != nil {
					t.Fatal(err)
				}
				dir = filepath.Join(alias, "metadata-must-not-create")
			case "symlink_target":
				if err := metadataSymlink(t, filepath.Dir(dir), dir); err != nil {
					t.Fatal(err)
				}
			case "ko", "external", "unknown":
				field := "method: " + mode
				if mode == "external" {
					field = "external: true"
				}
				data = bytes.Replace(data, []byte("- name: worker"), []byte("- name: worker\n        "+field), 1)
			case "nonhardened":
				data = bytes.Replace(data, []byte("hardened: true"), []byte("hardened: false"), 1)
			case "duplicate":
				data = bytes.Replace(data, []byte("- name: worker"), []byte("- name: server"), 1)
			case "unnamed":
				data = bytes.Replace(data, []byte("- name: worker"), []byte("- name: \"\""), 1)
			case "empty-config":
				data = []byte("{}")
			case "empty":
				args = append(args, "--skip", "server,worker")
			case "dry-run":
				args = append(args, "--dry-run")
			case "env-dry-run":
				t.Setenv("WFCTL_BUILD_DRY_RUN", "1")
			}
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			err = runBuildImageWithRunner(append(args, "--metadata-dir", dir), &out, func(*exec.Cmd) error { t.Fatal("preflight/dry-run executed a command"); return nil })
			dry := mode == "dry-run" || mode == "env-dry-run"
			if (err == nil) != dry {
				t.Fatalf("preflight: %v", err)
			}
			if dry {
				if _, err := os.Lstat(dir); !os.IsNotExist(err) {
					t.Fatal("dry-run created output")
				}
				if !strings.Contains(out.String(), "build-0001.json") || !strings.Contains(out.String(), "build-0002.json") {
					t.Fatal("dry-run omitted distinct planned paths")
				}
			}
		})
	}
}

func TestBuildMetadataPreservesCommand(t *testing.T) {
	for _, hardened := range []bool{false, true} {
		for _, push := range []bool{false, true} {
			ctr := config.CIContainerTarget{Name: "server", Dockerfile: "Dockerfile.server", Platforms: []string{"linux/amd64"}, PushTo: []string{"one", "two"}, BuildArgs: map[string]string{"MARKER": "inert"}, Secrets: []config.CIContainerSecret{{ID: "inert", Env: "INERT_ONLY"}}, Target: "final", Context: "unchanged-ignored-context"}
			var base, with [][]string
			var baseEnv, withEnv []string
			runner := func(dst *[][]string, env *[]string) func(*exec.Cmd) error {
				return func(cmd *exec.Cmd) error {
					*dst = append(*dst, append([]string(nil), cmd.Args...))
					*env = append([]string(nil), cmd.Env...)
					return nil
				}
			}
			if err := buildWithDockerfileRunner(ctr, "approved", false, hardened, push, nil, io.Discard, "", runner(&base, &baseEnv)); err != nil {
				t.Fatal(err)
			}
			if base[len(base)-1][len(base[len(base)-1])-1] != "." || !strings.Contains(strings.Join(base[len(base)-1], " "), "--secret id=inert,env=INERT_ONLY") {
				t.Fatal("default context/secret changed")
			}
			if !hardened {
				if base[0][1] != "build" {
					t.Fatal("legacy docker changed")
				}
				continue
			}
			path := filepath.Join(t.TempDir(), "metadata.json")
			if err := buildWithDockerfileRunner(ctr, "approved", false, hardened, push, nil, io.Discard, path, runner(&with, &withEnv)); err != nil {
				t.Fatal(err)
			}
			last := with[len(with)-1]
			without := append(append([]string(nil), last[:len(last)-3]...), last[len(last)-1])
			with[len(with)-1] = without
			if !reflect.DeepEqual(base, with) || !reflect.DeepEqual(baseEnv, withEnv) {
				t.Fatal("metadata changed existing args or environment")
			}
		}
	}
}

func TestBuildMetadataRootFlagAndFilteredTargets(t *testing.T) {
	path, dir := metadataFixture(t)
	if err := runBuild([]string{"--config", path, "--metadata-dir", dir, "--dry-run"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(dir); !os.IsNotExist(err) {
		t.Fatal("root dry-run wrote output")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.Replace(data, []byte("- name: worker"), []byte("- name: worker\n        method: ko"), 1)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	builds := 0
	if err := runBuildImageWithRunner([]string{"--config", path, "--metadata-dir", dir, "--only", "server"}, io.Discard, func(cmd *exec.Cmd) error {
		if metadataArgument(cmd) == "" {
			return nil
		}
		builds++
		return os.WriteFile(metadataArgument(cmd), validMetadata("a"), 0o600)
	}); err != nil {
		t.Fatal(err)
	}
	if builds != 1 {
		t.Fatal("selected target set changed")
	}
}

func TestBuildMetadataOrchestratorForwarding(t *testing.T) {
	path, dir := metadataFixture(t)
	cfg, err := config.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	calls := 0
	err = runBuildOrchestrateWithImages(cfg, buildOpts{cfgPath: path, metadataDir: dir, dryRun: true, tag: "inert"}, func(args []string) error {
		calls++
		return runBuildImageWithRunner(args, &output, func(*exec.Cmd) error { t.Fatal("dry-run executed command"); return nil })
	})
	if err != nil || calls != 1 {
		t.Fatalf("orchestration: %v calls=%d", err, calls)
	}
	for _, name := range []string{"build-0001.json", "build-0002.json"} {
		if !strings.Contains(output.String(), "--metadata-file "+filepath.Join(dir, name)) {
			t.Fatal("orchestrator dropped metadata output")
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("dry-run created metadata")
	}
}

func TestBuildMetadataTagsMatchActualCommand(t *testing.T) {
	path, dir := metadataFixture(t)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = bytes.ReplaceAll(data, []byte("push_to: [example.invalid/team]"), []byte("push_to: [unmapped, mapped]"))
	data = bytes.Replace(data, []byte("ci:\n"), []byte("ci:\n  registries:\n    - name: mapped\n      path: example.invalid/mapped\n"), 1)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	var actual [][]string
	err = runBuildImageWithRunner([]string{"--config", path, "--metadata-dir", dir, "--push"}, io.Discard, func(cmd *exec.Cmd) error {
		if metadataArgument(cmd) == "" {
			return nil
		}
		var tags []string
		for i, a := range cmd.Args {
			if a == "--tag" {
				tags = append(tags, cmd.Args[i+1])
			}
		}
		actual = append(actual, tags)
		return os.WriteFile(metadataArgument(cmd), validMetadata("a"), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(filepath.Join(dir, "builds.json"))
	if err != nil {
		t.Fatal(err)
	}
	var receipt struct{ Targets []buildMetadataTarget }
	if json.Unmarshal(data, &receipt) != nil || len(receipt.Targets) != 2 {
		t.Fatal("receipt missing")
	}
	for i, target := range receipt.Targets {
		if len(actual[i]) != 2 || actual[i][0] != actual[i][1] {
			t.Fatal("mixed registry control did not exercise legacy tag mapping")
		}
		if !reflect.DeepEqual(target.Tags, actual[i]) {
			t.Fatal("receipt claims tags the command did not emit")
		}
	}
}
