//go:build linux || darwin

package main

import (
	"bytes"
	"context"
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
	"github.com/stretchr/testify/require"
)

// A temporary PATH contains only two aliases of this test executable. Dispatch
// before the testing flag parser sees "sh -c". No shell, subprocess forwarding,
// raw argument logging, ambient PATH or real daemon is used by the recorder.
func init() {
	name := filepath.Base(os.Args[0])
	if name != "sh" && name != "docker" {
		return
	}
	if !ci353Isolated() || os.Args[0] != name {
		os.Exit(90)
	}
	op := ci353Operation(name, os.Args[1:])
	if op == "" {
		op = "unexpected"
	}
	os.Exit(ci353Report(op))
}

func ci353Isolated() bool {
	dir, err := os.Getwd()
	if err != nil || os.Getenv("WFCTL_353") != "recorder-v1" || os.Getenv("HOME") != dir ||
		os.Getenv("DOCKER_CONFIG") != filepath.Join(dir, "config") || os.Getenv("PATH") != filepath.Join(dir, "bin") {
		return false
	}
	actor := os.Getenv("WFCTL_353_ACTOR")
	if (actor != "A" && actor != "B") || filepath.Base(dir) != actor || os.Getenv("WFCTL_353_SOCKET") != filepath.Join(filepath.Dir(dir), "requests") {
		return false
	}
	for _, key := range []string{"DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CERT_PATH", "DOCKER_AUTH_CONFIG"} {
		if _, set := os.LookupEnv(key); set {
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
	entries, err := os.ReadDir(filepath.Join(dir, "bin"))
	if err != nil || len(entries) != 2 {
		return false
	}
	for _, name := range []string{"sh", "docker"} {
		path, err := exec.LookPath(name)
		if err != nil || path != filepath.Join(dir, "bin", name) {
			return false
		}
		fi, err := os.Stat(path)
		if err != nil || !os.SameFile(fi, self) {
			return false
		}
	}
	_, err = exec.LookPath("go")
	return errors.Is(err, exec.ErrNotFound)
}

// Numbered by successful creation, independent of the requested alias.
func ci353IDs() map[string]string {
	return map[string]string{"first": fmt.Sprintf("%064x", 1), "second": fmt.Sprintf("%064x", 2), "foreign": strings.Repeat("f", 64)}
}

// Exact synthetic argv allowlist. No shell interpretation. Return only inert
// operation labels to the parent so even an unexpected argument stays private.
func ci353Operation(name string, args []string) string {
	if name == "sh" {
		for _, phase := range []string{"unit", "integration", "e2e"} {
			if slices.Equal(args, []string{"-c", "marker-" + phase}) {
				return phase
			}
		}
		return ""
	}
	for dep, tail := range map[string]string{
		"postgres": "-e POSTGRES_PASSWORD=test -e POSTGRES_USER=test -e POSTGRES_DB=test -p 5432:5432 postgres:16-alpine",
		"redis":    "-p 6379:6379 redis:7-alpine",
		"mysql":    "-e MYSQL_ROOT_PASSWORD=test -e MYSQL_DATABASE=test -p 3306:3306 mysql:8",
	} {
		if slices.Equal(args, strings.Fields("run --rm -d --name wfctl-ci-"+dep+" "+tail)) {
			return "run/" + dep
		}
	}
	for _, dep := range []string{"postgres", "mysql", "redis", "unknown", ""} {
		if slices.Equal(args, []string{"rm", "-f", "wfctl-ci-" + dep}) {
			return "rm/" + dep
		}
	}
	// Bounded evidence for a full-ID removal and an alias read. A lookup
	// observes replacement but grants no permission to remove its result.
	for slot, id := range ci353IDs() {
		if slices.Equal(args, []string{"rm", "-f", id}) {
			return "rm-id/" + slot
		}
	}
	for _, dep := range []string{"postgres", "redis"} {
		if slices.Equal(args, []string{"inspect", "--format", "{{.Id}}", "wfctl-ci-" + dep}) {
			return "inspect/" + dep
		}
	}
	if slices.Equal(args, strings.Fields("build -f Dockerfile -t fixture:latest .")) && os.Getenv("DOCKER_BUILDKIT") == "0" {
		return "plain-build"
	}
	if slices.Equal(args, strings.Fields("buildx inspect --bootstrap")) && os.Getenv("DOCKER_BUILDKIT") == "0" {
		switch os.Getenv("BUILDX_BUILDER") {
		case "":
			return "bootstrap-default"
		case "fixture-builder":
			return "bootstrap-custom"
		}
	}
	if slices.Equal(args, strings.Fields("buildx build --file Dockerfile --tag fixture:latest --provenance=mode=max --sbom=true --load .")) && os.Getenv("DOCKER_BUILDKIT") == "1" {
		switch os.Getenv("BUILDX_BUILDER") {
		case "":
			return "buildkit-default"
		case "fixture-builder":
			return "buildkit-custom"
		}
	}
	return ""
}

// Only an explicit simulated failure returns 1. A recorder or transport
// fault must never masquerade as the expected dependency failure.
func ci353Report(op string) int {
	const broken = 91
	conn, err := net.DialTimeout("unix", os.Getenv("WFCTL_353_SOCKET"), 5*time.Second)
	if err != nil {
		return broken
	}
	defer conn.Close()
	if conn.SetDeadline(time.Now().Add(20*time.Second)) != nil {
		return broken
	}
	if _, err := fmt.Fprintf(conn, "%s:%s", os.Getenv("WFCTL_353_ACTOR"), op); err != nil {
		return broken
	}
	if conn.(*net.UnixConn).CloseWrite() != nil {
		return broken
	}
	reply, err := io.ReadAll(io.LimitReader(conn, 65))
	if err != nil || op == "unexpected" {
		return broken
	}
	if string(reply) == "failed" {
		return 1
	}
	if len(reply) == 64 && (strings.HasPrefix(op, "run/") || strings.HasPrefix(op, "inspect/")) {
		_, err = fmt.Fprintln(os.Stdout, string(reply))
		if err == nil {
			return 0
		}
		return broken
	}
	if string(reply) == "ok" && !strings.HasPrefix(op, "run/") {
		return 0
	}
	return broken
}

type ci353Case struct {
	name             string
	needs            []string
	trace, retained  string
	failure, warning string
}

// These expectations characterize the current requests, including unsafe
// ones. They are separate from the acceptance checks below.
func ci353Cases() []ci353Case {
	return []ci353Case{
		{"absent", nil, "A:integration", "", "", ""},
		{"empty", []string{}, "A:integration", "", "", ""},
		{"postgres", []string{"postgres"}, "A:run/postgres A:integration A:rm/postgres", "", "", ""},
		{"redis", []string{"redis"}, "A:run/redis A:integration A:rm/redis", "", "", ""},
		{"mysql", []string{"mysql"}, "A:run/mysql A:integration A:rm/mysql", "", "", ""},
		{"ordered", []string{"postgres", "redis"}, "A:run/postgres A:run/redis A:integration A:rm/postgres A:rm/redis", "", "", ""},
		{"unknown-late", []string{"postgres", "unknown"}, "A:unit A:run/postgres A:integration A:rm/postgres A:rm/unknown", "unknown:F", "", "failed to stop dep unknown"},
		{"blank", []string{""}, "A:integration A:rm/", "", "", "failed to stop dep "},
		{"duplicate", []string{"redis", "redis"}, "A:run/redis A:run/redis", "redis:A", "start dep redis for integration tests", ""},
		{"busy-port", []string{"postgres", "redis"}, "A:run/postgres A:run/redis", "other:F postgres:A", "start dep redis for integration tests", ""},
		{"command-failed", []string{"postgres", "redis"}, "A:run/postgres A:run/redis A:integration", "postgres:A redis:A", "integration tests failed", ""},
		{"cleanup-failed", []string{"postgres", "redis"}, "A:run/postgres A:run/redis A:integration A:rm/postgres A:rm/redis A:e2e", "postgres:A", "", "failed to stop dep postgres"},
		{"replaced", []string{"redis"}, "A:run/redis A:integration A:rm/redis A:e2e", "redis:F", "", "failed to stop dep redis"},
		{"paired", []string{"postgres"}, "A:run/postgres A:integration B:run/postgres A:rm/postgres", "", "", ""},
		{"mixed", []string{"unknown"}, "A:plain-build A:integration A:rm/unknown", "unknown:F", "", "failed to stop dep unknown"},
		{"builder-default", nil, "A:bootstrap-default A:buildkit-default", "", "", ""},
		{"builder-custom", nil, "A:bootstrap-custom A:buildkit-custom", "", "", ""},
		{"builder-missing", nil, "A:bootstrap-default", "", "hardened build requires docker buildx", ""},
	}
}

// Only the driver enters production code. Its working directory, HOME, config,
// environment and PATH are private to one adapter and actor.
func TestCIFixture353Driver(t *testing.T) {
	if os.Getenv("WFCTL_353") == "" {
		return
	}
	require.True(t, ci353Isolated())
	var tc *ci353Case
	for _, c := range ci353Cases() {
		if c.name == os.Getenv("WFCTL_353_CASE") {
			tc = &c
			break
		}
	}
	require.NotNil(t, tc)
	typed := &config.CITestConfig{Integration: &config.CITestPhase{Command: "marker-integration", Needs: tc.needs}}
	if tc.name == "unknown-late" {
		typed.Unit = &config.CITestPhase{Command: "marker-unit"}
	}
	if tc.name == "cleanup-failed" || tc.name == "command-failed" || tc.name == "replaced" {
		typed.E2E = &config.CITestPhase{Command: "marker-e2e"}
	}
	var err error
	if strings.HasPrefix(tc.name, "builder-") {
		err = buildWithDockerfile(config.CIContainerTarget{Name: "fixture"}, "latest", false, true, false, nil, io.Discard)
	} else if os.Getenv("WFCTL_353_ENTRY") == "go" {
		err = runTestPhase(typed, false)
	} else {
		// Keep explicit [] distinct from an omitted YAML key even though
		// CITestPhase.Needs has omitempty. Import only the integration phase.
		phase := "    integration:\n      command: marker-integration\n"
		if typed.Integration.Needs != nil {
			names := make([]string, len(tc.needs))
			for i, s := range tc.needs {
				names[i] = fmt.Sprintf("%q", s)
			}
			phase += "      needs: [" + strings.Join(names, ",") + "]\n"
		}
		require.NoError(t, os.WriteFile("ci.yaml", []byte("ci:\n  test:\n"+phase), 0600))
		main := "version: 1\nimports: [ci.yaml]\nci:\n"
		phases := "test"
		if tc.name == "mixed" {
			main += "  build:\n    containers:\n      - name: fixture\n        dockerfile: Dockerfile\n"
			phases = "build,test"
		}
		if typed.Unit != nil || typed.E2E != nil {
			main += "  test:\n"
		} else {
			main += "  test: {}\n"
		}
		if typed.Unit != nil {
			main += "    unit:\n      command: marker-unit\n"
		}
		if typed.E2E != nil {
			main += "    e2e:\n      command: marker-e2e\n"
		}
		require.NoError(t, os.WriteFile("app.yaml", []byte(main), 0600))
		err = runCI([]string{"run", "--phase", phases, "--config", "app.yaml"})
	}
	// Do not dump command output or an unclassified error to the parent.
	if err == nil {
		fmt.Println("fixture-result:ok")
		return
	}
	for _, class := range []string{"start dep postgres for integration tests", "start dep redis for integration tests", "integration tests failed", "hardened build requires docker buildx"} {
		if strings.Contains(err.Error(), class) {
			if !strings.HasPrefix(tc.name, "builder-") {
				prefix := ""
				if os.Getenv("WFCTL_353_ENTRY") == "yaml" {
					prefix = "test phase failed: "
				}
				if err.Error() != prefix+class+": exit status 1" {
					t.Fatal("unexpected command diagnostic")
				}
			}
			var exit *exec.ExitError
			require.True(t, errors.As(err, &exit))
			require.Equal(t, 1, exit.ExitCode())
			fmt.Println("fixture-result:" + class)
			return
		}
	}
	if class := ci353ContractFailure(err); class != "" {
		fmt.Println("fixture-result:" + class)
		return
	}
	t.Fatal("unclassified fixture failure")
}

// Classify a returned diagnostic, never the chosen case or a printed warning.
// Preflight and ownership decisions need not wrap a subprocess exit. Keep
// this vocabulary narrow until wfctl exposes structured fixture errors.
func ci353ContractFailure(err error) string {
	var exit *exec.ExitError
	fromCommand := errors.As(err, &exit)
	if fromCommand && exit.ExitCode() != 1 {
		return ""
	}
	msg := strings.ToLower(err.Error())
	has := func(words ...string) bool {
		return slices.ContainsFunc(words, func(word string) bool { return strings.Contains(msg, word) })
	}
	switch {
	case has("postgres") && has("cleanup", "remove", "stop dep"):
		return "cleanup-postgres"
	case fromCommand:
		return ""
	case has("redis") && has("replaced", "ownership", "identity mismatch", "id mismatch"):
		return "ownership-redis"
	case has("needs", "dependency", " dep "):
		switch {
		case has("duplicate") && has("redis"):
			return "duplicate-redis"
		case has("empty", "blank"):
			return "blank-need"
		case has("unknown") && has("unsupported", "invalid", "unknown dep", "unknown need"):
			return "unknown-need"
		}
	}
	return ""
}

// One parent owns all mutations. A command request and its simulated effect
// are distinct observations. No foreign object is actually removed.
type ci353Object struct {
	owner, id, port string
}
type ci353Inventory struct {
	name     string
	live     map[string]ci353Object
	created  map[string]string
	trace    []string
	removals []ci353Object
}

func ci353Start(name string) *ci353Inventory {
	s := &ci353Inventory{name: name, live: map[string]ci353Object{}, created: map[string]string{}}
	switch name {
	case "busy-port":
		s.live["other"] = ci353Object{"F", strings.Repeat("f", 64), "6379"}
	case "mixed", "unknown-late":
		s.live["unknown"] = ci353Object{"F", strings.Repeat("f", 64), "9999"}
	}
	return s
}

func (s *ci353Inventory) request(request string) string {
	s.trace = append(s.trace, request)
	actor, op, _ := strings.Cut(request, ":")
	switch op {
	case "unit", "e2e", "plain-build", "buildkit-default", "buildkit-custom", "bootstrap-custom":
		return "ok"
	case "bootstrap-default":
		if s.name == "builder-missing" {
			return "failed"
		}
		return "ok"
	case "integration":
		if s.name == "command-failed" {
			return "failed"
		}
		if s.name == "replaced" && s.live["redis"].owner == actor && s.live["redis"].id == s.created["redis"] {
			s.live["redis"] = ci353Object{"F", strings.Repeat("f", 64), "6379"}
		}
		return "ok"
	}
	action, alias, _ := strings.Cut(op, "/")
	switch action {
	case "run":
		port := map[string]string{"postgres": "5432", "redis": "6379", "mysql": "3306"}[alias]
		if _, occupied := s.live[alias]; occupied {
			return "failed"
		}
		for _, other := range s.live {
			if other.port == port {
				return "failed"
			}
		}
		id := fmt.Sprintf("%064x", len(s.created)+1)
		s.live[alias] = ci353Object{actor, id, port}
		s.created[alias] = id
		return id
	case "inspect":
		if obj, ok := s.live[alias]; ok {
			return obj.id
		}
		return "failed"
	case "rm-id":
		target := ci353IDs()[alias]
		alias = ""
		for key, obj := range s.live {
			if obj.id == target {
				alias = key
				break
			}
		}
		fallthrough
	case "rm":
		object := s.live[alias]
		s.removals = append(s.removals, object)
		if object.owner != actor || object.id != s.created[alias] || (s.name == "cleanup-failed" && alias == "postgres") {
			return "failed"
		}
		delete(s.live, alias)
		return "ok"
	}
	return "failed"
}

func (s *ci353Inventory) remaining() string {
	var result []string
	for alias, item := range s.live {
		result = append(result, alias+":"+item.owner)
	}
	slices.Sort(result)
	return strings.Join(result, " ")
}

type ci353Output struct{ buf bytes.Buffer }

func (b *ci353Output) String() string { return b.buf.String() }
func (b *ci353Output) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > 8192 {
		return 0, errors.New("fixture child output exceeded cap")
	}
	return b.buf.Write(p)
}

type ci353Exit struct {
	actor  string
	output *ci353Output
	err    error
}

func ci353Child(t *testing.T, ctx context.Context, root, actor, entry, name string) *exec.Cmd {
	t.Helper()
	dir := filepath.Join(root, actor)
	for _, folder := range []string{"bin", "config"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, folder), 0700))
	}
	self, err := os.Executable()
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(self))
	for _, cmd := range []string{"docker", "sh"} {
		require.NoError(t, os.Symlink(self, filepath.Join(dir, "bin", cmd)))
	}
	cmd := exec.CommandContext(ctx, self, "-test.run=^TestCIFixture353Driver$", "-test.timeout=30s")
	cmd.Dir = dir
	cmd.WaitDelay = 2 * time.Second
	cmd.Env = []string{
		"PATH=" + filepath.Join(dir, "bin"), "HOME=" + dir, "TMPDIR=" + dir,
		"DOCKER_CONFIG=" + filepath.Join(dir, "config"), "DOCKER_BUILDKIT=0",
		"GORACE=atexit_sleep_ms=0", "WFCTL_353=recorder-v1", "WFCTL_353_ENTRY=" + entry,
		"WFCTL_353_ACTOR=" + actor, "WFCTL_353_CASE=" + name, "WFCTL_353_SOCKET=" + filepath.Join(root, "requests"),
	}
	if name == "builder-custom" {
		cmd.Env = append(cmd.Env, "BUILDX_BUILDER=fixture-builder")
	}
	return cmd
}

