//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/GoCodeAlone/workflow/sandbox"
	"github.com/stretchr/testify/require"
)

func ciDockerTestSpec(service string) ciFixtureSpec {
	s, _ := ciFixtureTemplate(service)
	s.Owner, s.Phase = "0123456789abcdef0123456789abcdef", "integration"
	s.Name = "wfctl-ci-" + service + "-" + s.Owner
	return s
}

func TestCIFixtureDockerLocalOnly(t *testing.T) {
	dir, fixture := newPipelineDockerFixture(t)
	t.Setenv("PATH", dir)
	fixture.Context = strings.Replace(fixture.Context, "unix:///daemon-a.sock", "tcp://daemon.example:2376", 1)
	writePipelineDockerFixture(t, dir, fixture)
	client, err := openCIFixtures(t.Context())
	require.Nil(t, client)
	require.ErrorContains(t, err, "local Docker socket")
	calls := pipelineDockerCalls(t, dir)
	require.Len(t, calls, 1)
	require.Contains(t, calls[0].Args, "context")
}

func TestCIFixtureDockerPinnedCreate(t *testing.T) {
	dir, fixture := newPipelineDockerFixture(t)
	t.Setenv("PATH", dir)
	root, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)
	t.Setenv("XDG_STATE_HOME", root)
	fixture.Fail = "after-create-server-change"
	writePipelineDockerFixture(t, dir, fixture)

	ctx := t.Context()
	client, err := openCIFixtures(ctx)
	require.NoError(t, err)
	s := ciDockerTestSpec("postgres")
	id, err := client.Create(ctx, s)
	startErr := client.Start(ctx, id)
	require.NoError(t, client.Close())
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("a", 64), id)
	require.ErrorContains(t, startErr, "identity mismatch")

	state, err := openPipelineCleanupState(filepath.Join(root, "wfctl", "ci-fixtures", s.Owner))
	require.NoError(t, err)
	defer state.Close()
	entries, err := state.Entries()
	require.NoError(t, err)
	require.Len(t, entries, 1)
	entry := entries[0]
	require.Equal(t, []string{id}, entry.IDs)
	require.Equal(t, "daemon-A", entry.Docker.ServerID)
	require.Equal(t, "unix:///daemon-a.sock", entry.Docker.Endpoint)
	require.Len(t, entry.CIDFiles, 1)
	cid, err := readPipelineDockerFile(filepath.Join(state.root, entry.CIDFiles[0]), true, true)
	require.NoError(t, err)
	require.Equal(t, id, string(cid))
	creates := 0
	for _, call := range pipelineDockerCalls(t, dir) {
		require.NotContains(t, call.Args, "start")
		require.NotContains(t, call.Args, "rm")
		if slices.Contains(call.Args, "create") {
			creates++
			require.Positive(t, entry.Child.PID)
			require.Equal(t, entry.Child.PID, call.PGID)
			require.NotContains(t, call.Args, "--rm")
			require.Contains(t, call.Args, "--pull=never")
			require.Contains(t, call.Args, "type=tmpfs,target=/var/lib/postgresql/data,tmpfs-size=256m,tmpfs-mode=0700")
			require.Contains(t, call.Args, "127.0.0.1:5432:5432")
		}
	}
	require.Equal(t, 1, creates)
}

// Supply literal CLI observations, including malformed/contradictory ones.
// No daemon, host listener or fixture command is involved.
type ciDockerWire struct {
	reply        string
	cid          string
	aliases, ids []string
	err          error
	calls        [][]string
	before       pipelineCleanupEntry
}

func (w *ciDockerWire) Run(_ context.Context, args ...string) (*sandbox.ExecResult, error) {
	w.calls = append(w.calls, args)
	return &sandbox.ExecResult{Stdout: w.reply}, w.err
}

func (w *ciDockerWire) RunInProcessGroup(ctx context.Context, _ pipelineProcessIdentity, args ...string) (*sandbox.ExecResult, error) {
	i := slices.Index(args, "--cidfile")
	if i < 0 || i+1 >= len(args) {
		return nil, errors.New("no CID path")
	}
	dir := filepath.Dir(args[i+1])
	data, err := readPipelineDockerFile(filepath.Join(dir, "wfctl-"+filepath.Base(dir)+".json"), true, true)
	if err != nil || json.Unmarshal(data, &w.before) != nil {
		return nil, errors.New("missing pre-create journal")
	}
	if w.cid != "" {
		if err := os.WriteFile(args[i+1], []byte(w.cid), 0600); err != nil {
			return nil, err
		}
	}
	return w.Run(ctx, args...)
}

func (w *ciDockerWire) list(_ context.Context, filter string) ([]string, error) {
	w.calls = append(w.calls, []string{"filter", filter})
	return w.aliases, w.err
}

func (w *ciDockerWire) listID(_ context.Context, id string) ([]string, error) {
	w.calls = append(w.calls, []string{"id", id})
	return w.ids, w.err
}

