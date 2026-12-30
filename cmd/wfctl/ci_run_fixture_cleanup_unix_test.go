//go:build linux || darwin

package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	workflow "github.com/GoCodeAlone/workflow"
	"github.com/GoCodeAlone/workflow/config"
	"github.com/GoCodeAlone/workflow/handlers"
	"github.com/GoCodeAlone/workflow/module"
)

// A transport recorder, not a cleanup policy. Even a request against a
// foreign ID is recorded before any simulated effect. The real phase
// reporter, the shell and this recorder share one synchronous append log.
type fixture353 struct {
	t                                                *testing.T
	log                                              *os.File
	mode, owner, foreign                             string
	issued, aliases                                  map[string]string
	live                                             map[string]ciFixtureView
	creates, starts, ready, requests, removed, reads []string
	cancel                                           context.CancelFunc
}

func fixture353ID() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func newFixture353(t *testing.T, mode string) *fixture353 {
	t.Helper()
	log, err := os.OpenFile("events", os.O_CREATE|os.O_TRUNC|os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, log.Close()) })
	f := &fixture353{t: t, log: log, mode: mode, foreign: fixture353ID(), issued: map[string]string{}, aliases: map[string]string{}, live: map[string]ciFixtureView{}}
	if mode == "busy-port" || mode == "start-failed" {
		f.live[f.foreign] = ciFixtureView{ID: f.foreign, Owner: "foreign", Port: "6379", Running: true}
	}
	return f
}

func (f *fixture353) runner() ciRunner {
	return ciRunner{out: f.log, open: func(context.Context) (ciFixtureClient, error) { f.record("open"); return f, nil }}
}

func (f *fixture353) record(event string) {
	_, err := fmt.Fprintln(f.log, event)
	require.NoError(f.t, err)
}

func (f *fixture353) trace() string {
	data, err := os.ReadFile(f.log.Name())
	require.NoError(f.t, err)
	return string(data)
}

func (f *fixture353) Create(_ context.Context, s ciFixtureSpec) (string, error) {
	f.creates = append(f.creates, s.Service)
	f.record("create " + s.Service)
	require.Regexp(f.t, "^[0-9a-f]{32}$", s.Owner)
	if f.owner == "" {
		f.owner = s.Owner
	}
	require.Equal(f.t, f.owner, s.Owner)
	require.Equal(f.t, "integration", s.Phase)
	require.Equal(f.t, "wfctl-ci-"+s.Service+"-"+s.Owner, s.Name)
	if s.Service == "redis" {
		switch f.mode {
		case "busy-port":
			return "", errors.New("port in use")
		case "invalid-id":
			return "bad-password-sentinel", nil
		case "duplicate-id":
			return f.issued["postgres"], nil
		}
	}
	id := fixture353ID()
	f.issued[s.Service], f.aliases[s.Name] = id, id
	f.live[id] = ciFixtureView{ID: id, Name: s.Name, Owner: s.Owner, Phase: s.Phase, Service: s.Service, Image: s.Image, Port: s.Port, Mount: s.Mount, Size: s.Size}
	if s.Service == "redis" && f.mode == "lost-create" {
		return id, errors.New("lost create reply")
	}
	if f.mode == "cancel-create" {
		f.cancel()
	}
	return id, nil
}

func (f *fixture353) Start(_ context.Context, id string) error {
	f.starts = append(f.starts, id)
	f.record("start " + id)
	v := f.live[id]
	if v.Service == "redis" && f.mode == "start-failed" {
		return errors.New("port in use")
	}
	v.Running = true
	f.live[id] = v
	return nil
}

func (f *fixture353) Inspect(_ context.Context, ref string) (ciFixtureView, error) {
	id := ref
	if alias, ok := f.aliases[ref]; ok {
		id = alias
	}
	v := f.live[id]
	if strings.Contains(f.trace(), "marker-integration\n") {
		switch f.mode {
		case "replaced":
			if v.Service == "redis" && id != f.foreign {
				delete(f.live, id)
				v.ID, v.Owner = f.foreign, "foreign"
				f.live[f.foreign], f.aliases[v.Name] = v, f.foreign
				if ref != v.Name {
					v = ciFixtureView{}
				}
			}
		case "wrong-mount":
			v.Mount = "/other"
		case "wrong-owner":
			v.Owner = "other"
		case "wrong-port":
			v.Port = "1"
		case "wrong-daemon":
			return ciFixtureView{}, errors.New("daemon changed")
		}
	}
	f.record("inspect " + ref + " " + v.ID)
	return v, nil
}

