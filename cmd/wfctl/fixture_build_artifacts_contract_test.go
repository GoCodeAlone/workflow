//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func fixtureControlSource(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	fixtureControlPopulateSource(t, root)
	return root
}

func fixtureControlPopulateSource(t *testing.T, root string) {
	t.Helper()
	for name, data := range map[string]string{
		"go.mod":    "module fixture.control\n\ngo 1.26.5\n",
		"main.go":   "package main\nimport (\"embed\"; \"fmt\")\nvar _ embed.FS\n//go:embed asset.txt\nvar asset string\nfunc main(){fmt.Print(asset)}\n",
		"asset.txt": "one",
	} {
		fixtureControlWrite(t, filepath.Join(root, name), data)
	}
}

func fixtureControlWrite(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func fixtureControlCommand(ctx context.Context, root, output string, extra ...string) *exec.Cmd {
	args := append([]string{"build", "-o", output}, extra...)
	cmd := exec.CommandContext(ctx, "go", append(args, ".")...)
	cmd.Dir = root
	for _, item := range os.Environ() {
		name, _, _ := strings.Cut(item, "=")
		if !slices.Contains(fixtureNativeOverrideNames, name) {
			cmd.Env = append(cmd.Env, item)
		}
	}
	cmd.Env = append(cmd.Env, "GOWORK=off", "GOENV=off", "GOFLAGS=", "GOTOOLCHAIN=go1.27.2")
	return cmd
}

// Sentinels exercise custody/publication only, never claim host/plugin execution.
func fixtureControlSentinel(cmd *exec.Cmd) ([]byte, error) {
	for i, arg := range cmd.Args {
		if arg == "-o" {
			return nil, os.WriteFile(cmd.Args[i+1], []byte("unit-artifact-sentinel"), 0700)
		}
	}
	return nil, errors.New("control command has no output")
}

func fixtureControlRequest(t *testing.T, c *fixtureBuildArtifacts, root string, extra ...string) string {
	t.Helper()
	output := filepath.Join(t.TempDir(), "executable")
	cmd := fixtureControlCommand(t.Context(), root, output, extra...)
	if out, err := c.build(t.Context(), cmd, root, output, fixtureControlSentinel); err != nil {
		t.Fatalf("control build: %v\n%s", err, out)
	}
	return output
}

func fixtureControlCounts(t *testing.T, c *fixtureBuildArtifacts, builds, hits, bypasses int) {
	t.Helper()
	got := c.stats()
	t.Logf("artifact controls builds=%d hits=%d bypasses=%d", got.builds, got.hits, got.bypasses)
	if got != (fixtureBuildCounts{builds, hits, bypasses}) {
		t.Fatalf("repeated-build contract: got builds=%d hits=%d bypasses=%d; want %d/%d/%d", got.builds, got.hits, got.bypasses, builds, hits, bypasses)
	}
}

func TestFixtureBuildArtifactsIdenticalPrivateCopies(t *testing.T) {
	var c fixtureBuildArtifacts
	t.Cleanup(func() {
		if err := c.close(); err != nil {
			t.Error(err)
		}
	})
	if c.root != "" {
		t.Fatal("cache must start cold and lazy")
	}
	root := fixtureControlSource(t)
	a, b := fixtureControlRequest(t, &c, root), fixtureControlRequest(t, &c, root)
	fixtureControlCounts(t, &c, 1, 1, 0)
	if a == b || strings.HasPrefix(a, c.root+string(os.PathSeparator)) {
		t.Fatal("consumer received cache path")
	}
	for _, path := range []string{a, b, c.root} {
		info, err := os.Lstat(path)
		if err != nil || info.Mode().Perm() != 0700 {
			t.Fatalf("private mode: %s: %v %v", path, info, err)
		}
	}
	entries, err := os.ReadDir(c.root)
	if err != nil || len(entries) == 0 {
		t.Fatalf("missing private cache artifacts: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0400 {
			t.Fatalf("cache artifact not read-only regular file: %v %v", info, err)
		}
	}
	fixtureControlWrite(t, a, "mutated sibling")
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
	d := fixtureControlRequest(t, &c, root)
	data, err := os.ReadFile(d)
	if err != nil || string(data) != "unit-artifact-sentinel" {
		t.Fatalf("sibling mutation poisoned reuse: %q %v", data, err)
	}
	fixtureControlCounts(t, &c, 1, 2, 0)
	cacheRoot := c.root
	if err := c.close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cacheRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owned root survived close: %v", err)
	}
	if _, err := os.Stat(d); err != nil {
		t.Fatalf("close removed consumer: %v", err)
	}
	var next fixtureBuildArtifacts
	t.Cleanup(func() { _ = next.close() })
	fixtureControlRequest(t, &next, root)
	fixtureControlCounts(t, &next, 1, 0, 0)
}

func TestFixtureBuildArtifactsInputSeparation(t *testing.T) {
	var c fixtureBuildArtifacts
	t.Cleanup(func() { _ = c.close() })
	root := fixtureControlSource(t)
	fixtureControlRequest(t, &c, root)
	fixtureControlRequest(t, &c, root)
	fixtureControlCounts(t, &c, 1, 1, 0)
	for _, name := range []string{"ui/node_modules/dep/index.js", ".git/control"} {
		fixtureControlWrite(t, filepath.Join(root, name), "excluded non-input")
		fixtureControlRequest(t, &c, root)
	}
	fixtureControlCounts(t, &c, 1, 3, 0)
	for i, name := range []string{"asset.txt", "templates/template.txt", "plugin.json", "db/schema.sql", "main.go", "go.mod"} {
		path := filepath.Join(root, name)
		old, _ := os.ReadFile(path)
		fixtureControlWrite(t, path, string(old)+"\n// changed input")
		fixtureControlRequest(t, &c, root)
		fixtureControlCounts(t, &c, i+2, 3, 0)
	}
	if err := os.Chmod(filepath.Join(root, "asset.txt"), 0640); err != nil {
		t.Fatal(err)
	}
	fixtureControlRequest(t, &c, root)
	fixtureControlCounts(t, &c, 8, 3, 0)
	fixtureControlRequest(t, &c, fixtureControlSource(t))
	fixtureControlCounts(t, &c, 9, 3, 0)
}

