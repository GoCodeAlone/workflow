package plugincustody

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func planWrite(t *testing.T, root, name string, data []byte) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func planJSON(t *testing.T, root string, p ReleasePlan) {
	t.Helper()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	planWrite(t, root, "plan.json", b)
}

func planFixture(t *testing.T) (string, ReleasePlan) {
	t.Helper()
	root := t.TempDir()
	source := []byte("source")
	metadata := []byte(`[{"path":"not-authority"}]`)
	planWrite(t, root, "source/plugin.json", source)
	planWrite(t, root, "dist/metadata.json", metadata)
	p := ReleasePlan{
		Schema:   "workflow.release-archive-plan.v1",
		Metadata: []ReleasePlanMetadata{{"dist/metadata.json", int64(len(metadata)), digest(metadata)}},
	}
	for i, target := range []string{"linux-amd64", "windows-amd64"} {
		binary := []byte{byte(i + 1), 2, 3}
		binaryName := "tool"
		archiveName := "dist/tool-linux-amd64.tar.gz"
		if i == 1 {
			binaryName = "tool.exe"
			archiveName = "dist/tool_1.2.3_windows_amd64.tar.gz"
		}
		binaryPath := "dist/" + target + "/" + binaryName
		planWrite(t, root, binaryPath, binary)
		b := releaseFixtureGzip(t, releaseFixtureTar(t, []releaseFixtureMember{
			{"plugin.json", source, 0644, tar.TypeReg},
			{binaryName, binary, 0755, tar.TypeReg},
		}))
		planWrite(t, root, archiveName, b)
		p.Archives = append(p.Archives, ReleasePlanArchive{
			Target: target, Path: archiveName, Bytes: int64(len(b)), SHA256: digest(b),
			Members: []ReleasePlanMember{
				{"plugin.json", "source/plugin.json", "source", 0644},
				{binaryName, binaryPath, "binary", 0755},
			},
		})
	}
	planJSON(t, root, p)
	return root, p
}

func TestVerifyReleasePlanWholeLocalFamily(t *testing.T) {
	root, _ := planFixture(t)
	proof, err := VerifyReleasePlan(context.Background(), root, "plan.json")
	if err != nil || proof != (ReleasePlanProof{2, 4, 1}) {
		t.Fatalf("exact family: %+v %v", proof, err)
	}
}

