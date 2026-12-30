package plugincustody

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const fixtureReleaseVersion = "1.2.3"
const fixtureReleaseRepo = "example/workflow-plugin-fixture"
const fixtureRedirectPath = "/github-production-release-asset-2e65be/123/abcdef"
const fixtureSignedQuery = "opaque-test-signed-query=synthetic-sentinel&preserved=%2f%3A+~._!$'()*,:/?@"

func fixturePublicAsset(name string, body []byte) PublicReleaseAsset {
	return PublicReleaseAsset{Repository: fixtureReleaseRepo, Version: fixtureReleaseVersion,
		Name: name, URL: "https://github.com/" + fixtureReleaseRepo + "/releases/download/v" + fixtureReleaseVersion + "/" + name,
		Size: int64(len(body)), SHA256: digest(body)}
}

type fixtureAssetTransport struct {
	*http.Transport
	dials atomic.Int32
}

// Real TLS server, real HTTP transport, independently verified fixture cert.
// The test-only dial seam routes only the known release hosts to loopback;
// no synthetic fixture can contact a public or foreign destination.
func fixturePublicTLS(t *testing.T, handler http.HandlerFunc) *fixtureAssetTransport {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	transport := newPublicAssetTransport()
	transport.TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	cert := srv.Certificate()
	if len(cert.DNSNames) > 0 {
		transport.TLSClientConfig.ServerName = cert.DNSNames[0]
	} else if len(cert.IPAddresses) > 0 {
		transport.TLSClientConfig.ServerName = cert.IPAddresses[0].String()
	} else {
		t.Fatal("fixture TLS certificate has no identity")
	}
	if transport.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("fixture cannot skip TLS verification")
	}
	f := &fixtureAssetTransport{Transport: transport}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		f.dials.Add(1)
		switch address {
		case "github.com:443", "release-assets.githubusercontent.com:443", "objects.githubusercontent.com:443":
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		default:
			return nil, errors.New("fixture denied external dial")
		}
	}
	t.Cleanup(transport.CloseIdleConnections)
	return f
}

func fixtureRequireAnonymousTLS(t *testing.T, r *http.Request) {
	t.Helper()
	if r.TLS == nil || r.Method != http.MethodGet {
		t.Errorf("request not expected GET over TLS")
	}
	for _, name := range []string{"Authorization", "Cookie", "Proxy-Authorization", "Referer"} {
		if r.Header.Get(name) != "" {
			t.Errorf("unexpected request header: %s", name)
		}
	}
	if r.Header.Get("Accept-Encoding") != "identity" {
		t.Error("unexpected response encoding negotiation")
	}
}

func TestPublicAssetDirectTransportAndControls(t *testing.T) {
	// These are inert synthetic strings, never credentials.
	t.Setenv("GH_TOKEN", "synthetic-ambient-token")
	t.Setenv("GITHUB_TOKEN", "synthetic-ambient-token")
	t.Setenv("HTTPS_PROXY", "http://synthetic:sentinel@127.0.0.1:1")
	production := newPublicAssetTransport()
	defer production.CloseIdleConnections()
	if production.Proxy != nil || !production.DisableCompression || !production.DisableKeepAlives ||
		production.ResponseHeaderTimeout <= 0 || production.TLSHandshakeTimeout <= 0 || production.MaxResponseHeaderBytes <= 0 ||
		(production.TLSClientConfig != nil && production.TLSClientConfig.InsecureSkipVerify) {
		t.Fatal("production transport violates direct bounded verified-TLS contract")
	}
	for _, name := range []string{"checksums.txt", "workflow-plugin-fixture-linux-amd64.tar.gz"} {
		t.Run(name, func(t *testing.T) {
			body := []byte("synthetic public artifact bytes")
			asset := fixturePublicAsset(name, body)
			transport := fixturePublicTLS(t, func(w http.ResponseWriter, r *http.Request) {
				fixtureRequireAnonymousTLS(t, r)
				if r.Host != "github.com" || r.URL.Path != "/"+fixtureReleaseRepo+"/releases/download/v"+fixtureReleaseVersion+"/"+name || r.URL.RawQuery != "" {
					t.Error("unexpected initial asset identity")
				}
				_, _ = w.Write(body)
			})
			got, err := fetchPublicReleaseAsset(t.Context(), asset, transport)
			if err != nil || !bytes.Equal(got, body) || transport.dials.Load() != 1 {
				t.Fatalf("direct control failed: err=%v dials=%d", err, transport.dials.Load())
			}
		})
	}
}

