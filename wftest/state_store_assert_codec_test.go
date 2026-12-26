package wftest_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/wftest"
)

var errStateAssertCodecFixture = errors.New("synthetic state codec failure")

type stateAssertFailingCodec struct{}

func (stateAssertFailingCodec) MarshalJSON() ([]byte, error) {
	return nil, errStateAssertCodecFixture
}

// An assertion is an oracle, not a best-effort comparison of invalid bytes.
func TestStateStoreAssertRejectsInvalidSerialization(t *testing.T) {
	cycle := map[string]any{}
	cycle["self"] = cycle
	cases := []struct {
		name     string
		actual   any
		expected any
		side     string
		sentinel bool
	}{
		{"both-invalid-distinct-types", func() {}, make(chan int), "expected", false},
		{"both-invalid-nonfinite", math.NaN(), math.Inf(1), "expected", false},
		{"actual-invalid-function", func() {}, 1, "actual", false},
		{"expected-invalid-channel", 1, make(chan int), "expected", false},
		{"actual-invalid-cycle", cycle, map[string]any{}, "actual", false},
		{"actual-custom-codec", stateAssertFailingCodec{}, 1, "actual", true},
		{"expected-custom-codec", 1, stateAssertFailingCodec{}, "expected", true},
		{"both-custom-codec", stateAssertFailingCodec{}, stateAssertFailingCodec{}, "expected", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := wftest.NewStateStore()
			s.Set("fixture", "value", tc.actual)
			// Reject codec failures distinctly from a normal valid mismatch.
			err := s.Assert("fixture", map[string]any{"value": tc.expected})
			if err == nil {
				t.Fatal("unserializable state assertion falsely succeeded")
			}
			want := "state[fixture][value]: cannot marshal " + tc.side + " value"
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("expected %q codec diagnostic; got %v", want, err)
			}
			if tc.sentinel && !errors.Is(err, errStateAssertCodecFixture) {
				t.Fatalf("custom codec cause not retained: %v", err)
			}
		})
	}
}

func TestStateStoreAssertValidSerializationControls(t *testing.T) {
	s := wftest.NewStateStore()
	s.Seed("fixture", map[string]any{"value": map[string]any{
		"count": 7, "optional": nil,
	}})
	if err := s.Assert("fixture", map[string]any{"value": map[string]any{
		"count": float64(7), "optional": nil,
	}}); err != nil {
		t.Fatalf("existing numeric normalization and null should match: %v", err)
	}
	if err := s.Assert("fixture", map[string]any{"value": map[string]any{
		"count": json.Number("8"), "optional": nil,
	}}); err == nil || !strings.Contains(err.Error(), "state[fixture][value]: want ") {
		t.Fatalf("valid mismatch must retain the existing diagnostic: %v", err)
	}
	if err := s.Assert("fixture", map[string]any{"missing": nil}); err == nil ||
		!strings.Contains(err.Error(), "state[fixture][missing]: key not found") {
		t.Fatalf("missing key must remain distinct from null: %v", err)
	}
}

// Exercise the actual public YAML runner. Its assertion reports through
// *testing.T, so use this same already-built test binary as a bounded child:
// an expected failing fixture must not mark its parent test as failed.
func TestStateStoreAssertRejectsInvalidYAML(t *testing.T) {
	const childFlag = "WFC_STATE_ASSERT_CODEC_CHILD"
	if os.Getenv(childFlag) == "1" {
		path := filepath.Join(t.TempDir(), "invalid_state_test.yaml")
		const fixture = `
yaml: |
  pipelines:
    check-state:
      steps:
        - name: marker
          type: step.fixture_marker
mocks:
  steps:
    step.fixture_marker:
      marker: executed
tests:
  invalid-state:
    state:
      seed:
        fixture:
          value: .nan
    trigger:
      type: pipeline
      name: check-state
    assertions:
      - step: marker
        executed: true
      - output:
          marker: executed
      - state:
          fixture:
            value: .inf
`
		if err := os.WriteFile(path, []byte(fixture), 0600); err != nil {
			t.Fatal(err)
		}
		wftest.RunYAMLTests(t, path)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestStateStoreAssertRejectsInvalidYAML$", "-test.v")
	cmd.Env = append(os.Environ(), childFlag+"=1")
	output, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("YAML fixture child did not finish: %v", ctx.Err())
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("invalid YAML state must fail the actual runner assertion; exit=%v\n%s", err, output)
	}
	const expected = "assertion [2]: state[fixture][value]: cannot marshal expected value"
	if !strings.Contains(string(output), expected) {
		t.Fatalf("child failed without exact state codec diagnostic %q:\n%s", expected, output)
	}
	for _, line := range strings.Split(string(output), "\n") {
		if strings.Contains(line, "assertion ") && !strings.Contains(line, expected) {
			t.Fatalf("unexpected runner assertion failure: %s", line)
		}
	}
	if strings.Contains(string(output), "panic:") {
		t.Fatalf("child panic is not a state-assertion refusal:\n%s", output)
	}
}