func (*ciDockerWire) Close() error { return nil }

func TestCIFixtureDockerReceipts(t *testing.T) {
	id, other := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, tc := range []struct {
		name, reply, cid string
	}{
		{"mismatch", id, other},
		{"lost-reply", "", id},
		{"missing-cid", id, ""},
		{"ambiguous", id + "\n" + other, id},
		{"success", id + "\n", id},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			t.Setenv("XDG_STATE_HOME", root)
			w := &ciDockerWire{reply: tc.reply, cid: tc.cid}
			d := &ciDockerFixtures{client: w, pending: make(map[string]ciFixtureSpec),
				entry: pipelineCleanupEntry{Version: 1, Docker: pipelineDockerIdentity{
					Endpoint: "unix:///synthetic.sock", ServerID: "synthetic", TLSHash: "synthetic"}}}
			ctx := t.Context()
			s := ciDockerTestSpec("redis")
			got, createErr := d.Create(ctx, s)
			defer func() {
				require.NoError(t, d.Close())
				ownerDir := filepath.Join(root, "wfctl", "ci-fixtures", s.Owner)
				if tc.name == "success" {
					require.NoDirExists(t, ownerDir)
				} else {
					require.FileExists(t, filepath.Join(ownerDir, "wfctl-"+s.Owner+".json"))
				}
			}()
			require.Equal(t, id, got)
			require.Equal(t, "wfctl-"+s.Owner, w.before.Label)
			require.Equal(t, d.entry.Child, w.before.Child)
			require.Equal(t, d.entry.Docker, w.before.Docker)
			require.Equal(t, []string{"wfctl-" + s.Owner + "-integration-redis.cid"}, w.before.CIDFiles)
			require.Empty(t, w.before.IDs)
			records, err := d.state.Entries()
			require.NoError(t, err)
			require.Len(t, records, 1)
			require.Equal(t, []string{id}, records[0].IDs)
			w.reply = id + "\n"
			if tc.name != "success" {
				require.Error(t, createErr)
				require.Error(t, d.Start(ctx, id))
				require.Error(t, d.Remove(ctx, id))
				require.Len(t, w.calls, 1)
				return
			}
			require.NoError(t, createErr)
			require.NoError(t, d.Start(ctx, id))
			require.NoError(t, d.Remove(ctx, id))
			absent, err := d.Absent(ctx, id)
			require.NoError(t, err)
			require.True(t, absent)
			require.Equal(t, [][]string{{"start", "--", id}, {"rm", "--force", "--", id},
				{"id", id}, {"filter", "name=^/" + s.Name + "$"}}, w.calls[1:])
		})
	}
}

func TestCIFixtureDockerStartReceipt(t *testing.T) {
	id := strings.Repeat("a", 64)
	for name, reply := range map[string]string{"missing": "", "foreign": strings.Repeat("b", 64)} {
		t.Run(name, func(t *testing.T) {
			w := &ciDockerWire{reply: reply}
			d := &ciDockerFixtures{client: w, pending: map[string]ciFixtureSpec{id: ciDockerTestSpec("redis")}}
			err := d.Start(t.Context(), id)
			require.Error(t, err)
			require.Equal(t, [][]string{{"start", "--", id}}, w.calls)
			require.Contains(t, d.pending, id)
		})
	}
}

func TestCIFixtureDockerRemoval(t *testing.T) {
	id, other := strings.Repeat("a", 64), strings.Repeat("b", 64)
	s := ciDockerTestSpec("redis")
	for _, mode := range []string{"lost-reply", "still-present", "foreign-alias", "unavailable", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := &ciDockerWire{reply: id}
			d := &ciDockerFixtures{client: w, pending: map[string]ciFixtureSpec{id: s}}
			if mode == "lost-reply" {
				w.reply = ""
			}
			err := d.Remove(ctx, id)
			if mode == "lost-reply" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			switch mode {
			case "still-present":
				w.ids = []string{id}
			case "foreign-alias":
				w.aliases = []string{other}
			case "unavailable":
				w.err = errors.New("readback unavailable")
			case "canceled":
				cancel()
			}
			absent, err := d.Absent(ctx, id)
			require.Equal(t, mode == "lost-reply", absent)
			switch mode {
			case "unavailable":
				require.ErrorIs(t, err, w.err)
			case "canceled":
				require.ErrorIs(t, err, context.Canceled)
				require.Len(t, w.calls, 1)
			default:
				require.NoError(t, err)
			}
			require.Equal(t, mode == "lost-reply", d.retain)
			require.Equal(t, []string{"rm", "--force", "--", id}, w.calls[0])
			n := len(w.calls)
			require.Error(t, d.Remove(ctx, id))
			require.Len(t, w.calls, n)
		})
	}
}