func TestFixtureBuildArtifactsCommandEnvironmentVariants(t *testing.T) {
	for _, variant := range []string{"race", "ldflags", "api", "environment", "compiler", "launcher", "effective-config", "readonly", "argv0", "output-position"} {
		t.Run(variant, func(t *testing.T) {
			var c fixtureBuildArtifacts
			t.Cleanup(func() { _ = c.close() })
			root := fixtureControlSource(t)
			fixtureControlRequest(t, &c, root)
			output := filepath.Join(t.TempDir(), "executable")
			cmd := fixtureControlCommand(t.Context(), root, output)
			switch variant {
			case "race":
				cmd = fixtureControlCommand(t.Context(), root, output, "-race")
			case "ldflags":
				cmd = fixtureControlCommand(t.Context(), root, output, "-ldflags", "-s -w")
			case "api":
				cmd = fixtureControlCommand(t.Context(), root, output, "-ldflags", "-X main.gitHubAPIBaseURL=http://fixture.invalid")
			case "environment":
				cmd.Env = append(cmd.Env, "FIXTURE_CONTROL_VARIANT=changed")
			case "compiler":
				cmd.Env = append(cmd.Env, "GOTOOLCHAIN=go1.26.5")
			case "launcher":
				path := filepath.Join(t.TempDir(), "go-launcher")
				fixtureControlWrite(t, path, "#!/bin/sh\nexec "+cmd.Path+" \"$@\"\n")
				if err := os.Chmod(path, 0700); err != nil {
					t.Fatal(err)
				}
				cmd.Path = path
			case "effective-config":
				path := filepath.Join(t.TempDir(), "goenv")
				fixtureControlWrite(t, path, "GOPRIVATE=fixture.control\n")
				cmd.Env = append(cmd.Env, "GOENV="+path)
			case "readonly":
				cmd.Env = append(cmd.Env, "GOFLAGS=-mod=readonly")
			case "argv0":
				cmd.Args[0] = "distinct-launcher-argv0"
			case "output-position":
				cmd.Args = []string{cmd.Args[0], "build", ".", "-o", output}
			}
			if out, err := c.build(t.Context(), cmd, root, output, fixtureControlSentinel); err != nil {
				t.Fatalf("variant build: %v\n%s", err, out)
			}
			fixtureControlCounts(t, &c, 2, 0, 0)
		})
	}
}

func TestFixtureBuildArtifactsExternalInputsBypass(t *testing.T) {
	for _, flag := range []string{"-overlay", "-modfile", "-ldflags=-s", "-gcflags=all=-N", "-tags=unknown", "native", "goenv-native", "goenv-overlay"} {
		t.Run(flag, func(t *testing.T) {
			var c fixtureBuildArtifacts
			t.Cleanup(func() { _ = c.close() })
			root := fixtureControlSource(t)
			external := filepath.Join(t.TempDir(), "external")
			for i := 0; i < 2; i++ {
				fixtureControlWrite(t, external, fmt.Sprintf("changed %d", i))
				output := filepath.Join(t.TempDir(), "executable")
				cmd := fixtureControlCommand(t.Context(), root, output)
				value := flag
				if flag == "-overlay" || flag == "-modfile" {
					value += "=" + external
				}
				switch flag {
				case "native":
					cmd.Env = append(cmd.Env, "CGO_CFLAGS=-DFIXTURE_EXTERNAL")
				case "goenv-native", "goenv-overlay":
					config := filepath.Join(filepath.Dir(external), "goenv")
					setting := "CGO_CFLAGS=-DFIXTURE_EXTERNAL\n"
					if flag == "goenv-overlay" {
						setting = "GOFLAGS=-overlay=" + external + "\n"
					}
					fixtureControlWrite(t, config, setting)
					cmd.Env = append(cmd.Env, "GOENV="+config)
					// Remove inherited overrides before checking the GOENV settings.
					var env []string
					for _, item := range cmd.Env {
						if !strings.HasPrefix(item, "GOFLAGS=") && !strings.HasPrefix(item, "CGO_CFLAGS=") {
							env = append(env, item)
						}
					}
					cmd.Env = env
				default:
					cmd.Env = append(cmd.Env, "GOFLAGS="+value)
				}
				wantArgs, wantEnv := strings.Join(cmd.Args, "\x00"), strings.Join(cmd.Env, "\x00")
				run := func(got *exec.Cmd) ([]byte, error) {
					if strings.Join(got.Args, "\x00") != wantArgs || strings.Join(got.Env, "\x00") != wantEnv {
						return nil, errors.New("bypass rewrote original command")
					}
					return fixtureControlSentinel(got)
				}
				if out, err := c.build(t.Context(), cmd, root, output, run); err != nil {
					t.Fatalf("bypass: %v\n%s", err, out)
				}
			}
			fixtureControlCounts(t, &c, 2, 0, 2)
			if c.root != "" {
				t.Fatal("bypass allocated cache")
			}
		})
	}
}

var fixtureControlNativeEnvironmentNames = []string{
	"CC", "CXX", "AR", "PKG_CONFIG",
	"CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_FFLAGS", "CGO_LDFLAGS",
	"CPATH", "C_INCLUDE_PATH", "CPLUS_INCLUDE_PATH", "OBJC_INCLUDE_PATH",
	"LIBRARY_PATH", "COMPILER_PATH", "GCC_EXEC_PREFIX",
	"SDKROOT", "DEVELOPER_DIR", "TOOLCHAINS",
	"PKG_CONFIG_PATH", "PKG_CONFIG_LIBDIR", "PKG_CONFIG_SYSROOT_DIR", "PKG_CONFIG_TOP_BUILD_DIR",
	"LD_LIBRARY_PATH", "LD_PRELOAD", "LD_AUDIT", "LD_RUN_PATH",
	"DYLD_LIBRARY_PATH", "DYLD_FRAMEWORK_PATH", "DYLD_FALLBACK_LIBRARY_PATH",
	"DYLD_FALLBACK_FRAMEWORK_PATH", "DYLD_INSERT_LIBRARIES", "DYLD_ROOT_PATH",
}