func TestPublicAssetRejectsUntrustedTLS(t *testing.T) {
	for _, name := range []string{"untrusted fixture certificate", "wrong certificate hostname"} {
		t.Run(name, func(t *testing.T) {
			transport := fixturePublicTLS(t, func(http.ResponseWriter, *http.Request) {
				t.Error("invalid TLS identity reached HTTP handler")
			})
			switch name {
			case "untrusted fixture certificate":
				transport.TLSClientConfig.RootCAs = x509.NewCertPool()
			case "wrong certificate hostname":
				transport.TLSClientConfig.ServerName = "wrong-fixture.invalid"
			}
			asset := fixturePublicAsset("checksums.txt", []byte("synthetic"))
			got, err := fetchPublicReleaseAsset(t.Context(), asset, transport)
			if err == nil || got != nil || transport.dials.Load() != 1 {
				t.Fatalf("TLS refusal failed: err=%v dials=%d", err, transport.dials.Load())
			}
		})
	}
}

func TestPublicAssetRedirectAnonymousPositive(t *testing.T) {
	for _, host := range []string{"release-assets.githubusercontent.com", "objects.githubusercontent.com"} {
		t.Run(host, func(t *testing.T) {
			body := []byte("synthetic exact release asset")
			asset := fixturePublicAsset("workflow-plugin-fixture-linux-amd64.tar.gz", body)
			transport := fixturePublicTLS(t, func(w http.ResponseWriter, r *http.Request) {
				fixtureRequireAnonymousTLS(t, r)
				switch r.Host {
				case "github.com":
					w.Header().Add("Set-Cookie", "synthetic-cookie=sentinel; Secure")
					w.Header().Set("Location", "https://"+host+fixtureRedirectPath+"?"+fixtureSignedQuery)
					w.WriteHeader(http.StatusFound)
				case host:
					if r.URL.Path != fixtureRedirectPath || r.URL.RawQuery != fixtureSignedQuery {
						t.Error("signed redirect identity changed")
					}
					_, _ = w.Write(body)
				default:
					t.Error("unexpected request host")
				}
			})
			got, err := fetchPublicReleaseAsset(t.Context(), asset, transport)
			if err != nil || !bytes.Equal(got, body) || transport.dials.Load() != 2 {
				t.Fatalf("redirect control failed: err=%v dials=%d", err, transport.dials.Load())
			}
		})
	}
}

func TestPublicAssetRejectsInvalidIdentityBeforeDial(t *testing.T) {
	body := []byte("synthetic")
	asset := fixturePublicAsset("checksums.txt", body)
	cases := map[string]func(*PublicReleaseAsset){
		"foreign URL": func(a *PublicReleaseAsset) { a.URL = strings.Replace(a.URL, "github.com", "example.invalid", 1) },
		"scheme":      func(a *PublicReleaseAsset) { a.URL = strings.Replace(a.URL, "https", "http", 1) },
		"userinfo": func(a *PublicReleaseAsset) {
			a.URL = strings.Replace(a.URL, "github.com", "synthetic:sentinel@github.com", 1)
		},
		"port":                func(a *PublicReleaseAsset) { a.URL = strings.Replace(a.URL, "github.com", "github.com:443", 1) },
		"query":               func(a *PublicReleaseAsset) { a.URL += "?sentinel=secret" },
		"fragment":            func(a *PublicReleaseAsset) { a.URL += "#sentinel" },
		"URL alias":           func(a *PublicReleaseAsset) { a.URL = strings.Replace(a.URL, "checksums.txt", "%63hecksums.txt", 1) },
		"foreign repo":        func(a *PublicReleaseAsset) { a.Repository = "example/other" },
		"bad repo":            func(a *PublicReleaseAsset) { a.Repository = "../other" },
		"mutable version":     func(a *PublicReleaseAsset) { a.Version = "latest" },
		"prerelease":          func(a *PublicReleaseAsset) { a.Version = "1.2.3-beta" },
		"zero version":        func(a *PublicReleaseAsset) { a.Version = "0.0.0" },
		"unsupported asset":   func(a *PublicReleaseAsset) { a.Name = "fixture.zip" },
		"noncanonical digest": func(a *PublicReleaseAsset) { a.SHA256 = "sha256:" + strings.Repeat("A", 64) },
		"zero size":           func(a *PublicReleaseAsset) { a.Size = 0 },
		"oversize checksum":   func(a *PublicReleaseAsset) { a.Size = publicChecksumMaxBytes + 1 },
		"oversize archive": func(a *PublicReleaseAsset) {
			*a = fixturePublicAsset("fixture.tar.gz", body)
			a.Size = publicArchiveMaxBytes + 1
		},
		"oversize asset name": func(a *PublicReleaseAsset) { a.Name = strings.Repeat("a", publicAssetNameMaxBytes) + ".tar.gz" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			target := asset
			mutate(&target)
			transport := fixturePublicTLS(t, func(http.ResponseWriter, *http.Request) { t.Error("invalid identity reached network") })
			got, err := fetchPublicReleaseAsset(t.Context(), target, transport)
			if err == nil || got != nil || transport.dials.Load() != 0 || strings.Contains(err.Error(), "sentinel") {
				t.Fatalf("identity refusal failed: error=%v dials=%d", err, transport.dials.Load())
			}
		})
	}
}

