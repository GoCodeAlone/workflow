package copilotai

import (
	"context"
	"errors"
	"testing"

	"github.com/GoCodeAlone/workflow/ai"
	"github.com/GoCodeAlone/workflow/config"
	copilot "github.com/github/copilot-sdk/go"
	"github.com/github/copilot-sdk/go/rpc"
)

const missingPermissionPolicyMessage = "copilot permission policy is unavailable; no session was created"

// A nil SDK receiver makes an accidental SDK call fail at its transport mutex,
// before runtime startup. The expected Workflow error must be returned before
// that call; these tests never construct a real SDK client or invoke a permission handler.
func requirePreSDKRefusal(t *testing.T) {
	t.Helper()
	if recovered := recover(); recovered != nil {
		t.Fatalf("unexpected panic before local permission refusal: %v", recovered)
	}
}

func TestRealClientWrapper_RefusesMissingPermissionPolicy(t *testing.T) {
	cases := []struct {
		name string
		cfg  *copilot.SessionConfig
	}{
		{name: "nil_config"},
		{name: "empty_config", cfg: &copilot.SessionConfig{}},
		{name: "model_metadata", cfg: &copilot.SessionConfig{Model: "test-model"}},
		{name: "available_tools", cfg: &copilot.SessionConfig{Tools: workflowTools()}},
		{name: "prompt_only_handler", cfg: &copilot.SessionConfig{
			OnPermissionRequestWithPrompt: func(copilot.PermissionRequest, copilot.PermissionHandlerInvocation) (rpc.PermissionDecision, error) {
				panic("prompt-only permission handler must never run")
			},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer requirePreSDKRefusal(t)
			wrapper := &realClientWrapper{}
			session, err := wrapper.CreateSession(context.Background(), tc.cfg)
			if session != nil {
				t.Fatal("missing permission policy returned a session")
			}
			if err == nil || err.Error() != missingPermissionPolicyMessage {
				t.Fatalf("expected local permission refusal, got %v", err)
			}
		})
	}
}

// All generation entry points must preserve the real wrapper's refusal and
// return no generated output. Existing success-path mocks remain separate.
func TestClient_GenerationRefusesMissingPermissionPolicy(t *testing.T) {
	cases := []struct {
		name string
		call func(*testing.T, *Client) error
	}{
		{name: "GenerateWorkflow", call: func(t *testing.T, client *Client) error {
			result, err := client.GenerateWorkflow(context.Background(), ai.GenerateRequest{})
			if result != nil {
				t.Error("permission refusal returned a workflow")
			}
			return err
		}},
		{name: "GenerateComponent", call: func(t *testing.T, client *Client) error {
			result, err := client.GenerateComponent(context.Background(), ai.ComponentSpec{})
			if result != "" {
				t.Error("permission refusal returned component source")
			}
			return err
		}},
		{name: "SuggestWorkflow", call: func(t *testing.T, client *Client) error {
			result, err := client.SuggestWorkflow(context.Background(), "synthetic workflow")
			if result != nil {
				t.Error("permission refusal returned suggestions")
			}
			return err
		}},
		{name: "IdentifyMissingComponents", call: func(t *testing.T, client *Client) error {
			result, err := client.IdentifyMissingComponents(context.Background(), &config.WorkflowConfig{})
			if result != nil {
				t.Error("permission refusal returned component specifications")
			}
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer requirePreSDKRefusal(t)
			wrapper := &realClientWrapper{}
			err := tc.call(t, &Client{wrapper: wrapper})
			_, refusal := wrapper.CreateSession(context.Background(), nil)
			if refusal == nil || refusal.Error() != missingPermissionPolicyMessage {
				t.Fatalf("expected local permission refusal, got %v", refusal)
			}
			if !errors.Is(err, refusal) {
				t.Fatalf("generator did not preserve permission refusal: %v", err)
			}
			if err.Error() != "failed to create Copilot session: "+missingPermissionPolicyMessage {
				t.Fatalf("unexpected permission diagnostic: %v", err)
			}
		})
	}
}
