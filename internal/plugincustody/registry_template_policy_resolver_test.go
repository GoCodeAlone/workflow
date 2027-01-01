package plugincustody

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func registryTemplateResolverFixture(t *testing.T) (RegistryTemplateLocalBase, map[string]string) {
	t.Helper()
	raw := registryTemplatePolicyBytes(t, registryTemplatePolicyFixture())
	observation := registryTemplatePolicyFixtureObservation(t, raw)
	blob := metadataFixtureSHA("blob", raw)
	local := RegistryTemplateLocalBase{Commit: observation.BaseCommit, Tree: observation.BaseTree, PolicyBlob: blob, PolicyBytes: raw}
	identity := canonicalTemplateRegistryIdentity()
	prefix := "/repos/" + identity.Repository
	js := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	repo := func(name, login string, id, owner int64, branch string) string {
		return js(map[string]any{"full_name": name, "id": id, "owner": map[string]any{"id": owner, "login": login}, "private": false, "visibility": "public", "default_branch": branch})
	}
	return local, map[string]string{
		prefix:                                    repo(identity.Repository, "GoCodeAlone", 1163950497, 66024440, "main"),
		prefix + "/git/ref/heads/main":            js(map[string]any{"ref": identity.Ref, "object": map[string]any{"type": "commit", "sha": local.Commit}}),
		prefix + "/git/commits/" + local.Commit:   js(map[string]any{"sha": local.Commit, "tree": map[string]any{"sha": local.Tree}, "verification": map[string]any{"verified": true, "reason": "valid"}}),
		prefix + "/git/trees/" + local.Tree:       js(observation.RootTree),
		prefix + "/git/blobs/" + local.PolicyBlob: js(map[string]any{"sha": local.PolicyBlob, "size": len(raw), "encoding": "base64", "content": base64.StdEncoding.EncodeToString(raw)}),
		"/repos/example/workflow-plugin-a":        repo("example/workflow-plugin-a", "example", 101, 45, "master"),
	}
}

func TestCanonicalRegistryTemplateRoleVerifiedObservation(t *testing.T) {
	local, responses := registryTemplateResolverFixture(t)
	tr, calls := metadataFixtureTransport(t, responses, "")
	var zero VerifiedRegistryTemplateRole
	if _, ok := zero.Role(); ok {
		t.Fatal("zero role authorized")
	}
	if _, ok := zero.Binding(); ok {
		t.Fatal("zero binding authorized")
	}
	got, err := readCanonicalRegistryTemplateRole(t.Context(), "fixture-a", local, tr)
	role, ok := got.Role()
	binding, bound := got.Binding()
	if err != nil || !ok || !bound || calls.Load() != 8 || role.Repository != "example/workflow-plugin-a" ||
		binding.Registry != canonicalTemplateRegistryIdentity() || binding.BaseCommit != local.Commit || binding.BaseTree != local.Tree ||
		binding.Blob != local.PolicyBlob || binding.PolicyDigest != digest(local.PolicyBytes) ||
		binding.PublisherRepositoryID != "101" || binding.PublisherOwnerID != "45" {
		t.Fatalf("unexpected authenticated role: calls=%d role=%+v binding=%+v err=%v", calls.Load(), role, binding, err)
	}
	role.VersionedPolicy.Platforms[0].OS = "wrong"
	role.MemberPolicy.Required[0].Name = "wrong"
	role.MemberPolicy.Executables[0].Name = "wrong"
	fresh, ok := got.Role()
	if !ok || fresh.VersionedPolicy.Platforms[0].OS != "linux" || fresh.MemberPolicy.Required[0].Name != "LICENSE" ||
		fresh.MemberPolicy.Executables[0].Name != "workflow-plugin-a" {
		t.Fatal("caller mutated retained role custody")
	}
}