func TestPublicAssetRejectsRedirectBeforeForeignDial(t *testing.T) {
	valid := "https://release-assets.githubusercontent.com" + fixtureRedirectPath + "?" + fixtureSignedQuery
	cases := map[string][]string{
		"foreign host":         {strings.Replace(valid, "release-assets.githubusercontent.com", "example.invalid", 1)},
		"downgrade":            {strings.Replace(valid, "https", "http", 1)},
		"explicit port":        {strings.Replace(valid, ".com/", ".com:443/", 1)},
		"userinfo":             {strings.Replace(valid, "release-assets", "sentinel@release-assets", 1)},
		"fragment":             {valid + "#sentinel"},
		"empty fragment":       {valid + "#"},
		"invalid query escape": {valid + "%"},
		"raw query space":      {valid + " a"},
		"raw query tab":        {valid + "\ta"},
		"raw query nonASCII":   {valid + "é"},
		"raw query backslash":  {valid + "\\a"},
		"raw query bracket":    {valid + "[a]"},
		"raw query braces":     {valid + "{a}"},
		"raw query pipe":       {valid + "|a"},
		"raw query quote":      {valid + "\"a"},
		"raw query angle":      {valid + "<a>"},
		"raw query caret":      {valid + "^a"},
		"raw query backtick":   {valid + "`a"},
		"raw query semicolon":  {valid + ";a"},
		"empty pairs":          {strings.Split(valid, "?")[0] + "?&&"},
		"only empty keys":      {strings.Split(valid, "?")[0] + "?=sentinel&="},
		"relative":             {fixtureRedirectPath + "?" + fixtureSignedQuery},
		"wrong path":           {strings.Replace(valid, fixtureRedirectPath, "/other/asset", 1)},
		"encoded slash":        {strings.Replace(valid, "/123/", "/%2F123/", 1)},
		"path traversal":       {strings.Replace(valid, "/123/", "/../123/", 1)},
		"no signed query":      {strings.Split(valid, "?")[0]},
		"duplicate Location":   {valid, valid},
		"no Location":          {},
	}
	for name, locations := range cases {
		t.Run(name, func(t *testing.T) {
			transport := fixturePublicTLS(t, func(w http.ResponseWriter, r *http.Request) {
				fixtureRequireAnonymousTLS(t, r)
				if r.Host != "github.com" {
					t.Error("unapproved redirect executed")
				}
				for _, location := range locations {
					w.Header().Add("Location", location)
				}
				w.WriteHeader(http.StatusFound)
			})
			asset := fixturePublicAsset("checksums.txt", []byte("synthetic"))
			got, err := fetchPublicReleaseAsset(t.Context(), asset, transport)
			if err == nil || got != nil || transport.dials.Load() != 1 || strings.Contains(err.Error(), "sentinel") {
				t.Fatalf("redirect refusal failed: err=%v dials=%d", err, transport.dials.Load())
			}
		})
	}
	t.Run("second redirect", func(t *testing.T) {
		transport := fixturePublicTLS(t, func(w http.ResponseWriter, r *http.Request) {
			fixtureRequireAnonymousTLS(t, r)
			w.Header().Set("Location", valid)
			w.WriteHeader(http.StatusFound)
		})
		got, err := fetchPublicReleaseAsset(t.Context(), fixturePublicAsset("checksums.txt", []byte("synthetic")), transport)
		if err == nil || got != nil || transport.dials.Load() != 2 {
			t.Fatalf("second redirect was not refused: err=%v dials=%d", err, transport.dials.Load())
		}
	})
}

