package imagecustody

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/flate"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"strings"
	"testing"
)

type fixtureEntry struct {
	name string
	body []byte
	kind byte
}

func fixtureTar(t *testing.T, entries []fixtureEntry) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, e := range entries {
		kind := e.kind
		if kind == 0 {
			kind = tar.TypeReg
		}
		h := &tar.Header{Name: e.name, Mode: 0600, Size: int64(len(e.body)), Typeflag: kind, Format: tar.FormatUSTAR}
		if kind == tar.TypeSymlink {
			h.Linkname = "other"
			h.Size = 0
		}
		if err := w.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if kind == tar.TypeReg {
			if _, err := w.Write(e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func fixtureImage(t *testing.T, role string) (Target, []fixtureEntry) {
	t.Helper()
	layer := []byte("synthetic raw layer bytes " + role)
	config := []byte(fmt.Sprintf(`{"os":"linux","architecture":"amd64","rootfs":{"type":"layers","diff_ids":[%q]}}`, digest(layer)))
	name := strings.TrimPrefix(digest(config), "sha256:") + ".json"
	manifest, err := json.Marshal([]manifestImage{{Config: name, RepoTags: []string{}, Layers: []string{"layer.tar"}}})
	if err != nil {
		t.Fatal(err)
	}
	w := Witness{Role: role, BuildInputs: digest([]byte("build-" + role)), Config: digest(config), Platform: "linux/amd64", DiffIDs: []string{digest(layer)}, LaunchIDs: []string{digest(config)}, Policy: "plain-single-image"}
	return Target{Witness: w, Name: role + ".tar"}, []fixtureEntry{{"manifest.json", manifest, 0}, {name, config, 0}, {"layer.tar", layer, 0}}
}

func fixtureBundle(t *testing.T, transform func(*Receipt, *[]fixtureEntry, *[]fixtureEntry), outer func([]fixtureEntry) []fixtureEntry) (Expected, []byte) {
	t.Helper()
	app, a := fixtureImage(t, "app")
	migrate, m := fixtureImage(t, "migrate")
	source := Source{Repository: "owner/repo", Commit: strings.Repeat("1", 40), WorkflowPath: ".github/workflows/launch.yml", WorkflowBlob: strings.Repeat("2", 40), Run: 101, Attempt: 2, Job: "launch", UploadStep: "upload"}
	capture := digest([]byte("capture-one"))
	app.Witness.Source, migrate.Witness.Source = source, source
	app.Witness.CaptureID, migrate.Witness.CaptureID = capture, capture
	rec := Receipt{Version: 1, CaptureID: capture, Source: source, App: app, Migrate: migrate}
	expect := Expected{Source: source, CaptureID: capture, UploadTrace: "authenticated fixture trace", ArtifactID: 55, App: app.Witness, Migrate: migrate.Witness}
	if transform != nil {
		transform(&rec, &a, &m)
	}
	at, mt := fixtureTar(t, a), fixtureTar(t, m)
	rec.App.ArchiveDigest, rec.App.ArchiveSize = digest(at), int64(len(at))
	rec.Migrate.ArchiveDigest, rec.Migrate.ArchiveSize = digest(mt), int64(len(mt))
	body, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	entries := []fixtureEntry{{"capture.json", body, 0}, {"app.tar", at, 0}, {"migrate.tar", mt, 0}}
	if outer != nil {
		entries = outer(entries)
	}
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	for _, e := range entries {
		f, err := w.Create(e.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write(e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	expect.ArtifactDigest, expect.ArtifactSize = digest(b.Bytes()), int64(b.Len())
	return expect, b.Bytes()
}

func TestVerifyBundle(t *testing.T) {
	cases := []struct {
		name      string
		transform func(*Receipt, *[]fixtureEntry, *[]fixtureEntry)
		outer     func([]fixtureEntry) []fixtureEntry
		expected  func(*Expected)
		bad       bool
	}{
		{name: "exact"},
		{name: "missing-uploader", expected: func(e *Expected) { e.UploadTrace = "" }, bad: true},
		{name: "wrong-job", expected: func(e *Expected) { e.Source.Job = "other" }, bad: true},
		{name: "mixed-attempt", transform: func(r *Receipt, _, _ *[]fixtureEntry) { r.Source.Attempt++ }, bad: true},
		{name: "mixed-target-attempt", transform: func(r *Receipt, _, _ *[]fixtureEntry) { r.Migrate.Witness.Source.Attempt++ }, bad: true},
		{name: "mixed-target-capture", transform: func(r *Receipt, _, _ *[]fixtureEntry) {
			r.Migrate.Witness.CaptureID = digest([]byte("another capture"))
		}, bad: true},
		{name: "mixed-build-target", transform: func(r *Receipt, _, _ *[]fixtureEntry) { r.Migrate.Witness.BuildInputs = digest([]byte("another run")) }, bad: true},
		{name: "role-swap", transform: func(r *Receipt, _, _ *[]fixtureEntry) { r.App, r.Migrate = r.Migrate, r.App }, bad: true},
		{name: "missing-launch", transform: func(r *Receipt, _, _ *[]fixtureEntry) { r.App.Witness.LaunchIDs = nil }, bad: true},
		{name: "policy-attestation", transform: func(r *Receipt, _, _ *[]fixtureEntry) { r.App.Witness.Policy = "attest-required" }, bad: true},
		{name: "foreign-zip-entry", outer: func(e []fixtureEntry) []fixtureEntry { e[2] = fixtureEntry{"other", nil, 0}; return e }, bad: true},
		{name: "duplicate-zip", outer: func(e []fixtureEntry) []fixtureEntry { e[2] = e[1]; return e }, bad: true},
		{name: "foreign-tar-entry", transform: func(_ *Receipt, a, _ *[]fixtureEntry) { *a = append(*a, fixtureEntry{"extra", []byte("wrong"), 0}) }, bad: true},
		{name: "duplicate-tar", transform: func(_ *Receipt, a, _ *[]fixtureEntry) { *a = append(*a, (*a)[2]) }, bad: true},
		{name: "traversal-tar", transform: func(_ *Receipt, a, _ *[]fixtureEntry) { *a = append(*a, fixtureEntry{"../extra", []byte("wrong"), 0}) }, bad: true},
		{name: "special-tar-entry", transform: func(_ *Receipt, a, _ *[]fixtureEntry) { *a = append(*a, fixtureEntry{"link", nil, tar.TypeSymlink}) }, bad: true},
		{name: "diff-id-mismatch", transform: func(_ *Receipt, a, _ *[]fixtureEntry) { (*a)[2].body = []byte("substitute") }, bad: true},
		{name: "outer-digest-mismatch", expected: func(e *Expected) { e.ArtifactDigest = digest([]byte("not zip")) }, bad: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, b := fixtureBundle(t, tc.transform, tc.outer)
			if tc.expected != nil {
				tc.expected(&e)
			}
			_, err := VerifyBundle(bytes.NewReader(b), e, defaultLimits())
			if (err != nil) != tc.bad {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

func TestVerifyBundleRejectsTrailingArchives(t *testing.T) {
	// Recompute both inner claim and outer ZIP service digest: refusal must
	// come from structural full-consumption, not a mismatching checksum.
	for _, tc := range []struct {
		name  string
		extra func([]byte) []byte
	}{
		{"tar-byte", func(b []byte) []byte { return append(b, 1) }},
		{"tar-concatenated", func(b []byte) []byte { return append(b, b...) }},
		{"tar-extra-zero", func(b []byte) []byte { return append(b, make([]byte, 512)...) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, b := fixtureBundle(t, nil, func(entries []fixtureEntry) []fixtureEntry {
				entries[1].body = tc.extra(entries[1].body)
				var r Receipt
				if err := json.Unmarshal(entries[0].body, &r); err != nil {
					t.Fatal(err)
				}
				r.App.ArchiveDigest = digest(entries[1].body)
				r.App.ArchiveSize = int64(len(entries[1].body))
				entries[0].body, _ = json.Marshal(r)
				return entries
			})
			if _, err := VerifyBundle(bytes.NewReader(b), e, defaultLimits()); err == nil {
				t.Fatal("accepted trailing TAR")
			}
		})
	}
	for _, tc := range []struct {
		name  string
		extra func([]byte) []byte
	}{
		{"zip-byte", func(b []byte) []byte { return append(b, 1) }},
		{"zip-concatenated", func(b []byte) []byte { return append(b, b...) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, b := fixtureBundle(t, nil, nil)
			b = tc.extra(b)
			e.ArtifactDigest = digest(b)
			e.ArtifactSize = int64(len(b))
			if _, err := VerifyBundle(bytes.NewReader(b), e, defaultLimits()); err == nil {
				t.Fatal("accepted trailing ZIP")
			}
		})
	}
}
func TestVerifyBundleDistinctOuterAndInnerDigests(t *testing.T) {
	e, b := fixtureBundle(t, nil, nil)
	r, err := VerifyBundle(bytes.NewReader(b), e, defaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	e.ArtifactDigest = r.App.ArchiveDigest
	e.ArtifactSize = r.App.ArchiveSize
	if _, err = VerifyBundle(bytes.NewReader(b), e, defaultLimits()); err == nil {
		t.Fatal("TAR identity substituted for service ZIP")
	}
}

func TestMixedIndependentlyValidCaptures(t *testing.T) {
	first, firstZIP := fixtureBundle(t, nil, nil)
	r1, err := VerifyBundle(bytes.NewReader(firstZIP), first, defaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	// Build a genuinely valid second bundle with distinct capture and attempt,
	// then replace one target in a first-source receipt. Even if the caller
	// supplies trusted facts from both captures, no mixed receipt is accepted.
	second, secondZIP := fixtureBundle(t, func(r *Receipt, _, _ *[]fixtureEntry) {
		r.Source.Attempt++
		r.CaptureID = digest([]byte("capture-two"))
		r.App.Witness.Source, r.Migrate.Witness.Source = r.Source, r.Source
		r.App.Witness.CaptureID, r.Migrate.Witness.CaptureID = r.CaptureID, r.CaptureID
	}, nil)
	second.Source.Attempt++
	second.CaptureID = digest([]byte("capture-two"))
	second.App.Source, second.Migrate.Source = second.Source, second.Source
	second.App.CaptureID, second.Migrate.CaptureID = second.CaptureID, second.CaptureID
	r2, err := VerifyBundle(bytes.NewReader(secondZIP), second, defaultLimits())
	if err != nil {
		t.Fatal(err)
	}
	read := func(raw []byte, name string) []byte {
		z, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range z.File {
			if f.Name == name {
				body, err := f.Open()
				if err != nil {
					t.Fatal(err)
				}
				defer body.Close()
				b, err := io.ReadAll(body)
				if err != nil {
					t.Fatal(err)
				}
				return b
			}
		}
		t.Fatal("fixture missing entry")
		return nil
	}
	r1.Migrate = r2.Migrate
	rb, _ := json.Marshal(r1)
	var mixed bytes.Buffer
	w := zip.NewWriter(&mixed)
	for _, e := range []fixtureEntry{{"capture.json", rb, 0}, {"app.tar", read(firstZIP, "app.tar"), 0}, {"migrate.tar", read(secondZIP, "migrate.tar"), 0}} {
		f, err := w.Create(e.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = f.Write(e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	first.ArtifactDigest, first.ArtifactSize = digest(mixed.Bytes()), int64(mixed.Len())
	first.Migrate = second.Migrate
	if _, err = VerifyBundle(bytes.NewReader(mixed.Bytes()), first, defaultLimits()); err == nil {
		t.Fatal("accepted two independently valid captures as one")
	}
}
func TestNoncanonicalCentralDirectory(t *testing.T) {
	e, b := fixtureBundle(t, nil, nil)
	// Insert foreign bytes into the central directory and make its reported
	// size include the gap; both outer service digest and length recomputed.
	end := append([]byte{}, b[len(b)-22:]...)
	size := binary.LittleEndian.Uint32(end[12:])
	binary.LittleEndian.PutUint32(end[12:], size+1)
	altered := append(append(append([]byte{}, b[:len(b)-22]...), 0), end...)
	e.ArtifactDigest, e.ArtifactSize = digest(altered), int64(len(altered))
	if _, err := VerifyBundle(bytes.NewReader(altered), e, defaultLimits()); err == nil {
		t.Fatal("accepted hidden central directory byte")
	}
}

// Repack the exact service ZIP with a malicious but internally consistent raw
// entry. Recompute service digest/size in the test, so failures must come from
// content validation, not the authenticated outer-checksum comparison.
func rawEntryBundle(t *testing.T, name string, mode string) (Expected, []byte) {
	t.Helper()
	e, b := fixtureBundle(t, nil, nil)
	z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	w := zip.NewWriter(&out)
	for _, f := range z.File {
		raw, err := f.OpenRaw()
		if err != nil {
			t.Fatal(err)
		}
		compressed, err := io.ReadAll(raw)
		if err != nil {
			t.Fatal(err)
		}
		hdr := f.FileHeader
		// Explicit sizes and CRC in local/central records, no descriptor.
		hdr.Flags &= ^uint16(8)
		if f.Name == name {
			switch mode {
			case "stored", "stored-crc-zero":
				body, err := f.Open()
				if err != nil {
					t.Fatal(err)
				}
				compressed, err = io.ReadAll(body)
				_ = body.Close()
				if err != nil {
					t.Fatal(err)
				}
				hdr.Method = zip.Store
				if mode == "stored-crc-zero" {
					if crc32.ChecksumIEEE(compressed) == 0 {
						t.Fatal("fixture CRC unexpectedly zero")
					}
					hdr.CRC32 = 0
				}
			case "unchanged":
			case "trailing":
				compressed = append(compressed, 0x42)
			case "second-stream":
				var extra bytes.Buffer
				fw, err := flate.NewWriter(&extra, flate.DefaultCompression)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = fw.Write([]byte("second")); err != nil {
					t.Fatal(err)
				}
				if err = fw.Close(); err != nil {
					t.Fatal(err)
				}
				compressed = append(compressed, extra.Bytes()...)
			case "crc-zero":
				body, err := f.Open()
				if err != nil {
					t.Fatal(err)
				}
				data, err := io.ReadAll(body)
				_ = body.Close()
				if err != nil {
					t.Fatal(err)
				}
				if crc32.ChecksumIEEE(data) == 0 {
					t.Fatal("fixture CRC unexpectedly zero")
				}
				hdr.CRC32 = 0
			default:
				t.Fatal("unknown fixture mode")
			}
		}
		hdr.CompressedSize64 = uint64(len(compressed))
		dest, err := w.CreateRaw(&hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = dest.Write(compressed); err != nil {
			t.Fatal(err)
		}
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	e.ArtifactDigest, e.ArtifactSize = digest(out.Bytes()), int64(out.Len())
	return e, out.Bytes()
}
func TestRawCompressedEntryAndZeroCRC(t *testing.T) {
	for _, name := range []string{"capture.json", "app.tar", "migrate.tar"} {
		for _, mode := range []string{"trailing", "second-stream", "crc-zero"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				e, b := rawEntryBundle(t, name, mode)
				if _, err := VerifyBundle(bytes.NewReader(b), e, defaultLimits()); err == nil {
					t.Fatal("accepted noncanonical compressed entry or invalid CRC")
				}
			})
		}
	}
}
func TestJSONFieldUnicodeAlias(t *testing.T) {
	e, b := fixtureBundle(t, nil, func(entries []fixtureEntry) []fixtureEntry {
		var r Receipt
		if err := json.Unmarshal(entries[0].body, &r); err != nil {
			t.Fatal(err)
		}
		good, _ := json.Marshal(r.Source)
		r.Source.Run++
		bad, _ := json.Marshal(r)
		entries[0].body = append(append(append([]byte{}, bad[:len(bad)-1]...), []byte(`,"ſource":`)...), good...)
		entries[0].body = append(entries[0].body, '}')
		return entries
	})
	if _, err := VerifyBundle(bytes.NewReader(b), e, defaultLimits()); err == nil {
		t.Fatal("accepted Unicode alias overriding source")
	}
}
func TestJSONInvalidUTF8Rejected(t *testing.T) {
	var value imageConfig
	raw := append([]byte(`{"os":"linux","architecture":"amd64","extra":"`), 0xff)
	raw = append(raw, []byte(`"}`)...)
	if err := decodeJSON(raw, &value, false); err == nil {
		t.Fatal("accepted invalid UTF-8")
	}
}

func TestValidNoDescriptorZIPControl(t *testing.T) {
	e, b := rawEntryBundle(t, "capture.json", "unchanged")
	if _, err := VerifyBundle(bytes.NewReader(b), e, defaultLimits()); err != nil {
		t.Fatal(err)
	}
}

func TestStoredZIPEntryControl(t *testing.T) {
	for _, name := range []string{"capture.json", "app.tar", "migrate.tar"} {
		t.Run(name, func(t *testing.T) {
			e, b := rawEntryBundle(t, name, "stored")
			if _, err := VerifyBundle(bytes.NewReader(b), e, defaultLimits()); err != nil {
				t.Fatal(err)
			}
			e, b = rawEntryBundle(t, name, "stored-crc-zero")
			if _, err := VerifyBundle(bytes.NewReader(b), e, defaultLimits()); err == nil {
				t.Fatal("accepted stored entry with false zero CRC")
			}
		})
	}
}

// A malformed decoder count must not underflow the size counter or panic
// when sliced. The real Store/Deflate decoders are expected to honor io.Reader.
type invalidCountDecoder struct{ count int }

func (d invalidCountDecoder) Read([]byte) (int, error) { return d.count, nil }
func (d invalidCountDecoder) Close() error             { return nil }

func TestExactZIPEntryRejectsInvalidDecoderCount(t *testing.T) {
	for _, n := range []int{-1, 9} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			r := &exactZIPEntry{decoded: invalidCountDecoder{count: n}, remaining: 64}
			got, err := r.Read(make([]byte, 8))
			if got != 0 || err == nil || r.remaining != 64 {
				t.Fatalf("got %d, %v, remaining %d", got, err, r.remaining)
			}
		})
	}
}
