package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/interfaces"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

type reportLogServer struct {
	pb.UnimplementedIaCProviderLogCaptureServer
	chunks []*pb.LogChunk
	code   codes.Code
}

func (s *reportLogServer) CaptureLogs(_ *pb.CaptureLogsRequest, stream pb.IaCProviderLogCapture_CaptureLogsServer) error {
	for _, chunk := range s.chunks {
		if err := stream.Send(chunk); err != nil {
			return err
		}
	}
	if s.code != codes.OK {
		return status.Error(s.code, "synthetic secret status message")
	}
	return nil
}

func TestLogsCaptureDiagnosticReport(t *testing.T) {
	tmp := t.TempDir()
	cfg := filepath.Join(tmp, "fixture.yaml")
	if err := os.WriteFile(cfg, []byte(`
version: "1"
modules:
  - name: provider
    type: iac.provider
    config:
      provider: fixture
      token: synthetic-secret-token
  - name: web
    type: infra.container_service
    config:
      provider: provider
      provider_id: synthetic-private-id
`), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"capture", "--config", cfg, "--resource", "web"}
	orig := resolveIaCProvider
	t.Cleanup(func() { resolveIaCProvider = orig })
	for _, tc := range []struct {
		name       string
		chunks     []*pb.LogChunk
		code       codes.Code
		registered bool
		wantStage  string
		wantResult string
		wantCode   string
		wantChunks uint64
		wantBytes  uint64
		wantEOF    bool
	}{
		{"complete", []*pb.LogChunk{{Data: []byte("private line"), Source: "private-source"}, {Eof: true}}, codes.OK, true, "complete", "returned", "none", 2, 12, true},
		{"stream-end", []*pb.LogChunk{{Data: []byte("private line")}}, codes.OK, true, "complete", "returned", "none", 1, 12, false},
		{"partial", []*pb.LogChunk{{Data: []byte("private line")}}, codes.Unavailable, true, "capture_receive", "failed", "Unavailable", 1, 12, false},
		{"refusal", nil, codes.PermissionDenied, true, "capture_receive", "failed", "PermissionDenied", 0, 0, false},
		{"missing-option", nil, codes.OK, false, "capture_capability", "failed", "none", 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logServer pb.IaCProviderLogCaptureServer
			if tc.registered {
				logServer = &reportLogServer{chunks: tc.chunks, code: tc.code}
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			server := grpc.NewServer()
			t.Cleanup(server.Stop)
			pb.RegisterIaCProviderRequiredServer(server, &fixtureRequiredServer{})
			registered := map[string]bool{iacServiceRequired: true}
			if logServer != nil {
				pb.RegisterIaCProviderLogCaptureServer(server, logServer)
				registered[iacServiceLogCapture] = true
			}
			go func() { _ = server.Serve(listener) }()
			conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			adapter := newTypedIaCAdapter(conn, registered)
			resolves := 0
			resolveIaCProvider = func(context.Context, string, map[string]any) (interfaces.IaCProvider, io.Closer, error) {
				resolves++
				return adapter, nil, nil
			}
			var legacy, observed bytes.Buffer
			legacyErr := runLogsWithOutput(args, &legacy)
			path := filepath.Join(tmp, tc.name+".json")
			err = runLogsWithOutput(append(append([]string{}, args...), "--report", path), &observed)
			if (err != nil) != (tc.wantResult == "failed") || (legacyErr != nil) != (err != nil) || legacy.String() != observed.String() {
				t.Fatalf("report changed capture result or stdout")
			}
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			var got struct {
				Schema     string `json:"schema"`
				Stage      string `json:"stage"`
				Result     string `json:"result"`
				GRPCCode   string `json:"grpc_code"`
				ChunksSeen uint64 `json:"chunks_seen"`
				BytesSeen  uint64 `json:"bytes_seen"`
				EOFSeen    bool   `json:"eof_seen"`
				Saturated  bool   `json:"saturated"`
			}
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&got); err != nil || decoder.Decode(new(any)) != io.EOF {
				t.Fatalf("invalid closed report")
			}
			if got.Schema != "workflow.logs.capture-report.v1" || got.Stage != tc.wantStage || got.Result != tc.wantResult || got.GRPCCode != tc.wantCode || got.ChunksSeen != tc.wantChunks || got.BytesSeen != tc.wantBytes || got.EOFSeen != tc.wantEOF || got.Saturated {
				t.Fatalf("unexpected diagnostic report: %+v", got)
			}
			for _, forbidden := range []string{"synthetic-secret", "synthetic-private", "private line", "private-source", tmp, "secret status message"} {
				if bytes.Contains(raw, []byte(forbidden)) {
					t.Fatal("report exposed unapproved data")
				}
			}
			err = runLogsWithOutput(append(append([]string{}, args...), "--report", path), io.Discard)
			if err == nil || resolves != 2 {
				t.Fatal("existing report accepted or provider invoked again")
			}
			again, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(raw, again) {
				t.Fatal("existing report changed")
			}
		})
	}
	t.Run("actual-discovery", func(t *testing.T) {
		resolveIaCProvider = discoverAndLoadIaCProvider
		path := filepath.Join(tmp, "discovery.json")
		err := runLogsWithOutput(append(append([]string{}, args...), "--plugin-dir", tmp, "--report", path), io.Discard)
		raw, readErr := os.ReadFile(path)
		if err == nil || readErr != nil || !bytes.Contains(raw, []byte(`"stage":"provider_discovery"`)) || !bytes.Contains(raw, []byte(`"result":"failed"`)) || bytes.Contains(raw, []byte(tmp)) {
			t.Fatal("missing provider discovery report")
		}
	})
	t.Run("config-load", func(t *testing.T) {
		path := filepath.Join(tmp, "config.json")
		bad := filepath.Join(tmp, "bad.yaml")
		if err := os.WriteFile(bad, []byte("broken: ["), 0o600); err != nil {
			t.Fatal(err)
		}
		resolveIaCProvider = func(context.Context, string, map[string]any) (interfaces.IaCProvider, io.Closer, error) {
			t.Fatal("unexpected provider resolution")
			return nil, nil, fmt.Errorf("unexpected")
		}
		err := runLogsWithOutput([]string{"capture", "--config", bad, "--resource", "web", "--report", path}, io.Discard)
		raw, readErr := os.ReadFile(path)
		if err == nil || readErr != nil || !strings.Contains(string(raw), `"stage":"config_load"`) || bytes.Contains(raw, []byte(tmp)) {
			t.Fatal("missing config load report")
		}
	})
}
