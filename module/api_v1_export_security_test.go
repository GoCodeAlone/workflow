package module

import (
	"archive/tar"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestV1ExportRequiresDedicatedContainedWorkspace(t *testing.T) {
	const yaml = "name: synthetic-export\nmodules:\n  - name: static\n    type: static.fileserver\n    config:\n      root: assets\nworkflows: {}\ntriggers: {}\n"
	for _, name := range []string{"dedicated workspace", "symlink workspace escape", "symlink sibling workspace", "broad data root", "shared workspaces root", "shared workspaces case alias", "empty workspace"} {
		t.Run(name, func(t *testing.T) {
			handler, store, secret := setupTestHandler(t)
			dataDir := t.TempDir()
			handler.SetDataDir(dataDir)
			dir := filepath.Join(dataDir, "dedicated")
			actual := dir
			switch name {
			case "symlink workspace escape":
				actual = t.TempDir()
				if err := os.Symlink(actual, dir); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			case "symlink sibling workspace":
				actual = filepath.Join(dataDir, "other-workspace")
				if err := os.Mkdir(actual, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("other-workspace", dir); err != nil {
					t.Skipf("symlink unavailable: %v", err)
				}
			case "broad data root":
				dir, actual = dataDir, dataDir
			case "shared workspaces root":
				dir = filepath.Join(dataDir, "workspaces")
				actual = dir
			case "shared workspaces case alias":
				if err := os.Mkdir(filepath.Join(dataDir, "workspaces"), 0700); err != nil {
					t.Fatal(err)
				}
				dir = filepath.Join(dataDir, "WORKSPACES")
				actual = dir
			}
			token := generateTestToken(secret, "1", "synthetic@local.test", "editor")
			var id string
			if name == "empty workspace" {
				wf, err := store.CreateWorkflow("00000000-0000-0000-0000-000000000002", "workflow-only", "workflow-only", "", yaml, "synthetic")
				if err != nil {
					t.Fatal(err)
				}
				id = wf.ID
			} else {
				if err := os.MkdirAll(filepath.Join(actual, "assets", "nested"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(actual, "workflow.yaml"), []byte(yaml), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(actual, "assets", "nested", "file.txt"), []byte("synthetic-content"), 0600); err != nil {
					t.Fatal(err)
				}
				// The existing path-load endpoint is not fixed by this patch.
				body := fmt.Sprintf(`{"path":%q,"project_id":"00000000-0000-0000-0000-000000000002"}`, dir)
				load := doRequest(handler, "POST", "/api/v1/workflows/load-from-path", body, token)
				if load.Code != http.StatusCreated {
					t.Fatalf("fixture path load: status %d", load.Code)
				}
				var wf V1Workflow
				if err := json.Unmarshal(load.Body.Bytes(), &wf); err != nil {
					t.Fatal(err)
				}
				if wf.ID == "" {
					t.Fatal("missing fixture workflow ID")
				}
				id = wf.ID
			}
			res := doRequest(handler, "GET", "/api/v1/workflows/"+id+"/export", "", token)
			if name == "symlink workspace escape" || name == "symlink sibling workspace" || name == "broad data root" || name == "shared workspaces root" || name == "shared workspaces case alias" {
				if res.Code != http.StatusForbidden {
					t.Errorf("unsafe stored workspace export returned %d, want 403", res.Code)
				}
				if res.Header().Get("Content-Disposition") != "" {
					t.Error("unsafe request returned attachment header")
				}
				return
			}
			if res.Code != http.StatusOK {
				t.Fatalf("authorized workspace export returned %d", res.Code)
			}
			gz, err := gzip.NewReader(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			defer gz.Close()
			tr := tar.NewReader(gz)
			files := map[string]string{}
			for {
				h, err := tr.Next()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				b, err := io.ReadAll(tr)
				if err != nil {
					t.Fatal(err)
				}
				files[h.Name] = string(b)
			}
			if files["workflow.yaml"] != yaml {
				t.Fatal("workflow content missing")
			}
			if name == "dedicated workspace" && files["assets/nested/file.txt"] != "synthetic-content" {
				t.Fatal("nested workspace content missing")
			}
			if name == "empty workspace" && len(files) != 2 {
				t.Fatal("workflow-only export included workspace files")
			}
		})
	}
}