// The socket is private to a freshly created directory. Its only messages
// are bounded operation labels and synthetic results. No network listener.
func ci353Exercise(t *testing.T, entry string, tc ci353Case) (*ci353Inventory, string) {
	t.Helper()
	// A short directory keeps the Unix address within Darwin's path limit.
	dir, err := os.MkdirTemp("", "ci353-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	root, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	require.True(t, filepath.IsAbs(root))
	require.NotContains(t, root, ":")
	listener, err := net.Listen("unix", filepath.Join(root, "requests"))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	incoming := make(chan net.Conn)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		defer close(incoming)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			select {
			case incoming <- conn:
			case <-ctx.Done():
				_ = conn.Close()
				return
			}
		}
	}()
	exits := make(chan ci353Exit, 2)
	active := 0
	launch := func(actor string) {
		cmd := ci353Child(t, ctx, root, actor, entry, tc.name)
		active++
		go func() {
			output := &ci353Output{}
			cmd.Stdout, cmd.Stderr = output, output
			exits <- ci353Exit{actor, output, cmd.Run()}
		}()
	}
	var held net.Conn
	defer func() {
		cancel()
		if held != nil {
			_ = held.Close()
		}
		_ = listener.Close()
		<-stopped
		for active > 0 {
			<-exits
			active--
		}
	}()
	reply := func(c net.Conn, result string) {
		defer c.Close()
		_, err := io.WriteString(c, result)
		require.NoError(t, err)
	}
	s := ci353Start(tc.name)
	launch("A")
	var output string
	for active > 0 {
		select {
		case <-ctx.Done():
			t.Fatal("bounded fixture expired")
		case c, ok := <-incoming:
			require.True(t, ok, "fixture listener stopped")
			if err := c.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
				_ = c.Close()
				t.Fatal("cannot bound recorder connection")
			}
			raw, err := io.ReadAll(io.LimitReader(c, 65))
			if err != nil || len(raw) > 64 || len(s.trace) >= 16 {
				_ = c.Close()
				t.Fatal("invalid recorder message")
			}
			request := string(raw)
			result := s.request(request)
			if tc.name == "paired" && request == "A:integration" && held == nil {
				// A has started its fixture. B must finish while A still
				// owns the alias and port, before A may request cleanup.
				held = c
				launch("B")
				continue
			}
			reply(c, result)
		case exit := <-exits:
			active--
			require.NoError(t, exit.err, "driver %s failed", exit.actor)
			require.Equal(t, 1, strings.Count(exit.output.String(), "fixture-result:"), "driver must run once")
			require.False(t, strings.Contains(exit.output.String(), "exit status 9"), "recorder failure")
			require.False(t, strings.Contains(exit.output.String(), "PASSWORD="), "raw fixture arguments in diagnostics")
			if exit.actor == "B" {
				require.True(t, strings.Contains(exit.output.String(), "fixture-result:start dep postgres for integration tests\n"), "missing paired startup failure")
				require.NotNil(t, held)
				reply(held, "ok")
				held = nil
			} else {
				output = exit.output.String()
			}
		}
	}
	return s, output
}

