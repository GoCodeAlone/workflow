package signedcallback_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/pkg/signedcallback"
)

type goldenFixture struct {
	SchemaVersion string         `json:"schema_version"`
	Contract      string         `json:"contract"`
	SourceRefs    []string       `json:"source_refs"`
	Vectors       []goldenVector `json:"vectors"`
}

type goldenVector struct {
	Name              string              `json:"name"`
	Description       string              `json:"description"`
	NowUTC            string              `json:"now_utc"`
	Method            string              `json:"method"`
	RequestURI        string              `json:"request_uri"`
	ExpectedMethod    string              `json:"expected_method,omitempty"`
	ExpectedURI       string              `json:"expected_uri,omitempty"`
	MaxSkewSeconds    int                 `json:"max_skew_seconds,omitempty"`
	MaxBodyBytes      int64               `json:"max_body_bytes,omitempty"`
	StrictHexNonce    bool                `json:"strict_hex_nonce,omitempty"`
	Body              string              `json:"body"`
	BodySHA256        string              `json:"body_sha256,omitempty"`
	CanonicalString   string              `json:"canonical_string,omitempty"`
	KeyID             string              `json:"key_id"`
	Secret            string              `json:"secret"`
	KnownKeys         map[string]string   `json:"known_keys,omitempty"`
	Headers           map[string][]string `json:"headers"`
	ExpectedValid     bool                `json:"expected_valid"`
	ExpectedErrorKind string              `json:"expected_error_kind,omitempty"`
}

func loadGoldenFixture(t *testing.T) goldenFixture {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "signedcallback_v1_vectors.json"))
	if err != nil {
		t.Fatalf("read golden fixture: %v", err)
	}
	var fix goldenFixture
	if err := json.Unmarshal(raw, &fix); err != nil {
		t.Fatalf("unmarshal golden fixture: %v", err)
	}
	if fix.Contract != "canonical-hmac-v1" || len(fix.Vectors) == 0 {
		t.Fatalf("unexpected fixture metadata: %+v", fix)
	}
	return fix
}

// independentSignatureV1 independently implements the documented v1 wire
// computation with standard-library hash and HMAC primitives for parity.
func independentSignatureV1(method, requestURI string, payload []byte, timestamp, nonce, secret string) (bodyHash, base, sig string) {
	sum := sha256.Sum256(payload)
	bodyHash = hex.EncodeToString(sum[:])
	base = strings.Join([]string{
		"v1",
		method,
		requestURI,
		bodyHash,
		timestamp,
		nonce,
	}, "\n")
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(base))
	sig = base64.StdEncoding.EncodeToString(mac.Sum(nil))
	return bodyHash, base, sig
}

func expectedSentinel(t *testing.T, kind string) error {
	t.Helper()
	switch kind {
	case "missing_header":
		return signedcallback.ErrMissingHeader
	case "duplicate_header":
		return signedcallback.ErrDuplicateHeader
	case "malformed_header":
		return signedcallback.ErrMalformedHeader
	case "timestamp_skew":
		return signedcallback.ErrTimestampSkew
	case "method_mismatch":
		return signedcallback.ErrMethodMismatch
	case "uri_mismatch":
		return signedcallback.ErrURIMismatch
	case "body_too_large":
		return signedcallback.ErrBodyTooLarge
	case "unknown_key":
		return signedcallback.ErrUnknownKey
	case "invalid_signature":
		return signedcallback.ErrInvalidSignature
	default:
		t.Fatalf("unknown expected_error_kind %q", kind)
		return nil
	}
}

func assertNoSecretLeak(t *testing.T, err error, secret, sig, canonical, body string) {
	t.Helper()
	if err == nil {
		return
	}
	msg := err.Error()
	for label, sensitive := range map[string]string{
		"secret":           secret,
		"signature":        sig,
		"canonical_string": canonical,
	} {
		if sensitive != "" && strings.Contains(msg, sensitive) {
			t.Fatalf("error %q leaked %s", msg, label)
		}
	}
	if len(body) >= 16 && strings.Contains(msg, body) {
		t.Fatalf("error %q leaked request body", msg)
	}
}

