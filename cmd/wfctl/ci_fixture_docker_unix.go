//go:build linux || darwin

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/GoCodeAlone/workflow/sandbox"
	"golang.org/x/sys/unix"
)

// A phase owns one pinned transport. Discovery can corroborate a receipt but
// never adds removal authority. The phase runner serializes all operations.
type ciDockerTransport interface {
	Run(context.Context, ...string) (*sandbox.ExecResult, error)
	RunInProcessGroup(context.Context, pipelineProcessIdentity, ...string) (*sandbox.ExecResult, error)
	list(context.Context, string) ([]string, error)
	listID(context.Context, string) ([]string, error)
	Close() error
}

type ciDockerFixtures struct {
	client   ciDockerTransport
	state    *pipelineCleanupState
	entry    pipelineCleanupEntry
	leader   *exec.Cmd
	input    io.WriteCloser
	pending  map[string]ciFixtureSpec
	probe    func(context.Context, string) error
	done     <-chan struct{}
	removing string
	retain   bool
	verified int
}

func openCIFixtures(ctx context.Context) (ciFixtureClient, error) {
	client, err := resolvePipelineDockerClientWithPolicy(ctx, true)
	if err != nil {
		return nil, errors.Join(ctx.Err(), err)
	}
	d := &ciDockerFixtures{
		client:  client,
		probe:   ciDockerProbe,
		done:    ctx.Done(),
		pending: make(map[string]ciFixtureSpec),
		entry:   pipelineCleanupEntry{Version: 1, Docker: client.Identity},
	}
	return d, nil
}

// Use the private journal writer and group checks, in a separate tree that
// pipeline restart reconciliation never scans. An owner cannot reuse a prior
// directory, even one containing just a lock or a partial create receipt.
func (d *ciDockerFixtures) begin(owner string) error {
	root, err := pipelineCleanupRoot()
	if err != nil {
		return err
	}
	base := filepath.Join(filepath.Dir(root), "ci-fixtures")
	dir := filepath.Join(base, owner)
	if os.MkdirAll(base, 0700) != nil || os.Mkdir(dir, 0700) != nil {
		return errors.New("CI fixture owner directory unavailable")
	}
	state, err := openPipelineCleanupState(dir)
	if err != nil {
		return errors.New("CI fixture journal unavailable")
	}
	d.state = state
	d.entry.Label = "wfctl-" + owner
	parent := os.Getpid()
	token, err := pipelineProcessStartToken(parent)
	if err != nil {
		return errors.New("CI fixture parent identity unavailable")
	}
	d.entry.Parent = pipelineProcessIdentity{PID: parent, Start: token}

	// The pinned client's create helpers must join a live, recorded group.
	// A fixed pipe reader holds its PID until Close joins it, even when the
	// caller is not a group leader. EOF also releases it on parent death.
	cmd := exec.Command("/bin/cat")
	cmd.Env = []string{}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	in, err := cmd.StdinPipe()
	if err != nil {
		return errors.New("CI fixture group pipe unavailable")
	}
	if err := cmd.Start(); err != nil {
		_ = in.Close()
		return errors.New("CI fixture group unavailable")
	}
	d.leader, d.input = cmd, in
	pid := cmd.Process.Pid
	token, err = pipelineProcessStartToken(pid)
	if err != nil {
		return errors.New("CI fixture group identity unavailable")
	}
	d.entry.Child = pipelineProcessIdentity{PID: pid, PGID: pid, Start: token}
	return validatePipelineDockerProcessGroup(d.entry.Child)
}

func ciDockerCreateArgs(s ciFixtureSpec, cid string) []string {
	args := []string{"create", "--pull=never", "--name", s.Name, "--cidfile", cid,
		"--label", "wfctl.ci.owner=" + s.Owner, "--label", "wfctl.ci.phase=" + s.Phase,
		"--label", "wfctl.ci.service=" + s.Service,
		"--publish", "127.0.0.1:" + s.Port + ":" + s.Port,
		"--mount", "type=tmpfs,target=" + s.Mount + ",tmpfs-size=" + s.Size + ",tmpfs-mode=0700",
		"--health-interval=1s", "--health-timeout=2s", "--health-retries=60"}
	switch s.Service {
	case "postgres":
		args = append(args, "--env", "POSTGRES_PASSWORD=test", "--env", "POSTGRES_USER=test", "--env", "POSTGRES_DB=test",
			"--health-cmd", "pg_isready -h 127.0.0.1 -U test -d test")
	case "redis":
		args = append(args, "--health-cmd", "test \"$(redis-cli --raw ping)\" = PONG")
	case "mysql":
		args = append(args, "--env", "MYSQL_ROOT_PASSWORD=test", "--env", "MYSQL_DATABASE=test",
			"--health-cmd", "MYSQL_PWD=\"$MYSQL_ROOT_PASSWORD\" mysql -h 127.0.0.1 -u root test -e 'SELECT 1'")
	}
	return append(args, "--", s.Image)
}