func TestPublicAssetBodyAndDigestRefusals(t *testing.T) {
	body := []byte("synthetic exact bytes")
	asset := fixturePublicAsset("fixture.tar.gz", body)
	cases := map[string]http.HandlerFunc{
		"denied": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "sentinel-secret")
		},
		"not found": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) },
		"partial status": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(body)
		},
		"failed server": func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"encoded response": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(body)
		},
		"duplicate encoding": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Add("Content-Encoding", "identity")
			w.Header().Add("Content-Encoding", "identity")
			_, _ = w.Write(body)
		},
		"length mismatch": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)+1))
			_, _ = w.Write(body)
		},
		"truncated declared body": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = w.Write(body[:len(body)-1])
		},
		"oversize chunked body": func(w http.ResponseWriter, _ *http.Request) {
			w.(http.Flusher).Flush()
			_, _ = w.Write(append(bytes.Clone(body), 1))
		},
		"undersize chunked body": func(w http.ResponseWriter, _ *http.Request) {
			w.(http.Flusher).Flush()
			_, _ = w.Write(body[:len(body)-1])
		},
		"same size wrong digest": func(w http.ResponseWriter, _ *http.Request) {
			wrong := bytes.Clone(body)
			wrong[0] ^= 1
			_, _ = w.Write(wrong)
		},
	}
	for name, handler := range cases {
		t.Run(name, func(t *testing.T) {
			transport := fixturePublicTLS(t, func(w http.ResponseWriter, r *http.Request) { fixtureRequireAnonymousTLS(t, r); handler(w, r) })
			data, err := fetchPublicReleaseAsset(t.Context(), asset, transport)
			if err == nil || data != nil || strings.Contains(err.Error(), "sentinel") || transport.dials.Load() != 1 {
				t.Fatalf("invalid body admitted: err=%v dials=%d", err, transport.dials.Load())
			}
		})
	}
	t.Run("exact chunked length", func(t *testing.T) {
		transport := fixturePublicTLS(t, func(w http.ResponseWriter, r *http.Request) {
			fixtureRequireAnonymousTLS(t, r)
			w.(http.Flusher).Flush()
			_, _ = w.Write(body)
		})
		data, err := fetchPublicReleaseAsset(t.Context(), asset, transport)
		if err != nil || !bytes.Equal(data, body) {
			t.Fatalf("bounded chunked exact response refused: %v", err)
		}
	})
}

type fixtureRoundTrip func(*http.Request) (*http.Response, error)

func (f fixtureRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type fixtureCloseFailure struct{ io.ReadCloser }

func (b fixtureCloseFailure) Close() error {
	_ = b.ReadCloser.Close()
	return errors.New("synthetic-secret-close-error")
}

type fixtureFinalReadFailure struct {
	io.ReadCloser
	left int
}

func (b *fixtureFinalReadFailure) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.left -= n
	if n > 0 && b.left == 0 {
		return n, errors.New("synthetic-secret-final-read-error")
	}
	return n, err
}

func TestPublicAssetTerminalTransportAuthority(t *testing.T) {
	body := []byte("synthetic matching body")
	asset := fixturePublicAsset("checksums.txt", body)
	for _, mode := range []string{"close", "final read", "redirect close"} {
		t.Run(mode, func(t *testing.T) {
			transport := fixturePublicTLS(t, func(w http.ResponseWriter, r *http.Request) {
				fixtureRequireAnonymousTLS(t, r)
				if mode == "redirect close" {
					w.Header().Set("Location", "https://release-assets.githubusercontent.com"+fixtureRedirectPath+"?"+fixtureSignedQuery)
					w.WriteHeader(http.StatusFound)
					return
				}
				_, _ = w.Write(body)
			})
			wrapped := fixtureRoundTrip(func(req *http.Request) (*http.Response, error) {
				resp, err := transport.RoundTrip(req)
				if err != nil {
					return resp, err
				}
				if mode == "final read" {
					resp.Body = &fixtureFinalReadFailure{resp.Body, len(body)}
				} else {
					resp.Body = fixtureCloseFailure{resp.Body}
				}
				return resp, nil
			})
			data, err := fetchPublicReleaseAsset(t.Context(), asset, wrapped)
			if err == nil || data != nil || strings.Contains(err.Error(), "synthetic-secret") || transport.dials.Load() != 1 {
				t.Fatalf("failed transport admitted: err=%v dials=%d", err, transport.dials.Load())
			}
		})
	}
	t.Run("request failure redacted", func(t *testing.T) {
		transport := fixtureRoundTrip(func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("synthetic-secret URL %s", fixtureSignedQuery)
		})
		if data, err := fetchPublicReleaseAsset(t.Context(), asset, transport); err == nil || data != nil || strings.Contains(err.Error(), "synthetic-secret") || strings.Contains(err.Error(), fixtureSignedQuery) {
			t.Fatalf("request error leaked or was admitted: %v", err)
		}
	})
}

func TestPublicAssetCancellation(t *testing.T) {
	asset := fixturePublicAsset("checksums.txt", []byte("synthetic"))
	started := make(chan struct{})
	transport := fixturePublicTLS(t, func(w http.ResponseWriter, r *http.Request) {
		fixtureRequireAnonymousTLS(t, r)
		close(started)
		<-r.Context().Done()
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := fetchPublicReleaseAsset(ctx, asset, transport); done <- err }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("fixture request did not enter TLS handler")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled transport error=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled fixture request did not return")
	}
	if data, err := fetchPublicReleaseAsset(ctx, asset, transport); !errors.Is(err, context.Canceled) || data != nil || transport.dials.Load() != 1 {
		t.Fatalf("pre-cancel reached transport: err=%v dials=%d", err, transport.dials.Load())
	}
}
