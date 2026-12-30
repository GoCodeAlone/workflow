package plugincustody

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"
)

// PublicReleaseAsset is exact already-resolved public release metadata.
// FetchPublicReleaseAsset does not independently authorize the release,
// discover assets or select a full-plugin role. In particular, a matching
// checksum and a valid tar.gz name do not establish that role.
type PublicReleaseAsset struct {
	Repository string
	Version    string
	Name       string
	URL        string
	Size       int64
	SHA256     string
}

const (
	publicChecksumMaxBytes    = 1 << 20
	publicArchiveMaxBytes     = 64 << 20
	publicAssetNameMaxBytes   = 256
	publicAssetRequestTimeout = 30 * time.Second
)

func publicAssetValid(asset PublicReleaseAsset) bool {
	if len(asset.Repository) > maxTemplateRepositoryBytes || len(asset.Version) > maxTemplateVersionBytes ||
		len(asset.Name) > publicAssetNameMaxBytes || !validRepo(asset.Repository) ||
		!stableVersion.MatchString(asset.Version) || asset.Version == "0.0.0" ||
		!repoPart.MatchString(asset.Name) || asset.Name == "." || asset.Name == ".." ||
		!canonicalDigest(asset.SHA256) || asset.Size <= 0 {
		return false
	}
	switch {
	case asset.Name == "checksums.txt":
		if asset.Size > publicChecksumMaxBytes {
			return false
		}
	case strings.HasSuffix(asset.Name, ".tar.gz"):
		if asset.Size > publicArchiveMaxBytes {
			return false
		}
	default:
		return false
	}
	// Literal equality deliberately refuses proxy/credential/query/fragment/
	// escaped alias URLs, even when a URL parser could normalize them.
	return asset.URL == "https://github.com/"+asset.Repository+"/releases/download/v"+asset.Version+"/"+asset.Name
}

// A fresh dedicated transport deliberately does not clone DefaultTransport:
// the latter can pick up ambient HTTP(S)_PROXY settings or caller mutations.
// The default TLS verification path, trusted system DNS and system roots
// remain in effect; this is not a hostile-DNS defense.
func newPublicAssetTransport() *http.Transport {
	return &http.Transport{
		DialContext:            (&net.Dialer{Timeout: 8 * time.Second}).DialContext,
		TLSHandshakeTimeout:    8 * time.Second,
		ResponseHeaderTimeout:  10 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		DisableCompression:     true,
		DisableKeepAlives:      true,
	}
}

// FetchPublicReleaseAsset reads one bounded, exact public artifact into
// verifier-owned memory. The caller must still check release/role/source/
// checksum authority across the complete selected platform set. No extraction,
// execution, ambient token/cookie, or default client/proxy is used.
func FetchPublicReleaseAsset(ctx context.Context, asset PublicReleaseAsset) ([]byte, error) {
	transport := newPublicAssetTransport()
	defer transport.CloseIdleConnections()
	return fetchPublicReleaseAsset(ctx, asset, transport)
}

var releaseRedirectPathPrefix = regexp.MustCompile(`^github-production-release-asset(?:-[A-Za-z0-9]+)?$`)

// Only a single HTTPS redirect supplied by GitHub's exact release URL is
// permitted, to the explicit public release-storage hosts and path family.
// The bounded query is opaque; syntax is checked but its signature authority
// is not established here. Never echo it or forward request headers.
func publicReleaseRedirect(location string) (*url.URL, error) {
	if len(location) > 16<<10 || strings.Contains(location, "#") {
		return nil, errors.New("public release asset redirect too long")
	}
	u, err := url.Parse(location)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil ||
		(u.Host != "release-assets.githubusercontent.com" && u.Host != "objects.githubusercontent.com") ||
		u.Fragment != "" || u.RawFragment != "" || u.RawPath != "" || u.EscapedPath() != u.Path ||
		!strings.HasPrefix(u.Path, "/") || path.Clean(u.Path) != u.Path ||
		u.RawQuery == "" || len(u.RawQuery) > 8<<10 {
		return nil, errors.New("unapproved public release asset redirect")
	}
	// ParseQuery alone accepts raw bytes outside the RFC 3986 query alphabet.
	// Keep the raw bytes opaque and unchanged, but refuse invalid syntax.
	for i := range len(u.RawQuery) {
		c := u.RawQuery[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || strings.ContainsRune("-._~!$&'()*+,;=:/?@%", rune(c)) {
			continue
		}
		return nil, errors.New("unapproved public release asset redirect query")
	}
	values, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return nil, errors.New("unapproved public release asset redirect query")
	}
	nonemptyKey := false
	for k := range values {
		if k != "" {
			nonemptyKey = true
			break
		}
	}
	if !nonemptyKey {
		return nil, errors.New("unapproved public release asset redirect query")
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) < 3 || !releaseRedirectPathPrefix.MatchString(parts[0]) {
		return nil, errors.New("unapproved public release asset redirect path")
	}
	for _, segment := range parts[1:] {
		if !repoPart.MatchString(segment) || segment == "." || segment == ".." {
			return nil, errors.New("unapproved public release asset redirect path")
		}
	}
	return u, nil
}

func publicAssetRedirectStatus(status int) bool {
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

// Use the unexported transport seam for deterministic loopback TLS tests.
// Production calls always use the fresh direct transport above.
func fetchPublicReleaseAsset(ctx context.Context, asset PublicReleaseAsset, transport http.RoundTripper) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if transport == nil || !publicAssetValid(asset) {
		return nil, errors.New("invalid public release asset identity")
	}
	ctx, cancel := context.WithTimeout(ctx, publicAssetRequestTimeout)
	defer cancel()
	client := &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       publicAssetRequestTimeout,
	}
	endpoint := asset.URL
	for hop := 0; hop < 2; hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, errors.New("public release asset request invalid")
		}
		req.Header.Set("Accept-Encoding", "identity")
		req.Header.Set("Accept", "application/octet-stream")
		// Requests are created afresh on redirect. There is no Jar and no
		// Referer, Authorization, Cookie or Proxy-Authorization propagation.
		resp, err := client.Do(req)
		if err != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// A url.Error may contain the signed redirect query or injected
			// transport error body. Do not return it to terminal logs.
			return nil, errors.New("public release asset request failed")
		}
		if resp.Body == nil {
			return nil, errors.New("public release asset response missing body")
		}
		if publicAssetRedirectStatus(resp.StatusCode) {
			locations := resp.Header.Values("Location")
			closeErr := resp.Body.Close()
			if hop != 0 || len(locations) != 1 || closeErr != nil {
				return nil, errors.New("public release asset redirect refused")
			}
			next, err := publicReleaseRedirect(locations[0])
			if err != nil {
				return nil, err
			}
			endpoint = next.String()
			continue
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("public release asset HTTP status %d", resp.StatusCode)
		}
		enc := resp.Header.Values("Content-Encoding")
		if resp.Uncompressed || (len(enc) > 0 && (len(enc) != 1 || enc[0] != "identity")) ||
			(resp.ContentLength < -1 || (resp.ContentLength >= 0 && resp.ContentLength != asset.Size)) {
			_ = resp.Body.Close()
			return nil, errors.New("public release asset response encoding or length mismatch")
		}
		data, readErr := readOwnedArchive(contextReader{ctx, resp.Body}, asset.Size)
		closeErr := resp.Body.Close()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if readErr != nil || closeErr != nil {
			return nil, errors.New("public release asset read or close failed")
		}
		if digest(data) != asset.SHA256 {
			return nil, errors.New("public release asset digest mismatch")
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return data, nil
	}
	return nil, errors.New("public release asset redirect exhausted")
}
