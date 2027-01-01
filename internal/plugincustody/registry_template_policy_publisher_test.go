package plugincustody

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestVerifiedRegistryRolePublisherIdentityAroundMetadata(t *testing.T) {
	local, registryResponses := registryTemplateResolverFixture(t)
	registryTransport, calls := metadataFixtureTransport(t, registryResponses, "")
	verified, err := readCanonicalRegistryTemplateRole(t.Context(), "fixture-a", local, registryTransport)
	if err != nil || calls.Load() != 8 {
		t.Fatalf("fixture Registry authentication: %v", err)
	}
	const repo = "example/workflow-plugin-a"
	const tag = "v1.2.3"
	const source = `{"name":"workflow-plugin-a","version":"0.0.0","repository":"https://github.com/example/workflow-plugin-a","type":"external","downloads":[{"os":"linux","arch":"amd64","url":"https://github.com/example/workflow-plugin-a/releases/download/v0.2.12/workflow-plugin-a_0.2.12_linux_amd64.tar.gz"},{"os":"windows","arch":"amd64","url":"https://github.com/example/workflow-plugin-a/releases/download/v0.2.12/workflow-plugin-a_0.2.12_windows_amd64.tar.gz"}]}`
	commit := strings.Repeat("c", 40)
	blob := metadataFixtureSHA("blob", []byte(source))
	blobBytes, err := hex.DecodeString(blob)
	if err != nil {
		t.Fatal(err)
	}
	tree := metadataFixtureSHA("tree", append([]byte("100644 plugin.json\x00"), blobBytes...))
	prefix := "/repos/" + repo
	js := func(v any) string {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	asset := func(id int, name string) map[string]any {
		return map[string]any{"id": id, "name": name, "size": 1, "digest": "sha256:" + strings.Repeat("d", 64), "browser_download_url": "https://github.com/" + repo + "/releases/download/" + tag + "/" + name}
	}
	assets := []map[string]any{asset(1, "workflow-plugin-a_1.2.3_linux_amd64.tar.gz"), asset(2, "workflow-plugin-a_1.2.3_windows_amd64.tar.gz"), asset(3, "checksums.txt")}
	responses := map[string]string{
		prefix:                                             registryResponses[prefix],
		prefix + "/git/ref/tags/" + tag:                    js(map[string]any{"ref": "refs/tags/" + tag, "object": map[string]any{"type": "commit", "sha": commit}}),
		prefix + "/git/commits/" + commit:                  js(map[string]any{"sha": commit, "tree": map[string]any{"sha": tree}, "verification": map[string]any{"verified": true, "reason": "valid"}}),
		prefix + "/git/trees/" + tree:                      js(map[string]any{"sha": tree, "truncated": false, "tree": []map[string]any{{"path": "plugin.json", "mode": "100644", "type": "blob", "sha": blob}}}),
		prefix + "/git/blobs/" + blob:                      js(map[string]any{"sha": blob, "size": len(source), "encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte(source))}),
		prefix + "/releases/tags/" + tag:                   js(map[string]any{"id": 88, "tag_name": tag, "target_commitish": "main", "draft": false, "prerelease": false, "immutable": true, "assets": assets}),
		prefix + "/releases/88/assets?per_page=100&page=1": js(assets),
	}
	tr, metadataCalls := metadataFixtureTransport(t, responses, "")
	if _, err := verified.readPublisherMetadata(t.Context(), "example/workflow-plugin-b", tag, tr); err == nil || metadataCalls.Load() != 0 {
		t.Fatal("verified role admitted caller-selected publisher")
	}
	got, err := verified.readPublisherMetadata(t.Context(), repo, tag, tr)
	if err != nil || metadataCalls.Load() != 8 || got.SourceSHA != commit || got.SourceDigest != digest([]byte(source)) {
		t.Fatalf("publisher metadata custody: calls=%d err=%v", metadataCalls.Load(), err)
	}
	badResponses := map[string]string{prefix: strings.Replace(responses[prefix], `"id":101`, `"id":102`, 1)}
	bad, badCalls := metadataFixtureTransport(t, badResponses, "")
	if got, err := verified.readPublisherMetadata(t.Context(), repo, tag, bad); err == nil || got.SourceSHA != "" || badCalls.Load() != 1 {
		t.Fatalf("changed publisher identity admitted: calls=%d err=%v", badCalls.Load(), err)
	}
}
