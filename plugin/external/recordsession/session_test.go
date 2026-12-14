package recordsession

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

type inertConnection struct {
	mode     string
	finishes int
}

var errInertDelivery = errors.New("inert delivery failure")

func (c *inertConnection) Invoke(_ context.Context, method string, input, output any, _ ...grpc.CallOption) error {
	request := input.(*wrapperspb.StringValue).Value
	response := output.(*wrapperspb.StringValue)
	if strings.HasSuffix(method, "/Begin") {
		response.Value = request
		if c.mode == "capability" {
			response.Value = "unsupported:" + request
		}
		return nil
	}
	c.finishes++
	binding := strings.TrimPrefix(request, Capability+":")
	switch c.mode {
	case "absent":
		return nil
	case "mismatch":
		response.Value = Seal(strings.Repeat("b", 32))
	default:
		response.Value = Seal(binding)
	}
	return nil
}
func (*inertConnection) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, errors.New("no streaming fixture")
}

func TestHostRejectsUnprovedCompletion(t *testing.T) {
	for _, mode := range []string{"normal", "capability", "absent", "mismatch", "delivery", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			connection := &inertConnection{mode: mode}
			host, err := Open(ctx, connection, strings.Repeat("a", 32), func(context.Context) error {
				if mode == "delivery" {
					return errInertDelivery
				}
				return nil
			})
			if mode == "capability" {
				if !errors.Is(err, ErrCapability) || host != nil {
					t.Fatal("capability mismatch accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			cancelCtx, cancel := context.WithCancel(ctx)
			if mode == "cancel" {
				cancel()
			}
			err = host.Finish(cancelCtx)
			cancel()
			if (err == nil) != (mode == "normal") {
				t.Fatalf("unexpected result: %v", err)
			}
			repeated := host.Finish(context.Background())
			if (repeated == nil) != (err == nil) {
				t.Fatal("terminal result changed")
			}
			want := 1
			if mode == "cancel" {
				want = 0
			}
			if connection.finishes != want {
				t.Fatal("remote finish repeated or ran after cancellation")
			}
			if (mode == "absent" || mode == "mismatch") && !errors.Is(err, ErrSeal) {
				t.Fatal(err)
			}
			if mode == "delivery" && !errors.Is(err, errInertDelivery) {
				t.Fatal(err)
			}
		})
	}
}
