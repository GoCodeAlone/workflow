//go:build unix

package statemachine

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/module"
)

func TestStrictTransitionProcessReopen(t *testing.T) {
	child, helper := os.LookupEnv("WF_STRICT_CHILD")
	for _, entry := range []string{"go", "go-step", "registered-yaml"} {
		for _, fail := range []bool{true, false} {
			if entry == "go" && !fail {
				continue
			}
			for _, scenario := range []string{"kill-in-callback", "kill-after-refused-finish", "kill-after-unknown-callback", "clean-commit"} {
				name := entry
				if entry != "go" {
					name += fmt.Sprintf("/fail_on_error=%t", fail)
				}
				name += "/" + scenario
				if helper {
					if name == child {
						strictChild(t, entry, fail, scenario)
						return
					}
					continue
				}
				t.Run(name, func(t *testing.T) {
					strictProcessReopen(t, name, entry, fail, scenario)
				})
			}
		}
	}
	if helper {
		t.Fatal("unexpected strict child mode")
	}
}

func strictCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Each direction has a fixed sequence of small, nonce-bound frames. Neither
// test output nor completion of a write to stdout is evidence of progress.
type strictWire struct {
	in, out *os.File
	nonce   string
}

func (w strictWire) send(phase string) error {
	_, err := io.WriteString(w.out, w.nonce+" "+phase+"\n")
	return err
}

func (w strictWire) expect(phase string) error {
	want := w.nonce + " " + phase + "\n"
	frame := make([]byte, len(want))
	if _, err := io.ReadFull(w.in, frame); err != nil {
		return fmt.Errorf("waiting for %s: %w", phase, err)
	}
	if string(frame) != want {
		return fmt.Errorf("unexpected frame at %s", phase)
	}
	return nil
}

type strictEffect struct {
	Nonce string
	Event module.TransitionEvent
}

const strictEffectLimit = 1024