func (d *ciDockerFixtures) Create(ctx context.Context, s ciFixtureSpec) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	want, ok := ciFixtureTemplate(s.Service)
	want.Owner, want.Phase = s.Owner, s.Phase
	want.Name = "wfctl-ci-" + s.Service + "-" + s.Owner
	label := "wfctl-" + s.Owner
	if !ok || s != want || !validPipelineCleanupLabel(label) || !slices.Contains([]string{"unit", "integration", "e2e"}, s.Phase) {
		return "", errors.New("invalid CI fixture specification")
	}
	if d.state == nil {
		if err := d.begin(s.Owner); err != nil {
			return "", err
		}
	}
	name := label + "-" + s.Phase + "-" + s.Service + ".cid"
	if d.entry.Label != label || slices.Contains(d.entry.CIDFiles, name) {
		return "", errors.New("CI fixture ownership conflict")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	d.entry.Deadline = deadline.UTC().Format(time.RFC3339Nano)
	d.entry.CIDFiles = append(d.entry.CIDFiles, name)
	if err := d.state.Save(d.entry); err != nil {
		return "", errors.New("CI fixture create journal failed")
	}
	path := filepath.Join(d.state.root, name)
	result, err := d.client.RunInProcessGroup(ctx, d.entry.Child, ciDockerCreateArgs(s, path)...)
	id, replyErr := ciDockerReply(ctx, result, err)
	// Read the private CID independently, even on cancellation or a lost
	// reply. A single plausible ID is evidence only, never authority to act.
	cid := ""
	if data, readErr := readPipelineDockerFile(path, true, true); readErr == nil {
		cid = strings.TrimSuffix(string(data), "\n")
	}
	if id == "" && validPipelineDockerID(cid) {
		id = cid
	}
	if id != "" {
		d.entry.IDs = append(d.entry.IDs, id)
		if err := d.state.Save(d.entry); err != nil {
			return id, errors.Join(replyErr, errors.New("CI fixture ID journal failed"))
		}
	}
	if replyErr != nil || id != cid || ctx.Err() != nil {
		return id, errors.Join(ctx.Err(), replyErr, errors.New("CI fixture creation unconfirmed"))
	}
	d.pending[id] = s
	return id, nil
}

// Preserve a real transport failure and exit status without copying daemon
// output or manufacturing a workload exit error.
func ciDockerReply(ctx context.Context, result *sandbox.ExecResult, err error) (string, error) {
	if result == nil {
		return "", errors.Join(ctx.Err(), err, errors.New("no Docker reply available"))
	}
	id := strings.TrimSuffix(result.Stdout, "\n")
	if !validPipelineDockerID(id) {
		id = ""
		err = errors.Join(err, errors.New("invalid Docker ID receipt"))
	}
	if result.ExitCode != 0 {
		err = errors.Join(err, fmt.Errorf("fixture Docker CLI exit %d", result.ExitCode))
	}
	return id, errors.Join(ctx.Err(), err)
}

func (d *ciDockerFixtures) request(ctx context.Context, id string, args ...string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := d.pending[id]; !ok || d.removing != "" {
		return errors.New("an owned fixture is required for this Docker operation")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	result, err := d.client.Run(ctx, append(args, "--", id)...)
	reply, err := ciDockerReply(ctx, result, err)
	if err != nil {
		return err
	}
	if reply != id {
		return errors.New("unexpected fixture ID in Docker reply")
	}
	return nil
}

func (d *ciDockerFixtures) Start(ctx context.Context, id string) error {
	return d.request(ctx, id, "start")
}

func (d *ciDockerFixtures) Remove(ctx context.Context, id string) error {
	err := d.request(ctx, id, "rm", "--force")
	d.removing = id
	if err != nil {
		d.retain = true
	}
	return err
}

func (d *ciDockerFixtures) Absent(ctx context.Context, id string) (bool, error) {
	s, ok := d.pending[id]
	if !ok || d.removing != id {
		return false, errors.New("unexpected CI fixture absence check")
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	ids, err := d.client.listID(ctx, id)
	if err != nil || len(ids) > 0 || ctx.Err() != nil {
		return false, errors.Join(ctx.Err(), err)
	}
	ids, err = d.client.list(ctx, "name=^/"+s.Name+"$")
	if err != nil || len(ids) > 0 || ctx.Err() != nil {
		return false, errors.Join(ctx.Err(), err)
	}
	delete(d.pending, id)
	d.removing = ""
	d.verified++
	return true, nil
}

func (d *ciDockerFixtures) Close() error {
	err := d.client.Close()
	if d.leader != nil {
		// The pinned client kills its direct grouped child on cancellation.
		// Retire any inherited helpers before releasing our unreaped leader.
		pid := d.leader.Process.Pid
		if active, censusErr := pipelineProcessGroupActiveExcept(pid, pid); active || censusErr != nil {
			err = errors.Join(err, errors.New("CI fixture group did not drain"), unix.Kill(-pid, unix.SIGKILL))
		}
		_ = d.input.Close()
		stopped := make(chan struct{})
		watchdog := time.AfterFunc(time.Second, func() {
			_ = d.leader.Process.Kill()
			close(stopped)
		})
		err = errors.Join(err, d.leader.Wait())
		if !watchdog.Stop() {
			<-stopped
		}
		err = errors.Join(err, waitPipelineProcessGroupEmpty(pid, time.Second))
	}
	if d.state == nil {
		return err
	}
	err = errors.Join(err, d.state.Close())
	if err != nil || d.retain || d.verified == 0 || d.verified != len(d.entry.CIDFiles) {
		return err
	}
	select {
	case <-d.done:
		return nil
	default:
	}
	// Retire only this owner's known files after every independent readback.
	for _, name := range d.entry.CIDFiles {
		if os.Remove(filepath.Join(d.state.root, name)) != nil {
			return errors.New("CI fixture CID retirement failed")
		}
	}
	if d.state.Delete(d.entry.Label) != nil || os.Remove(filepath.Join(d.state.root, "lock")) != nil || os.Remove(d.state.root) != nil {
		return errors.New("CI fixture journal retirement failed")
	}
	return nil
}
