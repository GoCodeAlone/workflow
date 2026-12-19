package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

const testSHA = "6ad459c0031efd8a9494837fcf684fc40e6bcbb2"

type fixture struct {
	mode   string
	posts  int
	tagged bool
	run    run
	jobs   []job
}

func newFixture() *fixture {
	f := &fixture{}
	f.run = run{ID: 49346998601, Attempt: 1, WorkflowID: workflowID, SHA: testSHA, Branch: "main", Event: "push", Path: ".github/workflows/ci.yml", Status: "completed", Conclusion: "success"}
	f.run.Repository.ID = repositoryID
	f.run.HeadRepository.ID = repositoryID
	for i, n := range requiredJobs {
		f.jobs = append(f.jobs, job{ID: int64(i + 1), RunID: f.run.ID, Attempt: 1, SHA: testSHA, Name: n, Status: "completed", Conclusion: "success"})
	}
	return f
}
func (f *fixture) call(ctx context.Context, method, path string, body, out any) (int, error) {
	if f.mode == "no-permissions" {
		return 403, errRefused
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	send := func(v any) (int, error) { b, _ := json.Marshal(v); return 200, json.Unmarshal(b, out) }
	if method == "POST" {
		f.posts++
		if f.mode == "lost-post" {
			return 0, errors.New("synthetic uncertain")
		}
		b := body.(map[string]string)
		if b["sha"] != testSHA || !strings.HasPrefix(b["ref"], "refs/tags/release-canary-") {
			return 0, errRefused
		}
		f.tagged = true
		_, e := send(map[string]any{"ref": b["ref"], "object": map[string]string{"type": "commit", "sha": testSHA}})
		return 201, e
	}
	switch {
	case strings.Contains(path, "/branches/main"):
		sha := testSHA
		if f.mode == "head" {
			sha = strings.Repeat("b", 40)
		}
		return send(map[string]any{"name": "main", "protected": f.mode != "unprotected", "commit": map[string]string{"sha": sha}})
	case strings.Contains(path, "/git/ref/tags/"):
		if f.mode == "exists" {
			return 200, nil
		}
		if !f.tagged {
			return 404, nil
		}
		if f.mode == "lost-readback" {
			return 0, errRefused
		}
		return send(map[string]any{"ref": "refs/tags/" + strings.Split(path, "/git/ref/tags/")[1], "object": map[string]string{"type": "commit", "sha": testSHA}})
	case strings.Contains(path, "/jobs?"):
		return send(map[string]any{"total_count": len(f.jobs), "jobs": f.jobs})
	case strings.Contains(path, "/runs?"):
		return send(map[string]any{"total_count": 1, "workflow_runs": []run{f.run}})
	case strings.Contains(path, "/actions/runs/"):
		r := f.run
		if f.mode == "detail-wrong-id" {
			r.ID++
		}
		return send(r)
	case strings.Contains(path, "/actions/workflows/"):
		return send(map[string]any{"id": workflowID, "path": ".github/workflows/ci.yml", "state": "active"})
	}
	return 0, errRefused
}
func TestCanaryExactAndRefusals(t *testing.T) {
	for _, mode := range []string{"exact", "no-permissions", "detail-wrong-id", "head", "unprotected", "exists", "wrong-repo", "wrong-workflow", "wrong-event", "wrong-branch", "wrong-path", "pending", "failed", "wrong-attempt", "missing-job", "duplicate-job", "failed-job", "wrong-job-sha", "wrong-job-run", "lost-post", "lost-readback"} {
		t.Run(mode, func(t *testing.T) {
			f := newFixture()
			f.mode = mode
			switch mode {
			case "wrong-repo":
				f.run.Repository.ID++
			case "wrong-workflow":
				f.run.WorkflowID++
			case "wrong-event":
				f.run.Event = "pull_request"
			case "wrong-branch":
				f.run.Branch = "develop"
			case "wrong-path":
				f.run.Path = "another.yml"
			case "pending":
				f.run.Status = "in_progress"
			case "failed":
				f.run.Conclusion = "failure"
			case "wrong-attempt":
				f.run.Attempt++
			case "missing-job":
				f.jobs = f.jobs[1:]
			case "duplicate-job":
				j := f.jobs[0]
				j.ID = 99
				f.jobs = append(f.jobs, j)
			case "failed-job":
				f.jobs[0].Conclusion = "failure"
			case "wrong-job-sha":
				f.jobs[0].SHA = strings.Repeat("a", 40)
			case "wrong-job-run":
				f.jobs[0].RunID++
			}
			err := create(context.Background(), f.call, f.call, testSHA, 49346998601, 1)
			if (err == nil) != (mode == "exact") {
				t.Fatalf("error=%v", err)
			}
			want := 0
			if mode == "exact" || mode == "lost-post" || mode == "lost-readback" {
				want = 1
			}
			if f.posts != want {
				t.Fatalf("posts=%d want %d", f.posts, want)
			}
		})
	}
}
func TestCanaryCancellationAndPreflightBinding(t *testing.T) {
	f := newFixture()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if create(ctx, f.call, f.call, testSHA, f.run.ID, 1) == nil || f.posts != 0 {
		t.Fatal("canceled create")
	}
	for _, ids := range [][2]int64{{1, 1}, {49346998601, 2}} {
		f = newFixture()
		if create(context.Background(), f.call, f.call, testSHA, ids[0], ids[1]) == nil || f.posts != 0 {
			t.Fatal("preflight binding drift")
		}
	}
}
func TestCanarySourceContract(t *testing.T) {
	b, e := os.ReadFile("../.github/workflows/ci.yml")
	if e != nil {
		t.Fatal(e)
	}
	if fmt.Sprintf("%x", sha256.Sum256(b)) != ciDigest {
		t.Fatal("CI source drift: review required jobs before updating pin")
	}
	for _, s := range []string{"name: Go Mod Tidy", "name: Go Tests", "name: Build", "name: UI Tests", "name: Public Workflow Policy", "go-version: ['1.27.2', '1.27.4']"} {
		if !strings.Contains(string(b), s) {
			t.Fatalf("source contract missing %s", s)
		}
	}
}

func TestCanaryWrapperBinding(t *testing.T) {
	source, e := os.ReadFile("release-tag-canary.go")
	if e != nil {
		t.Fatal(e)
	}
	wrapper, e := os.ReadFile("release-tag-canary.sh")
	if e != nil {
		t.Fatal(e)
	}
	if !strings.Contains(string(wrapper), fmt.Sprintf("%x", sha256.Sum256(source))) {
		t.Fatal("go source no longer matches governed wrapper pin")
	}
}
