//go:build linux || darwin

package registry

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

func guardedPushFixture(t *testing.T) GuardedPushRequest {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{"auths": map[string]any{"registry.example.invalid": map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte("synthetic-user:synthetic-secret"))}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	return GuardedPushRequest{ConfigDir: dir, ImageRef: "registry.example.invalid/repo/image:release-tag", DaemonID: "fixture-daemon", ImageID: "sha256:" + strings.Repeat("a", 64)}
}

func TestGuardedDockerPush_ExactCustodyAndOneAttempt(t *testing.T) {
	for _, tc := range []struct {
		name            string
		stage, category string
		attempted       bool
	}{
		{name: "success", attempted: true},
		{name: "daemon_mismatch", stage: "daemon", category: "identity_mismatch"},
		{name: "local_image_mismatch", stage: "local_image", category: "identity_mismatch"},
		{name: "config_changed_before_push", stage: "config", category: "unproved"},
		{name: "daemon_transport", stage: "push", category: "daemon_transport", attempted: true},
		{name: "authorization", stage: "push", category: "authorization", attempted: true},
		{name: "deadline", stage: "push", category: "deadline", attempted: true},
		{name: "output_limit", stage: "push", category: "output_limit", attempted: true},
		{name: "unclassified", stage: "push", category: "child_failed", attempted: true},
		{name: "wrong_tag_receipt", stage: "receipt", category: "invalid", attempted: true},
		{name: "duplicate_receipt", stage: "receipt", category: "invalid", attempted: true},
		{name: "config_changed_after_push", stage: "receipt", category: "config_changed", attempted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := guardedPushFixture(t)
			// Prior Docker operations may have created their own metadata.
			if err := os.Mkdir(filepath.Join(req.ConfigDir, "buildx"), 0700); err != nil {
				t.Fatal(err)
			}
			digest := "sha256:" + strings.Repeat("b", 64)
			receiptLine := []byte("release-tag: digest: " + digest + " size: 123\n")
			var calls [][]string
			var pushes int
			env := []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir()}
			run := func(_ context.Context, _ time.Duration, actualEnv, args []string) guardedDockerResult {
				if !reflect.DeepEqual(env, actualEnv) {
					t.Fatal("Docker connection environment changed")
				}
				calls = append(calls, append([]string(nil), args...))
				if len(args) < 3 || args[0] != "--config" || args[1] != req.ConfigDir {
					t.Fatal("explicit private config not selected")
				}
				switch args[2] {
				case "info":
					if !reflect.DeepEqual(args[2:], []string{"info", "--format", "{{.ID}}"}) {
						t.Fatal("unexpected daemon observation")
					}
					id := req.DaemonID
					if tc.name == "daemon_mismatch" {
						id = "other-daemon"
					}
					return guardedDockerResult{stdout: []byte(id + "\n")}
				case "image":
					if !reflect.DeepEqual(args[2:], []string{"image", "inspect", "--format", "{{.Id}}", req.ImageRef}) {
						t.Fatal("unexpected image observation")
					}
					id := req.ImageID
					if tc.name == "local_image_mismatch" {
						id = "sha256:" + strings.Repeat("c", 64)
					}
					if tc.name == "config_changed_before_push" {
						if err := os.WriteFile(filepath.Join(req.ConfigDir, "config.json"), []byte("{}"), 0600); err != nil {
							t.Fatal(err)
						}
					}
					return guardedDockerResult{stdout: []byte(id + "\n")}
				case "push":
					pushes++
					if !reflect.DeepEqual(args[2:], []string{"push", req.ImageRef}) {
						t.Fatal("unexpected push target")
					}
					switch tc.name {
					case "daemon_transport":
						return guardedDockerResult{err: errors.New("exit"), stderr: []byte("failed to connect to the Docker API; synthetic-secret")}
					case "authorization":
						return guardedDockerResult{err: errors.New("exit"), stdout: []byte("unauthorized: synthetic-secret")}
					case "deadline":
						return guardedDockerResult{deadline: true}
					case "output_limit":
						return guardedDockerResult{overflow: true}
					case "unclassified":
						return guardedDockerResult{err: errors.New("exit"), stderr: []byte("synthetic-secret")}
					case "wrong_tag_receipt":
						return guardedDockerResult{stdout: []byte("foreign: digest: " + digest + " size: 123\n")}
					case "duplicate_receipt":
						return guardedDockerResult{stdout: receiptLine, stderr: receiptLine}
					case "config_changed_after_push":
						if err := os.WriteFile(filepath.Join(req.ConfigDir, "config.json"), []byte("{}"), 0600); err != nil {
							t.Fatal(err)
						}
					}
					return guardedDockerResult{stdout: receiptLine}
				default:
					t.Fatal("unexpected Docker operation")
					return guardedDockerResult{}
				}
			}
			receipt, err := runGuardedDockerPush(t.Context(), req, "registry.example.invalid", env, run)
			wantPushes := 0
			if tc.attempted {
				wantPushes = 1
			}
			if pushes != wantPushes {
				t.Fatalf("pushes=%d want=%d", pushes, wantPushes)
			}
			if tc.name == "success" {
				if err != nil || len(calls) != 3 || receipt.ImageRef != req.ImageRef || receipt.ManifestDigest != digest || receipt.DaemonID != req.DaemonID || receipt.ImageID != req.ImageID {
					t.Fatalf("receipt or invocation mismatch: %+v %v", receipt, err)
				}
				return
			}
			var failure GuardedPushFailure
			if !errors.As(err, &failure) || !failure.Valid() || failure.Stage != tc.stage || failure.Category != tc.category || failure.Attempted != tc.attempted || strings.Contains(err.Error(), "synthetic-secret") {
				t.Fatalf("closed refusal mismatch: %+v err=%v", failure, err)
			}
		})
	}
}

