// Package signedcallback implements the versioned, provider-neutral canonical
// HTTP callback signing and verification contract (v1).
//
// This package intentionally depends only on the Go standard library so any
// Go service, plugin, or consumer can adopt the exact v1 wire contract without
// pulling in the Workflow engine, HTTP framework, or database dependencies.
//
// # Wire Contract (v1)
//
// Requests carry four single-value HTTP headers (defaulting to the existing
// v1 WFCompute-* wire header names for backwards compatibility):
//
//   - WFCompute-Key-Id: non-empty opaque key selector
//   - WFCompute-Timestamp: RFC3339 / RFC3339Nano timestamp (UTC when signed)
//   - WFCompute-Nonce: unique per-request nonce (32 lowercase hex chars when signed)
//   - WFCompute-Signature: standard base64-encoded 32-byte HMAC-SHA256 digest
//
// The canonical signing input is six newline-delimited ("\n") fields:
//
//	v1
//	<RAW_HTTP_METHOD>
//	<RAW_REQUEST_URI>
//	<LOWERCASE_HEX_SHA256(RAW_BODY)>
//	<RAW_TIMESTAMP_HEADER>
//	<RAW_NONCE_HEADER>
//
// # Consumer Security Boundaries
//
// By design of the v1 wire contract, the key ID header is an untrusted lookup
// selector and is NOT included inside the v1 MAC canonical fields. Callers MUST:
//
//  1. Map each key ID in KeyResolver to a single authorized
//     scope with distinct high-entropy key material (never alias one secret
//     across distinct authorities).
//  2. Validate domain payload bindings (tenant, client, resource IDs)
//     against the resolved key scope after MAC verification succeeds.
//  3. Own durable nonce replay detection and idempotent retry handling at the
//     application/database boundary.
//  4. Process only the returned VerifiedCallback metadata and Body after
//     verification; do not reread a different request body or raw header value.
package signedcallback

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

const (
	// VersionV1 identifies the v1 canonical callback envelope.
	VersionV1 = "v1"

	// DefaultHeaderKeyID is the default v1 key identifier HTTP header.
	DefaultHeaderKeyID = "WFCompute-Key-Id"
	// DefaultHeaderTimestamp is the default v1 timestamp HTTP header.
	DefaultHeaderTimestamp = "WFCompute-Timestamp"
	// DefaultHeaderNonce is the default v1 nonce HTTP header.
	DefaultHeaderNonce = "WFCompute-Nonce"
	// DefaultHeaderSignature is the default v1 HMAC-SHA256 signature HTTP header.
	DefaultHeaderSignature = "WFCompute-Signature"

	// DefaultMaxSkew is the default allowed clock skew (±5 minutes).
	DefaultMaxSkew = 5 * time.Minute

	// DefaultMaxBodyBytes is the default bounded raw body limit (1 MiB).
	DefaultMaxBodyBytes int64 = 1 << 20

	// DefaultMaxTimestampLength bounds raw timestamp header strings.
	DefaultMaxTimestampLength = 40

	// MaxNonceLength bounds raw nonce header strings.
	MaxNonceLength = 128

	// StrictHexNonceLength is the exact length of a 16-byte lowercase hex nonce.
	StrictHexNonceLength = 32

	// SignatureBase64Length is the exact standard base64 length of a 32-byte SHA-256 MAC.
	SignatureBase64Length = 44
)

// Typed opaque sentinel errors returned by SignRequest, VerifyRequest, and
// VerifyHeaderAndBody. Errors never include secrets, expected digests,
// canonical signing strings, or raw request payloads.
var (
	ErrInvalidConfig    = errors.New("signedcallback: invalid configuration")
	ErrMissingHeader    = errors.New("signedcallback: missing required header")
	ErrDuplicateHeader  = errors.New("signedcallback: duplicate required header")
	ErrMalformedHeader  = errors.New("signedcallback: malformed header")
	ErrTimestampSkew    = errors.New("signedcallback: timestamp outside allowed skew")
	ErrMethodMismatch   = errors.New("signedcallback: HTTP method mismatch")
	ErrURIMismatch      = errors.New("signedcallback: request URI mismatch")
	ErrBodyTooLarge     = errors.New("signedcallback: request body exceeds maximum size")
	ErrUnknownKey       = errors.New("signedcallback: unknown or unauthorized key")
	ErrInvalidSignature = errors.New("signedcallback: signature verification failed")
	ErrRandomSource     = errors.New("signedcallback: random nonce generation failed")
)