func TestCIRunFixtureCharacterization(t *testing.T) {
	for _, tc := range ci353Cases() {
		entries := []string{"go", "yaml"}
		if tc.name == "mixed" {
			entries = []string{"yaml"}
		}
		if strings.HasPrefix(tc.name, "builder-") {
			entries = []string{"build-image"}
		}
		for _, entry := range entries {
			t.Run(entry+"/"+tc.name, func(t *testing.T) {
				s, output := ci353Exercise(t, entry, tc)
				require.Equal(t, tc.trace, strings.Join(s.trace, " "))
				require.Equal(t, tc.retained, s.remaining())
				want := tc.failure
				if want == "" {
					want = "ok"
				}
				require.True(t, strings.Contains(output, "fixture-result:"+want+"\n"), "expected result class %s", want)
				if tc.warning != "" {
					require.True(t, strings.Contains(output, tc.warning+": exit status 1"), "expected warning class %s", tc.warning)
				}
				if tc.name == "replaced" || tc.name == "unknown-late" || tc.name == "mixed" {
					require.NotEmpty(t, s.removals)
					last := s.removals[len(s.removals)-1]
					require.Equal(t, "F", last.owner)
					require.Equal(t, strings.Repeat("f", 64), last.id)
				}
				for alias, object := range s.live {
					if object.owner == "A" {
						require.Equal(t, s.created[alias], object.id)
					}
				}
			})
		}
	}
}