func TestCanonicalRegistryTemplateRoleRefusesInconsistentObservation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		maxCalls int32
		change   func(*RegistryTemplateLocalBase, map[string]string)
	}{
		{"malformed local HEAD", 0, func(l *RegistryTemplateLocalBase, _ map[string]string) { l.Commit = "HEAD" }},
		{"forged policy bytes", 0, func(l *RegistryTemplateLocalBase, _ map[string]string) {
			l.PolicyBytes = bytes.Replace(l.PolicyBytes, []byte("0.2.12"), []byte("0.2.13"), 1)
		}},
		{"forged policy and blob", 4, func(l *RegistryTemplateLocalBase, _ map[string]string) {
			l.PolicyBytes = bytes.Replace(l.PolicyBytes, []byte("0.2.12"), []byte("0.2.13"), 1)
			l.PolicyBlob = metadataFixtureSHA("blob", l.PolicyBytes)
		}},
		{"foreign registry identity", 1, func(_ *RegistryTemplateLocalBase, r map[string]string) {
			path := "/repos/GoCodeAlone/workflow-registry"
			r[path] = strings.Replace(r[path], "1163950497", "101", 1)
		}},
		{"wrong registry owner", 1, func(_ *RegistryTemplateLocalBase, r map[string]string) {
			path := "/repos/GoCodeAlone/workflow-registry"
			r[path] = strings.Replace(r[path], "66024440", "45", 1)
		}},
		{"nonmain branch", 1, func(_ *RegistryTemplateLocalBase, r map[string]string) {
			path := "/repos/GoCodeAlone/workflow-registry"
			r[path] = strings.Replace(r[path], `"default_branch":"main"`, `"default_branch":"other"`, 1)
		}},
		{"stale local HEAD", 2, func(l *RegistryTemplateLocalBase, _ map[string]string) { l.Commit = strings.Repeat("b", 40) }},
		{"mismatched local tree", 3, func(l *RegistryTemplateLocalBase, _ map[string]string) { l.Tree = strings.Repeat("b", 40) }},
		{"unsigned main", 3, func(l *RegistryTemplateLocalBase, r map[string]string) {
			path := "/repos/GoCodeAlone/workflow-registry/git/commits/" + l.Commit
			r[path] = strings.Replace(r[path], `"verified":true`, `"verified":false`, 1)
		}},
		{"invalid signature reason", 3, func(l *RegistryTemplateLocalBase, r map[string]string) {
			path := "/repos/GoCodeAlone/workflow-registry/git/commits/" + l.Commit
			r[path] = strings.Replace(r[path], `"reason":"valid"`, `"reason":"unknown"`, 1)
		}},
		{"symlink policy", 4, func(l *RegistryTemplateLocalBase, r map[string]string) {
			path := "/repos/GoCodeAlone/workflow-registry/git/trees/" + l.Tree
			r[path] = strings.Replace(r[path], `"mode":"100644"`, `"mode":"120000"`, 1)
		}},
		{"foreign publisher ID", 6, func(_ *RegistryTemplateLocalBase, r map[string]string) {
			path := "/repos/example/workflow-plugin-a"
			r[path] = strings.Replace(r[path], `"id":101`, `"id":102`, 1)
		}},
		{"foreign publisher owner", 6, func(_ *RegistryTemplateLocalBase, r map[string]string) {
			path := "/repos/example/workflow-plugin-a"
			r[path] = strings.Replace(r[path], `"id":45`, `"id":46`, 1)
		}},
		{"publisher alias", 6, func(_ *RegistryTemplateLocalBase, r map[string]string) {
			path := "/repos/example/workflow-plugin-a"
			r[path] = strings.Replace(r[path], "example/workflow-plugin-a", "EXAMPLE/workflow-plugin-a", 1)
		}},
		{"private publisher", 6, func(_ *RegistryTemplateLocalBase, r map[string]string) {
			path := "/repos/example/workflow-plugin-a"
			r[path] = strings.Replace(r[path], `"private":false`, `"private":true`, 1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			local, responses := registryTemplateResolverFixture(t)
			tc.change(&local, responses)
			tr, calls := metadataFixtureTransport(t, responses, "")
			got, err := readCanonicalRegistryTemplateRole(t.Context(), "fixture-a", local, tr)
			_, ok := got.Role()
			_, bound := got.Binding()
			if err == nil || ok || bound || calls.Load() != tc.maxCalls {
				t.Fatalf("inconsistent observation admitted: calls=%d err=%v", calls.Load(), err)
			}
		})
	}
}

type registryTemplateDriftTransport struct {
	base  http.RoundTripper
	reads int
}

func (d *registryTemplateDriftTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := d.base.RoundTrip(req)
	if err != nil || req.URL.Path != "/repos/GoCodeAlone/workflow-registry/git/ref/heads/main" {
		return resp, err
	}
	d.reads++
	if d.reads == 2 {
		if err := resp.Body.Close(); err != nil {
			return nil, err
		}
		body := `{"ref":"refs/heads/main","object":{"type":"commit","sha":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}}`
		resp.Body = io.NopCloser(strings.NewReader(body))
		resp.ContentLength = int64(len(body))
	}
	return resp, nil
}

func TestCanonicalRegistryTemplateRoleRejectsMainDriftBeforeVerifiedRole(t *testing.T) {
	local, responses := registryTemplateResolverFixture(t)
	tr, calls := metadataFixtureTransport(t, responses, "")
	drift := &registryTemplateDriftTransport{base: tr}
	got, err := readCanonicalRegistryTemplateRole(t.Context(), "fixture-a", local, drift)
	if _, ok := got.Role(); err == nil || ok || calls.Load() != 8 {
		t.Fatalf("changed main admitted: calls=%d err=%v", calls.Load(), err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := readCanonicalRegistryTemplateRole(ctx, "fixture-a", local, tr); err == nil {
		t.Fatalf("canceled resolver returned %+v", got)
	}
}
