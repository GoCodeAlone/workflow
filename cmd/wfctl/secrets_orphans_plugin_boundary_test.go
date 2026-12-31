package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

type orphanBoundaryTransport363 func(*http.Request) (*http.Response, error)

func (f orphanBoundaryTransport363) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

// The real legacy command accepts a source/name and, without any registered
// provider configuration, sends bearer-authenticated REST requests. A
// provider-supplied foreign next URL and a never-ending page sequence expose
// the exact unsafe behavior with an inert transport. The corrected command
// must fail before any direct transport or provider mutation in this scope.
func TestSecretsOrphansRequiresRegisteredProviderBoundary(t *testing.T) {
	for _, tc := range []struct {
		name string
		next string
	}{
		{"foreign_continuation", "https://foreign.invalid/v2/spaces/keys?page=2"},
		{"nonterminal_page_cap", "https://api.digitalocean.com/v2/spaces/keys?per_page=200&page=2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			t.Setenv("DIGITALOCEAN_TOKEN", "synthetic-orphan-boundary-token")
			old := http.DefaultClient
			t.Cleanup(func() { http.DefaultClient = old })
			var calls, foreign, tokenForwarded int
			http.DefaultClient = &http.Client{Transport: orphanBoundaryTransport363(func(req *http.Request) (*http.Response, error) {
				calls++
				if req.Method != http.MethodGet {
					t.Error("unexpected direct provider mutation in read-only fixture")
				}
				if req.URL.Host != "api.digitalocean.com" {
					foreign++
					if req.Header.Get("Authorization") == "Bearer synthetic-orphan-boundary-token" {
						tokenForwarded++
					}
				}
				body := `{"keys":[],"links":{"pages":{"next":"` + tc.next + `"}}}`
				if tc.name == "foreign_continuation" && calls > 1 {
					body = `{"keys":[],"links":{"pages":{}}}`
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})}
			err := runSecretsListOrphans([]string{"--source", "digitalocean.spaces", "--name", "fixture-orphan"})
			if calls != 0 || foreign != 0 || tokenForwarded != 0 {
				t.Errorf("unregistered direct provider reads=%d foreign=%d credential-forwarded=%d; want zero", calls, foreign, tokenForwarded)
			}
			if err == nil {
				t.Error("missing registered provider configuration was reported as a complete census")
			}
		})
	}
}
