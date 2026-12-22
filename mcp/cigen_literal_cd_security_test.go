package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestGeneratedMCPDeployRejectsUnsafeCDLiterals(t *testing.T) {
	for field, values := range map[string][]string{
		"registry":  {"registry.invalid\n  SYNTHETIC_INJECTED: marker", "https://registry.invalid", "registry.invalid/path", "${{ synthetic.marker }}", "example.invalid:99999"},
		"platforms": {"linux/amd64\n          labels: synthetic-marker", "linux/arm64,${{ synthetic.marker }}", "linux", "linux/amd64,,linux/arm64"},
	} {
		for _, value := range values {
			t.Run(field+"/"+value, func(t *testing.T) {
				srv := NewServer("")
				req := makeCallToolRequest(map[string]any{"yaml_content": testConfigSimpleYAML, field: value})
				result, err := srv.handleGenerateGithubActions(context.Background(), req)
				if err != nil {
					t.Fatal(err)
				}
				if !result.IsError {
					t.Fatal("unsafe CD literal returned successful artifact")
				}
			})
		}
	}
}

func TestGeneratedMCPDeployPreservesSafeRegistryAndPlatforms(t *testing.T) {
	srv := NewServer("")
	req := makeCallToolRequest(map[string]any{"yaml_content": testConfigSimpleYAML, "registry": "registry.example.invalid:5000", "platforms": "linux/amd64, linux/arm64/v8"})
	result, err := srv.handleGenerateGithubActions(context.Background(), req)
	if err != nil || result.IsError {
		t.Fatal("valid literal CD inputs rejected")
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(extractText(t, result)), &data); err != nil {
		t.Fatal(err)
	}
	var cd struct {
		Env  map[string]string `yaml:"env"`
		Jobs map[string]struct {
			Steps []struct {
				With map[string]string `yaml:"with"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(data["cd_yaml"].(string)), &cd); err != nil {
		t.Fatal(err)
	}
	if cd.Env["REGISTRY"] != "registry.example.invalid:5000" {
		t.Fatal("literal registry lost")
	}
	found := false
	for _, job := range cd.Jobs {
		for _, step := range job.Steps {
			if step.With["platforms"] == "linux/amd64,linux/arm64/v8" {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("literal platform list lost")
	}
}