// HeaderConfig defines the four HTTP header names used for the v1 envelope.
type HeaderConfig struct {
	KeyID     string
	Timestamp string
	Nonce     string
	Signature string
}

// DefaultHeaders returns the canonical v1 wire header names (WFCompute-*).
func DefaultHeaders() HeaderConfig {
	return HeaderConfig{
		KeyID:     DefaultHeaderKeyID,
		Timestamp: DefaultHeaderTimestamp,
		Nonce:     DefaultHeaderNonce,
		Signature: DefaultHeaderSignature,
	}
}

// HeadersWithPrefix returns a HeaderConfig with the given prefix applied to
// Key-Id, Timestamp, Nonce, and Signature (e.g. "WFCompute-" yields DefaultHeaders).
func HeadersWithPrefix(prefix string) HeaderConfig {
	return HeaderConfig{
		KeyID:     prefix + "Key-Id",
		Timestamp: prefix + "Timestamp",
		Nonce:     prefix + "Nonce",
		Signature: prefix + "Signature",
	}
}

func (h HeaderConfig) validate() error {
	names := []string{h.KeyID, h.Timestamp, h.Nonce, h.Signature}
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if !validHeaderName(name) {
			return fmt.Errorf("%w: invalid header name", ErrInvalidConfig)
		}
		canon := http.CanonicalHeaderKey(name)
		if _, dup := seen[canon]; dup {
			return fmt.Errorf("%w: duplicate configured header name %q", ErrInvalidConfig, canon)
		}
		seen[canon] = struct{}{}
	}
	return nil
}

// KeyResolver resolves the active HMAC secret bytes for an untrusted keyID.
// Returning a non-nil error or an empty slice causes verification to fail
// closed with ErrUnknownKey.
type KeyResolver func(ctx context.Context, keyID string) (secret []byte, err error)

// VerifiedCallback holds the verified envelope metadata and a defensive copy
// of the exact raw body bytes produced by VerifyRequest or VerifyHeaderAndBody.
// Consumers must process Body as the authenticated payload and treat it as
// read-only; later mutations are not covered by the original verification.
type VerifiedCallback struct {
	Version      string
	KeyID        string
	Timestamp    time.Time
	RawTimestamp string
	Nonce        string
	Method       string
	RequestURI   string
	BodySHA256   string
	Body         []byte
}

// BodyDigestHex returns the lowercase hexadecimal SHA-256 digest of body.
func BodyDigestHex(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// CanonicalStringV1 constructs the exact v1 canonical signing string:
//
//	v1\n<method>\n<requestURI>\n<hex(sha256(body))>\n<timestamp>\n<nonce>
//
// All fields must be non-empty and free of CR/LF characters so canonical
// boundaries cannot be injected.
func CanonicalStringV1(method, requestURI string, body []byte, timestamp, nonce string) (string, error) {
	if method == "" || requestURI == "" || timestamp == "" || nonce == "" {
		return "", fmt.Errorf("%w: canonical fields must be non-empty", ErrMalformedHeader)
	}
	if hasLineBreak(method) || hasLineBreak(requestURI) || hasLineBreak(timestamp) || hasLineBreak(nonce) {
		return "", fmt.Errorf("%w: canonical fields must not contain line breaks", ErrMalformedHeader)
	}
	return strings.Join([]string{
		VersionV1,
		method,
		requestURI,
		BodyDigestHex(body),
		timestamp,
		nonce,
	}, "\n"), nil
}

// ComputeSignatureV1 computes the standard base64-encoded HMAC-SHA256
// signature over the v1 canonical string.
func ComputeSignatureV1(method, requestURI string, body []byte, timestamp, nonce string, secret []byte) (string, error) {
	if len(secret) == 0 {
		return "", fmt.Errorf("%w: signing secret must be non-empty", ErrInvalidConfig)
	}
	base, err := CanonicalStringV1(method, requestURI, body, timestamp, nonce)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(base))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}

