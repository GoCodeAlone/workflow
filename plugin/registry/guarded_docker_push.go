package registry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const guardedDockerOutputLimit = 1 << 20

var (
	guardedDaemonID      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:_-]{0,127}$`)
	guardedDockerContext = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	guardedImageID       = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	guardedTag           = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	guardedDigestLine    = regexp.MustCompile(`^digest: (sha256:[0-9a-f]{64}) size: [0-9]+$`)
)

func ValidGuardedPushRequest(req GuardedPushRequest) bool {
	return filepath.IsAbs(req.ConfigDir) && filepath.Clean(req.ConfigDir) == req.ConfigDir &&
		len(req.ConfigDir) <= 4096 && len(req.ImageRef) <= 1024 &&
		req.ImageRef != "" && !strings.ContainsAny(req.ConfigDir+req.ImageRef, "\x00\r\n") &&
		!strings.ContainsAny(req.ImageRef, " \t@") &&
		guardedDaemonID.MatchString(req.DaemonID) && guardedImageID.MatchString(req.ImageID)
}

func ValidGuardedPushReceipt(receipt GuardedPushReceipt, req GuardedPushRequest, provider string) bool {
	return receipt.Version == "workflow.registry-guarded-push.v1" &&
		receipt.Provider == provider && receipt.ImageRef == req.ImageRef &&
		receipt.DaemonID == req.DaemonID && receipt.ImageID == req.ImageID &&
		guardedImageID.MatchString(receipt.ManifestDigest)
}

// The same explicitly selected Docker connection environment must be used
// by the caller when it observes/builds the candidate. No tokens, Docker
// credential-helper settings, blanket ambient environment or global
// configuration are inherited. The explicit --config flag owns the sink.
func guardedDockerEnvironment(lookup func(string) (string, bool)) ([]string, bool) {
	keys := []string{"PATH", "HOME", "TMPDIR", "XDG_RUNTIME_DIR", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"}
	var env []string
	values := map[string]string{}
	for _, key := range keys {
		value, present := lookup(key)
		if !present {
			continue
		}
		if len(value) > 4096 || strings.ContainsAny(value, "\x00\r\n") {
			return nil, false
		}
		if value == "" && strings.HasPrefix(key, "DOCKER_") {
			continue // equivalent to an absent selector
		}
		values[key] = value
		env = append(env, key+"="+value)
	}
	if values["PATH"] == "" || !filepath.IsAbs(values["HOME"]) {
		return nil, false
	}
	if host := values["DOCKER_HOST"]; host != "" {
		u, err := url.Parse(host)
		if err != nil || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(host, " \t") ||
			(u.Scheme != "unix" && u.Scheme != "npipe" && u.Scheme != "tcp" && u.Scheme != "ssh") {
			return nil, false
		}
		if u.User != nil {
			if _, password := u.User.Password(); password || u.Scheme != "ssh" || u.User.Username() == "" {
				return nil, false
			}
		}
		if values["DOCKER_CONTEXT"] != "" {
			return nil, false // avoid contradictory connection selectors
		}
	}
	if name := values["DOCKER_CONTEXT"]; name != "" && !guardedDockerContext.MatchString(name) {
		return nil, false
	}
	if tls := values["DOCKER_TLS_VERIFY"]; tls != "" && tls != "1" {
		return nil, false
	}
	if certs := values["DOCKER_CERT_PATH"]; certs != "" && (!filepath.IsAbs(certs) || filepath.Clean(certs) != certs) {
		return nil, false
	}
	return env, true
}

type guardedDockerConfig struct {
	dir    string
	root   *os.Root
	file   *os.File
	digest [sha256.Size]byte
}

// Read an already-issued dedicated one-host config, never create, merge,
// mutate, log or export credentials. The owning credential producer is
// responsible for authorization. This is only exact local file custody.
func openGuardedDockerConfig(dir, host string) (*guardedDockerConfig, bool) {
	if !guardedDockerPrivateSupported {
		return nil, false
	}
	visible, err := os.Lstat(dir)
	if err != nil || !visible.IsDir() || visible.Mode().Perm() != 0700 || !guardedDockerOwner(visible, false) {
		return nil, false
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, false
	}
	c := &guardedDockerConfig{dir: dir, root: root}
	keep := false
	defer func() {
		if !keep {
			c.close()
		}
	}()
	held, err := root.Stat(".")
	if err != nil || !os.SameFile(visible, held) {
		return nil, false
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, false
	}
	defaultDir, err := os.Stat(filepath.Join(home, ".docker"))
	if (err == nil && os.SameFile(held, defaultDir)) || (err != nil && !os.IsNotExist(err)) {
		return nil, false
	}
	// Docker/Buildx may have added its own non-credential metadata during
	// the preceding qualified build. Bind the exact config file and actual
	// daemon/image identity rather than requiring an empty working config.
	before, err := root.Lstat("config.json")
	if err != nil || !before.Mode().IsRegular() || before.Mode().Perm() != 0600 || !guardedDockerOwner(before, true) {
		return nil, false
	}
	file, err := guardedDockerOpenConfig(root)
	if err != nil {
		return nil, false
	}
	c.file = file
	opened, err := file.Stat()
	if err != nil || !os.SameFile(before, opened) {
		return nil, false
	}
	data, ok := c.readExact()
	if !ok {
		return nil, false
	}
	defer clear(data)
	var top map[string]map[string]map[string]string
	if json.Unmarshal(data, &top) != nil || len(top) != 1 || len(top["auths"]) != 1 || len(top["auths"][host]) != 1 {
		return nil, false
	}
	auth := top["auths"][host]["auth"]
	decoded, err := base64.StdEncoding.Strict().DecodeString(auth)
	if err != nil {
		return nil, false
	}
	defer clear(decoded)
	user, secret, ok := bytes.Cut(decoded, []byte(":"))
	if !ok || len(user) == 0 || len(secret) == 0 || bytes.ContainsAny(decoded, "\x00\r\n") || base64.StdEncoding.EncodeToString(decoded) != auth {
		return nil, false
	}
	// The credential producer writes this exact canonical one-host shape.
	// Canonical bytes also reject duplicate JSON keys and arbitrary helpers.
	canonical, err := json.Marshal(top)
	defer clear(canonical)
	if err != nil || !bytes.Equal(canonical, data) {
		return nil, false
	}
	c.digest = sha256.Sum256(data)
	keep = true
	return c, true
}

func (c *guardedDockerConfig) readExact() ([]byte, bool) {
	held, err := c.root.Stat(".")
	visible, visibleErr := os.Lstat(c.dir)
	if err != nil || visibleErr != nil || !visible.IsDir() || visible.Mode().Perm() != 0700 || !guardedDockerOwner(visible, false) || !os.SameFile(held, visible) {
		return nil, false
	}
	before, err := c.file.Stat()
	current, currentErr := c.root.Lstat("config.json")
	external, externalErr := os.Lstat(filepath.Join(c.dir, "config.json"))
	if err != nil || currentErr != nil || externalErr != nil || !before.Mode().IsRegular() || before.Mode().Perm() != 0600 ||
		!guardedDockerOwner(before, true) || !current.Mode().IsRegular() || !external.Mode().IsRegular() ||
		!os.SameFile(before, current) || !os.SameFile(before, external) || before.Size() <= 0 || before.Size() > 1<<20 {
		return nil, false
	}
	if _, err := c.file.Seek(0, io.SeekStart); err != nil {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(c.file, before.Size()+1))
	after, afterErr := c.file.Stat()
	current, currentErr = c.root.Lstat("config.json")
	external, externalErr = os.Lstat(filepath.Join(c.dir, "config.json"))
	visible, visibleErr = os.Lstat(c.dir)
	if err != nil || afterErr != nil || currentErr != nil || externalErr != nil || visibleErr != nil || int64(len(data)) != before.Size() ||
		!after.Mode().IsRegular() || after.Mode() != before.Mode() || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) ||
		!guardedDockerOwner(after, true) || !current.Mode().IsRegular() || !external.Mode().IsRegular() ||
		!os.SameFile(before, after) || !os.SameFile(before, current) || !os.SameFile(before, external) ||
		!visible.IsDir() || visible.Mode().Perm() != 0700 || !guardedDockerOwner(visible, false) || !os.SameFile(held, visible) {
		clear(data)
		return nil, false
	}
	return data, true
}

func (c *guardedDockerConfig) unchanged() bool {
	data, ok := c.readExact()
	defer clear(data)
	return ok && sha256.Sum256(data) == c.digest
}

func (c *guardedDockerConfig) close() {
	if c.file != nil {
		_ = c.file.Close()
	}
	_ = c.root.Close()
}

type guardedDockerResult struct {
	stdout, stderr     []byte
	err                error
	deadline, overflow bool
}

type guardedDockerRun func(context.Context, time.Duration, []string, []string) guardedDockerResult

// Both subprocess streams are private and bounded in aggregate. Exceeding
// the limit cancels the command; this never proves the daemon did not write.
type guardedDockerCapture struct {
	mu             sync.Mutex
	stdout, stderr []byte
	overflow       bool
	cancel         context.CancelFunc
}

type guardedDockerWriter struct {
	capture *guardedDockerCapture
	stderr  bool
}

func (w guardedDockerWriter) Write(p []byte) (int, error) {
	c := w.capture
	c.mu.Lock()
	defer c.mu.Unlock()
	remaining := guardedDockerOutputLimit - len(c.stdout) - len(c.stderr)
	n := min(len(p), remaining)
	if w.stderr {
		c.stderr = append(c.stderr, p[:n]...)
	} else {
		c.stdout = append(c.stdout, p[:n]...)
	}
	if n != len(p) {
		c.overflow = true
		c.cancel()
	}
	return len(p), nil
}

func guardedDockerRunner(binary string) guardedDockerRun {
	return func(ctx context.Context, timeout time.Duration, env, args []string) guardedDockerResult {
		work, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		capture := &guardedDockerCapture{cancel: cancel}
		// #nosec G204 -- binary is the absolute exec.LookPath("docker") result; args are the owning guard's fixed subcommands and validated exact image/config values, never shell input.
		cmd := exec.CommandContext(work, binary, args...)
		cmd.Env = env
		cmd.WaitDelay = 5 * time.Second
		cmd.Stdout = guardedDockerWriter{capture: capture}
		cmd.Stderr = guardedDockerWriter{capture: capture, stderr: true}
		err := cmd.Run()
		return guardedDockerResult{stdout: capture.stdout, stderr: capture.stderr, err: err, deadline: work.Err() != nil && !capture.overflow, overflow: capture.overflow}
	}
}

func exactDockerOutput(data []byte, expected string) bool {
	return bytes.Equal(data, []byte(expected+"\n")) || bytes.Equal(data, []byte(expected+"\r\n"))
}

func guardedPushDigest(ref string, stdout, stderr []byte) (string, bool) {
	i := strings.LastIndexByte(ref, ':')
	if i < 0 || !guardedTag.MatchString(ref[i+1:]) {
		return "", false
	}
	prefix := ref[i+1:] + ": "
	var digest string
	for _, stream := range [][]byte{stdout, stderr} {
		for _, line := range bytes.Split(stream, []byte("\n")) {
			text := strings.TrimSuffix(string(line), "\r")
			if !strings.HasPrefix(text, prefix) {
				continue
			}
			match := guardedDigestLine.FindStringSubmatch(strings.TrimPrefix(text, prefix))
			if len(match) != 2 {
				continue
			}
			if digest != "" {
				return "", false
			}
			digest = match[1]
		}
	}
	return digest, digest != ""
}

func guardedPushFailureCategory(result guardedDockerResult) string {
	if result.overflow {
		return "output_limit"
	}
	if result.deadline {
		return "deadline"
	}
	raw := strings.ToLower(string(result.stdout) + "\n" + string(result.stderr))
	switch {
	case containsGuardedDockerText(raw, "cannot connect to the docker daemon", "failed to connect to the docker api", "permission denied while trying to connect to the docker daemon"):
		return "daemon_transport"
	case containsGuardedDockerText(raw, "unauthorized", "authentication required", "access forbidden", "requested access to the resource is denied", "error getting credentials"):
		return "authorization"
	case containsGuardedDockerText(raw, "connection refused", "connection reset", "i/o timeout", "tls handshake timeout", "no such host"):
		return "transport"
	case containsGuardedDockerText(raw, "no such image", "an image does not exist locally with the tag"):
		return "local_image"
	case containsGuardedDockerText(raw, "toomanyrequests", "too many requests"):
		return "rate_limit"
	default:
		return "child_failed"
	}
}

func containsGuardedDockerText(raw string, patterns ...string) bool {
	for _, pattern := range patterns {
		if strings.Contains(raw, pattern) {
			return true
		}
	}
	return false
}

// RunGuardedDockerPush is a reusable local Docker transport for a registered
// owner. The provider must first validate its exact full image reference and
// host. No network/provider API is made by this helper directly.
func RunGuardedDockerPush(ctx Context, req GuardedPushRequest, host string) (GuardedPushReceipt, error) {
	if ctx.DryRun() || !ValidGuardedPushRequest(req) {
		return GuardedPushReceipt{}, NewGuardedPushFailure("invocation", "invalid_arguments", false)
	}
	env, ok := guardedDockerEnvironment(os.LookupEnv)
	if !ok {
		return GuardedPushReceipt{}, NewGuardedPushFailure("invocation", "invalid_arguments", false)
	}
	binary, err := exec.LookPath("docker")
	if err != nil || !filepath.IsAbs(binary) {
		return GuardedPushReceipt{}, NewGuardedPushFailure("daemon", "unavailable", false)
	}
	return runGuardedDockerPush(ctx, req, host, env, guardedDockerRunner(binary))
}

func runGuardedDockerPush(ctx context.Context, req GuardedPushRequest, host string, env []string, run guardedDockerRun) (GuardedPushReceipt, error) {
	// Reserve bounded process/receipt cleanup inside the caller's existing
	// 180-second outer operation window, without extending mutation time.
	ctx, cancel := context.WithTimeout(ctx, 170*time.Second)
	defer cancel()
	refuse := func(stage, category string, attempted bool) (GuardedPushReceipt, error) {
		return GuardedPushReceipt{}, NewGuardedPushFailure(stage, category, attempted)
	}
	config, ok := openGuardedDockerConfig(req.ConfigDir, host)
	if !ok {
		return refuse("config", "unproved", false)
	}
	defer config.close()
	command := func(timeout time.Duration, args ...string) guardedDockerResult {
		return run(ctx, timeout, env, append([]string{"--config", req.ConfigDir}, args...))
	}
	daemon := command(15*time.Second, "info", "--format", "{{.ID}}")
	if daemon.err != nil || daemon.deadline || daemon.overflow {
		return refuse("daemon", "unavailable", false)
	}
	if !exactDockerOutput(daemon.stdout, req.DaemonID) {
		return refuse("daemon", "identity_mismatch", false)
	}
	if !config.unchanged() {
		return refuse("config", "unproved", false)
	}
	image := command(15*time.Second, "image", "inspect", "--format", "{{.Id}}", req.ImageRef)
	if image.err != nil || image.deadline || image.overflow {
		return refuse("local_image", "unavailable", false)
	}
	if !exactDockerOutput(image.stdout, req.ImageID) {
		return refuse("local_image", "identity_mismatch", false)
	}
	if !config.unchanged() {
		return refuse("config", "unproved", false)
	}
	if ctx.Err() != nil {
		return refuse("local_image", "unavailable", false)
	}
	// Exactly one push. Any failure after this call is unknown; diagnostic
	// classification never authorizes a second mutation or proves absence.
	pushed := command(180*time.Second, "push", req.ImageRef)
	if !config.unchanged() {
		return refuse("receipt", "config_changed", true)
	}
	if pushed.err != nil || pushed.overflow || pushed.deadline {
		return refuse("push", guardedPushFailureCategory(pushed), true)
	}
	digest, ok := guardedPushDigest(req.ImageRef, pushed.stdout, pushed.stderr)
	if !ok {
		return refuse("receipt", "invalid", true)
	}
	return GuardedPushReceipt{Version: "workflow.registry-guarded-push.v1", ImageRef: req.ImageRef, ManifestDigest: digest, DaemonID: req.DaemonID, ImageID: req.ImageID}, nil
}
