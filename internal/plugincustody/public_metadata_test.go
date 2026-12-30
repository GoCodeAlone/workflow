package plugincustody

import (
	"context"
	"crypto/sha1" // #nosec G505 -- independent Git object fixture identity only.
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

const metadataFixtureRepo = "GoCodeAlone/workflow-plugin-github"
const metadataFixtureTag = "v1.1.3"
const metadataFixtureSource = `{"name":"workflow-plugin-github","version":"0.0.0","repository":"https://github.com/GoCodeAlone/workflow-plugin-github"}`
const metadataFixturePrefix = "/repos/" + metadataFixtureRepo

func metadataFixtureSHA(kind string, raw []byte) string {
	h := sha1.New() // #nosec G401 -- independent fixture object ID, not authentication.
	_, _ = fmt.Fprintf(h, "%s %d\x00", kind, len(raw))
	_, _ = h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}

func metadataFixtureBuild(t *testing.T, mutation string) map[string]string {
	t.Helper()
	commit, tag := strings.Repeat("a", 40), strings.Repeat("b", 40)
	source := []byte(metadataFixtureSource)
	blob := metadataFixtureSHA("blob", source)
	other := strings.Repeat("c", 40)
	ob, _ := hex.DecodeString(other)
	bb, _ := hex.DecodeString(blob)
	// Git tree sort places a file 'docs.txt' before a directory 'docs/'.
	rawTree := append([]byte("100644 docs.txt\x00"), ob...)
	rawTree = append(rawTree, []byte("40000 docs\x00")...)
	rawTree = append(rawTree, ob...)
	rawTree = append(rawTree, []byte("100644 plugin.json\x00")...)
	rawTree = append(rawTree, bb...)
	tree := metadataFixtureSHA("tree", rawTree)
	js := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	obj := func(kind, sha string) map[string]any { return map[string]any{"type": kind, "sha": sha} }
	root := []map[string]any{{"path": "plugin.json", "mode": "100644", "type": "blob", "sha": blob}, {"path": "docs", "mode": "040000", "type": "tree", "sha": other}, {"path": "docs.txt", "mode": "100644", "type": "blob", "sha": other}}
	asset := func(id int, name string) map[string]any {
		return map[string]any{"id": id, "name": name, "size": 1, "digest": "sha256:" + strings.Repeat("d", 64), "browser_download_url": "https://github.com/" + metadataFixtureRepo + "/releases/download/" + metadataFixtureTag + "/" + name, "download_count": 17}
	}
	assets := []map[string]any{}
	for _, osName := range []string{"darwin", "linux", "windows"} {
		for _, arch := range []string{"amd64", "arm64"} {
			assets = append(assets, asset(len(assets)+1, "workflow-plugin-github-"+osName+"-"+arch+".tar.gz"))
		}
	}
	assets = append(assets, asset(len(assets)+1, "checksums.txt"))
	for len(assets) < 101 {
		assets = append(assets, asset(len(assets)+1, fmt.Sprintf("sibling-%03d.txt", len(assets))))
	}
	release := map[string]any{"id": 88, "tag_name": metadataFixtureTag, "target_commitish": "main", "draft": false, "prerelease": false, "immutable": true, "assets": assets[:7]}
	ref := map[string]any{"ref": "refs/tags/" + metadataFixtureTag, "object": obj("tag", tag)}
	annotated := map[string]any{"sha": tag, "object": obj("commit", commit)}
	commitObject := map[string]any{"sha": commit, "tree": map[string]any{"sha": tree}, "verification": map[string]any{"verified": true, "reason": "valid"}}
	rootObject := map[string]any{"sha": tree, "truncated": false, "tree": root}
	blobObject := map[string]any{"sha": blob, "size": len(source), "encoding": "base64", "content": base64.StdEncoding.EncodeToString(source) + "\n"}
	switch mutation {
	case "wrong ref":
		ref["ref"] = "refs/tags/v0.0.1"
	case "tag cycle":
		annotated["object"] = obj("tag", tag)
	case "tag identity":
		annotated["sha"] = strings.Repeat("d", 40)
	case "commit identity":
		commitObject["sha"] = strings.Repeat("d", 40)
	case "unsigned source":
		commitObject["verification"].(map[string]any)["verified"] = false
	case "missing source signature":
		delete(commitObject, "verification")
	case "invalid source signature":
		commitObject["verification"].(map[string]any)["reason"] = "invalid"
	case "truncated tree":
		rootObject["truncated"] = true
	case "symlink root":
		root[0]["mode"] = "120000"
	case "case alias":
		root[0]["path"] = "Plugin.json"
	case "tree bytes mismatch":
		root[2]["sha"] = strings.Repeat("e", 40)
	case "blob identity":
		blobObject["sha"] = strings.Repeat("e", 40)
	case "blob bytes mismatch":
		blobObject["content"] = base64.StdEncoding.EncodeToString([]byte(strings.ReplaceAll(metadataFixtureSource, "0.0.0", "1.2.3")))
	case "blob size":
		blobObject["size"] = len(source) + 1
	case "noncanonical base64":
		blobObject["content"] = base64.StdEncoding.EncodeToString(source) + " "
	case "mutable release":
		release["immutable"] = false
	case "missing immutable":
		delete(release, "immutable")
	case "duplicate asset":
		assets[100] = assets[0]
	case "case alias asset":
		assets[100] = asset(101, strings.ToUpper(assets[0]["name"].(string)))
	case "wrong asset URL":
		assets[100]["browser_download_url"] = "https://example.invalid/asset"
	case "fractional asset ID":
		assets[100]["id"] = 1.5
	case "embedded mismatch":
		release["assets"] = []map[string]any{asset(77, "wrong.txt")}
	}
	out := map[string]string{
		metadataFixturePrefix + "/git/ref/tags/" + metadataFixtureTag:     js(ref),
		metadataFixturePrefix + "/git/tags/" + tag:                        js(annotated),
		metadataFixturePrefix + "/git/commits/" + commit:                  js(commitObject),
		metadataFixturePrefix + "/git/trees/" + tree:                      js(rootObject),
		metadataFixturePrefix + "/git/blobs/" + blob:                      js(blobObject),
		metadataFixturePrefix + "/releases/tags/" + metadataFixtureTag:    js(release),
		metadataFixturePrefix + "/releases/88/assets?per_page=100&page=1": js(assets[:100]),
		metadataFixturePrefix + "/releases/88/assets?per_page=100&page=2": js(assets[100:]),
	}
	if mutation == "duplicate JSON" {
		out[metadataFixturePrefix+"/git/ref/tags/"+metadataFixtureTag] = strings.Replace(js(ref), `"ref":`, `"REF":"refs/tags/v1.1.3","ref":`, 1)
	}
	if mutation == "trailing JSON" {
		out[metadataFixturePrefix+"/git/ref/tags/"+metadataFixtureTag] += "{}"
	}
	return out
}

func metadataFixtureTransport(t *testing.T, responses map[string]string, mutation string) (*http.Transport, *atomic.Int32) {
	t.Helper()
	calls := new(atomic.Int32)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Host != "api.github.com" || r.Method != http.MethodGet || r.TLS == nil || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("Referer") != "" || r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("metadata request escaped anonymous TLS contract")
		}
		if mutation == "redirect" {
			w.Header().Set("Location", "https://example.invalid/?secret=sentinel")
			w.WriteHeader(http.StatusFound)
			return
		}
		if mutation == "oversize" {
			_, _ = fmt.Fprint(w, strings.Repeat(" ", 5<<20))
			return
		}
		body, ok := responses[r.URL.RequestURI()]
		if !ok {
			t.Errorf("unexpected endpoint %s", r.URL.RequestURI())
			w.WriteHeader(404)
			return
		}
		if mutation == "bad link" {
			w.Header().Set("Link", `<https://example.invalid/secret>; rel="next"`)
		}
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	tr := newPublicAssetTransport()
	tr.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	cert := srv.Certificate()
	if len(cert.DNSNames) > 0 {
		tr.TLSClientConfig.ServerName = cert.DNSNames[0]
	} else {
		tr.TLSClientConfig.ServerName = cert.IPAddresses[0].String()
	}
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		if address != "api.github.com:443" {
			t.Errorf("foreign dial %s", address)
			return nil, fmt.Errorf("foreign fixture dial")
		}
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	t.Cleanup(tr.CloseIdleConnections)
	return tr, calls
}