// These callbacks read external bytes directly to control publication/bypass.
// They do not prove cgo compilation or invalidation of Go's own native cache.
func TestFixtureBuildArtifactsNativeExternalPathMutationBypass(t *testing.T) {
	for _, name := range fixtureControlNativeEnvironmentNames {
		t.Run(name, func(t *testing.T) {
			var c fixtureBuildArtifacts
			t.Cleanup(func() { _ = c.close() })
			root := fixtureControlSource(t)
			externalRoot := t.TempDir()
			header := filepath.Join(externalRoot, "external.h")
			calls := 0
			for _, want := range []string{"external-header-A", "external-header-B"} {
				fixtureControlWrite(t, header, want)
				output := filepath.Join(t.TempDir(), "executable")
				cmd := fixtureControlCommand(t.Context(), root, output)
				var env []string
				for _, item := range cmd.Env {
					key, _, _ := strings.Cut(item, "=")
					native := false
					for _, known := range fixtureControlNativeEnvironmentNames {
						if key == known {
							native = true
							break
						}
					}
					if !native {
						env = append(env, item)
					}
				}
				cmd.Env = append(env, name+"="+externalRoot)
				wantArgs, wantEnv := strings.Join(cmd.Args, "\x00"), strings.Join(cmd.Env, "\x00")
				run := func(got *exec.Cmd) ([]byte, error) {
					calls++
					if strings.Join(got.Args, "\x00") != wantArgs || strings.Join(got.Env, "\x00") != wantEnv {
						t.Errorf("native path bypass rewrote original argv/environment for %s", name)
					}
					data, err := os.ReadFile(header)
					if err != nil {
						return nil, err
					}
					for i, arg := range got.Args {
						if arg == "-o" {
							return nil, os.WriteFile(got.Args[i+1], data, 0700)
						}
					}
					return nil, errors.New("native path control has no output")
				}
				if out, err := c.build(t.Context(), cmd, root, output, run); err != nil {
					t.Fatalf("native path control: %v\n%s", err, out)
				}
				got, err := os.ReadFile(output)
				if err != nil || string(got) != want {
					t.Errorf("same-path external bytes became stale for %s: got %q, want %q: %v", name, got, want, err)
				}
			}
			if calls != 2 {
				t.Errorf("native external path callback ran %d times; want 2", calls)
			}
			if c.root != "" {
				t.Error("native external path bypass allocated a cache root")
			}
			fixtureControlCounts(t, &c, 2, 0, 2)
		})
	}
}

func TestFixtureBuildArtifactsControlCommandHermeticNativeEnvironment(t *testing.T) {
	root := fixtureControlSource(t)
	customPath := t.TempDir()
	for _, name := range fixtureControlNativeEnvironmentNames {
		value := customPath
		switch name {
		case "CC":
			value = "clang"
		case "CXX":
			value = "clang++"
		case "AR":
			value = "ar"
		case "PKG_CONFIG":
			value = "pkg-config"
		case "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_FFLAGS", "CGO_LDFLAGS":
			value = "-DFIXTURE_INHERITED_NATIVE"
		}
		t.Setenv(name, value)
	}
	t.Setenv("WFCTL_FIXTURE_CONTROL_ENV_SENTINEL", "unit-must-retain")
	parentEnv := strings.Join(os.Environ(), "\x00")
	var c fixtureBuildArtifacts
	t.Cleanup(func() { _ = c.close() })
	for i := 0; i < 2; i++ {
		output := filepath.Join(t.TempDir(), "executable")
		cmd := fixtureControlCommand(t.Context(), root, output)
		sentinel := false
		for _, item := range cmd.Env {
			key, value, _ := strings.Cut(item, "=")
			for _, native := range fixtureControlNativeEnvironmentNames {
				if key == native && value != "" {
					t.Errorf("unit control retained inherited native override %s", key)
				}
			}
			if item == "WFCTL_FIXTURE_CONTROL_ENV_SENTINEL=unit-must-retain" {
				sentinel = true
			}
		}
		if !sentinel {
			t.Error("unit control discarded an unrelated environment variable")
		}
		if strings.Join(os.Environ(), "\x00") != parentEnv {
			t.Error("unit command normalization rewrote the process environment")
		}
		if out, err := c.build(t.Context(), cmd, root, output, fixtureControlSentinel); err != nil {
			t.Fatalf("hermetic native environment control: %v\n%s", err, out)
		}
	}
	fixtureControlCounts(t, &c, 1, 1, 0)
}

func TestFixtureBuildArtifactsRealOverlayMutation(t *testing.T) {
	var c fixtureBuildArtifacts
	t.Cleanup(func() { _ = c.close() })
	root := fixtureControlSource(t)
	external := t.TempDir()
	asset, overlay := filepath.Join(external, "asset.txt"), filepath.Join(external, "overlay.json")
	sourceAsset, err := filepath.EvalSymlinks(filepath.Join(root, "asset.txt"))
	if err != nil {
		t.Fatal(err)
	}
	fixtureControlWrite(t, overlay, fmt.Sprintf(`{"Replace":{%q:%q}}`, sourceAsset, asset))
	for _, want := range []string{"first-overlay", "second-overlay"} {
		fixtureControlWrite(t, asset, want)
		output := filepath.Join(t.TempDir(), "executable")
		cmd := fixtureControlCommand(t.Context(), root, output)
		cmd.Env = append(cmd.Env, "GOFLAGS=-overlay="+overlay)
		if out, err := c.build(t.Context(), cmd, root, output, (*exec.Cmd).CombinedOutput); err != nil {
			t.Fatalf("real overlay build: %v\n%s", err, out)
		}
		got, err := exec.CommandContext(t.Context(), output).CombinedOutput()
		if err != nil || string(got) != want {
			t.Fatalf("real overlay output=%q: %v", got, err)
		}
	}
	fixtureControlCounts(t, &c, 2, 0, 2)
}