func TestGoldenVectors_V1ContractParity(t *testing.T) {
	fix := loadGoldenFixture(t)

	for _, vec := range fix.Vectors {
		t.Run(vec.Name, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339Nano, vec.NowUTC)
			if err != nil {
				t.Fatalf("parse now_utc: %v", err)
			}

			hdr := make(http.Header, len(vec.Headers))
			for k, vals := range vec.Headers {
				for _, v := range vals {
					hdr.Add(k, v)
				}
			}

			keys := vec.KnownKeys
			if len(keys) == 0 {
				keys = map[string]string{vec.KeyID: vec.Secret}
			}
			resolveKey := func(_ context.Context, keyID string) ([]byte, error) {
				sec, ok := keys[keyID]
				if !ok {
					return nil, errors.New("not found")
				}
				return []byte(sec), nil
			}

			opts := []signedcallback.VerifyOption{
				signedcallback.WithVerifyClock(func() time.Time { return now }),
				signedcallback.WithStrictHexNonce(vec.StrictHexNonce),
			}
			if vec.ExpectedMethod != "" {
				opts = append(opts, signedcallback.WithExpectedMethod(vec.ExpectedMethod))
			}
			if vec.ExpectedURI != "" {
				opts = append(opts, signedcallback.WithExpectedURI(vec.ExpectedURI))
			}
			if vec.MaxSkewSeconds > 0 {
				opts = append(opts, signedcallback.WithMaxSkew(time.Duration(vec.MaxSkewSeconds)*time.Second))
			}
			if vec.MaxBodyBytes > 0 {
				opts = append(opts, signedcallback.WithMaxBodyBytes(vec.MaxBodyBytes))
			}

			// 1. Verify via VerifyHeaderAndBody.
			verified, err := signedcallback.VerifyHeaderAndBody(
				context.Background(),
				hdr,
				vec.Method,
				vec.RequestURI,
				[]byte(vec.Body),
				resolveKey,
				opts...,
			)

			// 2. Verify via VerifyRequest using an actual *http.Request with streamed body.
			parsedURL, parseErr := url.ParseRequestURI(vec.RequestURI)
			if parseErr != nil {
				t.Fatalf("parse request_uri %q: %v", vec.RequestURI, parseErr)
			}
			req := &http.Request{
				Method:        vec.Method,
				URL:           parsedURL,
				Header:        hdr.Clone(),
				Body:          io.NopCloser(strings.NewReader(vec.Body)),
				ContentLength: -1, // force streaming LimitReader path
			}
			verifiedReq, reqErr := signedcallback.VerifyRequest(req, resolveKey, opts...)

			if vec.ExpectedValid {
				if err != nil {
					t.Fatalf("VerifyHeaderAndBody unexpected error: %v", err)
				}
				if reqErr != nil {
					t.Fatalf("VerifyRequest unexpected error: %v", reqErr)
				}
				if verified.Version != signedcallback.VersionV1 {
					t.Fatalf("version = %q, want %q", verified.Version, signedcallback.VersionV1)
				}
				if verified.KeyID != vec.KeyID || verifiedReq.KeyID != vec.KeyID {
					t.Fatalf("key_id = (%q, %q), want %q", verified.KeyID, verifiedReq.KeyID, vec.KeyID)
				}
				if verified.BodySHA256 != vec.BodySHA256 || verifiedReq.BodySHA256 != vec.BodySHA256 {
					t.Fatalf("body_sha256 = (%q, %q), want %q", verified.BodySHA256, verifiedReq.BodySHA256, vec.BodySHA256)
				}
				if string(verified.Body) != vec.Body || string(verifiedReq.Body) != vec.Body {
					t.Fatalf("verified body mismatch")
				}

				// Cross-check the exact independent v1 wire formula and canonical string.
				ts := hdr.Get(signedcallback.DefaultHeaderTimestamp)
				nonce := hdr.Get(signedcallback.DefaultHeaderNonce)
				sig := hdr.Get(signedcallback.DefaultHeaderSignature)
				wantHash, wantBase, wantSig := independentSignatureV1(vec.Method, vec.RequestURI, []byte(vec.Body), ts, nonce, vec.Secret)
				if wantHash != vec.BodySHA256 {
					t.Fatalf("independent body sha256 = %q, fixture = %q", wantHash, vec.BodySHA256)
				}
				if wantBase != vec.CanonicalString {
					t.Fatalf("independent canonical string mismatch:\ngot:  %q\nwant: %q", wantBase, vec.CanonicalString)
				}
				if wantSig != sig {
					t.Fatalf("independent signature = %q, fixture = %q", wantSig, sig)
				}
				gotBase, canonErr := signedcallback.CanonicalStringV1(vec.Method, vec.RequestURI, []byte(vec.Body), ts, nonce)
				if canonErr != nil || gotBase != vec.CanonicalString {
					t.Fatalf("CanonicalStringV1 = (%q, %v), want %q", gotBase, canonErr, vec.CanonicalString)
				}
				gotSig, sigErr := signedcallback.ComputeSignatureV1(vec.Method, vec.RequestURI, []byte(vec.Body), ts, nonce, []byte(vec.Secret))
				if sigErr != nil || gotSig != sig {
					t.Fatalf("ComputeSignatureV1 = (%q, %v), want %q", gotSig, sigErr, sig)
				}
				return
			}

			// Negative case assertions.
			wantErr := expectedSentinel(t, vec.ExpectedErrorKind)
			if !errors.Is(err, wantErr) {
				t.Fatalf("VerifyHeaderAndBody error = %v, want errors.Is(_, %v)", err, wantErr)
			}
			if !errors.Is(reqErr, wantErr) {
				t.Fatalf("VerifyRequest error = %v, want errors.Is(_, %v)", reqErr, wantErr)
			}
			rawSig := ""
			if vals := hdr.Values(signedcallback.DefaultHeaderSignature); len(vals) > 0 {
				rawSig = vals[0]
			}
			assertNoSecretLeak(t, err, vec.Secret, rawSig, vec.CanonicalString, vec.Body)
			assertNoSecretLeak(t, reqErr, vec.Secret, rawSig, vec.CanonicalString, vec.Body)
		})
	}
}