type signConfig struct {
	headers    HeaderConfig
	now        func() time.Time
	randReader io.Reader
	nonceGen   func() (string, error)
}

// SignOption customizes SignRequest.
type SignOption func(*signConfig)

// WithSignHeaders overrides the HTTP header names written by SignRequest.
func WithSignHeaders(h HeaderConfig) SignOption {
	return func(c *signConfig) {
		c.headers = h
	}
}

// WithSignClock overrides the clock used by SignRequest (defaults to time.Now).
func WithSignClock(now func() time.Time) SignOption {
	return func(c *signConfig) {
		c.now = now
	}
}

// WithSignRandReader overrides the CSPRNG reader used for default 16-byte hex
// nonce generation (defaults to crypto/rand.Reader).
func WithSignRandReader(r io.Reader) SignOption {
	return func(c *signConfig) {
		c.randReader = r
	}
}

// WithSignNonceGenerator overrides nonce generation (primarily for deterministic
// golden vector tests). Returning an empty string or error fails closed.
func WithSignNonceGenerator(fn func() (string, error)) SignOption {
	return func(c *signConfig) {
		c.nonceGen = fn
	}
}

// SignRequest populates the four v1 callback signature headers on req using
// the exact raw req.Method, req.URL.RequestURI(), and body bytes. Existing
// signature headers (including raw case aliases) are replaced with one value;
// unrelated headers are preserved.
//
// SignRequest fails closed if required inputs are missing or if random nonce
// generation fails; it never falls back to predictable timestamps for nonces.
func SignRequest(req *http.Request, body []byte, keyID string, secret []byte, opts ...SignOption) error {
	if req == nil || req.URL == nil {
		return fmt.Errorf("%w: request and URL are required", ErrInvalidConfig)
	}
	if req.Method == "" || hasLineBreak(req.Method) {
		return fmt.Errorf("%w: valid HTTP method is required", ErrInvalidConfig)
	}
	requestURI := req.URL.RequestURI()
	if requestURI == "" || hasLineBreak(requestURI) {
		return fmt.Errorf("%w: valid request URI is required", ErrInvalidConfig)
	}
	if keyID == "" || hasLineBreak(keyID) {
		return fmt.Errorf("%w: valid key ID is required", ErrInvalidConfig)
	}
	if len(secret) == 0 {
		return fmt.Errorf("%w: signing secret must be non-empty", ErrInvalidConfig)
	}

	cfg := signConfig{
		headers:    DefaultHeaders(),
		now:        time.Now,
		randReader: rand.Reader,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if err := cfg.headers.validate(); err != nil {
		return err
	}
	if cfg.now == nil {
		return fmt.Errorf("%w: clock function must be non-nil", ErrInvalidConfig)
	}

	var nonce string
	var err error
	if cfg.nonceGen != nil {
		nonce, err = cfg.nonceGen()
		if err != nil {
			return fmt.Errorf("%w: custom nonce generator failed", ErrRandomSource)
		}
	} else {
		if cfg.randReader == nil {
			return fmt.Errorf("%w: random reader must be non-nil", ErrInvalidConfig)
		}
		var buf [16]byte
		if _, err := io.ReadFull(cfg.randReader, buf[:]); err != nil {
			return fmt.Errorf("%w: unable to read random bytes", ErrRandomSource)
		}
		nonce = hex.EncodeToString(buf[:])
	}
	if nonce == "" || len(nonce) > MaxNonceLength || hasLineBreak(nonce) {
		return fmt.Errorf("%w: generated nonce is invalid", ErrRandomSource)
	}

	timestamp := cfg.now().UTC().Format(time.RFC3339Nano)
	sig, err := ComputeSignatureV1(req.Method, requestURI, body, timestamp, nonce, secret)
	if err != nil {
		return err
	}

	if req.Header == nil {
		req.Header = make(http.Header)
	}
	setSingleHeader(req.Header, cfg.headers.KeyID, keyID)
	setSingleHeader(req.Header, cfg.headers.Timestamp, timestamp)
	setSingleHeader(req.Header, cfg.headers.Nonce, nonce)
	setSingleHeader(req.Header, cfg.headers.Signature, sig)
	return nil
}

type verifyConfig struct {
	headers            HeaderConfig
	now                func() time.Time
	maxSkew            time.Duration
	maxSkewSet         bool
	maxBodyBytes       int64
	maxBodyBytesSet    bool
	maxTimestampLength int
	expectedMethod     string
	expectedURI        string
	strictHexNonce     bool
}

// VerifyOption customizes VerifyRequest and VerifyHeaderAndBody.
type VerifyOption func(*verifyConfig)

// WithVerifyHeaders overrides the HTTP header names inspected during verification.
func WithVerifyHeaders(h HeaderConfig) VerifyOption {
	return func(c *verifyConfig) {
		c.headers = h
	}
}

// WithVerifyClock overrides the clock used for timestamp skew verification.
func WithVerifyClock(now func() time.Time) VerifyOption {
	return func(c *verifyConfig) {
		c.now = now
	}
}

// WithMaxSkew overrides the allowed clock skew window (defaults to DefaultMaxSkew).
// Negative durations are rejected with ErrInvalidConfig.
func WithMaxSkew(d time.Duration) VerifyOption {
	return func(c *verifyConfig) {
		c.maxSkew = d
		c.maxSkewSet = true
	}
}

// WithMaxBodyBytes overrides the maximum accepted raw body size in bytes
// (defaults to DefaultMaxBodyBytes = 1 MiB). Non-positive values fail closed.
func WithMaxBodyBytes(n int64) VerifyOption {
	return func(c *verifyConfig) {
		c.maxBodyBytes = n
		c.maxBodyBytesSet = true
	}
}

// WithMaxTimestampLength overrides the maximum accepted timestamp header length
// (defaults to DefaultMaxTimestampLength = 40). Non-positive values fail closed.
func WithMaxTimestampLength(n int) VerifyOption {
	return func(c *verifyConfig) {
		c.maxTimestampLength = n
	}
}

// WithExpectedMethod requires the raw HTTP method to equal method exactly.
func WithExpectedMethod(method string) VerifyOption {
	return func(c *verifyConfig) {
		c.expectedMethod = method
	}
}

// WithExpectedURI requires the raw request URI (path + optional raw query) to
// equal uri exactly.
func WithExpectedURI(uri string) VerifyOption {
	return func(c *verifyConfig) {
		c.expectedURI = uri
	}
}

// WithStrictHexNonce requires the nonce header to be exactly 32 lowercase
// hexadecimal characters (matching the 16-byte CSPRNG signer).
func WithStrictHexNonce(strict bool) VerifyOption {
	return func(c *verifyConfig) {
		c.strictHexNonce = strict
	}
}

func resolveVerifyConfig(opts []VerifyOption) (verifyConfig, error) {
	cfg := verifyConfig{
		headers:            DefaultHeaders(),
		now:                time.Now,
		maxSkew:            DefaultMaxSkew,
		maxBodyBytes:       DefaultMaxBodyBytes,
		maxTimestampLength: DefaultMaxTimestampLength,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if err := cfg.headers.validate(); err != nil {
		return verifyConfig{}, err
	}
	if cfg.now == nil {
		return verifyConfig{}, fmt.Errorf("%w: clock function must be non-nil", ErrInvalidConfig)
	}
	if cfg.maxSkewSet && cfg.maxSkew < 0 {
		return verifyConfig{}, fmt.Errorf("%w: max skew must be non-negative", ErrInvalidConfig)
	}
	if cfg.maxBodyBytesSet && cfg.maxBodyBytes <= 0 {
		return verifyConfig{}, fmt.Errorf("%w: max body bytes must be positive", ErrInvalidConfig)
	}
	if cfg.maxTimestampLength <= 0 {
		return verifyConfig{}, fmt.Errorf("%w: max timestamp length must be positive", ErrInvalidConfig)
	}
	return cfg, nil
}

// VerifyRequest reads req.Body up to the configured maxBodyBytes limit and
// verifies the v1 canonical callback envelope using the exact raw req.Method,
// req.URL.RequestURI(), and req.Header values.
//
// VerifyRequest consumes req.Body when it reads the request; it does not rewind,
// replace, or close it. After successful verification, process only the
// returned VerifiedCallback.Body, not req.Body or a reconstructed payload.
// VerifyRequest never consults query parameters or body fields as header
// fallbacks and never includes secrets or payload content in returned errors.
func VerifyRequest(req *http.Request, resolveKey KeyResolver, opts ...VerifyOption) (*VerifiedCallback, error) {
	if req == nil || req.URL == nil {
		return nil, fmt.Errorf("%w: request and URL are required", ErrInvalidConfig)
	}
	if resolveKey == nil {
		return nil, fmt.Errorf("%w: key resolver is required", ErrInvalidConfig)
	}
	cfg, err := resolveVerifyConfig(opts)
	if err != nil {
		return nil, err
	}
	if req.ContentLength > cfg.maxBodyBytes {
		return nil, ErrBodyTooLarge
	}

	var body []byte
	if req.Body != nil {
		limit := cfg.maxBodyBytes
		if limit < math.MaxInt64 {
			limit++
		}
		limited := io.LimitReader(req.Body, limit)
		body, err = io.ReadAll(limited)
		if err != nil {
			return nil, fmt.Errorf("%w: unable to read request body", ErrMalformedHeader)
		}
		if int64(len(body)) > cfg.maxBodyBytes {
			return nil, ErrBodyTooLarge
		}
	}

	return verifyWithConfig(req.Context(), req.Header, req.Method, req.URL.RequestURI(), body, resolveKey, cfg)
}

// VerifyHeaderAndBody verifies a v1 canonical callback envelope from already
// bounded raw HTTP headers, raw method, raw request URI, and raw body bytes.
// On success it returns a defensive copy of the verified body. Callers must
// process that copy rather than reread or reconstruct the payload.
func VerifyHeaderAndBody(
	ctx context.Context,
	hdr http.Header,
	method string,
	requestURI string,
	body []byte,
	resolveKey KeyResolver,
	opts ...VerifyOption,
) (*VerifiedCallback, error) {
	if resolveKey == nil {
		return nil, fmt.Errorf("%w: key resolver is required", ErrInvalidConfig)
	}
	cfg, err := resolveVerifyConfig(opts)
	if err != nil {
		return nil, err
	}
	return verifyWithConfig(ctx, hdr, method, requestURI, body, resolveKey, cfg)
}

func verifyWithConfig(
	ctx context.Context,
	hdr http.Header,
	method string,
	requestURI string,
	body []byte,
	resolveKey KeyResolver,
	cfg verifyConfig,
) (*VerifiedCallback, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if int64(len(body)) > cfg.maxBodyBytes {
		return nil, ErrBodyTooLarge
	}
	if method == "" || hasLineBreak(method) {
		return nil, fmt.Errorf("%w: HTTP method is missing or invalid", ErrMethodMismatch)
	}
	if requestURI == "" || hasLineBreak(requestURI) {
		return nil, fmt.Errorf("%w: request URI is missing or invalid", ErrURIMismatch)
	}
	if cfg.expectedMethod != "" && method != cfg.expectedMethod {
		return nil, ErrMethodMismatch
	}
	if cfg.expectedURI != "" && requestURI != cfg.expectedURI {
		return nil, ErrURIMismatch
	}

	keyID, err := singleHeaderValue(hdr, cfg.headers.KeyID)
	if err != nil {
		return nil, err
	}
	rawTimestamp, err := singleHeaderValue(hdr, cfg.headers.Timestamp)
	if err != nil {
		return nil, err
	}
	nonce, err := singleHeaderValue(hdr, cfg.headers.Nonce)
	if err != nil {
		return nil, err
	}
	rawSignature, err := singleHeaderValue(hdr, cfg.headers.Signature)
	if err != nil {
		return nil, err
	}

	if len(rawTimestamp) > cfg.maxTimestampLength {
		return nil, fmt.Errorf("%w: timestamp exceeds maximum length", ErrMalformedHeader)
	}
	issuedAt, err := time.Parse(time.RFC3339Nano, rawTimestamp)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid timestamp encoding", ErrMalformedHeader)
	}
	now := cfg.now().UTC()
	if issuedAt.Before(now.Add(-cfg.maxSkew)) || issuedAt.After(now.Add(cfg.maxSkew)) {
		return nil, ErrTimestampSkew
	}

	if len(nonce) > MaxNonceLength {
		return nil, fmt.Errorf("%w: nonce exceeds maximum length", ErrMalformedHeader)
	}
	if cfg.strictHexNonce {
		if len(nonce) != StrictHexNonceLength || nonce != strings.ToLower(nonce) {
			return nil, fmt.Errorf("%w: nonce must be 32 lowercase hex characters", ErrMalformedHeader)
		}
		if _, err := hex.DecodeString(nonce); err != nil {
			return nil, fmt.Errorf("%w: nonce must be valid hexadecimal", ErrMalformedHeader)
		}
	}

	if len(rawSignature) != SignatureBase64Length {
		return nil, fmt.Errorf("%w: invalid signature length", ErrMalformedHeader)
	}
	decodedSig, err := base64.StdEncoding.Strict().DecodeString(rawSignature)
	if err != nil || len(decodedSig) != sha256.Size {
		return nil, fmt.Errorf("%w: invalid signature encoding", ErrMalformedHeader)
	}

	secret, err := resolveKey(ctx, keyID)
	if err != nil || len(secret) == 0 {
		return nil, ErrUnknownKey
	}

	bodyDigest := BodyDigestHex(body)
	base := strings.Join([]string{
		VersionV1,
		method,
		requestURI,
		bodyDigest,
		rawTimestamp,
		nonce,
	}, "\n")
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(base))
	if !hmac.Equal(mac.Sum(nil), decodedSig) {
		return nil, ErrInvalidSignature
	}

	bodyCopy := make([]byte, len(body))
	copy(bodyCopy, body)

	return &VerifiedCallback{
		Version:      VersionV1,
		KeyID:        keyID,
		Timestamp:    issuedAt.UTC(),
		RawTimestamp: rawTimestamp,
		Nonce:        nonce,
		Method:       method,
		RequestURI:   requestURI,
		BodySHA256:   bodyDigest,
		Body:         bodyCopy,
	}, nil
}