func TestPublicTemplateMetadataCompleteCensus(t *testing.T) {
	t.Setenv("GH_TOKEN", "synthetic-ambient")
	t.Setenv("GITHUB_TOKEN", "synthetic-ambient")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	for _, mutation := range []string{"", "bad link"} {
		t.Run("paging-"+mutation, func(t *testing.T) {
			tr, calls := metadataFixtureTransport(t, metadataFixtureBuild(t, ""), mutation)
			got, err := readPublicTemplateMetadata(t.Context(), metadataFixtureRepo, metadataFixtureTag, tr)
			if err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 8 || got.Release.ID != 88 || len(got.Release.Assets) != 101 || got.SourceSHA != strings.Repeat("a", 40) || len(got.TagObjects) != 2 || string(got.SourceManifest) != metadataFixtureSource || got.SourceDigest != digest([]byte(metadataFixtureSource)) {
				t.Fatalf("unexpected result or request count %d", calls.Load())
			}
			if got.TreeSHA == "" || got.BlobSHA != metadataFixtureSHA("blob", []byte(metadataFixtureSource)) {
				t.Fatal("missing root tree/blob identity")
			}
		})
	}
}
func TestPublicTemplateMetadataRefusesInvalidAuthority(t *testing.T) {
	cases := []string{"wrong ref", "tag cycle", "tag identity", "commit identity", "unsigned source", "missing source signature", "invalid source signature", "truncated tree", "symlink root", "case alias", "tree bytes mismatch", "blob identity", "blob bytes mismatch", "blob size", "noncanonical base64", "mutable release", "missing immutable", "duplicate asset", "case alias asset", "wrong asset URL", "fractional asset ID", "embedded mismatch", "duplicate JSON", "trailing JSON", "redirect", "oversize"}
	for _, name := range cases {
		t.Run(name, func(t *testing.T) {
			tr, calls := metadataFixtureTransport(t, metadataFixtureBuild(t, name), name)
			got, err := readPublicTemplateMetadata(t.Context(), metadataFixtureRepo, metadataFixtureTag, tr)
			if err == nil || !reflect.DeepEqual(got, PublicTemplateMetadata{}) || calls.Load() == 0 || strings.Contains(err.Error(), "sentinel") {
				t.Fatalf("invalid authority accepted/logged, calls=%d err=%v", calls.Load(), err)
			}
		})
	}
}
func TestPublicTemplateMetadataRejectsUnsupportedAndCanceled(t *testing.T) {
	tr, calls := metadataFixtureTransport(t, nil, "")
	for _, target := range [][2]string{{"other/repo", metadataFixtureTag}, {metadataFixtureRepo, "latest"}, {metadataFixtureRepo, "v0.0.0"}} {
		if _, err := readPublicTemplateMetadata(t.Context(), target[0], target[1], tr); err == nil {
			t.Fatal("unsupported metadata target")
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := readPublicTemplateMetadata(ctx, metadataFixtureRepo, metadataFixtureTag, tr); err == nil || calls.Load() != 0 {
		t.Fatal("canceled request admitted")
	}
}