type failingReader struct{}

func (failingReader) Read(_ []byte) (int, error) {
	return 0, errors.New("entropy unavailable")
}

func TestSignRequest_RoundTripAndCSPRNGFailClosed(t *testing.T) {
	fixedNow := time.Date(2026, 12, 25, 10, 0, 0, 123456789, time.UTC)
	secret := []byte("roundtrip-secret-material-32-bytes-minimum")
	body := []byte(`{"event":"example.record.updated","record":"record-42"}`)

	req, err := http.NewRequest(http.MethodPost, "https://callback.example.test/callbacks/v1/records?source=fixture", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if err := signedcallback.SignRequest(
		req,
		body,
		"fixture-key-1",
		secret,
		signedcallback.WithSignClock(func() time.Time { return fixedNow }),
	); err != nil {
		t.Fatalf("SignRequest: %v", err)
	}

	// Verify generated nonce is 32 lowercase hex chars and timestamp is RFC3339Nano UTC.
	gotNonce := req.Header.Get(signedcallback.DefaultHeaderNonce)
	if len(gotNonce) != signedcallback.StrictHexNonceLength || gotNonce != strings.ToLower(gotNonce) {
		t.Fatalf("unexpected generated nonce %q", gotNonce)
	}
	if _, err := hex.DecodeString(gotNonce); err != nil {
		t.Fatalf("generated nonce is not hex: %v", err)
	}

	verified, err := signedcallback.VerifyRequest(
		req,
		func(_ context.Context, keyID string) ([]byte, error) {
			if keyID != "fixture-key-1" {
				return nil, errors.New("unknown")
			}
			return secret, nil
		},
		signedcallback.WithVerifyClock(func() time.Time { return fixedNow.Add(30 * time.Second) }),
		signedcallback.WithExpectedMethod(http.MethodPost),
		signedcallback.WithExpectedURI("/callbacks/v1/records?source=fixture"),
		signedcallback.WithStrictHexNonce(true),
	)
	if err != nil {
		t.Fatalf("VerifyRequest after SignRequest: %v", err)
	}
	if verified.Nonce != gotNonce || !bytes.Equal(verified.Body, body) {
		t.Fatalf("verified result mismatch: %+v", verified)
	}

	// Defensive copy check: mutating verified.Body must not mutate caller input.
	verified.Body[0] = 'X'
	if body[0] != '{' {
		t.Fatal("mutating VerifiedCallback.Body aliased caller body slice")
	}

	// Fail-closed on CSPRNG error (never fall back to time.Now().UnixNano()).
	badReq, err := http.NewRequest(http.MethodPost, "https://callback.example.test/callbacks/v1", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	err = signedcallback.SignRequest(
		badReq,
		body,
		"fixture-key-1",
		secret,
		signedcallback.WithSignRandReader(failingReader{}),
	)
	if !errors.Is(err, signedcallback.ErrRandomSource) {
		t.Fatalf("SignRequest with failing CSPRNG = %v, want ErrRandomSource", err)
	}
	if badReq.Header.Get(signedcallback.DefaultHeaderSignature) != "" || badReq.Header.Get(signedcallback.DefaultHeaderNonce) != "" {
		t.Fatal("SignRequest must not populate headers when CSPRNG fails")
	}
}

func TestVerifyRequest_RejectsSpoofedQueryFallbackAndCRLFInjection(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	secret := []byte("spoof-check-secret-material-32-bytes-min")
	resolveKey := func(_ context.Context, _ string) ([]byte, error) { return secret, nil }

	// Put valid-looking headers into query string only — VerifyRequest must NOT read query params.
	u, err := url.ParseRequestURI("/callbacks/v1?WFCompute-Key-Id=k1&WFCompute-Timestamp=2026-12-25T10:00:00Z&WFCompute-Nonce=0123456789abcdef0123456789abcdef&WFCompute-Signature=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	if err != nil {
		t.Fatal(err)
	}
	req := &http.Request{Method: http.MethodPost, URL: u, Header: make(http.Header)}
	_, err = signedcallback.VerifyRequest(req, resolveKey, signedcallback.WithVerifyClock(func() time.Time { return now }))
	if !errors.Is(err, signedcallback.ErrMissingHeader) {
		t.Fatalf("query-only spoofed headers error = %v, want ErrMissingHeader", err)
	}

	// Reject CR/LF control characters in headers to prevent canonical envelope injection.
	hdr := make(http.Header)
	hdr.Set(signedcallback.DefaultHeaderKeyID, "k1")
	hdr.Set(signedcallback.DefaultHeaderTimestamp, "2026-12-25T10:00:00Z")
	hdr.Set(signedcallback.DefaultHeaderNonce, "abc\ndef")
	hdr.Set(signedcallback.DefaultHeaderSignature, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	_, err = signedcallback.VerifyHeaderAndBody(context.Background(), hdr, http.MethodPost, "/callbacks/v1", nil, resolveKey, signedcallback.WithVerifyClock(func() time.Time { return now }))
	if !errors.Is(err, signedcallback.ErrMalformedHeader) {
		t.Fatalf("CRLF nonce error = %v, want ErrMalformedHeader", err)
	}
}

func TestVerifyRequest_CustomHeaderPrefixAndContentLengthLimit(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	secret := []byte("custom-prefix-secret-material-32-bytes")
	customHeaders := signedcallback.HeadersWithPrefix("X-Callback-")
	body := []byte(`{"ok":true}`)

	req, err := http.NewRequest(http.MethodPost, "https://example.test/hook", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if err := signedcallback.SignRequest(
		req,
		body,
		"key-custom",
		secret,
		signedcallback.WithSignHeaders(customHeaders),
		signedcallback.WithSignClock(func() time.Time { return now }),
	); err != nil {
		t.Fatal(err)
	}

	verified, err := signedcallback.VerifyRequest(
		req,
		func(_ context.Context, keyID string) ([]byte, error) {
			if keyID == "key-custom" {
				return secret, nil
			}
			return nil, errors.New("unknown")
		},
		signedcallback.WithVerifyHeaders(customHeaders),
		signedcallback.WithVerifyClock(func() time.Time { return now }),
	)
	if err != nil {
		t.Fatalf("custom header verify failed: %v", err)
	}
	if verified.KeyID != "key-custom" {
		t.Fatalf("key_id = %q, want key-custom", verified.KeyID)
	}

	// Explicit ContentLength > maxBodyBytes fails closed immediately.
	oversizedReq, err := http.NewRequest(http.MethodPost, "https://example.test/hook", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	oversizedReq.ContentLength = 64
	_, err = signedcallback.VerifyRequest(
		oversizedReq,
		func(_ context.Context, _ string) ([]byte, error) { return secret, nil },
		signedcallback.WithMaxBodyBytes(16),
	)
	if !errors.Is(err, signedcallback.ErrBodyTooLarge) {
		t.Fatalf("oversized ContentLength error = %v, want ErrBodyTooLarge", err)
	}

	// MaxInt64 body limit must not overflow io.LimitReader.
	maxReq, err := http.NewRequest(http.MethodPost, "https://example.test/hook", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if err := signedcallback.SignRequest(maxReq, body, "key-custom", secret, signedcallback.WithSignClock(func() time.Time { return now })); err != nil {
		t.Fatal(err)
	}
	if _, err := signedcallback.VerifyRequest(
		maxReq,
		func(_ context.Context, _ string) ([]byte, error) { return secret, nil },
		signedcallback.WithVerifyClock(func() time.Time { return now }),
		signedcallback.WithMaxBodyBytes(math.MaxInt64),
	); err != nil {
		t.Fatalf("MaxInt64 maxBodyBytes failed: %v", err)
	}

	// Invalid configuration options fail closed with ErrInvalidConfig.
	for _, tc := range []struct {
		name string
		opt  signedcallback.VerifyOption
	}{
		{name: "negative skew", opt: signedcallback.WithMaxSkew(-time.Second)},
		{name: "zero max body", opt: signedcallback.WithMaxBodyBytes(0)},
		{name: "zero max timestamp", opt: signedcallback.WithMaxTimestampLength(0)},
		{name: "nil clock", opt: signedcallback.WithVerifyClock(nil)},
		{name: "duplicate header config", opt: signedcallback.WithVerifyHeaders(signedcallback.HeaderConfig{KeyID: "X-A", Timestamp: "x-a", Nonce: "X-B", Signature: "X-C"})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := signedcallback.VerifyHeaderAndBody(context.Background(), make(http.Header), http.MethodPost, "/hook", nil, func(_ context.Context, _ string) ([]byte, error) { return secret, nil }, tc.opt)
			if !errors.Is(err, signedcallback.ErrInvalidConfig) {
				t.Fatalf("%s error = %v, want ErrInvalidConfig", tc.name, err)
			}
		})
	}
}

func TestPackageImports_StdlibOnly(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "signedcallback.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parse signedcallback.go imports: %v", err)
	}
	for _, imp := range file.Imports {
		path := strings.Trim(imp.Path.Value, `"`)
		if strings.Contains(path, ".") {
			t.Fatalf("pkg/signedcallback must be stdlib-only, found non-stdlib import %q", path)
		}
	}
}

// Required HTTP header names are ASCII case-insensitive even when callers
// construct http.Header directly instead of using the net/http parser.
func TestVerify_AmbiguousRawHeaderNamesFailClosed(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	secret := bytes.Repeat([]byte{0x51}, 32)
	body := []byte("synthetic callback body")
	for _, headers := range []struct {
		name string
		cfg  signedcallback.HeaderConfig
	}{
		{"default", signedcallback.DefaultHeaders()},
		{"custom", signedcallback.HeadersWithPrefix("X-Callback-")},
	} {
		t.Run(headers.name, func(t *testing.T) {
			for _, name := range []string{headers.cfg.KeyID, headers.cfg.Timestamp, headers.cfg.Nonce, headers.cfg.Signature} {
				t.Run(name, func(t *testing.T) {
					canonical := http.CanonicalHeaderKey(name)
					alias := strings.ToLower(name)
					for _, tc := range []struct {
						name   string
						change func(http.Header)
						want   error
					}{
						{"lone differently-cased", func(h http.Header) { h[alias] = h[canonical]; delete(h, canonical) }, nil},
						{"conflicting case alias", func(h http.Header) { h[alias] = []string{"other-value"} }, signedcallback.ErrDuplicateHeader},
						{"identical case alias", func(h http.Header) { h[alias] = h[canonical] }, signedcallback.ErrDuplicateHeader},
						{"empty alias", func(h http.Header) { h[alias] = nil }, signedcallback.ErrDuplicateHeader},
						{"multiple canonical values", func(h http.Header) { h[canonical] = append(h[canonical], h[canonical][0]) }, signedcallback.ErrDuplicateHeader},
						{"multiple alias values", func(h http.Header) { h[alias] = append(h[canonical], h[canonical][0]); delete(h, canonical) }, signedcallback.ErrDuplicateHeader},
						{"lone empty alias", func(h http.Header) { h[alias] = nil; delete(h, canonical) }, signedcallback.ErrMissingHeader},
					} {
						t.Run(tc.name, func(t *testing.T) {
							req, err := http.NewRequest(http.MethodPost, "https://callback.example.test/hook?source=fixture", bytes.NewReader(body))
							if err != nil {
								t.Fatal(err)
							}
							if err = signedcallback.SignRequest(req, body, "synthetic-key", secret, signedcallback.WithSignClock(clock), signedcallback.WithSignNonceGenerator(func() (string, error) { return strings.Repeat("a", 32), nil }), signedcallback.WithSignHeaders(headers.cfg)); err != nil {
								t.Fatal(err)
							}
							tc.change(req.Header)
							for _, boundary := range []string{"header_and_body", "request"} {
								t.Run(boundary, func(t *testing.T) {
									resolves := 0
									resolver := func(_ context.Context, keyID string) ([]byte, error) {
										resolves++
										if keyID != "synthetic-key" {
											return nil, signedcallback.ErrUnknownKey
										}
										return secret, nil
									}
									opts := []signedcallback.VerifyOption{signedcallback.WithVerifyClock(clock), signedcallback.WithVerifyHeaders(headers.cfg), signedcallback.WithStrictHexNonce(true)}
									var verified *signedcallback.VerifiedCallback
									var err error
									switch boundary {
									case "header_and_body":
										verified, err = signedcallback.VerifyHeaderAndBody(context.Background(), req.Header, req.Method, req.URL.RequestURI(), body, resolver, opts...)
									case "request":
										copyReq := req.Clone(context.Background())
										copyReq.Body = io.NopCloser(bytes.NewReader(body))
										verified, err = signedcallback.VerifyRequest(copyReq, resolver, opts...)
									}
									if !errors.Is(err, tc.want) {
										t.Fatalf("raw header %s: got error %v, want %v", tc.name, err, tc.want)
									}
									if tc.want != nil {
										if resolves != 0 || verified != nil {
											t.Fatal("ambiguous or missing raw header reached key resolution or returned verified data")
										}
									} else if resolves != 1 || verified == nil || !bytes.Equal(verified.Body, body) {
										t.Fatal("one valid differently-cased header must verify its exact body")
									}
								})
							}
						})
					}
				})
			}
		})
	}
}

func TestHTTPFieldNameConfig_FailsClosedAcrossBoundaries(t *testing.T) {
	secret := bytes.Repeat([]byte{0x51}, 32)
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	for _, invalid := range []struct{ label, name string }{
		{"empty", ""},
		{"colon", "X-Bad:Name"},
		{"space", "X-Bad Name"},
		{"tab", "X-Bad\tName"},
		{"line break", "X-Bad\nName"},
		{"carriage return", "X-Bad\rName"},
		{"control", "X-Bad\x00Name"},
		{"del", "X-Bad\x7fName"},
		{"separator", "X-Bad/Name"},
		{"unicode", "X-Bad-名前"},
	} {
		t.Run(invalid.label, func(t *testing.T) {
			for field := range 4 {
				t.Run([]string{"key_id", "timestamp", "nonce", "signature"}[field], func(t *testing.T) {
					cfg := signedcallback.DefaultHeaders()
					*[]*string{&cfg.KeyID, &cfg.Timestamp, &cfg.Nonce, &cfg.Signature}[field] = invalid.name
					req, err := http.NewRequest(http.MethodPost, "https://callback.example.test/hook", bytes.NewReader(nil))
					if err != nil {
						t.Fatal(err)
					}
					if err = signedcallback.SignRequest(req, nil, "synthetic-key", secret, signedcallback.WithSignClock(func() time.Time { return now }), signedcallback.WithSignHeaders(cfg)); !errors.Is(err, signedcallback.ErrInvalidConfig) {
						t.Fatalf("invalid HTTP field-name config accepted by sign: %v", err)
					}
					if len(req.Header) != 0 {
						t.Fatal("invalid field-name config populated signing headers")
					}
					resolves := 0
					resolver := func(_ context.Context, _ string) ([]byte, error) { resolves++; return secret, nil }
					if _, err = signedcallback.VerifyHeaderAndBody(context.Background(), req.Header, req.Method, req.URL.RequestURI(), nil, resolver, signedcallback.WithVerifyHeaders(cfg)); !errors.Is(err, signedcallback.ErrInvalidConfig) {
						t.Fatalf("invalid HTTP field-name config accepted by header verifier: %v", err)
					}
					if _, err = signedcallback.VerifyRequest(req, resolver, signedcallback.WithVerifyHeaders(cfg)); !errors.Is(err, signedcallback.ErrInvalidConfig) {
						t.Fatalf("invalid HTTP field-name config accepted by request verifier: %v", err)
					}
					if resolves != 0 {
						t.Fatal("invalid config reached key resolution")
					}
				})
			}
		})
	}
}

func TestVerifiedBody_OnlyAuthenticatedBytesAreReturned(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	secret := bytes.Repeat([]byte{0x51}, 32)
	input := []byte("synthetic exact body")
	req, err := http.NewRequest(http.MethodPost, "https://callback.example.test/hook", bytes.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	// All RFC HTTP field-name token punctuation remains valid, not just
	// letters, digits, and hyphens.
	headers := signedcallback.DefaultHeaders()
	headers.KeyID = "X-!#$%&'*+-.^_`|~09"
	if err = signedcallback.SignRequest(req, input, "synthetic-key", secret, signedcallback.WithSignClock(clock), signedcallback.WithSignHeaders(headers)); err != nil {
		t.Fatalf("valid token field name refused: %v", err)
	}
	resolver := func(_ context.Context, _ string) ([]byte, error) { return secret, nil }
	opts := []signedcallback.VerifyOption{signedcallback.WithVerifyClock(clock), signedcallback.WithVerifyHeaders(headers)}
	verified, err := signedcallback.VerifyRequest(req, resolver, opts...)
	if err != nil || !bytes.Equal(verified.Body, input) || verified.BodySHA256 != signedcallback.BodyDigestHex(input) {
		t.Fatal("request verifier did not return exact authenticated bytes")
	}
	remaining, err := io.ReadAll(req.Body)
	if err != nil || len(remaining) != 0 {
		t.Fatal("VerifyRequest must consume the successful request body")
	}
	rawVerified, err := signedcallback.VerifyHeaderAndBody(context.Background(), req.Header, req.Method, req.URL.RequestURI(), input, resolver, opts...)
	if err != nil || !bytes.Equal(rawVerified.Body, input) {
		t.Fatal("header verifier did not return exact authenticated bytes")
	}
	want := append([]byte(nil), input...)
	input[0] = 'X'
	if !bytes.Equal(rawVerified.Body, want) || !bytes.Equal(verified.Body, want) {
		t.Fatal("verified bytes alias the caller's mutable body")
	}
}

// Resigning a request must emit an unambiguous single-value envelope even
// when the caller constructed the header map using noncanonical aliases.
func TestSignRequestNormalizesExistingSignatureHeaders(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	body := []byte("synthetic callback payload")
	secret := []byte("synthetic-demo-key-not-a-real-secret")
	req, err := http.NewRequest(http.MethodPost, "https://callback.example.test/callback", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	headers := signedcallback.DefaultHeaders()
	for _, key := range []string{headers.KeyID, headers.Timestamp, headers.Nonce, headers.Signature} {
		req.Header[http.CanonicalHeaderKey(key)] = []string{"old"}
		req.Header[strings.ToLower(key)] = []string{"old-alias"}
	}
	req.Header.Set("X-Unrelated", "preserved")
	if err := signedcallback.SignRequest(req, body, "fixture-key", secret, signedcallback.WithSignClock(func() time.Time { return now })); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{headers.KeyID, headers.Timestamp, headers.Nonce, headers.Signature} {
		count := 0
		for name, vals := range req.Header {
			if http.CanonicalHeaderKey(name) == http.CanonicalHeaderKey(key) {
				count += len(vals)
			}
		}
		if count != 1 {
			t.Fatalf("ambiguous signed header %s: %d values", key, count)
		}
	}
	if req.Header.Get("X-Unrelated") != "preserved" {
		t.Fatal("unrelated header changed")
	}
	if _, err := signedcallback.VerifyRequest(req, func(_ context.Context, key string) ([]byte, error) {
		if key != "fixture-key" {
			return nil, errors.New("wrong key")
		}
		return secret, nil
	}, signedcallback.WithVerifyClock(func() time.Time { return now }), signedcallback.WithStrictHexNonce(true)); err != nil {
		t.Fatalf("signed request not verifiable: %v", err)
	}
}
