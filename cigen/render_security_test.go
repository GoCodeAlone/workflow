package cigen_test

import (
	"strings"
	"testing"

	"github.com/GoCodeAlone/workflow/cigen"
	"gopkg.in/yaml.v3"
)

func TestRenderersRejectUnsafePlanFields(t *testing.T) {
	renderers := map[string]func(*cigen.CIPlan) (map[string]string, error){
		"github": cigen.RenderGitHubActions, "gitlab": cigen.RenderGitLabCI,
		"jenkins": cigen.RenderJenkins, "circleci": cigen.RenderCircleCI,
	}
	tests := []struct {
		name   string
		mutate func(*cigen.CIPlan)
	}{
		{"config-shell-quote", func(p *cigen.CIPlan) { p.Phases[0].ConfigPath = "deploy.yaml'; synthetic-marker; '" }},
		{"config-newline", func(p *cigen.CIPlan) { p.Phases[1].ConfigPath = "deploy.yaml\n    injected: true" }},
		{"config-expression", func(p *cigen.CIPlan) { p.Phases[0].ConfigPath = "${{ synthetic.marker }}" }},
		{"config-groovy", func(p *cigen.CIPlan) { p.Phases[0].ConfigPath = "${synthetic.marker}" }},
		{"config-circle", func(p *cigen.CIPlan) { p.Phases[0].ConfigPath = "<< pipeline.parameters.marker >>" }},
		{"config-absolute", func(p *cigen.CIPlan) { p.Phases[0].ConfigPath = "/outside/deploy.yaml" }},
		{"config-traversal", func(p *cigen.CIPlan) { p.Phases[0].ConfigPath = "../deploy.yaml" }},
		{"phase", func(p *cigen.CIPlan) { p.Phases[0].Name = "prereq') { syntheticMarker() }" }},
		{"migration-env", func(p *cigen.CIPlan) { p.Migrations.Env = "prod; synthetic-marker" }},
		{"migration-flag", func(p *cigen.CIPlan) { p.Migrations.Env = "--synthetic-marker" }},
		{"smoke-quote", func(p *cigen.CIPlan) { p.Smoke.URL = "https://example.invalid/health'; synthetic-marker; '" }},
		{"smoke-expression", func(p *cigen.CIPlan) { p.Smoke.URL = "https://example.invalid/${{ synthetic.marker }}" }},
		{"smoke-groovy", func(p *cigen.CIPlan) { p.Smoke.URL = "https://example.invalid/${synthetic.marker}" }},
		{"smoke-scheme", func(p *cigen.CIPlan) { p.Smoke.URL = "file:///synthetic" }},
		{"branch", func(p *cigen.CIPlan) { p.DefaultBranch = "main' || true || '" }},
		{"version", func(p *cigen.CIPlan) { p.WfctlVersion = "latest; synthetic-marker" }},
		{"secret", func(p *cigen.CIPlan) { p.Secrets[0].Name = "BAD\nmarker: true" }},
		{"phase-secret", func(p *cigen.CIPlan) {
			p.Phases[0].Scoped = true
			p.Phases[0].Secrets = []cigen.SecretRef{{Name: "BAD'\nmarker"}}
		}},
		{"runner", func(p *cigen.CIPlan) { p.Runner = "ubuntu-latest\n    injected: true" }},
		{"project", func(p *cigen.CIPlan) { p.Project = "project\njobs: {}" }},
	}
	for name, render := range renderers {
		for _, tc := range tests {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				p := richCIPlan()
				tc.mutate(p)
				files, err := render(p)
				if err == nil || len(files) != 0 {
					t.Error("unsafe plan returned generated CI artifact")
				}
				if err != nil && strings.Contains(err.Error(), "synthetic-marker") {
					t.Error("error echoed untrusted input")
				}
			})
		}
	}
}

