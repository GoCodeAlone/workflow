package plugincustody

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"testing"
)

type releaseFixtureMember struct {
	name string
	data []byte
	mode int64
	kind byte
}

func releaseFixtureTar(t *testing.T, members []releaseFixtureMember) []byte {
	t.Helper()
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	for _, m := range members {
		if err := w.WriteHeader(&tar.Header{Name: m.name, Mode: m.mode, Size: int64(len(m.data)), Typeflag: m.kind, Format: tar.FormatUSTAR}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(m.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func releaseFixtureGzip(t *testing.T, raw []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	if _, err := w.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func releaseFixture(t *testing.T) ([]releaseFixtureMember, []byte, ReleaseArchive) {
	t.Helper()
	members := []releaseFixtureMember{
		{"plugin.json", []byte("{}"), 0644, tar.TypeReg},
		{"plugin.contracts.json", []byte("{}"), 0644, tar.TypeReg},
		{"LICENSE", []byte("license"), 0644, tar.TypeReg},
		{"worker.exe", bytes.Repeat([]byte{0x42}, 4096), 0755, tar.TypeReg},
	}
	raw := releaseFixtureTar(t, members)
	compressed := releaseFixtureGzip(t, raw)
	target := ReleaseArchive{
		Bytes: int64(len(compressed)), SHA256: digest(compressed),
		Limits: ReleaseArchiveLimits{int64(len(compressed)), int64(len(raw)), 4096, 4, 32},
	}
	for _, m := range members {
		target.Members = append(target.Members, ReleaseMember{m.name, int64(len(m.data)), digest(m.data), m.mode})
	}
	return members, raw, target
}

func releaseRetarget(target ReleaseArchive, compressed []byte) ReleaseArchive {
	target.Bytes = int64(len(compressed))
	target.SHA256 = digest(compressed)
	target.Limits.CompressedBytes = target.Bytes
	return target
}

func TestVerifyReleaseArchiveExact(t *testing.T) {
	members, raw, target := releaseFixture(t)
	compressed := releaseFixtureGzip(t, raw)
	if err := VerifyReleaseArchive(context.Background(), target, bytes.NewReader(compressed)); err != nil {
		t.Fatal(err)
	}
	// Member order is not an authority or naming convention.
	members[0], members[3] = members[3], members[0]
	other := releaseFixtureGzip(t, releaseFixtureTar(t, members))
	if err := VerifyReleaseArchive(context.Background(), releaseRetarget(target, other), bytes.NewReader(other)); err != nil {
		t.Fatal(err)
	}
	// Reader may return the last bytes together with physical EOF.
	if err := VerifyReleaseArchive(context.Background(), target, &releaseTerminalReader{data: compressed, terminal: io.EOF}); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyReleaseArchivePaddingAndRawHeaders(t *testing.T) {
	_, raw, target := releaseFixture(t)
	for _, count := range []int{18, 19} {
		b := append(bytes.Clone(raw), make([]byte, count*512)...)
		gz := releaseFixtureGzip(t, b)
		a := releaseRetarget(target, gz)
		a.Limits.ExpandedBytes = int64(len(b))
		err := VerifyReleaseArchive(context.Background(), a, bytes.NewReader(gz))
		if (count == 18 && err != nil) || (count == 19 && err == nil) {
			t.Fatalf("unexpected record padding decision for %d blocks: %v", count, err)
		}
	}
	for _, tc := range []struct {
		name string
		edit func([]byte)
	}{
		{"nonzero member padding", func(b []byte) { b[512+2] = 1 }},
		{"invalid raw header checksum", func(b []byte) { b[148] ^= 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := bytes.Clone(raw)
			tc.edit(b)
			gz := releaseFixtureGzip(t, b)
			if err := VerifyReleaseArchive(context.Background(), releaseRetarget(target, gz), bytes.NewReader(gz)); err == nil {
				t.Fatal("accepted invalid physical archive framing")
			}
		})
	}
}

func TestVerifyReleaseArchiveLimitsAndExpectations(t *testing.T) {
	_, raw, original := releaseFixture(t)
	compressed := releaseFixtureGzip(t, raw)
	for _, tc := range []struct {
		name string
		edit func(*ReleaseArchive)
	}{
		{"compressed limit", func(a *ReleaseArchive) { a.Limits.CompressedBytes-- }},
		{"compressed short", func(a *ReleaseArchive) { a.Bytes-- }},
		{"compressed long", func(a *ReleaseArchive) { a.Bytes++; a.Limits.CompressedBytes++ }},
		{"wrong compressed digest", func(a *ReleaseArchive) { a.SHA256 = digest([]byte("wrong")) }},
		{"expanded plus one", func(a *ReleaseArchive) { a.Limits.ExpandedBytes-- }},
		{"member plus one", func(a *ReleaseArchive) { a.Limits.MemberBytes-- }},
		{"count plus one", func(a *ReleaseArchive) { a.Limits.Members-- }},
		{"name plus one", func(a *ReleaseArchive) { a.Limits.NameBytes = 20 }},
		{"wrong member bytes", func(a *ReleaseArchive) { a.Members[0].Bytes++ }},
		{"wrong member digest", func(a *ReleaseArchive) { a.Members[0].SHA256 = digest([]byte("no")) }},
		{"wrong member mode", func(a *ReleaseArchive) { a.Members[0].Mode = 0755 }},
		{"empty member", func(a *ReleaseArchive) { a.Members[0].Bytes = 0 }},
		{"duplicate expectation", func(a *ReleaseArchive) { a.Members[1] = a.Members[0] }},
		{"case alias expectation", func(a *ReleaseArchive) { a.Members[1].Name = "license" }},
		{"nested expectation", func(a *ReleaseArchive) { a.Members[1].Name = "x/license" }},
		{"missing expectation", func(a *ReleaseArchive) { a.Members = a.Members[:3] }},
		{"unbounded policy", func(a *ReleaseArchive) { a.Limits.ExpandedBytes = 1<<63 - 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := original
			a.Members = append([]ReleaseMember(nil), original.Members...)
			tc.edit(&a)
			if err := VerifyReleaseArchive(context.Background(), a, bytes.NewReader(compressed)); err == nil {
				t.Fatal("accepted invalid expectation")
			}
		})
	}
}

func TestVerifyReleaseArchivePhysicalRefusals(t *testing.T) {
	members, raw, target := releaseFixture(t)
	compressed := releaseFixtureGzip(t, raw)
	for _, tc := range []struct {
		name string
		edit func() []byte
	}{
		{"extra gzip", func() []byte { return append(bytes.Clone(compressed), compressed...) }},
		{"compressed trailing", func() []byte { return append(bytes.Clone(compressed), 1) }},
		{"bad CRC", func() []byte { b := bytes.Clone(compressed); b[len(b)-8] ^= 1; return b }},
		{"truncated gzip", func() []byte { return compressed[:len(compressed)-1] }},
		{"missing end record", func() []byte { return releaseFixtureGzip(t, raw[:len(raw)-512]) }},
		{"trailing tar data", func() []byte { return releaseFixtureGzip(t, append(bytes.Clone(raw), 1)) }},
		{"oversized zero record padding", func() []byte { return releaseFixtureGzip(t, append(bytes.Clone(raw), make([]byte, 19*512)...)) }},
		{"expansion bomb", func() []byte { return releaseFixtureGzip(t, append(bytes.Clone(raw), make([]byte, 1<<20)...)) }},
		{"unknown member", func() []byte {
			m := append([]releaseFixtureMember(nil), members...)
			m[1].name = "other"
			return releaseFixtureGzip(t, releaseFixtureTar(t, m))
		}},
		{"duplicate member", func() []byte {
			m := append([]releaseFixtureMember(nil), members...)
			m[1] = m[0]
			return releaseFixtureGzip(t, releaseFixtureTar(t, m))
		}},
		{"missing member", func() []byte { return releaseFixtureGzip(t, releaseFixtureTar(t, members[:3])) }},
		{"unexpected member content", func() []byte {
			m := append([]releaseFixtureMember(nil), members...)
			m[0].data = []byte("[]")
			return releaseFixtureGzip(t, releaseFixtureTar(t, m))
		}},
		{"oversized member", func() []byte {
			m := append([]releaseFixtureMember(nil), members...)
			m[3].data = make([]byte, 4097)
			return releaseFixtureGzip(t, releaseFixtureTar(t, m))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := tc.edit()
			a := releaseRetarget(target, b)
			if err := VerifyReleaseArchive(context.Background(), a, bytes.NewReader(b)); err == nil {
				t.Fatal("accepted malformed archive")
			}
		})
	}
	// Isolate physical syntax from digest, size and expansion caps.
	for _, kind := range []byte{tar.TypeLink, tar.TypeSymlink, tar.TypeGNUSparse, tar.TypeXHeader, tar.TypeGNULongName, tar.TypeDir} {
		b := bytes.Clone(raw)
		b[156] = kind
		// Recompute an unsigned valid header checksum.
		releaseFixtureChecksum(b[:512])
		gz := releaseFixtureGzip(t, b)
		if err := VerifyReleaseArchive(context.Background(), releaseRetarget(target, gz), bytes.NewReader(gz)); err == nil {
			t.Fatalf("accepted extension/foreign kind %d", kind)
		}
	}
}

func releaseFixtureChecksum(header []byte) {
	for i := 148; i < 156; i++ {
		header[i] = ' '
	}
	var sum int
	for _, b := range header {
		sum += int(b)
	}
	for i := 153; i >= 148; i-- {
		header[i] = byte('0' + sum%8)
		sum /= 8
	}
	header[154] = 0
	header[155] = ' '
}

type releaseTerminalReader struct {
	data     []byte
	terminal error
}

func (r *releaseTerminalReader) Read(p []byte) (int, error) {
	n := copy(p, r.data)
	r.data = r.data[n:]
	if len(r.data) == 0 {
		return n, r.terminal
	}
	return n, nil
}

type releaseNoProgressReader struct{}

func (releaseNoProgressReader) Read([]byte) (int, error) { return 0, nil }

func TestVerifyReleaseArchiveReaderRefusals(t *testing.T) {
	_, raw, target := releaseFixture(t)
	b := releaseFixtureGzip(t, raw)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		r    io.Reader
	}{
		{"cancelled", ctx, bytes.NewReader(b)},
		{"no progress", context.Background(), releaseNoProgressReader{}},
		{"no progress after valid bytes", context.Background(), &releaseTerminalReader{data: b, terminal: nil}},
		{"final non EOF error", context.Background(), &releaseTerminalReader{data: b, terminal: errors.New("test terminal")}},
		{"prefetched trailing byte", context.Background(), bytes.NewReader(append(bytes.Clone(b), 0))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := VerifyReleaseArchive(tc.ctx, target, tc.r); err == nil {
				t.Fatal("accepted incomplete stream")
			}
		})
	}
}