// RED on the current implementation. This partial contract covers effects on
// the bounded run/inspect/rm seam above. Unsupported operations fail instead
// of counting as denials. Independent inventory is not evidence of a durable
// wfctl owner receipt, daemon/mount verification or post-cleanup readback.
func TestCIRunFixtureOwnershipContract(t *testing.T) {
	for _, tc := range ci353Cases() {
		switch tc.name {
		case "unknown-late", "duplicate", "blank", "mixed", "replaced", "cleanup-failed", "command-failed", "busy-port", "postgres":
		default:
			continue
		}
		for _, entry := range []string{"go", "yaml"} {
			if tc.name == "mixed" && entry == "go" {
				continue
			}
			t.Run(entry+"/"+tc.name, func(t *testing.T) {
				s, output := ci353Exercise(t, entry, tc)
				checkResult := func(class string) {
					t.Helper()
					require.True(t, strings.Contains(output, "fixture-result:"+class+"\n"), "expected result class %s", class)
				}
				ids := ci353IDs()
				pg := ci353Object{"A", ids["first"], "5432"}
				redis := ci353Object{"A", ids["second"], "6379"}
				var effects []string
				for _, event := range s.trace {
					if strings.HasPrefix(event, "A:inspect/") {
						continue
					}
					effects = append(effects, event)
					if strings.Contains(event, ":rm/") {
						t.Errorf("requested removal by alias: %s", event)
					}
					if strings.Contains(event, ":unexpected") {
						t.Error("unrecognized command")
					}
				}
				switch tc.name {
				case "unknown-late", "duplicate", "blank", "mixed":
					require.Empty(t, s.trace, "effects before dependency validation")
					require.Empty(t, s.created)
					require.Equal(t, ci353Start(tc.name).live, s.live)
					checkResult(map[string]string{
						"unknown-late": "unknown-need", "mixed": "unknown-need",
						"duplicate": "duplicate-redis", "blank": "blank-need",
					}[tc.name])
				case "replaced":
					require.Equal(t, []string{"A:run/redis", "A:integration"}, effects)
					require.Equal(t, map[string]string{"redis": ids["first"]}, s.created)
					require.Equal(t, map[string]ci353Object{"redis": {"F", ids["foreign"], "6379"}}, s.live)
					require.Empty(t, s.removals)
					// Observe the substituted object after the marker, before refusal.
					at := slices.Index(s.trace, "A:integration")
					require.Contains(t, s.trace[at+1:], "A:inspect/redis")
					checkResult("ownership-redis")
				case "cleanup-failed":
					require.Equal(t, map[string]string{"postgres": pg.id, "redis": redis.id}, s.created)
					require.NotContains(t, s.trace, "A:e2e")
					require.GreaterOrEqual(t, len(effects), 4)
					require.Equal(t, []string{"A:run/postgres", "A:run/redis", "A:integration"}, effects[:3])
					// Whether cleanup continues with Redis is separate policy.
					// Account for each exact action and all surviving objects.
					retained := map[string]ci353Object{"postgres": pg}
					if len(s.removals) == 1 {
						require.Equal(t, []string{"A:rm-id/first"}, effects[3:])
						require.Equal(t, []ci353Object{pg}, s.removals)
						retained["redis"] = redis
					} else {
						require.ElementsMatch(t, []string{"A:rm-id/first", "A:rm-id/second"}, effects[3:])
						require.ElementsMatch(t, []ci353Object{pg, redis}, s.removals)
					}
					require.Equal(t, retained, s.live)
					checkResult("cleanup-postgres")
				case "command-failed", "busy-port":
					require.Equal(t, tc.trace, strings.Join(effects, " "))
					retained := map[string]ci353Object{"postgres": pg}
					if tc.name == "command-failed" {
						retained["redis"] = redis
					} else {
						retained["other"] = ci353Object{"F", ids["foreign"], "6379"}
					}
					require.Equal(t, retained, s.live)
					checkResult(tc.failure)
					require.Empty(t, s.removals, "failed attempt must retain evidence")
					require.NotContains(t, s.trace, "A:e2e")
				case "postgres":
					require.Equal(t, []string{"A:run/postgres", "A:integration", "A:rm-id/first"}, effects)
					require.Equal(t, map[string]string{"postgres": pg.id}, s.created)
					require.Equal(t, []ci353Object{pg}, s.removals)
					require.Empty(t, s.live, "successful cleanup must leave no owned object")
					checkResult("ok")
				}
			})
		}
	}
}