func (f *fixture353) Ready(_ context.Context, s ciFixtureSpec, id string) error {
	f.ready = append(f.ready, id)
	f.record("ready " + id)
	if f.mode == "cancel-ready" {
		f.cancel()
	}
	if f.mode == "readiness-failed" && s.Service == "redis" {
		return context.DeadlineExceeded
	}
	return nil
}

func (f *fixture353) Remove(_ context.Context, id string) error {
	f.requests = append(f.requests, id)
	f.record("remove " + id)
	if f.mode == "cleanup-failed" && id == f.issued["postgres"] || f.mode == "redis-refused" && id == f.issued["redis"] {
		return errors.New("refused")
	}
	if f.mode == "still-present" {
		return nil
	}
	f.removed = append(f.removed, id)
	delete(f.live, id)
	if f.mode == "cancel-remove" {
		f.cancel()
	}
	if f.mode == "lost-remove" {
		return errors.New("reply lost")
	}
	return nil
}

func (f *fixture353) Absent(_ context.Context, id string) (bool, error) {
	f.reads = append(f.reads, id)
	f.record("read " + id)
	if f.mode == "cancel-read" {
		f.cancel()
		return false, context.Canceled
	}
	if f.mode == "unavailable" {
		return false, errors.New("list failed")
	}
	_, ok := f.live[id]
	if !ok {
		f.record("absent " + id)
	}
	return !ok, nil
}

func (f *fixture353) Close() error {
	f.record("close")
	if f.mode == "close-failed" {
		return errors.New("close failed")
	}
	return nil
}

