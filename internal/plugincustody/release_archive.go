package plugincustody

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"strings"
	"time"
)

// ReleaseMember is an exact expected flat, regular archive entry. The caller
// independently establishes the role and custody of these expected bytes.
type ReleaseMember struct {
	Name   string
	Bytes  int64
	SHA256 string
	Mode   int64
}

// ReleaseArchiveLimits are explicit inclusive limits within hard ceilings.
// ExpandedBytes includes physical headers, member padding and end records.
type ReleaseArchiveLimits struct {
	CompressedBytes int64
	ExpandedBytes   int64
	MemberBytes     int64
	Members         int
	NameBytes       int
}

// ReleaseArchive is a local byte expectation, not release or runtime authority.
// All entries must be nonempty, including any executable.
type ReleaseArchive struct {
	Bytes   int64
	SHA256  string
	Members []ReleaseMember
	Limits  ReleaseArchiveLimits
}

var errReleaseArchive = errors.New("release archive custody refused")

// VerifyReleaseArchive inspects one strict USTAR gzip stream without extraction
// or retaining member contents. A caller must separately bound blocking IO
// (for example by a process deadline); context cannot interrupt an arbitrary
// Reader already blocked in Read. PAX and GNU extensions are not accepted.
func VerifyReleaseArchive(ctx context.Context, target ReleaseArchive, body io.Reader) error {
	l := target.Limits
	if ctx == nil || body == nil || l.CompressedBytes <= 0 || l.CompressedBytes > 1<<30 ||
		l.ExpandedBytes <= 0 || l.ExpandedBytes > 2<<30 || l.MemberBytes <= 0 || l.MemberBytes > 1<<30 ||
		l.Members <= 0 || l.Members > 512 || l.NameBytes <= 0 || l.NameBytes > 100 ||
		target.Bytes <= 0 || target.Bytes > l.CompressedBytes || !canonicalDigest(target.SHA256) ||
		len(target.Members) == 0 || len(target.Members) > l.Members {
		return errReleaseArchive
	}
	expected := make(map[string]ReleaseMember, len(target.Members))
	seen := make(map[string]observedEntry)
	var total int64
	for _, m := range target.Members {
		if len(m.Name) > l.NameBytes || strings.Contains(m.Name, "/") || !recordEntry(seen, m.Name, false) ||
			m.Bytes <= 0 || m.Bytes > l.MemberBytes || !canonicalDigest(m.SHA256) ||
			m.Mode < 0 || m.Mode > 0777 || m.Bytes > l.ExpandedBytes-total {
			return errReleaseArchive
		}
		total += m.Bytes
		expected[m.Name] = m
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	compressed := &releaseCompressedReader{ctx: ctx, r: body, expected: target.Bytes, digest: sha256.New()}
	input := bufio.NewReader(compressed)
	gz, err := gzip.NewReader(input)
	if err != nil {
		return errReleaseArchive
	}
	defer gz.Close()
	gz.Multistream(false)
	lim := &io.LimitedReader{R: contextReader{ctx, gz}, N: l.ExpandedBytes + 1}
	var block [512]byte
	zero := [512]byte{}
	for {
		if _, err := io.ReadFull(lim, block[:]); err != nil {
			return errReleaseArchive
		}
		if block == zero {
			if _, err := io.ReadFull(lim, block[:]); err != nil || block != zero {
				return errReleaseArchive
			}
			break
		}
		if block[156] != tar.TypeReg || !strictUSTARHeader(&block) ||
			!canonicalTarString(block[:100]) || !canonicalTarString(block[157:257]) || !canonicalTarString(block[345:500]) {
			return errReleaseArchive
		}
		h, err := tar.NewReader(bytes.NewReader(block[:])).Next()
		if err != nil || h.Format != tar.FormatUSTAR || h.Typeflag != tar.TypeReg || h.Linkname != "" ||
			len(h.Name) > l.NameBytes || h.Size <= 0 || h.Size > l.MemberBytes || h.Size > lim.N-1 {
			return errReleaseArchive
		}
		m, ok := expected[h.Name]
		if !ok || m.Bytes != h.Size || m.Mode != h.Mode {
			return errReleaseArchive
		}
		d := sha256.New()
		if _, err := io.CopyN(d, lim, h.Size); err != nil || "sha256:"+hex.EncodeToString(d.Sum(nil)) != m.SHA256 {
			return errReleaseArchive
		}
		delete(expected, h.Name)
		pad := (512 - h.Size%512) % 512
		if _, err := io.ReadFull(lim, block[:pad]); err != nil || !bytes.Equal(block[:pad], zero[:pad]) {
			return errReleaseArchive
		}
	}
	// Consume the gzip trailer, allowing only whole ordinary tar record padding.
	for padding := 0; ; padding++ {
		n, err := io.ReadFull(lim, block[:])
		if n == 0 && err == io.EOF {
			break
		}
		if padding >= 18 || err != nil || block != zero {
			return errReleaseArchive
		}
	}
	if len(expected) != 0 || lim.N <= 0 || ctx.Err() != nil {
		return errReleaseArchive
	}
	if _, err := input.ReadByte(); err != io.EOF {
		return errReleaseArchive
	}
	// Require physical EOF (not an artificial limit EOF), every byte counted,
	// and no hidden terminal error carried alongside the final compressed bytes.
	if compressed.terminal != io.EOF || compressed.count != target.Bytes || ctx.Err() != nil ||
		"sha256:"+hex.EncodeToString(compressed.digest.Sum(nil)) != target.SHA256 {
		return errReleaseArchive
	}
	return nil
}

// The one extra byte is a sentinel, not part of an accepted archive. Preserve
// n+error from the underlying stream even when bufio/gzip consumed those bytes
// successfully, and reject zero-progress readers rather than spinning.
type releaseCompressedReader struct {
	ctx      context.Context
	r        io.Reader
	expected int64
	count    int64
	digest   hash.Hash
	terminal error
}

func (r *releaseCompressedReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.terminal != nil {
		return 0, r.terminal
	}
	if err := r.ctx.Err(); err != nil {
		r.terminal = err
		return 0, err
	}
	remain := r.expected + 1 - r.count
	if remain <= 0 {
		r.terminal = errReleaseArchive
		return 0, r.terminal
	}
	if int64(len(p)) > remain {
		p = p[:remain]
	}
	n, err := r.r.Read(p)
	if n < 0 || n > len(p) {
		r.terminal = errReleaseArchive
		return 0, r.terminal
	}
	if n > 0 {
		r.count += int64(n)
		_, _ = r.digest.Write(p[:n])
	}
	if r.count > r.expected || (n == 0 && err == nil) {
		err = errReleaseArchive
	}
	if err != nil {
		r.terminal = err
	}
	return n, err
}
