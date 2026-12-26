// Package imagecustody validates inert single-image custody evidence. Expected
// facts must come from an independently authenticated CI adapter; this package
// does not authenticate them and never imports or publishes an image.
package imagecustody

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"path"
	"reflect"
	"strings"
	"unicode/utf8"
)

type Source struct {
	Repository, Commit, WorkflowPath, WorkflowBlob string
	Run, Attempt                                   uint64
	Job, UploadStep                                string
}
type Witness struct {
	Source                                      Source
	CaptureID                                   string
	Role, BuildInputs, Config, Platform, Policy string
	DiffIDs, LaunchIDs                          []string
}
type Target struct {
	Witness             Witness
	Name, ArchiveDigest string
	ArchiveSize         int64
}
type Receipt struct {
	Version      int
	CaptureID    string
	Source       Source
	App, Migrate Target
}

// Expected consists of facts provided by a future trusted CI adapter, not
// evidence authenticated by VerifyBundle. UploadTrace identifies the verified
// named sole-uploader trace. BuildInputs identifies the verified input manifest.
type Expected struct {
	CaptureID      string
	Source         Source
	UploadTrace    string
	ArtifactID     uint64
	ArtifactDigest string
	ArtifactSize   int64
	App, Migrate   Witness
}
type Limits struct {
	ArtifactBytes, ArchiveBytes, ExpandedBytes, EntryBytes, MetadataBytes int64
	Entries, Layers                                                       int
}

func defaultLimits() Limits {
	return Limits{ArtifactBytes: 1 << 30, ArchiveBytes: 1 << 30, ExpandedBytes: 2 << 30, EntryBytes: 1 << 30, MetadataBytes: 1 << 20, Entries: 256, Layers: 128}
}

type manifestImage struct {
	Config   string   `json:"Config"`
	RepoTags []string `json:"RepoTags"`
	Layers   []string `json:"Layers"`
}
type imageConfig struct {
	OS           string `json:"os"`
	Architecture string `json:"architecture"`
	RootFS       struct {
		Type    string   `json:"type"`
		DiffIDs []string `json:"diff_ids"`
	} `json:"rootfs"`
}