func ciDockerInspectionFixture(s ciFixtureSpec, id string) string {
	return fmt.Sprintf(`{"ID":%q,"Name":"/%s","Image":"mysql:8","Running":true,"Health":"healthy",
	"Labels":{"wfctl.ci.owner":%q,"wfctl.ci.service":"mysql","wfctl.ci.phase":"integration"},
	"Volumes":{"/var/lib/mysql":{}},
	"HostConfig":{"AutoRemove":false,"PublishAllPorts":false,"Binds":null,
	"PortBindings":{"3306/tcp":[{"HostIp":"127.0.0.1","HostPort":"3306"}]},
	"Mounts":[{"Type":"tmpfs","Target":"/var/lib/mysql","TmpfsOptions":{"SizeBytes":536870912,"Mode":448}}]},
	"Mounts":[{"Type":"tmpfs","Destination":"/var/lib/mysql","RW":true}],
	"Ports":{"3306/tcp":[{"HostIp":"127.0.0.1","HostPort":"3306"}],"33060/tcp":null}}`, id, s.Name, s.Owner)
}

func TestCIFixtureDockerInspect(t *testing.T) {
	ctx := t.Context()
	s, id := ciDockerTestSpec("mysql"), strings.Repeat("c", 64)
	good := ciDockerInspectionFixture(s, id)
	w := &ciDockerWire{reply: good, aliases: []string{id}}
	d := &ciDockerFixtures{client: w, pending: map[string]ciFixtureSpec{id: s}}
	view, err := d.Inspect(ctx, s.Name)
	require.NoError(t, err)
	require.Equal(t, id, view.ID)
	require.True(t, view.Running)
	require.Equal(t, []string{"filter", "name=^/" + s.Name + "$"}, w.calls[0])
	require.Equal(t, []string{"inspect", "--type", "container", "--format", ciDockerInspection, id}, w.calls[1])
	for _, tc := range []struct{ name, from, to string }{
		{"wrong-owner", "owner\":\"" + s.Owner, "owner\":\"other"},
		{"wrong-name", s.Name, "foreign"},
		{"wrong-phase", "integration", "unit"},
		{"image", "mysql:8", "mysql:other"},
		{"auto-remove", "AutoRemove\":false", "AutoRemove\":true"},
		{"bind", "Binds\":null", "Binds\":[\"/host:/mount\"]"},
		{"extra-tmpfs", "Binds\":null", "Tmpfs\":{\"/other\":\"rw\"}"},
		{"extra-volume", "Volumes\":{", "Volumes\":{\"/hidden\":{},"},
		{"extra-mount", "Mounts\":[{\"Type\":\"tmpfs\",\"Destination", "Mounts\":[{},{\"Type\":\"tmpfs\",\"Destination"},
		{"size", "536870912", "536870913"},
		{"mode", "448", "511"},
		{"readonly", "RW\":true", "RW\":false"},
		{"hidden-source", "RW\":true", "Source\":\"/host\",\"RW\":true"},
		{"wrong-target", "Target\":\"/var/lib/mysql", "Target\":\"/wrong"},
		{"public-bind", "127.0.0.1", "0.0.0.0"},
		{"extra-port", "33060/tcp\":null", "33060/tcp\":[{}]"},
		{"duplicate", "Running\":true", "Running\":false,\"Running\":true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w.reply = strings.Replace(good, tc.from, tc.to, 1)
			require.NotEqual(t, good, w.reply)
			_, err := d.Inspect(ctx, id)
			require.Error(t, err)
		})
	}
	w.reply, w.aliases, w.calls = good, []string{strings.Repeat("d", 64)}, nil
	_, err = d.Inspect(ctx, s.Name)
	require.Error(t, err)
	require.Len(t, w.calls, 1)
	require.Error(t, d.Remove(ctx, s.Name))
	require.Len(t, w.calls, 1)
}

func TestCIFixtureDockerReadiness(t *testing.T) {
	for _, mode := range []string{"healthy", "unhealthy", "starting", "unreachable"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, id := ciDockerTestSpec("mysql"), strings.Repeat("e", 64)
				w := &ciDockerWire{reply: ciDockerInspectionFixture(s, id)}
				if mode != "unreachable" {
					w.reply = strings.Replace(w.reply, "healthy", mode, 1)
				}
				attempts := 0
				d := &ciDockerFixtures{client: w, pending: map[string]ciFixtureSpec{id: s},
					probe: func(_ context.Context, address string) error {
						attempts++
						require.Equal(t, "127.0.0.1:3306", address)
						if mode == "unreachable" {
							return errors.New("no listener")
						}
						return nil
					}}
				err := d.Ready(t.Context(), s, id)
				switch mode {
				case "healthy":
					require.NoError(t, err)
					require.Equal(t, 1, attempts)
				case "unhealthy":
					require.ErrorContains(t, err, "health check failed")
					require.Zero(t, attempts)
				case "starting":
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.Zero(t, attempts)
				case "unreachable":
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.Positive(t, attempts)
				}
			})
		})
	}
}
