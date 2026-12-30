//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Exercise the current run -d boundary only. These are simulated stdout IDs
// and a separate in-memory inventory. Pinned daemon, CID file, mount, readiness
// and durable recovery checks require separate qualification.
func TestCIRunFixtureCleanup353(t *testing.T) {
	if os.Getenv("WFCTL_CLEANUP353") == "driver" {
		require.Len(t, os.Args, 7)
		require.Equal(t, []string{"-test.run=^TestCIRunFixtureCleanup353$", "-test.timeout=30s", "--", "cleanup353-driver"}, os.Args[1:5])
		driveCleanup353(t, os.Args[5], os.Args[6])
		return
	}
	for _, entry := range []string{"go", "yaml"} {
		for _, name := range []string{"postgres", "replaced", "cleanup-failed", "command-failed", "busy-port"} {
			t.Run(entry+"/"+name, func(t *testing.T) {
				s := exerciseCleanup353(t, entry, name)
				s.check(t)
			})
		}
	}
}

// Only the re-executed test and its two private aliases may use the recorder.
// Check the executable identity before invoking production on either path.
func isolatedCleanup353() bool {
	dir, err := os.Getwd()
	if err != nil || os.Getenv("HOME") != dir || os.Getenv("TMPDIR") != dir ||
		os.Getenv("PATH") != filepath.Join(dir, "bin") || os.Getenv("DOCKER_CONFIG") != filepath.Join(dir, "config") {
		return false
	}
	for _, key := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CERT_PATH", "DOCKER_AUTH_CONFIG"} {
		if _, ok := os.LookupEnv(key); ok {
			return false
		}
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	self, err := os.Stat(exe)
	if err != nil {
		return false
	}
	files, err := os.ReadDir("bin")
	if err != nil || len(files) != 2 {
		return false
	}
	for _, tool := range []string{"docker", "sh"} {
		path, err := exec.LookPath(tool)
		if err != nil || path != filepath.Join(dir, "bin", tool) {
			return false
		}
		file, err := os.Stat(path)
		if err != nil || !os.SameFile(self, file) {
			return false
		}
	}
	return true
}

// Intercept both aliases before testing parses flags. No command is forwarded.
func init() {
	tool := filepath.Base(os.Args[0])
	if tool != "docker" && tool != "sh" {
		return
	}
	if os.Getenv("WFCTL_CLEANUP353") != "driver" || !isolatedCleanup353() {
		os.Exit(90)
	}
	os.Exit(reportCleanup353(operationCleanup353(tool, os.Args[1:])))
}