// Replace matching raw aliases only after signing succeeds. Header.Set alone
// canonicalizes its argument but does not delete differently-cased map keys.
func setSingleHeader(hdr http.Header, name, value string) {
	canonical := http.CanonicalHeaderKey(name)
	for key := range hdr {
		if http.CanonicalHeaderKey(key) == canonical {
			delete(hdr, key)
		}
	}
	hdr.Set(canonical, value)
}

func singleHeaderValue(hdr http.Header, name string) (string, error) {
	canonical := http.CanonicalHeaderKey(name)
	var vals []string
	seen := false
	// http.Header.Values canonicalizes only the lookup key. Callers may have
	// constructed raw maps with differently-cased keys, so count every matching
	// key and reject ambiguous aliases even if one has no values.
	for key, values := range hdr {
		if http.CanonicalHeaderKey(key) != canonical {
			continue
		}
		if seen || len(values) > 1 {
			return "", fmt.Errorf("%w: %s", ErrDuplicateHeader, canonical)
		}
		seen = true
		vals = values
	}
	if len(vals) == 0 || vals[0] == "" {
		return "", fmt.Errorf("%w: %s", ErrMissingHeader, canonical)
	}
	if hasLineBreak(vals[0]) {
		return "", fmt.Errorf("%w: %s", ErrMalformedHeader, canonical)
	}
	return vals[0], nil
}

// An HTTP field-name is a non-empty ASCII token (RFC 9110 tchar).
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		b := name[i]
		if b >= '0' && b <= '9' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' {
			continue
		}
		switch b {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		default:
			return false
		}
	}
	return true
}

func hasLineBreak(s string) bool {
	return strings.ContainsAny(s, "\r\n")
}