func (e strictEffect) append() error {
	data, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(data)+1 > strictEffectLimit {
		return errors.New("oversized effect")
	}
	file, err := os.OpenFile("effect", os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(append(data, '\n'))
	return errors.Join(err, file.Sync(), file.Close())
}

func strictChild(t *testing.T, entry string, fail bool, scenario string) {
	wire := strictWire{os.NewFile(3, "control"), os.NewFile(4, "events"), os.Getenv("WF_STRICT_NONCE")}
	if wire.in == nil || wire.out == nil || len(wire.nonce) < 26 || len(wire.nonce) > 128 {
		t.Fatal("invalid child setup")
	}
	defer wire.in.Close()
	defer wire.out.Close()
	strictCheck(t, wire.expect("OPEN"))
	unknown := errors.New("fixture unknown outcome")
	var calls atomic.Int32
	handler := module.NewFunctionTransitionHandler(func(_ context.Context, event module.TransitionEvent) error {
		attempt := calls.Add(1)
		// Append before rejecting a duplicate, even while the first call is parked.
		if err := (strictEffect{wire.nonce, event}).append(); err != nil {
			return err
		}
		if attempt != 1 {
			return errors.New("second callback")
		}
		if err := wire.send("EFFECT"); err != nil {
			return err
		}
		if err := wire.expect("RELEASE"); err != nil {
			return err
		}
		if scenario == "kill-after-unknown-callback" {
			return unknown
		}
		return nil
	})
	owner := openStrictParityOwner(t, t.Context(), "strict.db", handler)
	strictCheck(t, owner.engine.LoadAllPersistedInstances())
	before, err := owner.engine.GetInstanceSnapshot(matrixID)
	strictCheck(t, err)
	if scenario == "kill-after-refused-finish" {
		_, err = owner.database.DB().ExecContext(t.Context(), `CREATE TRIGGER refuse_finish BEFORE UPDATE OF current_state ON workflow_instances
            WHEN OLD.current_state='new' AND NEW.current_state='processing'
            BEGIN SELECT RAISE(ABORT,'fixture refused finish'); END`)
		strictCheck(t, err)
	}
	invoke := owner.prepare(t, entry, "process", fail)
	strictCheck(t, wire.send("READY"))
	strictCheck(t, wire.expect("PROCESS"))
	step, err := invoke(t.Context())
	result := strictParityResult{step, err}
	if calls.Load() != 1 {
		t.Fatalf("child callback count %d", calls.Load())
	}
	switch scenario {
	case "clean-commit":
		result.require(t, entry, fail, "")
		owner.shutdown(t)
		if !t.Failed() {
			strictCheck(t, wire.send("CLOSED"))
		}
		return
	case "kill-after-refused-finish":
		result.require(t, entry, fail, "strict completion write refused")
	case "kill-after-unknown-callback":
		result.require(t, entry, fail, "strict transition callback outcome requires reconciliation: "+unknown.Error())
		if fail && !errors.Is(err, unknown) {
			t.Fatal("lost callback cause")
		}
	default:
		t.Fatal("callback was released unexpectedly")
	}
	owner.pending = true
	requireStrictLocal(t, owner, *before)
	strictCheck(t, wire.send("HELD"))
	// The parent never releases this barrier, even on error.
	var extra [1]byte
	_, err = wire.in.Read(extra[:])
	t.Fatalf("parked child resumed: %v", err)
}

// Pin the raw graph and source digest independently before the child runs.
// Every later check uses a fresh pool, including BEFORE reopening the engine,
// because registration can insert a missing graph.
type strictEvidence struct {
	dir, nonce, graph, source, token string
	eventTime                        time.Time
}

func (e *strictEvidence) observe(t *testing.T, ctx context.Context, want module.WorkflowInstance) {
	t.Helper()
	claims, revision := 0, 1
	if e.graph != "" {
		claims = 1
		e.checkEffect(t)
	}
	if want.CurrentState == "processing" {
		revision = 2
	}
	db, err := sql.Open("sqlite", filepath.Join(e.dir, "strict.db"))
	strictCheck(t, err)
	defer func() { strictCheck(t, db.Close()) }()
	// One statement sees all tables and the complete claim or its absence.
	var raw [9]any
	var graph, digest, token string
	err = db.QueryRowContext(ctx, `
	SELECT i.id,i.workflow_type,i.current_state,i.previous_state,i.data,i.start_time,i.last_updated,i.completed,i.error_msg,
	       g.digest,r.row_digest,coalesce(c.token,'')
	FROM workflow_instances i
	JOIN workflow_authority_revisions r ON r.instance_id=i.id
	JOIN workflow_authority_graphs g ON g.workflow_type=i.workflow_type AND g.digest=r.graph_digest
	JOIN workflow_authority a ON a.singleton=1 AND a.version=1 AND a.encryption_check=''
	LEFT JOIN workflow_authority_claims c ON c.instance_id=i.id
	WHERE (SELECT count(*) FROM workflow_instances)=1
	  AND (SELECT count(*) FROM workflow_authority_revisions)=1
	  AND (SELECT count(*) FROM workflow_authority_graphs)=1
	  AND (SELECT count(*) FROM workflow_authority)=1
	  AND (SELECT count(*) FROM workflow_recovery_holds)=0
	  AND (SELECT count(*) FROM workflow_authority_claims)=? AND r.revision=?
	  AND ((?=0 AND c.instance_id IS NULL) OR
	       (c.token<>'' AND c.graph_digest=g.digest AND c.source_revision=1 AND c.source_digest=?
	        AND c.edge='process' AND c.from_state='new' AND c.to_state='processing'
	        AND ((r.revision=1 AND c.status='pending' AND r.row_digest=c.source_digest AND c.next_revision=0 AND c.next_digest='')
	          OR (r.revision=2 AND c.status='committed' AND c.next_revision=2 AND c.next_digest=r.row_digest AND r.row_digest<>c.source_digest))))`,
		claims, revision, claims, e.source).Scan(&raw[0], &raw[1], &raw[2], &raw[3], &raw[4], &raw[5], &raw[6], &raw[7], &raw[8], &graph, &digest, &token)
	strictCheck(t, err)
	data, err := json.Marshal(want.Data)
	strictCheck(t, err)
	expected := [9]any{matrixID, "order", want.CurrentState, want.PreviousState, string(data),
		want.StartTime.Format(time.RFC3339Nano), want.LastUpdated.Format(time.RFC3339Nano), int64(0), ""}
	encoded, err := json.Marshal(raw)
	strictCheck(t, err)
	if !reflect.DeepEqual(raw, expected) || digest != fmt.Sprintf("%x", sha256.Sum256(encoded)) || graph == "" {
		t.Fatal("unexpected raw instance, graph or row digest")
	}
	if claims == 0 {
		e.graph, e.source = graph, digest
		return
	}
	if e.graph != graph || (e.token != "" && token != e.token) {
		t.Fatal("graph or claim replaced")
	}
	e.token = requireStrictReceipt(t, ctx, db, want, e.source, token)
}

func (e *strictEvidence) checkEffect(t *testing.T) {
	t.Helper()
	f, err := os.Open(filepath.Join(e.dir, "effect"))
	strictCheck(t, err)
	data, err := io.ReadAll(io.LimitReader(f, strictEffectLimit+1))
	strictCheck(t, errors.Join(err, f.Close()))
	var actual strictEffect
	strictCheck(t, json.Unmarshal(data, &actual))
	if e.eventTime.IsZero() {
		e.eventTime = actual.Event.Timestamp
	}
	want := strictEffect{e.nonce, module.TransitionEvent{
		WorkflowID: matrixID, TransitionID: "process", FromState: "new", ToState: "processing",
		Timestamp: e.eventTime, Data: map[string]any{"last_event": "process"},
	}}
	encoded, err := json.Marshal(want)
	strictCheck(t, err)
	if e.eventTime.IsZero() || len(data) > strictEffectLimit || !bytes.Equal(data, append(encoded, '\n')) {
		t.Fatal("expected exactly one unchanged callback record")
	}
}

// stdout and stderr share one exec writer. Drain both even on overflow, then
// inspect the bounded buffer only after Wait has joined the copying goroutine.
type strictDiagnostics struct {
	data      []byte
	truncated bool
}

func (d *strictDiagnostics) Write(p []byte) (int, error) {
	n := min(len(p), (16<<10)-len(d.data))
	d.data = append(d.data, p[:n]...)
	d.truncated = d.truncated || n < len(p)
	return len(p), nil
}

func (e *strictEvidence) interrupt(t *testing.T, ctx context.Context, name, scenario string, source module.WorkflowInstance) {
	t.Helper()
	self, err := os.Executable()
	strictCheck(t, err)
	control, send, err := os.Pipe()
	strictCheck(t, err)
	defer control.Close()
	defer send.Close()
	events, notify, err := os.Pipe()
	strictCheck(t, err)
	defer events.Close()
	defer notify.Close()
	deadline, _ := ctx.Deadline()
	strictCheck(t, events.SetReadDeadline(deadline))
	strictCheck(t, send.SetWriteDeadline(deadline))
	wire := strictWire{events, send, e.nonce}
	coverage := filepath.Join(e.dir, "coverage")
	strictCheck(t, os.Mkdir(coverage, 0o700))
	cmd := exec.CommandContext(ctx, self, "-test.run=^TestStrictTransitionProcessReopen$", "-test.count=1", "-test.timeout=30s")
	cmd.Dir = e.dir
	cmd.Env = []string{"WF_STRICT_CHILD=" + name, "WF_STRICT_NONCE=" + e.nonce, "GOCOVERDIR=" + coverage, "GORACE=halt_on_error=1"}
	cmd.ExtraFiles = []*os.File{control, notify}
	diag := new(strictDiagnostics)
	cmd.Stdout, cmd.Stderr = diag, diag
	cmd.WaitDelay = time.Second
	strictCheck(t, cmd.Start())
	wait := make(chan error, 1)
	reaped := false
	defer func() {
		if !reaped {
			_ = cmd.Process.Kill()
			select {
			case <-wait:
				t.Logf("child diagnostics: %s", diag.data)
			case <-time.After(3 * time.Second):
				t.Error("child cleanup timed out")
			}
		}
	}()
	go func() { wait <- cmd.Wait() }()
	strictCheck(t, errors.Join(control.Close(), notify.Close()))
	strictCheck(t, wire.send("OPEN"))
	strictCheck(t, wire.expect("READY"))
	strictCheck(t, wire.send("PROCESS"))
	strictCheck(t, wire.expect("EFFECT"))
	e.observe(t, ctx, source)
	if scenario != "kill-in-callback" {
		strictCheck(t, wire.send("RELEASE"))
		if scenario == "clean-commit" {
			strictCheck(t, wire.expect("CLOSED"))
		} else {
			strictCheck(t, wire.expect("HELD"))
			e.observe(t, ctx, source)
		}
	}
	killed := scenario != "clean-commit"
	if killed {
		strictCheck(t, ctx.Err())
		strictCheck(t, cmd.Process.Kill())
	}
	select {
	case err = <-wait:
		reaped = true
	case <-ctx.Done():
		t.Fatal("deadline waiting for child")
	}
	strictCheck(t, ctx.Err())
	if diag.truncated || bytes.Contains(diag.data, []byte("DATA RACE")) {
		t.Fatalf("invalid child diagnostics: %s", diag.data)
	}
	if killed {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ProcessState == nil {
			t.Fatalf("missing child exit status: %v", err)
		}
		status, ok := exit.Sys().(syscall.WaitStatus)
		if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
			t.Fatalf("expected deliberate SIGKILL, got %v: %s", err, diag.data)
		}
	} else if err != nil {
		t.Fatalf("unexpected clean control failure: %v: %s", err, diag.data)
	}
	var extra [1]byte
	if n, err := events.Read(extra[:]); n != 0 || err != io.EOF {
		t.Fatalf("expected end of event stream: %d, %v", n, err)
	}
}