func TestGuardedDockerPush_RejectsUnownedOrNoncanonicalConfig(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*testing.T, GuardedPushRequest)
	}{
		{"foreign_keys", func(t *testing.T, req GuardedPushRequest) {
			if err := os.WriteFile(filepath.Join(req.ConfigDir, "config.json"), []byte(`{"auths":{"registry.example.invalid":{"auth":"dTpw"}},"credsStore":"other"}`), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"hardlink", func(t *testing.T, req GuardedPushRequest) {
			if err := os.Link(filepath.Join(req.ConfigDir, "config.json"), filepath.Join(t.TempDir(), "alias")); err != nil {
				t.Fatal(err)
			}
		}},
		{"directory_mode", func(t *testing.T, req GuardedPushRequest) {
			if err := os.Chmod(req.ConfigDir, 0755); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := guardedPushFixture(t)
			tc.mutate(t, req)
			calls := 0
			run := func(context.Context, time.Duration, []string, []string) guardedDockerResult {
				calls++
				return guardedDockerResult{}
			}
			_, err := runGuardedDockerPush(t.Context(), req, "registry.example.invalid", nil, run)
			var failure GuardedPushFailure
			if calls != 0 || !errors.As(err, &failure) || failure.Stage != "config" || failure.Attempted {
				t.Fatalf("configuration refusal failed: calls=%d error=%v", calls, err)
			}
		})
	}
}

func TestGuardedDockerPush_ClosedConnectionEnvironment(t *testing.T) {
	base := map[string]string{"PATH": "/usr/bin:/bin", "HOME": "/tmp/fixture-owner", "XDG_RUNTIME_DIR": "/tmp/fixture-runtime", "DOCKER_HOST": "unix:///tmp/fixture.sock", "DIGITALOCEAN_TOKEN": "synthetic-secret", "DOCKER_CONFIG": "/tmp/foreign"}
	read := func(key string) (string, bool) { v, ok := base[key]; return v, ok }
	env, ok := guardedDockerEnvironment(read)
	if !ok || !reflect.DeepEqual(env, []string{"PATH=/usr/bin:/bin", "HOME=/tmp/fixture-owner", "XDG_RUNTIME_DIR=/tmp/fixture-runtime", "DOCKER_HOST=unix:///tmp/fixture.sock"}) {
		t.Fatal("connection env was not exact and redacted")
	}
	base["DOCKER_CONTEXT"] = "contradiction"
	if _, ok := guardedDockerEnvironment(read); ok {
		t.Fatal("conflicting host/context accepted")
	}
	delete(base, "DOCKER_CONTEXT")
	base["DOCKER_HOST"] = "tcp://user:synthetic-secret@example.invalid:2376"
	if _, ok := guardedDockerEnvironment(read); ok {
		t.Fatal("credential-bearing Docker host accepted")
	}
}

func TestGuardedDockerConfig_NonblockingNoFollow(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	config := filepath.Join(dir, "config.json")
	if err := syscall.Mkfifo(config, 0600); err != nil {
		t.Fatal(err)
	}
	// Observe the actual platform-owned open rather than relying on the
	// earlier Lstat. No FIFO writer is present.
	done := make(chan struct{})
	go func() {
		defer close(done)
		f, err := guardedDockerOpenConfig(root)
		if err == nil {
			_ = f.Close()
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		// Unblock an incorrect blocking reader without leaving a test child.
		f, err := os.OpenFile(config, os.O_WRONLY|syscall.O_NONBLOCK, 0600)
		if err == nil {
			_ = f.Close()
		}
		t.Fatal("guarded config open blocked on FIFO")
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "other")
	if err := os.WriteFile(target, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", config); err != nil {
		t.Fatal(err)
	}
	if f, err := guardedDockerOpenConfig(root); err == nil {
		_ = f.Close()
		t.Fatal("guarded config followed symlink")
	}
}