func prepareFixture353(t *testing.T, mode string, needs []string) *config.CITestConfig {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("PATH", dir)
	t.Setenv(envNoUpdateCheck, "1")
	t.Setenv("FIXTURE_CASE", mode)
	const shell = `#!/bin/sh
set -eu
[ "$#" -eq 2 ] && [ "$1" = -c ] || exit 91
case "$2" in
 marker-integration|marker-e2e|marker-build) printf '%s\n' "$2" >> events ;;
 *) exit 92 ;;
esac
if [ "$2" = marker-integration ]; then
 case "$FIXTURE_CASE" in
  command-failed) exit 1 ;;
  cancel-command) printf '%s\n' "$$" > child; read -r token < gate; exit 93 ;;
 esac
fi
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sh"), []byte(shell), 0700))
	test := &config.CITestConfig{Integration: &config.CITestPhase{Command: "marker-integration", Needs: needs}}
	main := "version: 1\nimports: [ci.yaml]\nci:\n  build:\n    assets: [{name: fixture, build: marker-build, path: dummy}]\n"
	if mode == "postgres" {
		main += "  test: {}\n"
	} else {
		test.E2E = &config.CITestPhase{Command: "marker-e2e"}
		main += "  test:\n    e2e: {command: marker-e2e}\n"
	}
	imported := "ci:\n  test:\n    integration:\n      command: marker-integration\n      needs: [" + strings.Join(needs, ", ") + "]\n"
	require.NoError(t, os.WriteFile("ci.yaml", []byte(imported), 0600))
	require.NoError(t, os.WriteFile("app.yaml", []byte(main), 0600))
	cfg, err := config.LoadFromFile("app.yaml")
	require.NoError(t, err)
	require.Equal(t, test, ciTest(cfg))
	require.Empty(t, cfg.Services)
	build := ciBuild(cfg)
	require.NotNil(t, build)
	require.Empty(t, build.Targets)
	require.Empty(t, build.Containers)
	require.Len(t, build.Assets, 1)
	require.Equal(t, "marker-build", build.Assets[0].Build)
	return test
}

func TestCIRunFixtureCleanup353(t *testing.T) {
	for _, entry := range []string{"go", "yaml"} {
		for _, mode := range []string{"postgres", "replaced", "cleanup-failed", "command-failed", "busy-port", "ordered", "mysql", "start-failed", "lost-create", "invalid-id", "duplicate-id", "readiness-failed", "wrong-mount", "wrong-owner", "wrong-port", "wrong-daemon", "redis-refused", "still-present", "unavailable", "lost-remove", "close-failed"} {
			t.Run(entry+"/"+mode, func(t *testing.T) {
				needs := []string{"postgres", "redis"}
				switch mode {
				case "postgres", "mysql":
					needs = []string{mode}
				case "replaced":
					needs = []string{"redis"}
				}
				test := prepareFixture353(t, mode, needs)
				f := newFixture353(t, mode)
				r := f.runner()
				var err error
				if entry == "go" {
					err = r.runTestPhase(t.Context(), test)
				} else {
					err = r.runCI(t.Context(), []string{"run", "--config", "app.yaml", "--phase", "test,build"})
				}
				require.Equal(t, needs, f.creates)
				if mode == "ordered" || mode == "postgres" || mode == "mysql" {
					require.NoError(t, err)
					f.checkSuccess(entry, needs)
				} else {
					require.Error(t, err)
					f.checkFailure(entry, err)
				}
			})
		}
	}
}

func (f *fixture353) checkSuccess(entry string, needs []string) {
	t := f.t
	t.Helper()
	trace := f.trace()
	var ids []string
	var cleanup strings.Builder
	for _, service := range needs {
		id := f.issued[service]
		require.Len(t, id, 64)
		require.NotContains(t, ids, id)
		ids = append(ids, id)
		alias := "wfctl-ci-" + service + "-" + f.owner
		fmt.Fprintf(&cleanup, "inspect %s %s\ninspect %s %s\nremove %s\nread %s\nabsent %s\n", alias, id, id, id, id, id, id)
	}
	require.Equal(t, ids, f.starts)
	require.Equal(t, ids, f.ready)
	require.Equal(t, ids, f.requests)
	require.Equal(t, ids, f.removed)
	require.Equal(t, ids, f.reads)
	require.Empty(t, f.live)
	before, after, ok := strings.Cut(trace, "marker-integration\n")
	require.True(t, ok, trace)
	require.Contains(t, before, "ready "+ids[len(ids)-1]+"\n")
	require.NotContains(t, after, "marker-integration")
	require.Equal(t, 1, strings.Count(trace, "integration tests passed"))
	require.Contains(t, after, cleanup.String()+"close\n  integration tests passed (")
	tail := ""
	if f.mode != "postgres" {
		tail = "Running e2e tests...\nmarker-e2e\n  e2e tests passed (DURATION)\n"
	}
	if entry == "yaml" {
		tail += "marker-build\n"
	}
	normalized := ""
	for _, line := range strings.SplitAfter(trace, "\n") {
		if prefix, _, ok := strings.Cut(line, " tests passed ("); ok {
			line = prefix + " tests passed (DURATION)\n"
		}
		normalized += line
	}
	require.True(t, strings.HasSuffix(normalized, "  integration tests passed (DURATION)\n"+tail), trace)
	require.Equal(t, strings.Count(tail, "marker-e2e"), strings.Count(trace, "marker-e2e"))
	require.Equal(t, strings.Count(tail, "marker-build"), strings.Count(trace, "marker-build"))
}

func (f *fixture353) checkFailure(entry string, err error) {
	t := f.t
	t.Helper()
	trace := f.trace()
	require.NotContains(t, trace, "tests passed")
	require.NotContains(t, trace, "marker-e2e")
	require.NotContains(t, trace, "marker-build")
	require.True(t, strings.HasSuffix(trace, "close\n"), trace)
	require.Contains(t, err.Error(), "CI fixture owner "+f.owner)
	require.NotContains(t, err.Error(), "bad-password-sentinel")
	msg := err.Error()
	if entry == "yaml" {
		require.True(t, strings.HasPrefix(msg, "test phase failed: "), msg)
		msg = strings.TrimPrefix(msg, "test phase failed: ")
	}
	pg, redis := f.issued["postgres"], f.issued["redis"]
	both := []string{pg, redis}
	starts, ready := both, both
	var requests, effects []string
	survivors := both
	integration := 1
	var exit *exec.ExitError
	if f.mode != "command-failed" {
		require.False(t, errors.As(err, &exit))
	}
	switch f.mode {
	case "busy-port", "invalid-id", "duplicate-id":
		integration = 0
		starts, ready, survivors = []string{pg}, []string{pg}, []string{pg}
		require.Empty(t, redis)
		if f.mode == "busy-port" {
			require.Contains(t, msg, "port in use")
			require.Equal(t, "foreign", f.live[f.foreign].Owner)
			survivors = append(survivors, f.foreign)
		} else {
			require.Contains(t, msg, "container ID")
		}
	case "start-failed", "lost-create", "readiness-failed":
		integration = 0
		require.NotEmpty(t, redis)
		switch f.mode {
		case "start-failed":
			ready = []string{pg}
			require.Contains(t, msg, "port in use")
			require.False(t, f.live[redis].Running)
			require.Equal(t, "foreign", f.live[f.foreign].Owner)
			survivors = append(survivors, f.foreign)
		case "lost-create":
			starts, ready = []string{pg}, []string{pg}
			require.Contains(t, msg, "lost create reply")
		case "readiness-failed":
			require.ErrorIs(t, err, context.DeadlineExceeded)
		}
	case "replaced":
		starts, ready, survivors = []string{redis}, []string{redis}, []string{f.foreign}
		require.Equal(t, "foreign", f.live[f.foreign].Owner)
		require.Contains(t, msg, "redis fixture ownership mismatch")
		_, after, _ := strings.Cut(trace, "marker-integration\n")
		require.Contains(t, after, "inspect wfctl-ci-redis-"+f.owner+" "+f.foreign)
	case "command-failed":
		require.ErrorAs(t, err, &exit)
		require.Equal(t, 1, exit.ExitCode())
		require.True(t, strings.HasPrefix(msg, "integration tests failed: exit status 1\n"), msg)
	case "cleanup-failed", "redis-refused":
		requests = []string{pg}
		if f.mode == "redis-refused" {
			requests, effects, survivors = both, []string{pg}, []string{redis}
			require.Contains(t, msg, "cleanup redis fixture: refused")
		} else {
			require.Contains(t, msg, "cleanup postgres fixture: refused")
		}
	case "still-present", "unavailable", "lost-remove":
		requests = []string{pg}
		if f.mode != "still-present" {
			effects, survivors = []string{pg}, []string{redis}
		}
		require.Contains(t, msg, map[string]string{"still-present": "still present", "unavailable": "list failed", "lost-remove": "reply lost"}[f.mode])
	case "close-failed":
		requests, effects, survivors = both, both, nil
		require.Contains(t, msg, "close failed")
	case "wrong-mount", "wrong-owner", "wrong-port", "wrong-daemon":
		require.Contains(t, msg, "ownership")
	default:
		t.Fatal("missing failure assertion")
	}
	if integration == 0 {
		require.True(t, strings.HasPrefix(msg, "start dep redis for integration tests: "), msg)
	}
	require.Equal(t, integration, strings.Count(trace, "marker-integration"))
	require.Equal(t, starts, f.starts)
	require.Equal(t, ready, f.ready)
	require.Equal(t, requests, f.requests)
	require.Equal(t, requests, f.reads)
	require.Equal(t, effects, f.removed)
	require.Len(t, f.live, len(survivors))
	for _, id := range survivors {
		require.Contains(t, f.live, id)
		if id != f.foreign {
			require.Equal(t, f.owner, f.live[id].Owner)
		}
	}
	for service, id := range f.issued {
		state := "unresolved"
		if strings.Contains(trace, "absent "+id+"\n") {
			state = "absent"
		}
		require.Contains(t, msg, service+"="+id+" ("+state+")")
	}
}

// Use the embedded cmd-ci pipeline and its real CLI invoke step. Registering
// a direct handler here would silently bypass the context binding under test.
func fixture353CLI(t *testing.T) (*handlers.CLIWorkflowHandler, *module.CLICommandRegistry) {
	t.Helper()
	cfg, err := config.LoadFromBytes(wfctlConfigBytes)
	require.NoError(t, err)
	engine, err := workflow.NewEngineBuilder().WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))).WithAllDefaults().Build()
	require.NoError(t, err)
	registry := module.NewCLICommandRegistry()
	require.NoError(t, engine.App().RegisterService(module.CLICommandRegistryServiceName, registry))
	engine.AddStepType("step.cli_invoke", module.NewCLIInvokeStepFactory())
	engine.AddStepType("step.cli_print", module.NewCLIPrintStepFactory())
	require.NoError(t, engine.BuildFromConfig(cfg))
	var handler *handlers.CLIWorkflowHandler
	require.NoError(t, engine.App().GetService(handlers.CLIWorkflowHandlerServiceName, &handler))
	require.NotNil(t, handler)
	handler.SetOutput(io.Discard)
	return handler, registry
}

func cancelFixture353Command(t *testing.T, cancel context.CancelFunc) func() {
	t.Helper()
	require.NoError(t, unix.Mkfifo("gate", 0600))
	gate, err := os.OpenFile("gate", os.O_RDWR, 0600)
	require.NoError(t, err)
	done, joined := make(chan struct{}), make(chan int, 1)
	go func() {
		pid := 0
		defer func() { joined <- pid }()
		tick := time.NewTicker(5 * time.Millisecond)
		defer tick.Stop()
		limit := time.NewTimer(5 * time.Second)
		defer limit.Stop()
		for {
			select {
			case <-done:
				return
			case <-limit.C:
				// Bound even a regression which ignores cancellation.
				_, _ = fmt.Fprintln(gate, "deadline")
				cancel()
				return
			case <-tick.C:
				if pid == 0 {
					data, _ := os.ReadFile("child")
					if n, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && n > 0 {
						pid = n
						cancel()
					}
				}
			}
		}
	}()
	return func() {
		close(done)
		pid := <-joined
		require.NoError(t, gate.Close())
		require.Positive(t, pid)
		require.ErrorIs(t, unix.Kill(pid, 0), unix.ESRCH, "shell must be joined before returning")
	}
}

func TestCIRunFixtureCancellation353(t *testing.T) {
	for _, mode := range []string{"cancel-create", "cancel-ready", "cancel-command", "cancel-remove", "cancel-read"} {
		t.Run(mode, func(t *testing.T) {
			needs := []string{"postgres", "redis"}
			prepareFixture353(t, mode, needs)
			handler, registry := fixture353CLI(t)
			args := []string{"ci", "run", "--config", "app.yaml", "--phase", "test,build"}
			f := newFixture353(t, mode)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			f.cancel = cancel
			join := func() {}
			if mode == "cancel-command" {
				join = cancelFixture353Command(t, cancel)
			}
			start := time.Now()
			err := dispatchWithCI(ctx, handler, registry, f.runner(), args)
			join()
			require.Less(t, time.Since(start), 4*time.Second)
			require.ErrorIs(t, err, context.Canceled)
			display := commandErrorForDisplay(err)
			require.ErrorContains(t, display, "CI fixture owner "+f.owner)
			trace := f.trace()
			require.True(t, strings.HasSuffix(trace, "close\n"), trace)
			require.NotContains(t, trace, "tests passed")
			require.NotContains(t, trace, "marker-e2e")
			require.NotContains(t, trace, "marker-build")
			for service, id := range f.issued {
				require.ErrorContains(t, display, service+"="+id+" (unresolved)")
			}
			switch mode {
			case "cancel-create", "cancel-ready":
				require.Equal(t, needs[:1], f.creates)
				if mode == "cancel-create" {
					require.Empty(t, f.starts)
				} else {
					require.Equal(t, []string{f.issued["postgres"]}, f.ready)
				}
				require.NotContains(t, trace, "marker-integration")
				require.Empty(t, f.requests)
			case "cancel-command":
				require.Contains(t, trace, "marker-integration")
				require.Empty(t, f.requests)
				require.Len(t, f.live, 2)
			case "cancel-remove", "cancel-read":
				require.Equal(t, []string{f.issued["postgres"]}, f.requests)
				require.Contains(t, f.live, f.issued["redis"])
				if mode == "cancel-remove" {
					require.Empty(t, f.reads)
				} else {
					require.Equal(t, f.requests, f.reads)
				}
			}
			t.Setenv("FIXTURE_CASE", "ordered")
			next := newFixture353(t, "ordered")
			require.NoError(t, dispatchWithCI(t.Context(), handler, registry, next.runner(), args))
			require.NotEqual(t, f.owner, next.owner)
			next.checkSuccess("yaml", needs)
		})
	}
}
