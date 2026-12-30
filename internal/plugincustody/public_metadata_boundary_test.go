package plugincustody

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func boundaryMetadataJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestPublicTemplateMetadataTagLinkBounds(t *testing.T) {
	for _, count := range []int{8, 9} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			responses := metadataFixtureBuild(t, "")
			obj := func(typ, sha string) map[string]any { return map[string]any{"type": typ, "sha": sha} }
			id := func(i int) string { return fmt.Sprintf("%040x", i+1) }
			responses[metadataFixturePrefix+"/git/ref/tags/"+metadataFixtureTag] = boundaryMetadataJSON(t, map[string]any{"ref": "refs/tags/" + metadataFixtureTag, "object": obj("tag", id(0))})
			for i := range count {
				next := obj("tag", id(i+1))
				if i == count-1 {
					next = obj("commit", strings.Repeat("a", 40))
				}
				responses[metadataFixturePrefix+"/git/tags/"+id(i)] = boundaryMetadataJSON(t, map[string]any{"sha": id(i), "object": next})
			}
			tr, calls := metadataFixtureTransport(t, responses, "")
			got, err := readPublicTemplateMetadata(t.Context(), metadataFixtureRepo, metadataFixtureTag, tr)
			if count == 8 {
				if err != nil || len(got.TagObjects) != 9 || calls.Load() != 15 {
					t.Fatalf("exact eight-link boundary failed: %v calls=%d", err, calls.Load())
				}
				return
			}
			if err == nil || !reflect.DeepEqual(got, PublicTemplateMetadata{}) || calls.Load() != 9 {
				t.Fatalf("ninth tag link not refused before its lookup: %v calls=%d", err, calls.Load())
			}
		})
	}
}
func TestPublicTemplateMetadataAssetCensusBounds(t *testing.T) {
	for _, count := range []int{500, 512, 513} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			responses := metadataFixtureBuild(t, "")
			prefix := metadataFixturePrefix + "/releases/88/assets?per_page=100&page="
			var first []map[string]any
			if err := json.Unmarshal([]byte(responses[prefix+"1"]), &first); err != nil {
				t.Fatal(err)
			}
			assets := append([]map[string]any(nil), first[:7]...)
			for len(assets) < count {
				n := len(assets) + 1
				name := fmt.Sprintf("extra-%04d.txt", n)
				assets = append(assets, map[string]any{"id": n, "name": name, "size": 1, "digest": "sha256:" + strings.Repeat("d", 64), "browser_download_url": "https://github.com/" + metadataFixtureRepo + "/releases/download/" + metadataFixtureTag + "/" + name})
			}
			// 500 requires a sixth *empty* terminal page; 512 and 513 a short sixth
			// page. All are requested only by the locally constructed numeric cursor.
			for page := 1; page <= 6; page++ {
				start := min((page-1)*100, len(assets))
				end := min(start+100, len(assets))
				responses[prefix+strconv.Itoa(page)] = boundaryMetadataJSON(t, assets[start:end])
			}
			tr, calls := metadataFixtureTransport(t, responses, "")
			got, err := readPublicTemplateMetadata(t.Context(), metadataFixtureRepo, metadataFixtureTag, tr)
			if count <= 512 {
				if err != nil || len(got.Release.Assets) != count || calls.Load() != 12 {
					t.Fatalf("complete bounded census failed: %v count=%d calls=%d", err, len(got.Release.Assets), calls.Load())
				}
				return
			}
			if err == nil || !reflect.DeepEqual(got, PublicTemplateMetadata{}) || calls.Load() != 12 {
				t.Fatalf("over-bound census accepted: %v calls=%d", err, calls.Load())
			}
		})
	}
}

// Real local TLS; only the fixed API host can dial the fixture. The
// revalidation header is an explicit request, not an atomic snapshot proof.
func boundaryMetadataTransport(t *testing.T, handler http.HandlerFunc) *http.Transport {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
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
			t.Errorf("foreign metadata dial %s", address)
			return nil, errors.New("foreign fixture dial")
		}
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}
	t.Cleanup(tr.CloseIdleConnections)
	return tr
}
func TestPublicTemplateMetadataAggregateBytes(t *testing.T) {
	var calls atomic.Int32
	tr := boundaryMetadataTransport(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Cache-Control") != "no-cache" {
			t.Error("missing exact metadata revalidation request")
		}
		w.Header().Set("Content-Length", strconv.Itoa(publicMetadataMaxBody))
		// Stream one tiny JSON object followed by legal whitespace. No 32MiB
		// fixture allocation and no response data retained between requests.
		_, _ = w.Write([]byte(`{}`))
		chunk := bytes.Repeat([]byte{' '}, 64<<10)
		left := publicMetadataMaxBody - 2
		for left > 0 {
			n := min(left, len(chunk))
			if _, err := w.Write(chunk[:n]); err != nil {
				return
			}
			left -= n
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	reader := publicMetadataReader{ctx: ctx, client: &http.Client{Transport: tr}, remaining: publicMetadataMaxTotal}
	for i := range publicMetadataMaxTotal / publicMetadataMaxBody {
		v, err := reader.object("/fixture")
		if err != nil || len(v) != 0 {
			t.Fatalf("exact aggregate boundary request %d: %v", i, err)
		}
	}
	if reader.remaining != 0 || calls.Load() != 8 {
		t.Fatalf("wrong aggregate accounting: %d calls=%d", reader.remaining, calls.Load())
	}
	if _, err := reader.value("/fixture"); err == nil || calls.Load() != 8 {
		t.Fatal("over-budget metadata request reached network")
	}
}
func TestPublicTemplateMetadataInFlightCancellation(t *testing.T) {
	entered, finished := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	tr := boundaryMetadataTransport(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Cache-Control") != "no-cache" {
			t.Error("missing exact metadata revalidation request")
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(entered)
		<-r.Context().Done()
		close(finished)
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type result struct {
		metadata PublicTemplateMetadata
		err      error
	}
	done := make(chan result, 1)
	go func() {
		m, err := readPublicTemplateMetadata(ctx, metadataFixtureRepo, metadataFixtureTag, tr)
		done <- result{m, err}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("metadata response never entered")
	}
	cancel()
	select {
	case got := <-done:
		if !errors.Is(got.err, context.Canceled) || !reflect.DeepEqual(got.metadata, PublicTemplateMetadata{}) || calls.Load() != 1 {
			t.Fatalf("canceled metadata admitted: %v calls=%d", got.err, calls.Load())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled metadata reader did not return")
	}
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not close fixture request")
	}
}