func TestVerifyReleasePlanRefusesWholeFamily(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*testing.T, string, *ReleasePlan)
	}{
		{"wrong second expected binary", func(t *testing.T, root string, p *ReleasePlan) {
			planWrite(t, root, p.Archives[1].Members[1].Path, []byte{9, 2, 3})
		}},
		{"wrong second archive digest", func(t *testing.T, _ string, p *ReleasePlan) {
			p.Archives[1].SHA256 = digest([]byte("wrong"))
		}},
		{"wrong second archive mode", func(t *testing.T, _ string, p *ReleasePlan) {
			p.Archives[1].Members[1].Mode = 0644
		}},
		{"duplicate target", func(t *testing.T, _ string, p *ReleasePlan) {
			p.Archives[1].Target = p.Archives[0].Target
		}},
		{"case target alias", func(t *testing.T, _ string, p *ReleasePlan) {
			p.Archives[1].Target = "LINUX-amd64"
		}},
		{"archive path alias", func(t *testing.T, _ string, p *ReleasePlan) {
			p.Archives[1].Path = p.Archives[0].Path
		}},
		{"binary reuse", func(t *testing.T, _ string, p *ReleasePlan) {
			p.Archives[1].Members[1].Path = p.Archives[0].Members[1].Path
		}},
		{"member expectation alias", func(t *testing.T, _ string, p *ReleasePlan) {
			p.Archives[1].Members[1].Path = p.Archives[1].Members[0].Path
		}},
		{"archive as source", func(t *testing.T, _ string, p *ReleasePlan) {
			p.Archives[0].Members[0].Path = p.Archives[1].Path
		}},
		{"absolute path", func(t *testing.T, _ string, p *ReleasePlan) {
			p.Archives[0].Members[0].Path = "/source/plugin.json"
		}},
		{"traversal path", func(t *testing.T, _ string, p *ReleasePlan) {
			p.Archives[0].Members[0].Path = "../plugin.json"
		}},
		{"missing binary role", func(t *testing.T, _ string, p *ReleasePlan) {
			p.Archives[0].Members[1].Role = "source"
		}},
		{"unapproved additional role", func(t *testing.T, _ string, p *ReleasePlan) {
			p.Archives[0].Members[1].Role = "other"
		}},
		{"aggregate compressed cap", func(t *testing.T, _ string, p *ReleasePlan) {
			p.Archives[0].Bytes = 1 << 30
		}},
		{"malformed metadata rebound", func(t *testing.T, root string, p *ReleasePlan) {
			b := []byte(`{"key":1,"key":2}`)
			p.Metadata[0].Bytes = int64(len(b))
			p.Metadata[0].SHA256 = digest(b)
			planWrite(t, root, p.Metadata[0].Path, b)
		}},
		{"oversize metadata", func(t *testing.T, root string, p *ReleasePlan) {
			b := make([]byte, releasePlanJSONMax+1)
			p.Metadata[0].Bytes = int64(len(b))
			p.Metadata[0].SHA256 = digest(b)
			planWrite(t, root, p.Metadata[0].Path, b)
		}},
		{"missing actual expected file", func(t *testing.T, root string, p *ReleasePlan) {
			if err := os.Remove(filepath.Join(root, filepath.FromSlash(p.Archives[1].Members[1].Path))); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, p := planFixture(t)
			tc.edit(t, root, &p)
			planJSON(t, root, p)
			if proof, err := VerifyReleasePlan(context.Background(), root, "plan.json"); err == nil || proof != (ReleasePlanProof{}) {
				t.Fatalf("partial or false proof: %+v %v", proof, err)
			}
		})
	}
}

func TestVerifyReleasePlanStrictJSONAndCancellation(t *testing.T) {
	root, p := planFixture(t)
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range [][]byte{
		append(append([]byte{}, b...), []byte(`,{"extra":1}`)...),
		append([]byte(`{"schema":"duplicate",`), b[1:]...),
		append([]byte(`{"unknown":true,`), b[1:]...),
		bytes.Replace(b, []byte(`"schema":`), []byte(`"Schema":`), 1),
		bytes.Replace(b, []byte(`,"mode":420`), nil, 1),
		make([]byte, releasePlanJSONMax+1),
	} {
		planWrite(t, root, "plan.json", raw)
		if proof, err := VerifyReleasePlan(context.Background(), root, "plan.json"); err == nil || proof != (ReleasePlanProof{}) {
			t.Fatal("malformed plan accepted")
		}
	}
	planJSON(t, root, p)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if proof, err := VerifyReleasePlan(ctx, root, "plan.json"); err == nil || proof != (ReleasePlanProof{}) {
		t.Fatal("cancelled plan accepted")
	}
}

func TestVerifyReleasePlanRefusesLinks(t *testing.T) {
	for _, kind := range []string{"leaf", "parent", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			root, p := planFixture(t)
			var err error
			switch kind {
			case "leaf":
				link := filepath.Join(root, "link")
				err = os.Symlink(filepath.Join(root, "source", "plugin.json"), link)
				p.Archives[0].Members[0].Path = "link"
			case "parent":
				err = os.Symlink(filepath.Join(root, "source"), filepath.Join(root, "alias"))
				p.Archives[0].Members[0].Path = "alias/plugin.json"
			case "hardlink":
				err = os.Link(filepath.Join(root, "source", "plugin.json"), filepath.Join(root, "alias"))
				p.Archives[1].Members[0].Path = "alias"
			}
			if err != nil {
				if runtime.GOOS == "windows" && kind != "hardlink" {
					t.Skip("host filesystem does not permit symlink fixture")
				}
				t.Fatal(err)
			}
			planJSON(t, root, p)
			if proof, err := VerifyReleasePlan(context.Background(), root, "plan.json"); err == nil || proof != (ReleasePlanProof{}) {
				t.Fatal("linked input accepted")
			}
		})
	}
}