func TestFixtureBuildArtifactsFailureRetry(t *testing.T) {
	for _, failure := range []string{"failed-partial", "cancelled-partial", "symlink", "directory", "special"} {
		t.Run(failure, func(t *testing.T) {
			var c fixtureBuildArtifacts
			t.Cleanup(func() { _ = c.close() })
			root := fixtureControlSource(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			output := filepath.Join(t.TempDir(), "executable")
			cmd := fixtureControlCommand(ctx, root, output)
			partial := ""
			run := func(cmd *exec.Cmd) ([]byte, error) {
				for i, arg := range cmd.Args {
					if arg == "-o" {
						partial = cmd.Args[i+1]
					}
				}
				switch failure {
				case "failed-partial":
					_, _ = fixtureControlSentinel(cmd)
					return nil, errors.New("expected build failure")
				case "cancelled-partial":
					_, _ = fixtureControlSentinel(cmd)
					cancel()
					return nil, nil
				case "symlink":
					return nil, os.Symlink(filepath.Join(root, "asset.txt"), partial)
				case "directory":
					return nil, os.Mkdir(partial, 0700)
				case "special":
					return exec.Command("mkfifo", partial).CombinedOutput()
				}
				return nil, nil
			}
			if _, err := c.build(ctx, cmd, root, output, run); err == nil {
				t.Error("invalid/failed/cancelled artifact was published")
			}
			if _, err := os.Lstat(partial); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("partial artifact survived failed publication: %v", err)
			}
			fixtureControlRequest(t, &c, root)
			fixtureControlRequest(t, &c, root)
			fixtureControlCounts(t, &c, 2, 1, 0)
		})
	}
}

func TestFixtureBuildArtifactsConcurrentCancellation(t *testing.T) {
	var c fixtureBuildArtifacts
	ctx, cancelOwner := context.WithTimeout(t.Context(), 3*time.Minute)
	waitCtx, cancelWaiter := context.WithCancel(ctx)
	owned, err := os.MkdirTemp("", "wfctl-concurrent-control-")
	if err != nil {
		cancelWaiter()
		cancelOwner()
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseOwner := func() { releaseOnce.Do(func() { close(release) }) }
	lifecycle := fixtureControlLifecycle{
		cancel:  func() { cancelWaiter(); cancelOwner() },
		release: releaseOwner,
		remove:  func() error { return errors.Join(c.close(), os.RemoveAll(owned)) },
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := lifecycle.close(cleanupCtx); err != nil {
			t.Errorf("fixture cleanup incomplete; owned paths retained if not joined: %v", err)
		}
	})
	// All source and consumer paths exist before work starts. Outputs stay
	// outside the immutable fingerprint root. Only joined cleanup removes them.
	root := filepath.Join(owned, "source")
	fixtureControlPopulateSource(t, root)
	outputRoot := filepath.Join(owned, "outputs")
	if err := os.MkdirAll(outputRoot, 0700); err != nil {
		t.Fatal(err)
	}
	ownerOutput := filepath.Join(outputRoot, "owner")
	waitOutput := filepath.Join(outputRoot, "cancelled-waiter")
	const callers = 6
	outputs := make([]string, callers)
	for i := range outputs {
		outputs[i] = filepath.Join(outputRoot, fmt.Sprintf("waiter-%d", i))
	}
	var attempts atomic.Int32
	run := func(cmd *exec.Cmd) ([]byte, error) {
		if attempts.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return fixtureControlSentinel(cmd)
	}
	owner := lifecycle.start(func() error {
		_, err := c.build(ctx, fixtureControlCommand(ctx, root, ownerOutput), root, ownerOutput, run)
		return err
	})
	if err := fixtureControlAwaitReady(ctx, started, owner); err != nil {
		t.Fatalf("owner did not reach the publication gate: %v", err)
	}
	waitCmd := fixtureControlCommand(waitCtx, root, waitOutput)
	key, outputIndex, err := fixtureBuildKey(ctx, waitCmd, root)
	if err != nil {
		t.Fatal(err)
	}
	waiting := make(chan struct{})
	waitContext := &fixtureControlWaitContext{Context: waitCtx, waiting: waiting}
	waiter := lifecycle.start(func() error {
		_, err := c.buildKey(waitContext, waitCmd, key, outputIndex, waitOutput, run)
		return err
	})
	if err := fixtureControlAwaitReady(ctx, waiting, waiter); err != nil {
		t.Fatalf("waiter did not enter the cache wait: %v", err)
	}
	cancelWaiter()
	if err := waiter.wait(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled waiter consumed/build artifact: %v", err)
	}
	if _, err := os.Stat(waitOutput); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("cancelled waiter created executable: %v", err)
	}
	consumers := make([]*fixtureControlOperation, 0, callers)
	for _, output := range outputs {
		consumers = append(consumers, lifecycle.start(func() error {
			_, err := c.build(ctx, fixtureControlCommand(ctx, root, output), root, output, run)
			return err
		}))
	}
	releaseOwner()
	if err := owner.wait(ctx); err != nil {
		t.Error(err)
	}
	for _, consumer := range consumers {
		if err := consumer.wait(ctx); err != nil {
			t.Error(err)
		}
	}
	if got := attempts.Load(); got != 1 {
		t.Errorf("repeated-build concurrency contract: actual builds=%d; want 1", got)
	}
	fixtureControlCounts(t, &c, 1, callers, 0)
}

type fixtureControlWaitContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

var errFixtureControlEarlyCompletion = errors.New("fixture operation completed before readiness")

type fixtureControlOperation struct {
	done chan struct{}
	err  error // Read only after done is observed.
}

type fixtureControlLifecycle struct {
	operations []*fixtureControlOperation // Owned by the test goroutine until close.
	cancel     func()
	release    func()
	remove     func() error
	closeOnce  sync.Once
	closeErr   error
}

func (l *fixtureControlLifecycle) start(run func() error) *fixtureControlOperation {
	op := &fixtureControlOperation{done: make(chan struct{})}
	l.operations = append(l.operations, op)
	go func() {
		op.err = run()
		close(op.done)
	}()
	return op
}

