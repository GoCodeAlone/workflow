package sdk

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/plugin/external/recordsession"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

var errRecordNormalReturnFixture = errors.New("inert producer failure")

// These callbacks exercise only the dormant coordinator/wrappers. Goexit runs
// in an owned child goroutine, never the test goroutine or a plugin process.
func TestRecordProducerRequiresNormalReturn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		work     func() error
		want     error
		abnormal bool
	}{
		{
			name: "normal",
			work: func() error { return nil },
		},
		{
			name: "error",
			work: func() error { return errRecordNormalReturnFixture },
			want: errRecordNormalReturnFixture,
		},
		{
			name: "panic",
			work: func() error { panic("inert producer panic") },
			want: errRecordProducerPanic,
		},
		{
			name: "goexit",
			work: func() error {
				runtime.Goexit()
				return nil
			},
			abnormal: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := newRecordSession()
			producers := &RecordProducers{session: session}
			if err := producers.Go("owned", tc.work); err != nil {
				t.Fatal(err)
			}
			assertRecordNormalReturnTerminal(t, session, tc.want, tc.abnormal)
		})
	}
}

func TestRecordForegroundRequiresNormalReturn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		handler  grpc.UnaryHandler
		want     error
		returns  bool
		panics   bool
		abnormal bool
	}{
		{
			name:    "normal",
			handler: func(context.Context, any) (any, error) { return nil, nil },
			returns: true,
		},
		{
			name: "error",
			handler: func(context.Context, any) (any, error) {
				return nil, errRecordNormalReturnFixture
			},
			want:    errRecordNormalReturnFixture,
			returns: true,
		},
		{
			name: "panic",
			handler: func(context.Context, any) (any, error) {
				panic("inert foreground panic")
			},
			want:   errRecordProducerPanic,
			panics: true,
		},
		{
			name: "goexit",
			handler: func(context.Context, any) (any, error) {
				runtime.Goexit()
				return nil, nil
			},
			abnormal: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := newRecordSession()
			lifecycle := &recordProducerLifecycle{session: session, ready: true}
			done := make(chan struct{})
			var returned bool
			var recovered any
			var callErr error
			go func() {
				defer close(done)
				defer func() { recovered = recover() }()
				_, callErr = lifecycle.intercept(context.Background(), nil,
					&grpc.UnaryServerInfo{FullMethod: "/workflow.plugin.v1.PluginService/ExecuteStep"},
					tc.handler)
				returned = true
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("owned foreground callback did not terminate")
			}
			if returned != tc.returns {
				t.Fatalf("normal return = %t, want %t", returned, tc.returns)
			}
			if tc.panics {
				if recovered != "inert foreground panic" {
					t.Fatalf("foreground panic was not preserved: %v", recovered)
				}
			} else if recovered != nil {
				t.Fatalf("unexpected panic: %v", recovered)
			}
			if tc.returns && !errors.Is(callErr, tc.want) {
				t.Fatalf("handler error = %v, want %v", callErr, tc.want)
			}
			assertRecordNormalReturnTerminal(t, session, tc.want, tc.abnormal)
		})
	}
}

func assertRecordNormalReturnTerminal(t *testing.T, session *recordSession, want error, abnormal bool) {
	t.Helper()
	matches := func(got error) bool {
		if abnormal {
			return got != nil && got.Error() == "record-session producer did not return normally"
		}
		return errors.Is(got, want)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session.seal()
	if got := session.join(ctx); !matches(got) {
		t.Fatalf("session terminal = %v, want %v", got, want)
	}
	session.mu.Lock()
	pending := session.pending
	session.mu.Unlock()
	if pending != 0 {
		t.Fatalf("owned producer was not accounted for: pending=%d", pending)
	}
	binding := strings.Repeat("a", 32)
	lifecycle := &recordProducerLifecycle{
		session: session, binding: binding, ready: true,
	}
	seal, err := lifecycle.Finish(ctx, wrapperspb.String(recordsession.Request(binding)))
	if want != nil || abnormal {
		if err == nil || seal != nil {
			t.Fatal("failed producer received a successful SDK seal")
		}
	} else if err != nil || seal.GetValue() != recordsession.Seal(binding) {
		t.Fatalf("normal producer seal = %v / %v", seal, err)
	}
	if got := session.join(ctx); !matches(got) {
		t.Fatalf("terminal result changed: %v", got)
	}
}
