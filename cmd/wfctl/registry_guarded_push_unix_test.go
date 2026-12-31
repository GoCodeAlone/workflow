//go:build linux || darwin

package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/plugin/registry"
)

func TestRunRegistryPush_GuardedRegisteredDOActualProcess(t *testing.T) {
	for _, tc := range []struct {
		name, provider                        string
		expectedDaemon                        string
		foreignImage, differentRepo, wantPush bool
		malformed                             string
		wantStage                             string
	}{
		{"success", "do", "fixture-daemon", false, false, true, "", ""},
		{"wrong_daemon", "do", "other-daemon", false, false, false, "", "daemon"},
		{"unregistered", "fixture-unregistered", "fixture-daemon", false, false, false, "", "invocation"},
		{"foreign_image", "do", "fixture-daemon", true, false, false, "", "invocation"},
		{"same_registry_other_repository", "do", "fixture-daemon", false, true, false, "", "invocation"},
		{"positional_before_guard", "do", "fixture-daemon", false, false, false, "positional", "invocation"},
		{"double_dash_before_guard", "do", "fixture-daemon", false, false, false, "double_dash", "invocation"},
		{"unknown_before_guard", "do", "fixture-daemon", false, false, false, "unknown", "invocation"},
		{"duplicate_guard", "do", "fixture-daemon", false, false, false, "duplicate", "invocation"},
		{"missing_guard_value", "do", "fixture-daemon", false, false, false, "missing", "invocation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			home := filepath.Join(dir, "home")
			configDir := filepath.Join(dir, "docker-config")
			for _, path := range []string{home, configDir} {
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("HOME", home)
			t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("DIGITALOCEAN_TOKEN", "synthetic-must-not-reach-child")
			for _, key := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH", "WFCTL_BUILD_DRY_RUN"} {
				t.Setenv(key, "")
			}
			ref := "registry.digitalocean.com/fixture-registry/repo:fixture-tag"
			if tc.foreignImage {
				ref = "registry.digitalocean.com/foreign-registry/repo:fixture-tag"
			}
			if tc.differentRepo {
				ref = "registry.digitalocean.com/fixture-registry/other:fixture-tag"
			}
			image := "sha256:" + strings.Repeat("a", 64)
			digest := "sha256:" + strings.Repeat("b", 64)
			data, err := json.Marshal(map[string]any{"auths": map[string]any{"registry.digitalocean.com": map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte("synthetic-user:synthetic-private-value"))}}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(configDir, "config.json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			log := filepath.Join(dir, "argv.log")
			quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
			// Actual child process only; no Docker socket or network. The
			// fixture records exact arguments and refuses leaked token/env.
			script := "#!/bin/sh\n" +
				"[ -z \"${DIGITALOCEAN_TOKEN+x}\" ] || exit 91\n" +
				"[ -z \"${DOCKER_CONFIG+x}\" ] || exit 92\n" +
				"printf '%s\\n' \"$@\" >> " + quote(log) + "\n" +
				"case \"$3\" in\n" +
				"info) printf '%s\\n' fixture-daemon ;;\n" +
				"image) printf '%s\\n' " + quote(image) + " ;;\n" +
				"push) printf '%s\\n' " + quote("fixture-tag: digest: "+digest+" size: 99") + " ;;\n" +
				"*) exit 93 ;;\nesac\n"
			if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			cfg := fmt.Sprintf(`{"ci":{"registries":[{"name":"guarded","type":%q,"path":"registry.digitalocean.com/fixture-registry"}],"build":{"containers":[{"name":"repo","push_to":["guarded"]}]}}}`, tc.provider)
			cfgPath := filepath.Join(dir, "workflow.json")
			if err := os.WriteFile(cfgPath, []byte(cfg), 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"--config", cfgPath, "--registry", "guarded", "--image", ref, "--guarded-config-dir", configDir, "--expected-daemon-id", tc.expectedDaemon, "--expected-image-id", image}
			switch tc.malformed {
			case "positional":
				args = append(append(append([]string(nil), args[:6]...), "unexpected-positional"), args[6:]...)
			case "double_dash":
				args = append(append(append([]string(nil), args[:6]...), "--"), args[6:]...)
			case "unknown":
				args = append(append(append([]string(nil), args[:6]...), "--unsupported-flag"), args[6:]...)
			case "duplicate":
				args = append(args, "--guarded-config-dir", configDir)
			case "missing":
				args = args[:len(args)-1]
			}
			read, write, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			old := os.Stdout
			os.Stdout = write
			runErr := runRegistryPush(args)
			os.Stdout = old
			_ = write.Close()
			raw, readErr := io.ReadAll(read)
			_ = read.Close()
			if readErr != nil {
				t.Fatal(readErr)
			}
			if strings.Contains(string(raw), "synthetic-private-value") || strings.Contains(string(raw), "synthetic-must-not-reach-child") {
				t.Fatal("private child material escaped")
			}
			if tc.wantPush {
				var receipt registry.GuardedPushReceipt
				if runErr != nil || json.Unmarshal(raw, &receipt) != nil || receipt.ManifestDigest != digest ||
					!registry.ValidGuardedPushReceipt(receipt, registry.GuardedPushRequest{ConfigDir: configDir, ImageRef: ref, DaemonID: tc.expectedDaemon, ImageID: image}, "do") {
					t.Fatalf("invalid guarded receipt: %v", runErr)
				}
			} else {
				var refusal registry.GuardedPushFailure
				var failure registry.GuardedPushFailure
				if !errors.As(runErr, &failure) || json.Unmarshal(raw, &refusal) != nil || !refusal.Valid() || refusal.Stage != tc.wantStage || refusal.Attempted {
					t.Fatalf("wrong pre-effect refusal: %v", runErr)
				}
			}
			logged, err := os.ReadFile(log)
			if tc.provider == "fixture-unregistered" || tc.foreignImage || tc.differentRepo || tc.malformed != "" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatal("guarded invocation refusal fell back to Docker")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			expected := []string{"--config", configDir, "info", "--format", "{{.ID}}"}
			if tc.wantPush {
				expected = append(expected, "--config", configDir, "image", "inspect", "--format", "{{.Id}}", ref, "--config", configDir, "push", ref)
			}
			if string(logged) != strings.Join(expected, "\n")+"\n" {
				t.Fatal("exact Docker argument/one-push custody mismatch")
			}
		})
	}
}

func TestGuardedRegistryPushFlags_ExactSingleInvocation(t *testing.T) {
	args := []string{"--config", "workflow.json", "--registry", "fixture", "--image", "ref", "--guarded-config-dir", "/owned", "--expected-daemon-id", "daemon", "--expected-image-id", "image"}
	if !guardedRegistryPushFlagsExact(args) {
		t.Fatal("exact guard flags refused")
	}
	for _, bad := range [][]string{
		append(append([]string(nil), args...), "--image", "other"),
		append(append([]string(nil), args...), "--dry-run"),
		append(append([]string(nil), args...), "extra"),
		args[:len(args)-2],
	} {
		if guardedRegistryPushFlagsExact(bad) {
			t.Fatal("ambiguous guarded invocation accepted")
		}
	}
}