func TestRenderersPreserveSafeLiteralPlanFields(t *testing.T) {
	plan := richCIPlan()
	plan.Project = "Example Project"
	plan.DefaultBranch = "release/v1.2"
	plan.WfctlVersion = "v1.2.3-rc.1+meta"
	plan.Runner = "self-hosted"
	plan.Phases[0].ConfigPath = "./ci/prereq config.yaml"
	plan.Phases[1].ConfigPath = "ci/config/deploy.yaml"
	plan.Migrations.Env = "prod-us_1"
	plan.Secrets[0].Name = "mixed_Case"
	plan.Smoke.URL = "https://example.invalid:8443/api/check?x=a%20b&ready=true"
	for name, render := range map[string]func(*cigen.CIPlan) (map[string]string, error){
		"github": cigen.RenderGitHubActions, "gitlab": cigen.RenderGitLabCI,
		"jenkins": cigen.RenderJenkins, "circleci": cigen.RenderCircleCI,
	} {
		t.Run(name, func(t *testing.T) {
			files, err := render(plan)
			if err != nil {
				t.Fatal(err)
			}
			for _, content := range files {
				for _, want := range []string{"./ci/prereq config.yaml", "ci/config/deploy.yaml", "prod-us_1", plan.Smoke.URL, plan.DefaultBranch, plan.WfctlVersion} {
					if !strings.Contains(content, want) {
						t.Errorf("safe literal lost: %s", want)
					}
				}
				if name != "jenkins" {
					var node yaml.Node
					if err := yaml.Unmarshal([]byte(content), &node); err != nil {
						t.Fatal(err)
					}
				}
			}
		})
	}
}

func TestRenderersKeepAmbiguousYAMLNamesAsStrings(t *testing.T) {
	p := richCIPlan()
	p.Project = "null"
	p.DefaultBranch = "123"
	p.Runner = "[self-hosted, true]"
	files, err := cigen.RenderGitHubActions(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range files {
		var doc struct {
			Name string `yaml:"name"`
			On   struct {
				Push struct {
					Branches []any `yaml:"branches"`
				} `yaml:"push"`
			} `yaml:"on"`
			Jobs map[string]struct {
				Runner []any `yaml:"runs-on"`
			} `yaml:"jobs"`
		}
		if err := yaml.Unmarshal([]byte(content), &doc); err != nil {
			t.Fatal(err)
		}
		if doc.Name != "null" || len(doc.On.Push.Branches) != 1 || doc.On.Push.Branches[0] != "123" {
			t.Fatal("ambiguous names were not literal YAML strings")
		}
		for _, job := range doc.Jobs {
			if len(job.Runner) != 2 || job.Runner[1] != "true" {
				t.Fatal("runner labels were not literal YAML strings")
			}
		}
	}
}

func TestRenderersSecretLiteralKeysAndDuplicates(t *testing.T) {
	p := richCIPlan()
	p.Secrets = []cigen.SecretRef{{Name: "true"}, {Name: "null"}, {Name: "true"}}
	for name, render := range map[string]func(*cigen.CIPlan) (map[string]string, error){"gha": cigen.RenderGitHubActions, "gitlab": cigen.RenderGitLabCI} {
		t.Run(name, func(t *testing.T) {
			files, err := render(p)
			if err != nil {
				t.Fatal(err)
			}
			for _, content := range files {
				var node yaml.Node
				if err := yaml.Unmarshal([]byte(content), &node); err != nil {
					t.Fatal(err)
				}
				var scan func(*yaml.Node)
				scan = func(n *yaml.Node) {
					if n.Kind == yaml.MappingNode {
						seen := map[string]bool{}
						for i := 0; i+1 < len(n.Content); i += 2 {
							k := n.Content[i]
							if k.Value == "true" || k.Value == "null" {
								if k.Tag != "!!str" || seen[k.Value] {
									t.Errorf("secret key %s not unique literal string", k.Value)
								}
								seen[k.Value] = true
							}
						}
					}
					for _, child := range n.Content {
						scan(child)
					}
				}
				scan(&node)
			}
		})
	}
	if files, err := cigen.RenderJenkins(p); err == nil || len(files) != 0 {
		t.Error("Groovy keyword used as environment identifier")
	}
	p.Secrets = []cigen.SecretRef{{Name: "APP_DB_URL"}, {Name: "APP_DB_URL"}, {Name: "class"}}
	if files, err := cigen.RenderJenkins(p); err == nil || len(files) != 0 {
		t.Error("Groovy reserved class name accepted")
	}
	p.Secrets = p.Secrets[:2]
	if files, err := cigen.RenderJenkins(p); err != nil || len(files) != 1 {
		t.Fatal("valid duplicate reference should deduplicate safely")
	}
}
