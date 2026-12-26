// Standalone, stdlib-only canary verifier. No release/version tag operations.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const repository = "/repos/GoCodeAlone/workflow"
const repositoryID int64 = 960233419
const workflowID int64 = 174088487
const ciDigest = "5d9762db51305bb9f3b01ed1280a7aa0674cc679f00a3cbdd9187a4a75aa504e"

var errRefused = errors.New("canary verification refused; no automatic retry")
var requiredJobs = []string{"Go Mod Tidy", "Go Tests", "Build", "UI Tests", "Public Workflow Policy", "Test (Go 1.27.2)", "Test (Go 1.27.4)", "PostgreSQL race (PG 16)"}

type run struct {
	ID         int64  `json:"id"`
	Attempt    int64  `json:"run_attempt"`
	WorkflowID int64  `json:"workflow_id"`
	SHA        string `json:"head_sha"`
	Branch     string `json:"head_branch"`
	Event      string `json:"event"`
	Path       string `json:"path"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Repository struct {
		ID int64 `json:"id"`
	} `json:"repository"`
	HeadRepository struct {
		ID int64 `json:"id"`
	} `json:"head_repository"`
}
type job struct {
	ID         int64  `json:"id"`
	RunID      int64  `json:"run_id"`
	Attempt    int64  `json:"run_attempt"`
	SHA        string `json:"head_sha"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}
type ref struct {
	Ref    string `json:"ref"`
	Object struct {
		Type string `json:"type"`
		SHA  string `json:"sha"`
	} `json:"object"`
}
type request func(context.Context, string, string, any, any) (int, error)

