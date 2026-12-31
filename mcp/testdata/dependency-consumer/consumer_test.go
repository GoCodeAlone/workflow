package consumer

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/mcp"
	_ "github.com/firebase/genkit/go/genkit" // Compile the real downstream dependency.
	"go.yaml.in/yaml/v4"
)

func TestStandaloneMCPPreview(t *testing.T) {
	const cfg = "modules:\n  - name: server\n    type: http.server\n    config:\n      address: ':8080'\n"

	provider := mcp.NewInProcessServer()
	for _, name := range []string{"ci_plan", "generate_github_actions"} {
		if !slices.Contains(provider.ListTools(), name) {
			t.Fatalf("missing registered tool %q", name)
		}
	}
	args := map[string]any{"yaml_content": cfg}
	result, err := provider.CallTool(t.Context(), "ci_plan", args)
	if err != nil {
		t.Fatal(err)
	}
	planText, ok := result.(string)
	if !ok {
		t.Fatalf("unexpected CI plan response type %T", result)
	}
	var plan struct {
		Phases []struct {
			ConfigPath string `json:"config_path"`
		} `json:"phases"`
	}
	if err := json.Unmarshal([]byte(planText), &plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Phases) != 1 || plan.Phases[0].ConfigPath != "deploy.yaml" {
		t.Fatalf("unexpected logical config paths: %+v", plan.Phases)
	}

	result, err = provider.CallTool(t.Context(), "generate_github_actions", args)
	if err != nil {
		t.Fatal(err)
	}
	rendered, ok := result.(string)
	if !ok {
		t.Fatalf("unexpected rendered CI response type %T", result)
	}
	var files struct {
		Files map[string]string `json:"files"`
	}
	if err := json.Unmarshal([]byte(rendered), &files); err != nil {
		t.Fatal(err)
	}
	if len(files.Files) != 1 {
		t.Fatalf("expected one rendered GitHub Actions preview, got %d", len(files.Files))
	}
	for path, content := range files.Files {
		if !strings.HasPrefix(path, ".github/workflows/") || !strings.Contains(content, "deploy.yaml") {
			t.Fatalf("unexpected preview path or config reference: %s", path)
		}
		var doc struct {
			Jobs map[string]any `yaml:"jobs"`
		}
		if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Jobs) == 0 {
			t.Fatal("rendered preview contains no CI jobs")
		}
	}
	if _, err := provider.CallTool(t.Context(), "ci_plan", map[string]any{}); err == nil {
		t.Fatal("missing required config was accepted")
	}
}