func strictProcessReopen(t *testing.T, name, entry string, fail bool, scenario string) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	proof := strictEvidence{dir: t.TempDir(), nonce: rand.Text()}
	path := filepath.Join(proof.dir, "strict.db")
	var callbacks atomic.Int32
	refuse := module.NewFunctionTransitionHandler(func(context.Context, module.TransitionEvent) error {
		callbacks.Add(1)
		return errors.New("unexpected parent callback")
	})
	seed := openStrictParityOwner(t, ctx, path, refuse)
	initial, err := seed.engine.CreateWorkflow("order", matrixID, map[string]any{"owner": "fixture"})
	strictCheck(t, err)
	source := module.WorkflowInstance{ID: matrixID, WorkflowType: "order", CurrentState: "new", Data: map[string]any{"owner": "fixture"}, StartTime: initial.StartTime, LastUpdated: initial.StartTime}
	requireStrictLocal(t, seed, source)
	proof.observe(t, ctx, source)
	seed.shutdown(t)
	if t.Failed() {
		t.FailNow()
	}
	proof.interrupt(t, ctx, name, scenario, source)
	want := source
	pending := scenario != "clean-commit"
	if !pending {
		want.PreviousState, want.CurrentState, want.LastUpdated = "new", "processing", proof.eventTime
		want.Data = map[string]any{"owner": "fixture", "last_event": "process"}
	}
	proof.observe(t, ctx, want)
	fresh := openStrictParityOwner(t, ctx, path, refuse)
	strictCheck(t, fresh.engine.LoadAllPersistedInstances())
	fresh.pending = pending
	check := func() {
		t.Helper()
		requireStrictLocal(t, fresh, want)
		proof.observe(t, ctx, want)
		if callbacks.Load() != 0 {
			t.Fatal("parent replayed callback")
		}
	}
	check()
	if pending {
		for _, edge := range []string{"process", "cancel"} {
			step, err := fresh.prepare(t, entry, edge, fail)(ctx)
			strictParityResult{step, err}.require(t, entry, fail, "strict transition unavailable")
			check()
		}
	}
	fresh.shutdown(t)
	proof.observe(t, ctx, want)
	if callbacks.Load() != 0 {
		t.Fatal("unexpected callback on shutdown")
	}
	strictCheck(t, ctx.Err())
}