// Origin is compiled in; redirect following, cookies, proxy env and retries are
// disabled. The write token is sent only to the single create-ref endpoint.
func transport(readToken, writeToken string) request {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	tr.DisableKeepAlives = true
	client := &http.Client{Transport: tr, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errRefused }}
	return func(ctx context.Context, method, path string, body, out any) (int, error) {
		if !strings.HasPrefix(path, repository+"/") || strings.ContainsAny(path, "\r\n#") {
			return 0, errRefused
		}
		token := readToken
		if method == "POST" {
			if path != repository+"/git/refs" || writeToken == "" {
				return 0, errRefused
			}
			token = writeToken
		} else if method != "GET" {
			return 0, errRefused
		}
		var reader io.Reader
		if body != nil {
			b, e := json.Marshal(body)
			if e != nil {
				return 0, errRefused
			}
			reader = strings.NewReader(string(b))
		}
		req, e := http.NewRequestWithContext(ctx, method, "https://api.github.com"+path, reader)
		if e != nil {
			return 0, errRefused
		}
		req.GetBody = nil
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		req.Header.Set("Content-Type", "application/json")
		response, e := client.Do(req)
		if e != nil {
			return 0, errRefused
		}
		defer response.Body.Close()
		if response.StatusCode == 404 {
			return 404, nil
		}
		if response.StatusCode != 200 && response.StatusCode != 201 {
			return response.StatusCode, errRefused
		}
		b, e := io.ReadAll(io.LimitReader(response.Body, (2<<20)+1))
		if e != nil || len(b) > 2<<20 {
			return 0, errRefused
		}
		if json.Unmarshal(b, out) != nil {
			return 0, errRefused
		}
		return response.StatusCode, nil
	}
}
func get(ctx context.Context, call request, path string, out any) error {
	code, e := call(ctx, "GET", repository+path, nil, out)
	if e != nil || code != 200 {
		return errRefused
	}
	return nil
}
func mainHead(ctx context.Context, call request, sha string) error {
	var branch struct {
		Name      string `json:"name"`
		Protected bool   `json:"protected"`
		Commit    struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if get(ctx, call, "/branches/main", &branch) != nil || branch.Name != "main" || !branch.Protected || branch.Commit.SHA != sha {
		return errRefused
	}
	return nil
}
func latest(ctx context.Context, call request, sha string) (run, error) {
	var found run
	seen := map[int64]bool{}
	count := 0
	total := -1
	for page := 1; page <= 10; page++ {
		var list struct {
			Total int   `json:"total_count"`
			Runs  []run `json:"workflow_runs"`
		}
		q := url.Values{"event": {"push"}, "branch": {"main"}, "head_sha": {sha}, "per_page": {"100"}, "page": {strconv.Itoa(page)}}
		if get(ctx, call, fmt.Sprintf("/actions/workflows/%d/runs?%s", workflowID, q.Encode()), &list) != nil || list.Total < 1 || list.Total > 1000 {
			return run{}, errRefused
		}
		if total < 0 {
			total = list.Total
		}
		if total != list.Total || len(list.Runs) == 0 {
			return run{}, errRefused
		}
		for i := range list.Runs {
			r := &list.Runs[i]
			if r.ID <= 0 || seen[r.ID] || !identity(*r, sha) {
				return run{}, errRefused
			}
			seen[r.ID] = true
			count++
			if r.ID > found.ID {
				found = *r
			}
		}
		if count == total {
			return found, nil
		}
		if count > total {
			return run{}, errRefused
		}
	}
	return run{}, errRefused
}
func identity(r run, sha string) bool {
	return r.ID > 0 && r.Attempt > 0 && r.WorkflowID == workflowID && r.Repository.ID == repositoryID && r.HeadRepository.ID == repositoryID && r.SHA == sha && r.Branch == "main" && r.Event == "push" && r.Path == ".github/workflows/ci.yml"
}
func verify(ctx context.Context, call request, sha string) (run, string, error) {
	if !regexp.MustCompile(`^[0-9a-f]{40}$`).MatchString(sha) || mainHead(ctx, call, sha) != nil {
		return run{}, "", errRefused
	}
	var workflow struct {
		ID    int64  `json:"id"`
		Path  string `json:"path"`
		State string `json:"state"`
	}
	if get(ctx, call, fmt.Sprintf("/actions/workflows/%d", workflowID), &workflow) != nil || workflow.ID != workflowID || workflow.Path != ".github/workflows/ci.yml" || workflow.State != "active" {
		return run{}, "", errRefused
	}
	r, e := latest(ctx, call, sha)
	if e != nil {
		return run{}, "", errRefused
	}
	var current run
	if get(ctx, call, fmt.Sprintf("/actions/runs/%d", r.ID), &current) != nil || !identity(current, sha) || current.ID != r.ID || current.Attempt != r.Attempt || current.Status != "completed" || current.Conclusion != "success" {
		return run{}, "", errRefused
	}
	seen := map[int64]bool{}
	names := map[string]int{}
	total := -1
	count := 0
	for page := 1; page <= 10; page++ {
		var list struct {
			Total int   `json:"total_count"`
			Jobs  []job `json:"jobs"`
		}
		if get(ctx, call, fmt.Sprintf("/actions/runs/%d/attempts/%d/jobs?per_page=100&page=%d", r.ID, r.Attempt, page), &list) != nil || list.Total < 1 || list.Total > 1000 {
			return run{}, "", errRefused
		}
		if total < 0 {
			total = list.Total
		}
		if total != list.Total || len(list.Jobs) == 0 {
			return run{}, "", errRefused
		}
		for _, j := range list.Jobs {
			if j.ID <= 0 || seen[j.ID] || j.RunID != r.ID || j.Attempt != r.Attempt || j.SHA != sha {
				return run{}, "", errRefused
			}
			seen[j.ID] = true
			count++
			for _, name := range requiredJobs {
				if j.Name == name {
					names[name]++
					if j.Status != "completed" || j.Conclusion != "success" {
						return run{}, "", errRefused
					}
				}
			}
		}
		if count == total {
			break
		}
		if count > total || page == 10 {
			return run{}, "", errRefused
		}
	}
	for _, name := range requiredJobs {
		if names[name] != 1 {
			return run{}, "", errRefused
		}
	}
	tag := fmt.Sprintf("release-canary-%d-%d-%s", r.ID, r.Attempt, sha)
	var existing ref
	code, e := call(ctx, "GET", repository+"/git/ref/tags/"+tag, nil, &existing)
	if e != nil || code != 404 {
		return run{}, "", errRefused
	}
	return current, tag, nil
}
func create(ctx context.Context, read, write request, sha string, wantID, wantAttempt int64) error {
	r, tag, e := verify(ctx, read, sha)
	if e != nil || r.ID != wantID || r.Attempt != wantAttempt {
		return errRefused
	}
	// Final fresh observations narrow, but cannot eliminate, GitHub's non-atomic
	// main/check-to-ref creation race. No retry, update, delete or compensation.
	fresh, e := latest(ctx, read, sha)
	if e != nil || fresh.ID != r.ID || fresh.Attempt != r.Attempt || fresh.Status != "completed" || fresh.Conclusion != "success" || mainHead(ctx, read, sha) != nil {
		return errRefused
	}
	var out ref
	code, e := write(ctx, "POST", repository+"/git/refs", map[string]string{"ref": "refs/tags/" + tag, "sha": sha}, &out)
	if e != nil || code != 201 || out.Ref != "refs/tags/"+tag || out.Object.Type != "commit" || out.Object.SHA != sha {
		return errRefused
	}
	if get(ctx, read, "/git/ref/tags/"+tag, &out) != nil || out.Ref != "refs/tags/"+tag || out.Object.Type != "commit" || out.Object.SHA != sha {
		return errRefused
	}
	return nil
}
func execute() error {
	if len(os.Args) != 2 || (os.Args[1] != "verify" && os.Args[1] != "create") {
		return errRefused
	}
	sha := os.Getenv("EXPECTED_SHA")
	if os.Getenv("GITHUB_RUN_ATTEMPT") != "1" || os.Getenv("GITHUB_REPOSITORY") != "GoCodeAlone/workflow" || os.Getenv("GITHUB_REPOSITORY_ID") != "960233419" || os.Getenv("GITHUB_REF") != "refs/heads/main" || os.Getenv("GITHUB_EVENT_NAME") != "workflow_dispatch" || sha != os.Getenv("GITHUB_SHA") || os.Getenv("WORKFLOW_RELEASE_APP_ID") != "6226607" || os.Getenv("READ_TOKEN") == "" {
		return errRefused
	}
	b, e := os.ReadFile(".github/workflows/ci.yml")
	if e != nil || fmt.Sprintf("%x", sha256.Sum256(b)) != ciDigest {
		return errRefused
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	call := transport(os.Getenv("READ_TOKEN"), os.Getenv("APP_TOKEN"))
	if os.Args[1] == "create" {
		if os.Getenv("INSTALLATION_ID") != "193105708" {
			return errRefused
		}
		id, e := strconv.ParseInt(os.Getenv("VERIFIED_RUN_ID"), 10, 64)
		if e != nil {
			return errRefused
		}
		attempt, e := strconv.ParseInt(os.Getenv("VERIFIED_ATTEMPT"), 10, 64)
		if e != nil {
			return errRefused
		}
		return create(ctx, call, call, sha, id, attempt)
	}
	r, _, e := verify(ctx, call, sha)
	if e != nil {
		return errRefused
	}
	f, e := os.OpenFile(os.Getenv("GITHUB_OUTPUT"), os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		return errRefused
	}
	_, e = fmt.Fprintf(f, "run_id=%d\nattempt=%d\n", r.ID, r.Attempt)
	closeErr := f.Close()
	if e != nil || closeErr != nil {
		return errRefused
	}
	return nil
}
func main() {
	if execute() != nil {
		fmt.Fprintln(os.Stderr, "canary refused or outcome uncertain; inspect before any new attempt")
		os.Exit(1)
	}
}
