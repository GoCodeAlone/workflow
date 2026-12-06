package sdk

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	"github.com/GoCodeAlone/workflow/plugin/external/recordsession"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type recordLifecycleFixture struct {
	producers *RecordProducers
	release   chan struct{}
	started   chan struct{}
	launched  chan struct{}
	done      chan struct{}
	sink      io.Writer
}

func (*recordLifecycleFixture) Manifest() PluginManifest {
	return PluginManifest{Name: "inert-record-fixture"}
}
func (*recordLifecycleFixture) StepTypes() []string { return []string{"step.inert.record"} }
func (p *recordLifecycleFixture) BindRecordProducers(_ context.Context, producers *RecordProducers) error {
	p.producers = producers
	return nil
}
func (p *recordLifecycleFixture) CreateStep(string, string, map[string]any) (StepInstance, error) {
	return recordLifecycleStep{provider: p}, nil
}

type recordLifecycleStep struct{ provider *recordLifecycleFixture }

func (s recordLifecycleStep) Execute(context.Context, map[string]any, map[string]map[string]any, map[string]any, map[string]any, map[string]any) (*StepResult, error) {
	p := s.provider
	if err := p.producers.Go("late", func() error {
		defer close(p.done)
		close(p.started)
		<-p.release
		_, err := io.WriteString(p.sink, "benign late scoped output")
		return err
	}); err != nil {
		return nil, err
	}
	close(p.launched)
	return &StepResult{Output: map[string]any{"inert": true}}, nil
}

type recordLifecycleBadSink struct{}

var errRecordLifecycleSink = errors.New("inert sink refusal")

func (recordLifecycleBadSink) Write([]byte) (int, error) { return 0, errRecordLifecycleSink }

func TestRecordLifecycleSDKAndHost(t *testing.T) {
	for _, mode := range []string{"normal", "producer-error", "delivery-error", "deadline"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var output bytes.Buffer
			provider := &recordLifecycleFixture{
				release: make(chan struct{}), started: make(chan struct{}),
				launched: make(chan struct{}), done: make(chan struct{}), sink: &output,
			}
			if mode == "producer-error" {
				provider.sink = recordLifecycleBadSink{}
			}
			server := newGRPCServer(provider)
			WithRecordProducerLifecycle()(server)
			transport := server.transportServer(nil)
			if err := (&servePlugin{server: server}).GRPCServer(nil, transport); err != nil {
				t.Fatal(err)
			}
			listener := bufconn.Listen(64 * 1024)
			served := make(chan struct{})
			go func() { defer close(served); _ = transport.Serve(listener) }()
			t.Cleanup(func() { transport.Stop(); _ = listener.Close(); <-served })
			connection, err := grpc.NewClient("passthrough:///owned-inert-fixture",
				grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
				grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = connection.Close() })
			var release sync.Once
			unblock := func() { release.Do(func() { close(provider.release) }) }
			t.Cleanup(func() {
				unblock()
				select {
				case <-provider.launched:
					select {
					case <-provider.done:
					case <-time.After(5 * time.Second):
						t.Error("owned fixture producer did not join")
					}
				default:
				}
			})
			client := pb.NewPluginServiceClient(connection)
			if _, err := client.CreateStep(ctx, &pb.CreateStepRequest{Type: "step.inert.record", Name: "before-begin"}); err == nil {
				t.Fatal("business call admitted before explicit Begin")
			}
			host, err := recordsession.Open(ctx, connection, strings.Repeat("a", 32), func(context.Context) error {
				if mode == "delivery-error" {
					return errRecordLifecycleSink
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			handle, err := client.CreateStep(ctx, &pb.CreateStepRequest{Type: "step.inert.record", Name: "inert"})
			if err != nil || handle.GetError() != "" {
				t.Fatalf("create: %v / %v", handle, err)
			}
			result, err := client.ExecuteStep(ctx, &pb.ExecuteStepRequest{HandleId: handle.HandleId})
			if err != nil || result.GetError() != "" {
				t.Fatalf("execute: %v / %v", result, err)
			}
			select {
			case <-provider.started:
			case <-ctx.Done():
				t.Fatal("producer did not start")
			}
			// The ExecuteStep RPC has returned while its admitted producer is
			// live. Retiring the real SDK handle must not release that owner.
			destroyed, err := client.DestroyStep(ctx, &pb.HandleRequest{HandleId: handle.HandleId})
			if err != nil || destroyed.GetError() != "" {
				t.Fatalf("destroy: %v / %v", destroyed, err)
			}
			if err := provider.producers.Retire("late"); err != nil {
				t.Fatal(err)
			}
			server.recording.mu.Lock()
			session := server.recording.session
			server.recording.mu.Unlock()
			if mode == "deadline" {
				expired, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				defer stop()
				seal, err := server.recording.Finish(expired, wrapperspb.String(recordsession.Request(strings.Repeat("a", 32))))
				if err == nil || seal != nil {
					t.Fatal("live producer received a seal at timeout")
				}
				unblock()
				<-provider.done
				if err := host.Finish(ctx); err == nil {
					t.Fatal("late completion repaired SDK deadline")
				}
				return
			}
			session.mu.Lock()
			changed := session.changed
			session.mu.Unlock()
			finished := make(chan error, 1)
			go func() { finished <- host.Finish(ctx) }()
			select {
			case <-changed:
			case <-ctx.Done():
				t.Fatal("SDK seal did not close admission")
			}
			session.mu.Lock()
			sealed, pending := session.sealed, session.pending
			session.mu.Unlock()
			if !sealed || pending != 1 {
				t.Fatalf("ownership lost: sealed=%t pending=%d", sealed, pending)
			}
			select {
			case err := <-finished:
				t.Fatalf("finish returned with live producer: %v", err)
			default:
			}
			unblock()
			select {
			case err := <-finished:
				if mode == "normal" {
					if err != nil || output.String() != "benign late scoped output" {
						t.Fatalf("normal completion: %q / %v", output.String(), err)
					}
				} else if err == nil {
					t.Fatal("producer/delivery failure was accepted")
				}
				if repeated := host.Finish(ctx); (repeated == nil) != (err == nil) {
					t.Fatal("terminal result changed")
				}
			case <-ctx.Done():
				t.Fatal("finish did not join the released producer")
			}
		})
	}
}

func TestRecordLifecycleIsExplicit(t *testing.T) {
	server := newGRPCServer(&recordLifecycleFixture{})
	if server.recording != nil {
		t.Fatal("default enabled recording")
	}
	transport := server.transportServer(nil)
	t.Cleanup(transport.Stop)
}