func (op *fixtureControlOperation) wait(ctx context.Context) error {
	select {
	case <-op.done:
		return op.err
	default:
	}
	select {
	case <-op.done:
		return op.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func fixtureControlAwaitReady(ctx context.Context, ready <-chan struct{}, op *fixtureControlOperation) error {
	early := func() error { return errors.Join(errFixtureControlEarlyCompletion, op.err) }
	select {
	case <-op.done:
		return early()
	default:
	}
	select {
	case <-ready:
		select {
		case <-op.done:
			return early()
		default:
			return nil
		}
	case <-op.done:
		return early()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *fixtureControlLifecycle) close(ctx context.Context) error {
	l.closeOnce.Do(func() {
		l.cancel()
		l.release()
		// Operation failures remain available to assertions. Cleanup requires
		// completion, not a successful result, before it may remove storage.
		for i, op := range l.operations {
			select {
			case <-op.done:
				continue
			default:
			}
			select {
			case <-op.done:
			case <-ctx.Done():
				l.closeErr = fmt.Errorf("join fixture operation %d: %w", i, ctx.Err())
				return
			}
		}
		l.closeErr = l.remove()
	})
	return l.closeErr
}

func TestFixtureBuildArtifactsLifecycleEarlyCompletion(t *testing.T) {
	failure := errors.New("benign failure before readiness")
	for _, tc := range []struct {
		name string
		err  error
	}{{"success", nil}, {"failure", failure}} {
		t.Run(tc.name, func(t *testing.T) {
			var l fixtureControlLifecycle
			op := l.start(func() error { return tc.err })
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if err := op.wait(ctx); !errors.Is(err, tc.err) {
				t.Fatalf("early operation result changed: %v", err)
			}
			// Completion is observed before the readiness check: the deadline
			// only bounds a broken check; it does not establish the ordering.
			err := fixtureControlAwaitReady(ctx, make(chan struct{}), op)
			if !errors.Is(err, errFixtureControlEarlyCompletion) || tc.err != nil && !errors.Is(err, tc.err) {
				t.Fatalf("early completion was not reported: %v", err)
			}
		})
	}
}

func TestFixtureBuildArtifactsLifecycleCleanupJoins(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	release, stopping, finish := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var releaseOnce, finishOnce sync.Once
	releaseOwner := func() { releaseOnce.Do(func() { close(release) }) }
	finishOwner := func() { finishOnce.Do(func() { close(finish) }) }
	var canceled, released, removed atomic.Int32
	var releasedBeforeCancel atomic.Bool
	var op *fixtureControlOperation
	l := fixtureControlLifecycle{
		cancel: func() { canceled.Add(1); cancel() },
		release: func() {
			if ctx.Err() == nil {
				releasedBeforeCancel.Store(true)
			}
			released.Add(1)
			releaseOwner()
		},
		remove: func() error {
			removed.Add(1)
			select {
			case <-op.done:
				return nil
			default:
				return errors.New("fixture storage removed before operation joined")
			}
		},
	}
	op = l.start(func() error {
		<-ctx.Done()
		<-release
		close(stopping)
		<-finish
		return errors.New("benign operation failure during cleanup")
	})
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cleanupCancel()
	joining := make(chan struct{})
	joinContext := &fixtureControlWaitContext{Context: cleanupCtx, waiting: joining}
	closed := make(chan struct{})
	var closeErr error
	go func() {
		closeErr = l.close(joinContext)
		close(closed)
	}()
	t.Cleanup(func() {
		cancel()
		releaseOwner()
		finishOwner()
		joinCtx, joinCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer joinCancel()
		select {
		case <-op.done:
		case <-joinCtx.Done():
			t.Error("cleanup control operation did not stop")
		}
		select {
		case <-closed:
		case <-joinCtx.Done():
			t.Error("cleanup control did not return")
		}
	})
	select {
	case <-stopping:
	case <-cleanupCtx.Done():
		t.Fatal("cleanup did not cancel and release its operation")
	}
	select {
	case <-joining:
	case <-closed:
		t.Fatal("cleanup returned before joining its operation")
	case <-cleanupCtx.Done():
		t.Fatal("cleanup did not enter its join")
	}
	if removed.Load() != 0 || releasedBeforeCancel.Load() {
		t.Fatal("cleanup did not preserve cancel, release, join, remove ordering")
	}
	finishOwner()
	select {
	case <-closed:
		if closeErr != nil {
			t.Fatal(closeErr)
		}
	case <-cleanupCtx.Done():
		t.Fatal("cleanup did not join its operation")
	}
	if err := l.close(cleanupCtx); err != nil || canceled.Load() != 1 || released.Load() != 1 || removed.Load() != 1 {
		t.Fatal("fixture cleanup was not idempotent")
	}
}

func TestFixtureBuildArtifactsLifecycleIncompleteJoinRetainsStorage(t *testing.T) {
	finish := make(chan struct{})
	var removed bool
	l := fixtureControlLifecycle{cancel: func() {}, release: func() {}, remove: func() error { removed = true; return nil }}
	op := l.start(func() error { <-finish; return nil })
	t.Cleanup(func() {
		close(finish)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := op.wait(ctx); err != nil {
			t.Errorf("retained operation did not stop: %v", err)
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := l.close(ctx); !errors.Is(err, context.Canceled) || removed {
		t.Fatalf("incomplete join removed storage or lost its failure: %v", err)
	}
}

func (c *fixtureControlWaitContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func TestFixtureBuildArtifactsUnknownArgumentsBypass(t *testing.T) {
	for _, args := range [][]string{{"-mod=mod"}, {"-overlay=outside.json"}, {"-modfile=outside.mod"}, {"-gcflags=all=-N"}, {"-ldflags", "-extldflags=-L/outside"}, {"-ldflags", "-importcfg /outside/config"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			var c fixtureBuildArtifacts
			t.Cleanup(func() { _ = c.close() })
			root := fixtureControlSource(t)
			for i := 0; i < 2; i++ {
				output := filepath.Join(t.TempDir(), "executable")
				cmd := fixtureControlCommand(t.Context(), root, output, args...)
				want := strings.Join(cmd.Args, "\x00")
				run := func(got *exec.Cmd) ([]byte, error) {
					if strings.Join(got.Args, "\x00") != want {
						return nil, errors.New("unknown-argument bypass rewrote build")
					}
					return fixtureControlSentinel(got)
				}
				if out, err := c.build(t.Context(), cmd, root, output, run); err != nil {
					t.Fatalf("argument bypass: %v\n%s", err, out)
				}
			}
			fixtureControlCounts(t, &c, 2, 0, 2)
		})
	}
}

func TestFixtureBuildArtifactsExclusiveCopy(t *testing.T) {
	var c fixtureBuildArtifacts
	t.Cleanup(func() { _ = c.close() })
	root := fixtureControlSource(t)
	output := fixtureControlRequest(t, &c, root)
	cmd := fixtureControlCommand(t.Context(), root, output)
	if _, err := c.build(t.Context(), cmd, root, output, fixtureControlSentinel); err == nil {
		t.Fatal("existing consumer executable was overwritten instead of exclusive copy failure")
	}
	fixtureControlCounts(t, &c, 1, 1, 0)
}

func TestFixtureBuildArtifactsEffectiveConfigMutation(t *testing.T) {
	var c fixtureBuildArtifacts
	t.Cleanup(func() { _ = c.close() })
	root := fixtureControlSource(t)
	config := filepath.Join(t.TempDir(), "goenv")
	for i := 0; i < 2; i++ {
		fixtureControlWrite(t, config, fmt.Sprintf("GOPRIVATE=fixture%d.control\n", i))
		output := filepath.Join(t.TempDir(), "executable")
		cmd := fixtureControlCommand(t.Context(), root, output)
		cmd.Env = append(cmd.Env, "GOENV="+config)
		if out, err := c.build(t.Context(), cmd, root, output, fixtureControlSentinel); err != nil {
			t.Fatalf("effective config mutation: %v\n%s", err, out)
		}
	}
	fixtureControlCounts(t, &c, 2, 0, 0)
}

func TestFixtureBuildArtifactsOrdinaryFailureTeardown(t *testing.T) {
	if path := os.Getenv("WFCTL_FIXTURE_TEARDOWN_CONTROL"); path != "" {
		root := fixtureControlSource(t)
		fixtureControlRequest(t, &invocationFixtureBuilds, root)
		if invocationFixtureBuilds.root == "" {
			t.Fatal("lazy invocation cache was not allocated")
		}
		fixtureControlWrite(t, path, invocationFixtureBuilds.root)
		t.Error("expected ordinary failure teardown control")
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "owned-root")
	cmd := exec.CommandContext(t.Context(), self, "-test.run=^TestFixtureBuildArtifactsOrdinaryFailureTeardown$", "-test.count=1")
	cmd.Env = append(os.Environ(), "WFCTL_FIXTURE_TEARDOWN_CONTROL="+path)
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "expected ordinary failure teardown control") {
		t.Fatalf("not an ordinary assertion failure: %v\n%s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		t.Fatalf("no teardown root evidence: %v", err)
	}
	if _, err := os.Lstat(string(data)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invocation root survived ordinary test failure: %v", err)
	}
}

func TestFixtureBuildArtifactsObservation(t *testing.T) {
	const secret = "private-observation-input-must-not-be-logged"
	tests := []struct {
		name           string
		beforeCancel   bool
		beforeDeadline bool
		missingProbe   bool
		duringCancel   bool
		bypass         bool
		fail           bool
	}{
		{name: "success-and-cache-reuse"},
		{name: "build-failure", fail: true},
		{name: "build-cancellation", duringCancel: true},
		{name: "already-canceled", beforeCancel: true},
		{name: "already-expired-deadline", beforeDeadline: true},
		{name: "failed-probe", missingProbe: true, fail: true},
		{name: "unobserved-bypass", bypass: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var c fixtureBuildArtifacts
			t.Cleanup(func() {
				if err := c.close(); err != nil {
					t.Error(err)
				}
			})
			root := fixtureControlSource(t)
			ctx, cancel := context.WithCancel(t.Context())
			if tt.beforeDeadline {
				cancel()
				ctx, cancel = context.WithTimeout(t.Context(), 0)
			}
			defer cancel()
			if tt.beforeCancel {
				cancel()
			}
			output := filepath.Join(t.TempDir(), "executable")
			cmd := fixtureControlCommand(ctx, root, output)
			cmd.Env = append(cmd.Env, "FIXTURE_OBSERVATION_SECRET="+secret)
			if tt.bypass {
				cmd.Args = append(cmd.Args, "-unknown-fixture-flag")
			}
			if tt.missingProbe {
				cmd.Path = filepath.Join(t.TempDir(), "missing-go")
			}
			privateErr := errors.New(secret)
			calls := 0
			run := func(cmd *exec.Cmd) ([]byte, error) {
				calls++
				if tt.duringCancel {
					cancel()
					return []byte("canceled output"), ctx.Err()
				}
				if tt.fail {
					return []byte("original failure output"), privateErr
				}
				return fixtureControlSentinel(cmd)
			}
			var observation fixtureBuildObservation
			data, err := c.buildObserved(ctx, cmd, root, output, run, &observation)
			if tt.fail && (!errors.Is(err, privateErr) || string(data) != "original failure output") {
				t.Fatalf("original failure bytes/error changed: %q %v", data, err)
			}
			if (tt.beforeCancel || tt.duringCancel) && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation changed: %v", err)
			}
			if tt.beforeDeadline && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("deadline changed: %v", err)
			}
			if !tt.fail && !tt.beforeCancel && !tt.beforeDeadline && !tt.duringCancel && err != nil {
				t.Fatal(err)
			}
			wantCalls := 1
			if tt.beforeCancel || tt.beforeDeadline {
				wantCalls = 0
			}
			if calls != wantCalls || observation.buildRuns != wantCalls || observation.failed != (err != nil) {
				t.Fatalf("run/result observation: calls=%d observation=%s", calls, observation)
			}
			wantContext := "none"
			if tt.beforeCancel || tt.duringCancel {
				wantContext = "canceled"
			}
			if tt.beforeDeadline {
				wantContext = "deadline"
			}
			if observation.contextStatus != wantContext || observation.keyFailed != (tt.bypass || tt.missingProbe) {
				t.Fatalf("context/key observation: %s", observation)
			}
			unobserved := tt.beforeCancel || tt.beforeDeadline || tt.bypass || tt.missingProbe
			wantProbe := !tt.beforeCancel && !tt.beforeDeadline && !tt.bypass
			if observation.probeAttempted != wantProbe || observation.probeFailed != tt.missingProbe {
				t.Fatalf("probe observation: %s", observation)
			}
			if unobserved {
				if observation.goVersion != "" || observation.goRoot != "" || observation.goToolDir != "" || observation.toolchain != "" {
					t.Fatalf("unobserved selection invented: %s", observation)
				}
			} else if observation.goVersion != "go1.27.2" || observation.toolchain != "go1.27.2" || observation.goRoot == "" || observation.goToolDir == "" || observation.goOS == "" || observation.goArch == "" {
				t.Fatalf("actual selected child compiler missing: %s", observation)
			}
			if observation.probeElapsed < 0 || observation.keyElapsed < observation.probeElapsed || observation.buildElapsed < 0 || observation.totalElapsed < observation.keyElapsed+observation.buildElapsed {
				t.Fatalf("phase timings overlap or are invalid: %s", observation)
			}
			if strings.Contains(observation.String(), secret) || strings.Contains(observation.String(), "FIXTURE_OBSERVATION_SECRET") {
				t.Fatal("diagnostic exposed environment or arbitrary error text")
			}
			if tt.fail || tt.beforeCancel || tt.beforeDeadline || tt.duringCancel || tt.bypass {
				return
			}
			if observation.probeElapsed <= 0 || observation.buildElapsed <= 0 {
				t.Fatalf("executed probe/build timings missing: %s", observation)
			}
			// Old nil-observer entry point must reuse the observed key unchanged.
			second := filepath.Join(t.TempDir(), "second")
			next := fixtureControlCommand(t.Context(), root, second)
			next.Env = append(next.Env, "FIXTURE_OBSERVATION_SECRET="+secret)
			if _, err := c.build(t.Context(), next, root, second, fixtureControlSentinel); err != nil {
				t.Fatal(err)
			}
			fixtureControlCounts(t, &c, 1, 1, 0)
			third := filepath.Join(t.TempDir(), "third")
			last := fixtureControlCommand(t.Context(), root, third)
			last.Env = append(last.Env, "FIXTURE_OBSERVATION_SECRET="+secret)
			var hit fixtureBuildObservation
			if _, err := c.buildObserved(t.Context(), last, root, third, fixtureControlSentinel, &hit); err != nil {
				t.Fatal(err)
			}
			fixtureControlCounts(t, &c, 1, 2, 0)
			if hit.buildRuns != 0 || hit.buildElapsed != 0 || hit.goVersion != "go1.27.2" || hit.failed {
				t.Fatalf("cache reuse incorrectly reported an executed build: %s", hit)
			}
		})
	}
}

func TestFixtureBuildArtifactsObservationReuse(t *testing.T) {
	var c fixtureBuildArtifacts
	t.Cleanup(func() { _ = c.close() })
	root := fixtureControlSource(t)
	var observation fixtureBuildObservation
	build := func(ctx context.Context, bypass bool) error {
		output := filepath.Join(t.TempDir(), "executable")
		cmd := fixtureControlCommand(ctx, root, output)
		if bypass {
			cmd.Args = append(cmd.Args, "-unknown-fixture-flag")
		}
		_, err := c.buildObserved(ctx, cmd, root, output, fixtureControlSentinel, &observation)
		return err
	}
	if err := build(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if observation.buildRuns != 1 || observation.goVersion != "go1.27.2" {
		t.Fatalf("initial observed build missing: %s", observation)
	}
	if err := build(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if observation.buildRuns != 0 || observation.buildElapsed != 0 || observation.goVersion != "go1.27.2" {
		t.Fatalf("reused observation retained executed build: %s", observation)
	}
	if err := build(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if observation.goVersion != "" || observation.goRoot != "" || observation.goToolDir != "" || observation.goOS != "" || observation.goArch != "" || observation.toolchain != "" || observation.probeAttempted || observation.probeFailed || observation.probeElapsed != 0 || observation.buildRuns != 1 || !observation.keyFailed {
		t.Fatalf("reused observation retained prior selection/probe: %s", observation)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := build(ctx, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("reused canceled observation changed error: %v", err)
	}
	if observation.goVersion != "" || observation.probeAttempted || observation.keyFailed || observation.buildRuns != 0 || observation.probeElapsed != 0 || observation.keyElapsed != 0 || observation.buildElapsed != 0 || !observation.failed || observation.contextStatus != "canceled" {
		t.Fatalf("reused canceled observation retained prior phases: %s", observation)
	}
	fixtureControlCounts(t, &c, 2, 1, 1)
}

func TestDiscoveryBuildUsesInvokingToolchain(t *testing.T) {
	root := fixtureControlSource(t)
	fixtureControlWrite(t, filepath.Join(root, "main.go"), "package main\nimport (\"embed\"; \"fmt\"; \"runtime\")\nvar _ embed.FS\n//go:embed asset.txt\nvar asset string\nfunc main(){fmt.Printf(\"%s:%s\",runtime.Version(),asset)}\n")
	fake := t.TempDir()
	launcher := filepath.Join(fake, "go")
	fixtureControlWrite(t, launcher, "#!/bin/sh\nprintf '%s\\n' 'wrong-path-go-launcher' >&2\nexit 1\n")
	if err := os.Chmod(launcher, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fake+string(os.PathListSeparator)+os.Getenv("PATH"))
	output := filepath.Join(t.TempDir(), "executable")
	discoveryBuild(t, root, output, ".")
	got, err := exec.CommandContext(t.Context(), output).CombinedOutput()
	if err != nil {
		t.Fatalf("actual invoking-compiler artifact: %v", err)
	}
	if want := runtime.Version() + ":one"; string(got) != want {
		t.Fatalf("discovery selected compiler output=%q, want %q", got, want)
	}
}

func TestFixtureInvokingGoStartupPath(t *testing.T) {
	if os.Getenv("WFCTL_FIXTURE_STARTUP_GO_CONTROL") == "child" {
		if os.Getenv("WFCTL_FIXTURE_MISSING_GO_CONTROL") == "yes" {
			fixtureInvokingGoBinary(t)
			t.Fatal("missing startup compiler was accepted")
		}
		root := fixtureControlSource(t)
		fixtureControlWrite(t, filepath.Join(root, "main.go"), "package main\nimport (\"embed\"; \"fmt\"; \"runtime\")\nvar _ embed.FS\n//go:embed asset.txt\nvar asset string\nfunc main(){fmt.Printf(\"%s:%s\",runtime.Version(),asset)}\n")
		fake := t.TempDir()
		fixtureControlWrite(t, filepath.Join(fake, "go"), "#!/bin/sh\nprintf '%s\\n' 'wrong-startup-path-go-launcher' >&2\nexit 1\n")
		if err := os.Chmod(filepath.Join(fake, "go"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fake+string(os.PathListSeparator)+os.Getenv("PATH"))
		output := filepath.Join(t.TempDir(), "executable")
		discoveryBuild(t, root, output, ".")
		got, err := exec.CommandContext(t.Context(), output).CombinedOutput()
		if err != nil {
			t.Fatalf("startup compiler artifact: %v", err)
		}
		if want := runtime.Version() + ":one"; string(got) != want {
			t.Fatalf("startup selected compiler output=%q, want %q", got, want)
		}
		t.Logf("startup compiler artifact=%s", got)
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	invoking := fixtureInvokingGoBinary(t)
	for _, tc := range []struct {
		name, path string
		missing    bool
	}{
		{"misleading-process-start-GOROOT", filepath.Dir(invoking) + string(os.PathListSeparator) + os.Getenv("PATH"), false},
		{"missing-startup-compiler-fails-closed", t.TempDir(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, self, "-test.run=^TestFixtureInvokingGoStartupPath$", "-test.v")
			cmd.WaitDelay = 5 * time.Second
			for _, item := range os.Environ() {
				name, _, _ := strings.Cut(item, "=")
				if name != "GOROOT" && name != "PATH" && name != "WFCTL_FIXTURE_STARTUP_GO_CONTROL" && name != "WFCTL_FIXTURE_MISSING_GO_CONTROL" {
					cmd.Env = append(cmd.Env, item)
				}
			}
			cmd.Env = append(cmd.Env, "GOROOT="+t.TempDir(), "PATH="+tc.path, "WFCTL_FIXTURE_STARTUP_GO_CONTROL=child")
			if tc.missing {
				cmd.Env = append(cmd.Env, "WFCTL_FIXTURE_MISSING_GO_CONTROL=yes")
			}
			got, err := cmd.CombinedOutput()
			if ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay) {
				t.Fatalf("startup control did not finish: %v, %v", ctx.Err(), err)
			}
			if tc.missing {
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(got), "locate invoking Go compiler:") {
					t.Fatalf("missing compiler did not fail closed: %v\n%s", err, got)
				}
			} else if err != nil || !strings.Contains(string(got), "startup compiler artifact="+runtime.Version()+":one") {
				t.Fatalf("startup compiler artifact subprocess: %v\n%s", err, got)
			}
		})
	}
}

func TestRegistryFallbackUsesInvokingToolchain(t *testing.T) {
	mode := os.Getenv("WFCTL_FIXTURE_REGISTRY_GO_CONTROL")
	if mode == "normal" || mode == "trap" {
		if mode == "trap" {
			fake := t.TempDir()
			fixtureControlWrite(t, filepath.Join(fake, "go"), "#!/bin/sh\nprintf '%s\\n' 'wrong-registry-path-go-launcher' >&2\nexit 1\n")
			if err := os.Chmod(filepath.Join(fake, "go"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", fake+string(os.PathListSeparator)+os.Getenv("PATH"))
		}
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		build := registrySyncHostBuildCommand(t, ctx, runtime.GOOS, filepath.Join(t.TempDir(), "wfctl"), "http://fixture.invalid")
		probe := exec.CommandContext(ctx, build.Path, "env", "GOVERSION")
		probe.Env = build.Env
		probe.WaitDelay = 5 * time.Second
		got, err := probe.CombinedOutput()
		if err != nil {
			t.Fatalf("probe registry build compiler: %v\n%s", err, got)
		}
		if version := strings.TrimSpace(string(got)); version != runtime.Version() {
			t.Fatalf("registry selected compiler probe=%q, want %q", version, runtime.Version())
		}
		t.Logf("registry compiler probe=%s", runtime.Version())
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"normal", "trap"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, self, "-test.run=^TestRegistryFallbackUsesInvokingToolchain$", "-test.v")
			cmd.WaitDelay = 5 * time.Second
			for _, item := range os.Environ() {
				name, _, _ := strings.Cut(item, "=")
				if name != "WFCTL_REGISTRY_SYNC_HOST_BINARY" && name != "WFCTL_FIXTURE_REGISTRY_GO_CONTROL" {
					cmd.Env = append(cmd.Env, item)
				}
			}
			cmd.Env = append(cmd.Env, "WFCTL_FIXTURE_REGISTRY_GO_CONTROL="+mode)
			got, err := cmd.CombinedOutput()
			if ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay) {
				t.Fatalf("registry compiler control did not finish: %v, %v", ctx.Err(), err)
			}
			if err != nil || !strings.Contains(string(got), "registry compiler probe="+runtime.Version()) {
				t.Fatalf("registry compiler subprocess: %v\n%s", err, got)
			}
		})
	}
}