func digest(b []byte) string { s := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(s[:]) }
func validHex(s string, n int) bool {
	if len(s) != n || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
func validDigest(s string) bool {
	return strings.HasPrefix(s, "sha256:") && validHex(strings.TrimPrefix(s, "sha256:"), 64)
}
func safeName(s string) bool {
	if len(s) == 0 || len(s) > 255 || path.Clean(s) != s || strings.HasPrefix(s, "/") {
		return false
	}
	for _, part := range strings.Split(s, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	for _, c := range s {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && !strings.ContainsRune("._-/", c) {
			return false
		}
	}
	return true
}
func validSource(s Source) bool {
	return safeName(s.Repository) && strings.Count(s.Repository, "/") == 1 && validHex(s.Commit, 40) && safeName(s.WorkflowPath) && validHex(s.WorkflowBlob, 40) && s.Run > 0 && s.Attempt > 0 && s.Job != "" && s.UploadStep != ""
}
func validWitness(w Witness, role string, l Limits) bool {
	if w.Role != role || w.Platform != "linux/amd64" || w.Policy != "plain-single-image" || !validDigest(w.BuildInputs) || !validDigest(w.Config) || len(w.DiffIDs) == 0 || len(w.DiffIDs) > l.Layers || len(w.LaunchIDs) == 0 || len(w.LaunchIDs) > l.Entries {
		return false
	}
	for _, v := range w.DiffIDs {
		if !validDigest(v) {
			return false
		}
	}
	for _, v := range w.LaunchIDs {
		if v != w.Config {
			return false
		}
	}
	return true
}

// VerifyBundle validates a canonical, bounded ZIP containing exactly one
// capture receipt and its app/migrate Docker-save TARs. Returned receipt is
// inert evidence only, never publish authorization. The caller owns an
// immutable ReaderAt for this entire call; an actual CI adapter must enforce
// source/transport authenticity and immutable file custody independently.
func VerifyBundle(r io.ReaderAt, e Expected, l Limits) (Receipt, error) {
	var rec Receipt
	if l.ArtifactBytes <= 0 || l.ArchiveBytes <= 0 || l.ExpandedBytes <= 0 || l.ExpandedBytes > 1<<33 || l.EntryBytes <= 0 || l.MetadataBytes <= 0 || l.Entries <= 0 || l.Layers <= 0 || l.ArtifactBytes > 1<<32-1 || l.ArchiveBytes > 1<<32-1 || l.MetadataBytes > 16<<20 || l.Entries > 4096 || l.Layers > 4096 {
		return rec, errors.New("invalid custody limits")
	}
	if !validSource(e.Source) || !validDigest(e.CaptureID) || e.App.Source != e.Source || e.Migrate.Source != e.Source || e.App.CaptureID != e.CaptureID || e.Migrate.CaptureID != e.CaptureID || e.UploadTrace == "" || e.ArtifactID == 0 || !validDigest(e.ArtifactDigest) || e.ArtifactSize < 22 || e.ArtifactSize > l.ArtifactBytes || !validWitness(e.App, "app", l) || !validWitness(e.Migrate, "migrate", l) {
		return rec, errors.New("invalid expected custody facts")
	}
	var extra [1]byte
	n, err := r.ReadAt(extra[:], e.ArtifactSize)
	if n != 0 || err != io.EOF {
		return rec, errors.New("artifact length mismatch")
	}
	h := sha256.New()
	n64, err := io.Copy(h, io.NewSectionReader(r, 0, e.ArtifactSize))
	if err != nil || n64 != e.ArtifactSize || "sha256:"+hex.EncodeToString(h.Sum(nil)) != e.ArtifactDigest {
		return rec, errors.New("artifact digest mismatch")
	}
	if err := precheckZIP(r, e.ArtifactSize); err != nil {
		return rec, err
	}
	z, err := zip.NewReader(r, e.ArtifactSize)
	if err != nil {
		return rec, errors.New("invalid artifact ZIP")
	}
	if err := validateZIPLayout(r, e.ArtifactSize, z); err != nil {
		return rec, err
	}
	files := map[string]*zip.File{}
	var expanded uint64
	for _, f := range z.File {
		if f.Name != "capture.json" && f.Name != "app.tar" && f.Name != "migrate.tar" || files[f.Name] != nil || !f.Mode().IsRegular() {
			return rec, errors.New("unexpected ZIP entry")
		}
		if f.UncompressedSize64 > uint64(l.ArchiveBytes) || f.CompressedSize64 > uint64(l.ArtifactBytes) || f.CompressedSize64 == 0 || f.UncompressedSize64 > 1024*f.CompressedSize64 || f.UncompressedSize64 > uint64(l.ExpandedBytes)-expanded {
			return rec, errors.New("ZIP entry exceeds limit")
		}
		expanded += f.UncompressedSize64
		files[f.Name] = f
	}
	if len(files) != 3 {
		return rec, errors.New("incomplete artifact")
	}
	b, err := readZIPMetadata(files["capture.json"], l.MetadataBytes)
	if err != nil {
		return rec, err
	}
	if err = decodeJSON(b, &rec, true); err != nil {
		return Receipt{}, errors.New("invalid capture receipt")
	}
	if rec.Version != 1 || rec.CaptureID != e.CaptureID || rec.Source != e.Source || !reflect.DeepEqual(rec.App.Witness, e.App) || !reflect.DeepEqual(rec.Migrate.Witness, e.Migrate) {
		return Receipt{}, errors.New("capture identity mismatch")
	}
	for _, target := range []*Target{&rec.App, &rec.Migrate} {
		if target.Name != target.Witness.Role+".tar" || target.ArchiveSize <= 0 || target.ArchiveSize > l.ArchiveBytes || !validDigest(target.ArchiveDigest) {
			return Receipt{}, errors.New("invalid archive claim")
		}
		f := files[target.Name]
		if f.UncompressedSize64 != uint64(target.ArchiveSize) {
			return Receipt{}, errors.New("archive size mismatch")
		}
		body, err := openExactZIPEntry(f)
		if err != nil {
			return Receipt{}, errors.New("archive open failed")
		}
		err = verifyTAR(body, *target, l)
		closeErr := body.Close()
		if err != nil {
			return Receipt{}, err
		}
		if closeErr != nil {
			return Receipt{}, errors.New("archive close failed")
		}
	}
	return rec, nil
}

// exactZIPEntry uses the bounded raw ZIP section. A buffered ByteReader lets
// flate stop at the first stream end without hiding unread raw bytes. Both
// Store and Deflate verify full raw exhaustion, exact expanded size and CRC,
// including declared CRC zero. No caller may accept an entry without EOF.
type exactZIPEntry struct {
	raw         *io.LimitedReader
	buf         *bufio.Reader
	decoded     io.ReadCloser
	remaining   int64
	expectedCRC uint32
	crc         uint32
	done        bool
}

func openExactZIPEntry(f *zip.File) (io.ReadCloser, error) {
	raw, err := f.OpenRaw()
	if err != nil {
		return nil, errors.New("ZIP raw entry unavailable")
	}
	if f.CompressedSize64 > 1<<32-1 || f.UncompressedSize64 > 1<<32-1 {
		return nil, errors.New("ZIP entry size unsupported")
	}
	limited := &io.LimitedReader{R: raw, N: int64(f.CompressedSize64)}
	buffered := bufio.NewReader(limited)
	var decoded io.ReadCloser
	switch f.Method {
	case zip.Store:
		if f.CompressedSize64 != f.UncompressedSize64 {
			return nil, errors.New("ZIP stored entry size mismatch")
		}
		decoded = io.NopCloser(buffered)
	case zip.Deflate:
		decoded = flate.NewReader(buffered)
	default:
		return nil, errors.New("unsupported ZIP compression")
	}
	return &exactZIPEntry{raw: limited, buf: buffered, decoded: decoded, remaining: int64(f.UncompressedSize64), expectedCRC: f.CRC32}, nil
}
func (r *exactZIPEntry) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if int64(len(p)) > r.remaining+1 {
		p = p[:r.remaining+1]
	}
	n, err := r.decoded.Read(p)
	if n < 0 || n > len(p) || int64(n) > r.remaining {
		return 0, errors.New("ZIP expanded size exceeded")
	}
	r.remaining -= int64(n)
	r.crc = crc32.Update(r.crc, crc32.IEEETable, p[:n])
	if err == io.EOF {
		if r.remaining != 0 || r.crc != r.expectedCRC || r.raw.N != 0 || r.buf.Buffered() != 0 {
			return n, errors.New("ZIP entry size, CRC or raw stream mismatch")
		}
		r.done = true
	}
	return n, err
}
func (r *exactZIPEntry) Close() error {
	err := r.decoded.Close()
	if !r.done {
		return errors.New("ZIP entry was not fully validated")
	}
	return err
}

func readZIPMetadata(f *zip.File, max int64) ([]byte, error) {
	if max <= 0 || max > 16<<20 || f.UncompressedSize64 > uint64(max) {
		return nil, errors.New("metadata limit")
	}
	r, err := openExactZIPEntry(f)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil || int64(len(b)) > max || uint64(len(b)) != f.UncompressedSize64 {
		return nil, errors.New("metadata read failed")
	}
	return b, nil
}

// Limit directory parsing before zip.NewReader can allocate or walk attacker
// controlled records. Exactly three short canonical ASCII names are supported.
func precheckZIP(r io.ReaderAt, size int64) error {
	var end [22]byte
	if _, err := r.ReadAt(end[:], size-22); err != nil {
		return errors.New("ZIP end unavailable")
	}
	u16 := binary.LittleEndian.Uint16
	u32 := binary.LittleEndian.Uint32
	n, off := int64(u32(end[12:])), int64(u32(end[16:]))
	if u32(end[:]) != 0x06054b50 || u16(end[4:]) != 0 || u16(end[6:]) != 0 || u16(end[8:]) != 3 || u16(end[10:]) != 3 || u16(end[20:]) != 0 || n < 3*46 || n > 3*(46+255) || off+n != size-22 {
		return errors.New("ZIP central directory exceeds canonical bounds")
	}
	return nil
}

// Canonical ZIP subset: no prefix/suffix, ZIP64, comment, alias/extra fields,
// hidden local entry or gap. Local records must exactly exhaust pre-central data.
func validateZIPLayout(r io.ReaderAt, size int64, z *zip.Reader) error {
	if size < 22 || size > 1<<32-1 {
		return errors.New("ZIP layout size unsupported")
	}
	read := func(off int64, n int) ([]byte, error) {
		if off < 0 || int64(n) > size-off {
			return nil, io.ErrUnexpectedEOF
		}
		b := make([]byte, n)
		_, err := r.ReadAt(b, off)
		return b, err
	}
	u16 := binary.LittleEndian.Uint16
	u32 := binary.LittleEndian.Uint32
	end, err := read(size-22, 22)
	if err != nil || u32(end) != 0x06054b50 || u16(end[4:]) != 0 || u16(end[6:]) != 0 || u16(end[8:]) != 3 || u16(end[10:]) != 3 || u16(end[20:]) != 0 || len(z.File) != 3 || z.Comment != "" {
		return errors.New("noncanonical ZIP end")
	}
	central := int64(u32(end[16:]))
	if central+int64(u32(end[12:])) != size-22 {
		return errors.New("invalid ZIP central boundary")
	}
	var off int64
	cpos := central
	for _, f := range z.File {
		if !safeName(f.Name) || len(f.Extra) != 0 || f.Comment != "" || f.Flags & ^uint16(0x808) != 0 || f.Method != zip.Store && f.Method != zip.Deflate || f.CompressedSize64 > 1<<32-1 || f.CompressedSize64 > uint64(size) || f.UncompressedSize64 > 1<<32-1 {
			return errors.New("unsupported ZIP entry")
		}
		c, err := read(cpos, 46)
		if err != nil || u32(c) != 0x02014b50 || u16(c[8:]) != f.Flags || u16(c[10:]) != f.Method || u32(c[16:]) != f.CRC32 || uint64(u32(c[20:])) != f.CompressedSize64 || uint64(u32(c[24:])) != f.UncompressedSize64 || int(u16(c[28:])) != len(f.Name) || u16(c[30:]) != 0 || u16(c[32:]) != 0 || u16(c[34:]) != 0 || int64(u32(c[42:])) != off {
			return errors.New("ZIP central record mismatch")
		}
		cname, err := read(cpos+46, len(f.Name))
		if err != nil || string(cname) != f.Name {
			return errors.New("ZIP central name mismatch")
		}
		cpos += 46 + int64(len(f.Name))
		local, err := read(off, 30)
		if err != nil || u32(local) != 0x04034b50 || u16(local[6:]) != f.Flags || u16(local[8:]) != f.Method || u16(local[28:]) != 0 || int(u16(local[26:])) != len(f.Name) {
			return errors.New("invalid ZIP local header")
		}
		name, err := read(off+30, len(f.Name))
		if err != nil || string(name) != f.Name {
			return errors.New("ZIP name mismatch")
		}
		data := off + 30 + int64(len(name))
		actual, err := f.DataOffset()
		if err != nil || actual != data {
			return errors.New("ZIP local offset mismatch")
		}
		off = data + int64(f.CompressedSize64)
		if off > central {
			return errors.New("ZIP compressed data out of bounds")
		}
		if f.Flags&8 != 0 {
			if u32(local[14:]) != 0 || u32(local[18:]) != 0 || u32(local[22:]) != 0 {
				return errors.New("ZIP descriptor header fields")
			}
			d, err := read(off, 16)
			if err != nil || u32(d) != 0x08074b50 || u32(d[4:]) != f.CRC32 || uint64(u32(d[8:])) != f.CompressedSize64 || uint64(u32(d[12:])) != f.UncompressedSize64 {
				return errors.New("ZIP descriptor mismatch")
			}
			off += 16
		} else if u32(local[14:]) != f.CRC32 || uint64(u32(local[18:])) != f.CompressedSize64 || uint64(u32(local[22:])) != f.UncompressedSize64 {
			return errors.New("ZIP local size or CRC mismatch")
		}
	}
	if off != central || cpos != size-22 {
		return errors.New("unexpected ZIP local bytes")
	}
	return nil
}

// JSON rejects duplicate/case-alias keys recursively before typed decoding.
func decodeJSON(b []byte, out any, strict bool) error {
	if !utf8.Valid(b) {
		return errors.New("invalid UTF-8 JSON")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	var parse func(int) error
	parse = func(depth int) error {
		if depth > 32 {
			return errors.New("JSON depth")
		}
		v, err := d.Token()
		if err != nil {
			return err
		}
		switch v {
		case json.Delim('{'):
			seen := map[string]bool{}
			for d.More() {
				k, err := d.Token()
				if err != nil {
					return err
				}
				s, ok := k.(string)
				if !ok || seen[strings.ToLower(s)] {
					return errors.New("duplicate JSON key")
				}
				// encoding/json matches field names with Unicode SimpleFold.
				// This synthetic schema supports ASCII keys only, so the
				// lower-case duplicate map cannot miss a Unicode alias.
				for _, c := range s {
					if c > 127 {
						return errors.New("non-ASCII JSON key")
					}
				}
				seen[strings.ToLower(s)] = true
				if err := parse(depth + 1); err != nil {
					return err
				}
			}
			v, err = d.Token()
			if err != nil || v != json.Delim('}') {
				return errors.New("JSON object end")
			}
		case json.Delim('['):
			for d.More() {
				if err := parse(depth + 1); err != nil {
					return err
				}
			}
			v, err = d.Token()
			if err != nil || v != json.Delim(']') {
				return errors.New("JSON array end")
			}
		case json.Delim('}'), json.Delim(']'):
			return errors.New("unexpected JSON delimiter")
		}
		return nil
	}
	if err := parse(0); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("trailing JSON")
	}
	d = json.NewDecoder(bytes.NewReader(b))
	if strict {
		d.DisallowUnknownFields()
	}
	return d.Decode(out)
}

// Strict synthetic Docker-save subset: USTAR regular files only, exact two
// zero end blocks, no extra bytes, no extraction. Stream raw uncompressed layer
// bytes and compare rootfs diff IDs. Actual Docker format remains unqualified.
func verifyTAR(body io.Reader, target Target, l Limits) error {
	h := sha256.New()
	lim := &io.LimitedReader{R: io.TeeReader(body, h), N: target.ArchiveSize + 1}
	configName := strings.TrimPrefix(target.Witness.Config, "sha256:") + ".json"
	var manifest []manifestImage
	var cfg imageConfig
	entries := map[string]string{}
	seen := map[string]bool{}
	for {
		var block [512]byte
		if _, err := io.ReadFull(lim, block[:]); err != nil {
			return errors.New("invalid TAR header")
		}
		if block == [512]byte{} {
			if _, err := io.ReadFull(lim, block[:]); err != nil || block != [512]byte{} {
				return errors.New("invalid TAR terminator")
			}
			var b [1]byte
			n, err := lim.Read(b[:])
			if n != 0 || err != io.EOF || lim.N != 1 {
				return errors.New("trailing or truncated TAR")
			}
			break
		}
		th, err := tar.NewReader(bytes.NewReader(block[:])).Next()
		if err != nil || th.Format != tar.FormatUSTAR || th.Typeflag != tar.TypeReg || th.Linkname != "" || !safeName(th.Name) || th.Size < 0 || th.Size > l.EntryBytes || th.Size > lim.N-1 || len(entries) >= l.Entries {
			return errors.New("invalid TAR entry")
		}
		if seen[strings.ToLower(th.Name)] {
			return errors.New("duplicate TAR entry")
		}
		seen[strings.ToLower(th.Name)] = true
		entry := io.LimitReader(lim, th.Size)
		eh := sha256.New()
		if th.Name == "manifest.json" || th.Name == configName {
			if th.Size > l.MetadataBytes {
				return errors.New("TAR metadata limit")
			}
			b, err := io.ReadAll(io.TeeReader(entry, eh))
			if err != nil || int64(len(b)) != th.Size {
				return errors.New("TAR metadata read")
			}
			if th.Name == "manifest.json" {
				if decodeJSON(b, &manifest, true) != nil {
					return errors.New("invalid TAR manifest")
				}
			} else {
				if decodeJSON(b, &cfg, false) != nil {
					return errors.New("invalid image config")
				}
			}
		} else {
			n, err := io.Copy(eh, entry)
			if err != nil || n != th.Size {
				return errors.New("TAR layer read")
			}
		}
		entries[th.Name] = "sha256:" + hex.EncodeToString(eh.Sum(nil))
		pad := (512 - th.Size%512) % 512
		if pad > 0 {
			if _, err := io.ReadFull(lim, block[:pad]); err != nil || !bytes.Equal(block[:pad], make([]byte, pad)) {
				return errors.New("invalid TAR padding")
			}
		}
	}
	if "sha256:"+hex.EncodeToString(h.Sum(nil)) != target.ArchiveDigest {
		return errors.New("TAR archive digest mismatch")
	}
	if len(manifest) != 1 || manifest[0].Config != configName || len(manifest[0].RepoTags) != 0 || entries[configName] != target.Witness.Config || cfg.OS != "linux" || cfg.Architecture != "amd64" || cfg.RootFS.Type != "layers" || !reflect.DeepEqual(cfg.RootFS.DiffIDs, target.Witness.DiffIDs) {
		return errors.New("image config identity mismatch")
	}
	layers := manifest[0].Layers
	if len(layers) != len(target.Witness.DiffIDs) || len(layers) > l.Layers {
		return errors.New("image layer count mismatch")
	}
	used := map[string]bool{"manifest.json": true, configName: true}
	for i, name := range layers {
		if !safeName(name) || used[name] || path.Base(name) != "layer.tar" || entries[name] != target.Witness.DiffIDs[i] {
			return fmt.Errorf("image layer %d mismatch", i)
		}
		used[name] = true
	}
	if len(used) != len(entries) {
		return errors.New("unreferenced TAR entry")
	}
	return nil
}
