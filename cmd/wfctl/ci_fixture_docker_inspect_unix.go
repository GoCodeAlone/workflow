//go:build linux || darwin

package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strconv"
	"strings"
	"time"
)

// Do not request Config.Env, health logs or command output in the projection.
const ciDockerInspection = `{"ID":{{json .Id}},"Name":{{json .Name}},"Running":{{json .State.Running}},"Health":{{json .State.Health.Status}},"Image":{{json .Config.Image}},"Labels":{{json .Config.Labels}},"Volumes":{{json .Config.Volumes}},"HostConfig":{{json .HostConfig}},"Mounts":{{json .Mounts}},"Ports":{{json .NetworkSettings.Ports}}}`

type ciDockerPort struct {
	HostIP   string `json:"HostIp"`
	HostPort string
}

type ciDockerInspectionResult struct {
	ID, Name, Image, Health string
	Running                 bool
	Labels                  map[string]string
	Volumes                 map[string]json.RawMessage
	HostConfig              struct {
		AutoRemove, PublishAllPorts *bool
		Binds, VolumesFrom          []string
		Tmpfs                       map[string]string
		PortBindings                map[string][]ciDockerPort
		Mounts                      []struct {
			Type, Source, Target string
			ReadOnly             bool
			TmpfsOptions         struct {
				SizeBytes int64
				Mode      int
				Options   [][]string
			}
		}
	}
	Mounts []struct {
		Type, Name, Source, Destination, Mode, Driver string
		RW                                            bool
	}
	Ports map[string][]ciDockerPort
}

func ciDockerBoundPort(bindings map[string][]ciDockerPort, port string) bool {
	key := port + "/tcp"
	for name, ports := range bindings {
		// Images may expose additional, unpublished ports (MySQL X).
		if name != key && len(ports) != 0 {
			return false
		}
	}
	bound := bindings[key]
	return len(bound) == 1 && bound[0] == (ciDockerPort{HostIP: "127.0.0.1", HostPort: port})
}

func (r *ciDockerInspectionResult) matchesMount(s ciFixtureSpec) bool {
	h := &r.HostConfig
	if len(h.Binds)+len(h.VolumesFrom)+len(h.Tmpfs) != 0 || len(h.Mounts) != 1 || len(r.Mounts) != 1 {
		return false
	}
	for path := range r.Volumes {
		if path != s.Mount {
			return false
		}
	}
	m := &h.Mounts[0]
	size, err := strconv.ParseInt(strings.TrimSuffix(s.Size, "m"), 10, 32)
	if err != nil || m.Type != "tmpfs" || m.Target != s.Mount || m.Source != "" || m.ReadOnly ||
		m.TmpfsOptions.SizeBytes != size<<20 || m.TmpfsOptions.Mode != 0700 || len(m.TmpfsOptions.Options) != 0 {
		return false
	}
	actual := &r.Mounts[0]
	return actual.Type == "tmpfs" && actual.Destination == s.Mount && actual.RW &&
		actual.Source == "" && actual.Name == "" && actual.Driver == "" && actual.Mode == ""
}

func (d *ciDockerFixtures) inspectID(ctx context.Context, id string) (ciFixtureView, string, error) {
	var view ciFixtureView
	s, ok := d.pending[id]
	if !ok {
		return view, "", errors.New("unknown CI fixture ID")
	}
	result, err := d.client.Run(ctx, "inspect", "--type", "container", "--format", ciDockerInspection, id)
	if err != nil || result == nil || result.ExitCode != 0 || ctx.Err() != nil {
		return view, "", errors.Join(ctx.Err(), err, errors.New("fixture inspection failed"))
	}
	var r ciDockerInspectionResult
	data := []byte(result.Stdout)
	if validatePipelinePrivateJSON(data) != nil || json.Unmarshal(data, &r) != nil || r.ID != id || r.Name != "/"+s.Name ||
		r.Image != s.Image || r.Labels["wfctl.ci.owner"] != s.Owner || r.Labels["wfctl.ci.service"] != s.Service ||
		r.Labels["wfctl.ci.phase"] != s.Phase {
		return view, "", errors.New("CI fixture ownership mismatch")
	}
	h := &r.HostConfig
	if h.AutoRemove == nil || *h.AutoRemove || h.PublishAllPorts == nil || *h.PublishAllPorts ||
		!ciDockerBoundPort(h.PortBindings, s.Port) || !ciDockerBoundPort(r.Ports, s.Port) || !r.matchesMount(s) {
		return view, "", errors.New("CI fixture retention, mount or port mismatch")
	}
	view = ciFixtureView{ID: id, Name: s.Name, Owner: s.Owner, Phase: s.Phase, Service: s.Service,
		Image: s.Image, Port: s.Port, Mount: s.Mount, Size: s.Size, Running: r.Running}
	return view, r.Health, nil
}

func (d *ciDockerFixtures) Inspect(ctx context.Context, key string) (ciFixtureView, error) {
	if err := ctx.Err(); err != nil {
		return ciFixtureView{}, err
	}
	id := key
	if !validPipelineDockerID(key) {
		id = ""
		for candidate := range d.pending {
			if d.pending[candidate].Name == key {
				id = candidate
				break
			}
		}
		if id == "" {
			return ciFixtureView{}, errors.New("unknown CI fixture alias")
		}
		ids, err := d.client.list(ctx, "name=^/"+key+"$")
		if err != nil || ctx.Err() != nil || len(ids) != 1 || ids[0] != id {
			return ciFixtureView{}, errors.Join(ctx.Err(), err, errors.New("CI fixture alias ownership mismatch"))
		}
	}
	view, _, err := d.inspectID(ctx, id)
	return view, err
}

func ciDockerProbe(ctx context.Context, address string) error {
	dialer := net.Dialer{Timeout: time.Second}
	conn, err := dialer.DialContext(ctx, "tcp4", address)
	if err != nil {
		return err
	}
	return conn.Close()
}

func (d *ciDockerFixtures) Ready(ctx context.Context, s ciFixtureSpec, id string) error {
	if known, ok := d.pending[id]; !ok || s != known {
		return errors.New("CI readiness requires an owned fixture")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for ctx.Err() == nil {
		view, health, err := d.inspectID(ctx, id)
		if err != nil || !view.Running {
			return errors.Join(err, errors.New("CI fixture not running"))
		}
		switch health {
		case "healthy":
			// The daemon's in-container probe alone cannot prove that the
			// published loopback port is reachable by the test command.
			if d.probe(ctx, "127.0.0.1:"+s.Port) == nil {
				return ctx.Err()
			}
		case "starting":
		default:
			return errors.New("CI fixture health check failed")
		}
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
	return ctx.Err()
}
