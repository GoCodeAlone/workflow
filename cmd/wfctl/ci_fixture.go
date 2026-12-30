package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

type ciRunner struct {
	open func(context.Context) (ciFixtureClient, error)
	out  io.Writer
}

func newCIRunner() ciRunner { return ciRunner{open: openCIFixtures, out: os.Stdout} }

type ciFixtureSpec struct {
	Service, Image, Port, Mount, Size, Name, Owner, Phase string
}

type ciFixtureView struct {
	ID, Name, Owner, Phase, Service, Image, Port, Mount, Size string
	Running                                                   bool
}

// An open client represents one pinned daemon. Only Inspect accepts an
// alias, as an additional observation. Actions always use the issued ID.
type ciFixtureClient interface {
	Create(context.Context, ciFixtureSpec) (string, error)
	Start(context.Context, string) error
	Inspect(context.Context, string) (ciFixtureView, error)
	Ready(context.Context, ciFixtureSpec, string) error
	Remove(context.Context, string) error
	Absent(context.Context, string) (bool, error)
	Close() error
}

type ciFixtureReceipt struct {
	spec   ciFixtureSpec
	id     string
	absent bool
}

func (f ciFixtureReceipt) verify(ctx context.Context, client ciFixtureClient) error {
	s := f.spec
	want := ciFixtureView{ID: f.id, Name: s.Name, Owner: s.Owner, Phase: s.Phase, Service: s.Service, Image: s.Image, Port: s.Port, Mount: s.Mount, Size: s.Size, Running: true}
	for _, ref := range []string{s.Name, f.id} {
		if err := ctx.Err(); err != nil {
			return err
		}
		got, err := client.Inspect(ctx, ref)
		if err != nil {
			return fmt.Errorf("verify %s fixture ownership: %w", s.Service, err)
		}
		if got != want {
			return fmt.Errorf("%s fixture ownership mismatch", s.Service)
		}
	}
	return ctx.Err()
}

type ciFixtureGroup struct {
	client   ciFixtureClient
	owner    string
	receipts []ciFixtureReceipt
}

func (g *ciFixtureGroup) start(ctx context.Context, phase, service string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	spec, ok := ciFixtureTemplate(service)
	if !ok {
		return errors.New("unknown dependency")
	}
	spec.Name, spec.Owner, spec.Phase = "wfctl-ci-"+service+"-"+g.owner, g.owner, phase
	id, err := g.client.Create(ctx, spec)
	// A valid ID returned alongside an error is important recovery evidence,
	// but does not authorize a start or a later removal.
	if len(id) != 64 || strings.Trim(id, "0123456789abcdef") != "" {
		id = ""
		err = errors.Join(err, errors.New("missing or invalid container ID"))
	}
	for i := range g.receipts {
		if id == g.receipts[i].id {
			err = errors.Join(err, errors.New("duplicate container ID"))
		}
	}
	receipt := ciFixtureReceipt{spec: spec, id: id}
	g.receipts = append(g.receipts, receipt)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := g.client.Start(ctx, id); err != nil {
		return err
	}
	if err := receipt.verify(ctx, g.client); err != nil {
		return err
	}
	return g.client.Ready(ctx, spec, id)
}

func (g *ciFixtureGroup) verifyAll(ctx context.Context) error {
	for i := range g.receipts {
		f := &g.receipts[i]
		if err := f.verify(ctx, g.client); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (g *ciFixtureGroup) cleanup(ctx context.Context) error {
	// Detect a substitution of any dependency before the first removal.
	if err := g.verifyAll(ctx); err != nil {
		return err
	}
	for i := range g.receipts {
		f := &g.receipts[i]
		if len(g.receipts) > 1 {
			if err := f.verify(ctx, g.client); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		err := g.client.Remove(ctx, f.id)
		// A lost reply can hide a successful removal. Reconcile independently
		// without retrying or touching the next fixture on an ambiguous result.
		if ctx.Err() == nil {
			absent, readErr := g.client.Absent(ctx, f.id)
			switch {
			case readErr != nil:
				err = errors.Join(err, fmt.Errorf("absence unconfirmed: %w", readErr))
			case !absent:
				err = errors.Join(err, errors.New("fixture still present"))
			default:
				f.absent = true
			}
		}
		if err = errors.Join(err, ctx.Err()); err != nil {
			return fmt.Errorf("cleanup %s fixture: %w", f.spec.Service, err)
		}
	}
	return nil
}

func (g *ciFixtureGroup) finish(ctx context.Context, cause error) error {
	if g.client == nil {
		return cause
	}
	if err := g.client.Close(); err != nil {
		cause = errors.Join(cause, fmt.Errorf("close fixture client: %w", err))
	}
	if ctx.Err() != nil && !errors.Is(cause, ctx.Err()) {
		cause = errors.Join(cause, ctx.Err())
	}
	if cause == nil {
		return nil
	}
	var evidence strings.Builder
	for i := range g.receipts {
		f := &g.receipts[i]
		state, id := "unresolved", f.id
		if f.absent {
			state = "absent"
		}
		if id == "" {
			id = "unknown"
		}
		fmt.Fprintf(&evidence, " %s=%s (%s)", f.spec.Service, id, state)
	}
	return fmt.Errorf("%w\nCI fixture owner %s:%s", cause, g.owner, evidence.String())
}

func (r ciRunner) runSubphase(ctx context.Context, phase string, needs []string, command string) error {
	var group ciFixtureGroup
	if len(needs) > 0 {
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return fmt.Errorf("create fixture owner: %w", err)
		}
		group.owner = hex.EncodeToString(nonce[:])
		client, err := r.open(ctx)
		if err != nil {
			return fmt.Errorf("open %s test fixtures: %w", phase, err)
		}
		group.client = client
	}
	for _, service := range needs {
		fmt.Fprintf(r.out, "  starting ephemeral %s...\n", service)
		if err := group.start(ctx, phase, service); err != nil {
			return group.finish(ctx, fmt.Errorf("start dep %s for %s tests: %w", service, phase, err))
		}
	}
	if err := group.verifyAll(ctx); err != nil {
		return group.finish(ctx, err)
	}
	fmt.Fprintf(r.out, "Running %s tests...\n", phase)
	start := time.Now()
	cmd := exec.CommandContext(ctx, "sh", "-c", command) //nolint:gosec // configured test command
	if err := runCITestCommand(ctx, cmd); err != nil {
		return group.finish(ctx, fmt.Errorf("%s tests failed: %w", phase, err))
	}
	if err := group.finish(ctx, group.cleanup(ctx)); err != nil {
		return err
	}
	fmt.Fprintf(r.out, "  %s tests passed (%s)\n", phase, time.Since(start).Truncate(time.Millisecond))
	return nil
}

func runCITestCommand(ctx context.Context, cmd *exec.Cmd) error {
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.WaitDelay = 250 * time.Millisecond
	configureCITestCommand(cmd)
	err := cmd.Run()
	if ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
		return errors.Join(ctx.Err(), err)
	}
	return err
}