func fullCleanup353ID(id string) bool {
	if len(id) != 64 || strings.ToLower(id) != id {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

func operationCleanup353(tool string, args []string) string {
	if tool == "sh" {
		for _, phase := range []string{"integration", "e2e"} {
			if slices.Equal(args, []string{"-c", "marker-" + phase}) {
				return phase
			}
		}
		return "unexpected"
	}
	for dep, tail := range map[string]string{
		"postgres": "-e POSTGRES_PASSWORD=test -e POSTGRES_USER=test -e POSTGRES_DB=test -p 5432:5432 postgres:16-alpine",
		"redis":    "-p 6379:6379 redis:7-alpine",
	} {
		if slices.Equal(args, strings.Fields("run --rm -d --name wfctl-ci-"+dep+" "+tail)) {
			return "run/" + dep
		}
	}
	if len(args) < 2 {
		return "unexpected"
	}
	target := args[len(args)-1]
	flags := args[:len(args)-1]
	if slices.Equal(flags, []string{"ps", "--all", "--quiet", "--no-trunc", "--filter"}) {
		if id, ok := strings.CutPrefix(target, "id="); ok && fullCleanup353ID(id) {
			return "list/" + id
		}
		for _, alias := range []string{"wfctl-ci-postgres", "wfctl-ci-redis"} {
			if target == "name=^/"+alias+"$" {
				return "list/" + alias
			}
		}
	}
	if !fullCleanup353ID(target) && target != "wfctl-ci-postgres" && target != "wfctl-ci-redis" {
		return "unexpected"
	}
	if slices.Equal(flags, []string{"inspect", "--format", "{{.Id}}"}) ||
		slices.Equal(flags, []string{"inspect", "--type", "container", "--format", "{{.Id}}"}) {
		return "inspect/" + target
	}
	if slices.Equal(flags, []string{"rm", "-f"}) || slices.Equal(flags, []string{"rm", "--force", "--"}) {
		return "rm/" + target
	}
	return "unexpected"
}

// Only an explicit fixture refusal returns exit status 1. Transport or setup
// failures are distinct, and never include raw argv in a diagnostic.
func reportCleanup353(request string) int {
	const broken = 91
	c, err := net.DialTimeout("unix", "control", 5*time.Second)
	if err != nil {
		return broken
	}
	defer c.Close()
	if c.SetDeadline(time.Now().Add(5*time.Second)) != nil {
		return broken
	}
	if _, err := io.WriteString(c, request); err != nil || c.(*net.UnixConn).CloseWrite() != nil {
		return broken
	}
	data, err := io.ReadAll(io.LimitReader(c, 65))
	if err != nil {
		return broken
	}
	switch reply := string(data); reply {
	case "ok":
		return 0
	case "failed":
		return 1
	default:
		if fullCleanup353ID(reply) {
			if _, err := fmt.Fprintln(os.Stdout, reply); err == nil {
				return 0
			}
		}
	}
	return broken
}

func driveCleanup353(t *testing.T, entry, name string) {
	require.True(t, isolatedCleanup353())
	needs := []string{"postgres", "redis"}
	if name == "postgres" {
		needs = needs[:1]
	} else if name == "replaced" {
		needs = needs[1:]
	}
	test := &config.CITestConfig{Integration: &config.CITestPhase{Command: "marker-integration", Needs: needs}}
	main := "version: 1\nimports: [ci.yaml]\nci:\n  test: {}\n"
	if name != "postgres" {
		test.E2E = &config.CITestPhase{Command: "marker-e2e"}
		main = "version: 1\nimports: [ci.yaml]\nci:\n  test:\n    e2e:\n      command: marker-e2e\n"
	}
	run := func() error { return runTestPhase(test, false) }
	prefix := ""
	if entry == "yaml" {
		imported := "ci:\n  test:\n    integration:\n      command: marker-integration\n      needs: [" + strings.Join(needs, ", ") + "]\n"
		require.NoError(t, os.WriteFile("ci.yaml", []byte(imported), 0o600))
		require.NoError(t, os.WriteFile("app.yaml", []byte(main), 0o600))
		cfg, err := config.LoadFromFile("app.yaml")
		require.NoError(t, err)
		require.Equal(t, test, ciTest(cfg), "imported phases must actually be armed")
		run = func() error { return runCI([]string{"run", "--config", "app.yaml", "--phase", "test"}) }
		prefix = "test phase failed: "
	} else {
		require.Equal(t, "go", entry)
	}
	err := run()
	result := "ok"
	if err != nil {
		var exit *exec.ExitError
		fromCommand := errors.As(err, &exit)
		if fromCommand {
			require.Equal(t, 1, exit.ExitCode(), "unexpected child failure")
		}
		msg := strings.ToLower(err.Error())
		switch {
		case fromCommand && msg == prefix+"integration tests failed: exit status 1":
			result = "command-failed"
		case fromCommand && msg == prefix+"start dep redis for integration tests: exit status 1":
			result = "busy-port"
		case strings.Contains(msg, "postgres") && (strings.Contains(msg, "cleanup") || strings.Contains(msg, "remov") || strings.Contains(msg, "stop dep")):
			result = "cleanup-postgres"
		case !fromCommand && strings.Contains(msg, "redis") && (strings.Contains(msg, "ownership") || strings.Contains(msg, "replaced") || strings.Contains(msg, "identity mismatch") || strings.Contains(msg, "id mismatch")):
			result = "ownership-redis"
		default:
			t.Fatal("unclassified fixture error")
		}
	}
	require.Equal(t, 0, reportCleanup353("result/"+result))
}

type cleanup353Object struct {
	owner, alias, port string
}

// Preserve the actual requested target even when the daemon finds no object.
type cleanup353Event struct {
	op, target, resolved, outcome string
}

type cleanup353State struct {
	name, foreign, result string
	issued                map[string]string           // original full IDs returned to this invocation
	live                  map[string]cleanup353Object // one isolated daemon, indexed by ID
	trace                 []cleanup353Event
}

func cleanup353ID() string {
	var id [32]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

// Only the parent mutates inventory. The fake must not protect a foreign
// object against a bad alias-based removal on behalf of the CLI.
func (s *cleanup353State) respond(t *testing.T, request string) string {
	t.Helper()
	require.Empty(t, s.result, "operation after driver completion")
	op, target, _ := strings.Cut(request, "/")
	e := cleanup353Event{op: op, target: target}
	defer func() { s.trace = append(s.trace, e) }()
	switch op {
	case "run":
		port := map[string]string{"postgres": "5432", "redis": "6379"}[target]
		require.NotEmpty(t, port)
		for id, other := range s.live {
			if other.port == port {
				e.resolved, e.outcome = id, "busy"
				return "failed"
			}
		}
		id := cleanup353ID()
		s.issued[target] = id
		s.live[id] = cleanup353Object{"owned", "wfctl-ci-" + target, port}
		e.resolved, e.outcome = id, "started"
		return id
	case "integration":
		for _, id := range s.issued {
			require.Equal(t, "owned", s.live[id].owner, "fixture missing at integration")
		}
		if s.name == "command-failed" {
			e.outcome = "failed"
			return "failed"
		}
		e.outcome = "passed"
		if s.name == "replaced" {
			delete(s.live, s.issued["redis"])
			s.live[s.foreign] = cleanup353Object{"foreign", "wfctl-ci-redis", "6379"}
			e.outcome = "replaced"
		}
		return "ok"
	case "e2e":
		e.outcome = "ran"
		return "ok"
	case "inspect", "list", "rm":
		for id, obj := range s.live {
			if target == id || target == obj.alias {
				e.resolved = id
				break
			}
		}
		if e.resolved == "" {
			e.outcome = "absent"
			if op == "list" {
				return "ok"
			}
			return "failed"
		}
		if op != "rm" {
			e.outcome = "found"
			return e.resolved
		}
		if s.name == "cleanup-failed" && e.resolved == s.issued["postgres"] {
			e.outcome = "refused"
			return "failed"
		}
		delete(s.live, e.resolved)
		e.outcome = "removed"
		return "ok"
	case "result":
		require.NotEmpty(t, target)
		s.result = target
		e.outcome = "reported"
		return "ok"
	default:
		t.Fatal("unsupported fixture request")
		return ""
	}
}

func (s *cleanup353State) serve(t *testing.T, conn net.Conn) {
	t.Helper()
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	data, err := io.ReadAll(io.LimitReader(conn, 97))
	require.NoError(t, err)
	require.LessOrEqual(t, len(data), 96)
	require.Less(t, len(s.trace), 64, "unbounded command sequence")
	_, err = io.WriteString(conn, s.respond(t, string(data)))
	require.NoError(t, err)
}

type cleanup353Output struct{ data bytes.Buffer }

func (o *cleanup353Output) Write(p []byte) (int, error) {
	if o.data.Len()+len(p) > 8192 {
		return 0, errors.New("fixture driver output exceeded limit")
	}
	return o.data.Write(p)
}

func exerciseCleanup353(t *testing.T, entry, name string) *cleanup353State {
	t.Helper()
	// Keep the socket address short even on Darwin.
	tmp, err := os.MkdirTemp("", "wf353-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(tmp)) })
	root, err := filepath.EvalSymlinks(tmp)
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(root))
	require.NotContains(t, root, ":")
	self, err := os.Executable()
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(self))
	bin := filepath.Join(root, "bin")
	require.NoError(t, os.Mkdir(bin, 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(root, "config"), 0o700))
	for _, tool := range []string{"docker", "sh"} {
		require.NoError(t, os.Symlink(self, filepath.Join(bin, tool)))
	}
	s := &cleanup353State{name: name, foreign: cleanup353ID(), issued: make(map[string]string), live: make(map[string]cleanup353Object)}
	if name == "busy-port" {
		s.live[s.foreign] = cleanup353Object{"foreign", "other", "6379"}
	}
	listener, err := net.Listen("unix", filepath.Join(root, "control"))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	cmd := exec.CommandContext(ctx, self, "-test.run=^TestCIRunFixtureCleanup353$", "-test.timeout=30s", "--", "cleanup353-driver", entry, name)
	cmd.Dir = root
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = []string{
		"HOME=" + root, "TMPDIR=" + root, "PATH=" + bin, "DOCKER_CONFIG=" + filepath.Join(root, "config"),
		"GORACE=atexit_sleep_ms=0", "WFCTL_CLEANUP353=driver",
	}
	// The classified result comes over the private socket. Bound the
	// diagnostic stream separately and never print the raw driver output.
	var output cleanup353Output
	cmd.Stdout, cmd.Stderr = &output, &output
	var childErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		childErr = cmd.Run()
		_ = listener.Close()
	}()
	defer func() {
		cancel()
		_ = listener.Close()
		<-done
	}()
	for {
		conn, err := listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			break
		}
		require.NoError(t, err)
		s.serve(t, conn)
	}
	<-done
	require.NoError(t, ctx.Err(), "driver deadline")
	require.NoError(t, childErr, "fixture driver or recorder failed")
	log := output.data.String()
	require.False(t, strings.Contains(log, "exit status 9") || strings.Contains(log, "PASSWORD="), "recorder failure or raw argv")
	require.NotEmpty(t, s.result, "fixture driver did not complete")
	return s
}

func (s *cleanup353State) check(t *testing.T) {
	t.Helper()
	pg, redis := s.issued["postgres"], s.issued["redis"]
	var starts []string
	var removals []cleanup353Event
	var integration string
	var observedReplacement, confirmedAbsent bool
	issued := make(map[string]bool)
	checked := make(map[string]bool)
	for _, e := range s.trace {
		switch e.op {
		case "run":
			require.Empty(t, integration, "startup after integration")
			starts = append(starts, e.target+"/"+e.outcome)
			if e.outcome == "busy" {
				require.Equal(t, s.foreign, e.resolved)
			} else {
				require.True(t, fullCleanup353ID(e.resolved))
				require.NotEqual(t, s.foreign, e.resolved)
				require.False(t, issued[e.resolved], "reused container ID")
				require.Equal(t, s.issued[e.target], e.resolved)
				issued[e.resolved] = true
			}
		case "integration":
			require.Empty(t, integration, "repeated integration")
			integration = e.outcome
		case "e2e":
			t.Error("continued into E2E after failure")
		case "inspect", "list":
			if integration == "replaced" && e.target == "wfctl-ci-redis" && e.resolved == s.foreign {
				observedReplacement = true
			}
			if integration == "passed" && issued[e.target] && e.target == e.resolved && e.outcome == "found" {
				checked[e.target] = true
			}
			if e.op == "list" && len(removals) > 0 && e.target == pg && e.outcome == "absent" {
				confirmedAbsent = true
			}
		case "rm":
			removals = append(removals, e)
			if !issued[e.target] || e.target != e.resolved {
				t.Errorf("unsafe removal request: %+v", e)
			} else if !checked[e.target] {
				t.Error("removal without confirming the original full ID after integration")
			}
		}
	}
	require.Len(t, s.issued, len(issued))
	ownedPG := cleanup353Object{"owned", "wfctl-ci-postgres", "5432"}
	ownedRedis := cleanup353Object{"owned", "wfctl-ci-redis", "6379"}
	both := []string{"postgres/started", "redis/started"}
	switch s.name {
	case "postgres":
		require.Equal(t, []string{"postgres/started"}, starts)
		require.Equal(t, "passed", integration)
		if s.result != "ok" || len(removals) != 1 || removals[0].target != pg || removals[0].outcome != "removed" || !confirmedAbsent || len(s.live) != 0 {
			t.Error("expected one original PostgreSQL ID removal and independent absence readback")
		}
	case "replaced":
		require.Equal(t, []string{"redis/started"}, starts)
		require.Equal(t, "replaced", integration)
		if !observedReplacement || s.result != "ownership-redis" || len(removals) != 0 {
			t.Error("expected observation of the substituted Redis, ownership failure and zero removal requests")
		}
		require.Equal(t, map[string]cleanup353Object{s.foreign: {"foreign", "wfctl-ci-redis", "6379"}}, s.live)
	case "cleanup-failed":
		require.Equal(t, both, starts)
		require.Equal(t, "passed", integration)
		want := []cleanup353Event{{"rm", pg, pg, "refused"}}
		retained := map[string]cleanup353Object{pg: ownedPG, redis: ownedRedis}
		if len(removals) == 2 {
			want = append(want, cleanup353Event{"rm", redis, redis, "removed"})
			delete(retained, redis)
		}
		assert.ElementsMatch(t, want, removals)
		assert.Equal(t, retained, s.live)
		assert.Equal(t, "cleanup-postgres", s.result)
	case "command-failed":
		require.Equal(t, both, starts)
		require.Equal(t, "failed", integration)
		require.Empty(t, removals)
		require.Equal(t, map[string]cleanup353Object{pg: ownedPG, redis: ownedRedis}, s.live)
		require.Equal(t, "command-failed", s.result)
	case "busy-port":
		// The current run --rm refusal returned no Redis ID. A future
		// create/start split must also account for any stopped second CID.
		require.Equal(t, []string{"postgres/started", "redis/busy"}, starts)
		require.Empty(t, integration)
		require.Empty(t, removals)
		require.Equal(t, map[string]cleanup353Object{pg: ownedPG, s.foreign: {"foreign", "other", "6379"}}, s.live)
		require.Equal(t, "busy-port", s.result)
	}
}
