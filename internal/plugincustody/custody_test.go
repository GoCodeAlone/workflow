package plugincustody

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

const sourceManifest = `{"name":"workflow-plugin-fixture","version":"0.0.0","repository":"https://github.com/example/workflow-plugin-fixture","downloads":[{"os":"linux","arch":"amd64","url":"https://github.com/example/workflow-plugin-fixture/releases/download/v0.0.0/fixture.tar.gz"},{"url":"https://example.invalid/unchanged"}],"capabilities":{"nested":{"limit":9007199254740993}},"required_secrets":[{"name":"SYNTHETIC","sensitive":true}]}`
const stampedManifest = `{"repository":"https://github.com/example/workflow-plugin-fixture","version":"1.2.3","name":"workflow-plugin-fixture","downloads":[{"url":"https://github.com/example/workflow-plugin-fixture/releases/download/v1.2.3/fixture.tar.gz","arch":"amd64","os":"linux"},{"url":"https://example.invalid/unchanged"}],"capabilities":{"nested":{"limit":9007199254740993}},"required_secrets":[{"sensitive":true,"name":"SYNTHETIC"}]}`

type fixtureEntry struct {
	name, content string
	kind          byte
	link          string
	pax           bool
}

func fixtureTar(t *testing.T, entries ...fixtureEntry) []byte {
	t.Helper()
	var raw bytes.Buffer
	w := tar.NewWriter(&raw)
	for _, e := range entries {
		kind := e.kind
		if kind == 0 {
			kind = tar.TypeReg
		}
		header := &tar.Header{Name: e.name, Mode: 0600, Typeflag: kind, Linkname: e.link, Size: int64(len(e.content)), Format: tar.FormatUSTAR}
		if e.pax {
			header.Format = tar.FormatPAX
			header.PAXRecords = map[string]string{"fixture.note": "hidden"}
		}
		if err := w.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return raw.Bytes()
}

func fixtureGzip(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(raw); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func fixtureTarget(archive []byte) TemplateArchive {
	return TemplateArchive{PluginName: "workflow-plugin-fixture", Repository: "example/workflow-plugin-fixture", Version: "1.2.3", SourceManifest: []byte(sourceManifest), ArchiveBytes: int64(len(archive)), ArchiveSHA256: digest(archive)}
}

func fixtureManifestArchive(t *testing.T, manifest string) []byte {
	t.Helper()
	return fixtureGzip(t, fixtureTar(t,
		fixtureEntry{name: "plugin.json", content: manifest},
		fixtureEntry{name: "contracts/", kind: tar.TypeDir},
		fixtureEntry{name: "contracts/example.json", content: "{}"},
		fixtureEntry{name: "fixture", content: "not executable"},
	))
}

func TestTemplateArchiveVerifiedProjection(t *testing.T) {
	archive := fixtureManifestArchive(t, stampedManifest)
	target := fixtureTarget(archive)
	proof, err := VerifyTemplateArchive(t.Context(), target, bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	want := Proof{ArchiveBytes: int64(len(archive)), ArchiveSHA256: digest(archive), SourceSHA256: digest([]byte(sourceManifest)), ManifestSHA256: digest([]byte(stampedManifest))}
	if proof != want {
		t.Fatalf("proof = %+v, want %+v", proof, want)
	}
	if !bytes.Equal(target.SourceManifest, []byte(sourceManifest)) {
		t.Fatal("source was mutated")
	}
}

func TestTemplateArchiveManifestRefusals(t *testing.T) {
	cases := map[string]string{
		"wrong version":              strings.Replace(stampedManifest, `"version":"1.2.3"`, `"version":"1.2.4"`, 1),
		"wrong name":                 strings.Replace(stampedManifest, `"name":"workflow-plugin-fixture"`, `"name":"other"`, 1),
		"foreign URL":                strings.Replace(stampedManifest, "github.com/example/workflow-plugin-fixture/releases", "github.com/other/workflow-plugin-fixture/releases", 1),
		"changed invariant URL":      strings.Replace(stampedManifest, "https://example.invalid/unchanged", "https://example.invalid/changed", 1),
		"nested duplicate":           strings.Replace(stampedManifest, `"limit":9007199254740993`, `"limit":0,"limit":9007199254740993`, 1),
		"nested case alias":          strings.Replace(stampedManifest, `"limit":9007199254740993`, `"LIMIT":0,"limit":9007199254740993`, 1),
		"number precision":           strings.Replace(stampedManifest, "9007199254740993", "9007199254740992", 1),
		"changed number spelling":    strings.Replace(stampedManifest, "9007199254740993", "9007199254740993.0", 1),
		"changed secret declaration": strings.Replace(stampedManifest, `"sensitive":true`, `"sensitive":false`, 1),
		"manifest field added":       strings.Replace(stampedManifest, `"version":"1.2.3"`, `"version":"1.2.3","new":true`, 1),
		"trailing JSON":              stampedManifest + "{}",
		"invalid UTF8":               strings.Replace(stampedManifest, "SYNTHETIC", string([]byte{0xff}), 1),
		"invalid escaped surrogate":  strings.Replace(stampedManifest, "SYNTHETIC", `\ud800`, 1),
	}
	for name, manifest := range cases {
		t.Run(name, func(t *testing.T) {
			archive := fixtureManifestArchive(t, manifest)
			if proof, err := VerifyTemplateArchive(t.Context(), fixtureTarget(archive), bytes.NewReader(archive)); err == nil || proof != (Proof{}) {
				t.Fatalf("invalid manifest admitted: proof=%+v err=%v", proof, err)
			}
		})
	}
}

func TestTemplateArchiveInvalidSourceAndTarget(t *testing.T) {
	archive := fixtureManifestArchive(t, stampedManifest)
	cases := map[string]func(*TemplateArchive){
		"non-template": func(s *TemplateArchive) {
			s.SourceManifest = []byte(strings.Replace(sourceManifest, `"version":"0.0.0"`, `"version":"1.2.3"`, 1))
		},
		"missing version": func(s *TemplateArchive) {
			s.SourceManifest = []byte(strings.Replace(sourceManifest, `"version":"0.0.0",`, "", 1))
		},
		"case alias": func(s *TemplateArchive) {
			s.SourceManifest = []byte(strings.Replace(sourceManifest, `"version"`, `"Version"`, 1))
		},
		"duplicate": func(s *TemplateArchive) {
			s.SourceManifest = []byte(strings.Replace(sourceManifest, `"version":"0.0.0"`, `"version":"2.0.0","version":"0.0.0"`, 1))
		},
		"nested source duplicate": func(s *TemplateArchive) {
			s.SourceManifest = []byte(strings.Replace(sourceManifest, `"limit":9007199254740993`, `"limit":0,"limit":9007199254740993`, 1))
		},
		"malformed source": func(s *TemplateArchive) { s.SourceManifest = []byte("{") },
		"template URL query": func(s *TemplateArchive) {
			s.SourceManifest = []byte(strings.Replace(sourceManifest, "fixture.tar.gz", "fixture.tar.gz?x=1", 1))
		},
		"wrong repository":      func(s *TemplateArchive) { s.Repository = "example/other" },
		"wrong expected plugin": func(s *TemplateArchive) { s.PluginName = "other" },
		"mutable target":        func(s *TemplateArchive) { s.Version = "latest" },
		"prerelease target":     func(s *TemplateArchive) { s.Version = "1.2.3-rc.1" },
		"zero target":           func(s *TemplateArchive) { s.Version = "0.0.0" },
		"missing digest":        func(s *TemplateArchive) { s.ArchiveSHA256 = "" },
		"wrong digest":          func(s *TemplateArchive) { s.ArchiveSHA256 = "sha256:" + strings.Repeat("0", 64) },
		"noncanonical digest":   func(s *TemplateArchive) { s.ArchiveSHA256 = "sha256:" + strings.Repeat("A", 64) },
		"wrong size short":      func(s *TemplateArchive) { s.ArchiveBytes-- },
		"wrong size long":       func(s *TemplateArchive) { s.ArchiveBytes++ },
		"oversize compressed":   func(s *TemplateArchive) { s.ArchiveBytes = (64 << 20) + 1 },
		"zero size":             func(s *TemplateArchive) { s.ArchiveBytes = 0 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			target := fixtureTarget(archive)
			mutate(&target)
			if proof, err := VerifyTemplateArchive(t.Context(), target, bytes.NewReader(archive)); err == nil || proof != (Proof{}) {
				t.Fatalf("invalid source/target admitted: proof=%+v err=%v", proof, err)
			}
		})
	}
}

func TestTemplateArchiveTarMemberRefusals(t *testing.T) {
	cases := map[string][]fixtureEntry{
		"duplicate root manifest": {{name: "plugin.json", content: stampedManifest}},
		"trailing dot manifest":   {{name: "plugin.json.", content: stampedManifest}},
		"windows device name":     {{name: "CON.txt", content: "x"}},
		"case root manifest":      {{name: "Plugin.json", content: stampedManifest}},
		"nested manifest":         {{name: "nested/plugin.json", content: stampedManifest}},
		"traversal":               {{name: "../outside", content: "x"}},
		"absolute":                {{name: "/outside", content: "x"}},
		"backslash":               {{name: `x\y`, content: "x"}},
		"drive":                   {{name: "C:/name", content: "x"}},
		"double slash":            {{name: "a//b", content: "x"}},
		"dot segment":             {{name: "a/./b", content: "x"}},
		"symlink":                 {{name: "sym", kind: tar.TypeSymlink, link: "plugin.json"}},
		"hardlink":                {{name: "hard", kind: tar.TypeLink, link: "plugin.json"}},
		"pax hidden header":       {{name: "extra", content: "x", pax: true}},
		"case parent alias":       {{name: "Contracts/a", content: "x"}, {name: "contracts/b", content: "x"}},
		"file parent":             {{name: "a", content: "x"}, {name: "a/b", content: "x"}},
		"late file parent":        {{name: "a/b", content: "x"}, {name: "a", content: "x"}},
		"duplicate other member":  {{name: "other", content: "x"}, {name: "other", content: "x"}},
	}
	for name, extra := range cases {
		t.Run(name, func(t *testing.T) {
			entries := append([]fixtureEntry{{name: "plugin.json", content: stampedManifest}}, extra...)
			archive := fixtureGzip(t, fixtureTar(t, entries...))
			if proof, err := VerifyTemplateArchive(t.Context(), fixtureTarget(archive), bytes.NewReader(archive)); err == nil || proof != (Proof{}) {
				t.Fatalf("unsafe tar admitted: proof=%+v err=%v", proof, err)
			}
		})
	}
}

func fixtureChecksum(raw []byte) {
	for i := 148; i < 156; i++ {
		raw[i] = ' '
	}
	sum := 0
	for _, b := range raw[:512] {
		sum += int(b)
	}
	copy(raw[148:156], fmt.Sprintf("%06o\x00 ", sum))
}

func TestTemplateArchiveRawUSTARFraming(t *testing.T) {
	original := fixtureTar(t, fixtureEntry{name: "plugin.json", content: stampedManifest})
	cases := map[string]func([]byte){
		"hidden size suffix": func(raw []byte) {
			digits := fmt.Sprintf("%o", len(stampedManifest))
			clear(raw[124:136])
			copy(raw[124:136], digits)
			raw[124+len(digits)+1] = '7'
		},
		"invalid USTAR version":    func(raw []byte) { copy(raw[263:265], "01") },
		"reserved nonzero trailer": func(raw []byte) { raw[500] = 1 },
		"hidden mode suffix":       func(raw []byte) { clear(raw[100:108]); copy(raw[100:108], []byte{'6', '0', '0', 0, '7'}) },
		"hidden UID suffix":        func(raw []byte) { clear(raw[108:116]); copy(raw[108:116], []byte{'0', 0, '7'}) },
		"hidden GID suffix":        func(raw []byte) { clear(raw[116:124]); copy(raw[116:124], []byte{'0', 0, '7'}) },
		"hidden mtime suffix":      func(raw []byte) { clear(raw[136:148]); copy(raw[136:148], []byte{'0', 0, '7'}) },
		"hidden devmajor suffix":   func(raw []byte) { clear(raw[329:337]); copy(raw[329:337], []byte{'0', 0, '7'}) },
		"hidden devminor suffix":   func(raw []byte) { clear(raw[337:345]); copy(raw[337:345], []byte{'0', 0, '7'}) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			raw := bytes.Clone(original)
			mutate(raw)
			fixtureChecksum(raw)
			archive := fixtureGzip(t, raw)
			if proof, err := VerifyTemplateArchive(t.Context(), fixtureTarget(archive), bytes.NewReader(archive)); err == nil || proof != (Proof{}) {
				t.Fatalf("noncanonical raw header admitted: proof=%+v err=%v", proof, err)
			}
		})
	}
	t.Run("hidden checksum suffix", func(t *testing.T) {
		raw := bytes.Clone(original)
		fixtureChecksum(raw)
		// Checksum has six digits followed by NUL and space. The old Go
		// parser accepted a nonpadding byte after NUL; its checksum sum
		// excludes the checksum field itself.
		raw[155] = '7'
		archive := fixtureGzip(t, raw)
		if proof, err := VerifyTemplateArchive(t.Context(), fixtureTarget(archive), bytes.NewReader(archive)); err == nil || proof != (Proof{}) {
			t.Fatalf("hidden checksum suffix admitted: proof=%+v err=%v", proof, err)
		}
	})
	t.Run("canonical space padding and unused device fields", func(t *testing.T) {
		raw := bytes.Clone(original)
		clear(raw[124:136])
		copy(raw[124:136], fmt.Sprintf("%10o ", len(stampedManifest)))
		clear(raw[329:345])
		fixtureChecksum(raw)
		archive := fixtureGzip(t, raw)
		if _, err := VerifyTemplateArchive(t.Context(), fixtureTarget(archive), bytes.NewReader(archive)); err != nil {
			t.Fatalf("canonical octal padding and unused fields refused: %v", err)
		}
	})
}

type finalStatusReader struct {
	*bytes.Reader
	status error
}

func (r finalStatusReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 && r.Len() == 0 {
		return n, r.status
	}
	return n, err
}

// Every oversized identity also has an otherwise matching source/archive;
// refusal must precede even the first body read, not rely on projection drift.
type unreadArchive struct{ t *testing.T }

func (r unreadArchive) Read([]byte) (int, error) {
	r.t.Fatal("archive body read before identity length validation")
	return 0, io.EOF
}

func fixtureIdentityTarget(t *testing.T, name, repo, version string) (TemplateArchive, []byte) {
	t.Helper()
	source := strings.ReplaceAll(sourceManifest, "example/workflow-plugin-fixture", repo)
	source = strings.Replace(source, `"name":"workflow-plugin-fixture"`, `"name":"`+name+`"`, 1)
	stamped := strings.ReplaceAll(stampedManifest, "example/workflow-plugin-fixture", repo)
	stamped = strings.Replace(stamped, `"name":"workflow-plugin-fixture"`, `"name":"`+name+`"`, 1)
	stamped = strings.ReplaceAll(stamped, "1.2.3", version)
	archive := fixtureManifestArchive(t, stamped)
	target := fixtureTarget(archive)
	target.PluginName = name
	target.Repository = repo
	target.Version = version
	target.SourceManifest = []byte(source)
	return target, archive
}

func TestTemplateArchiveIdentityBounds(t *testing.T) {
	for _, delta := range []int{0, 1} {
		for _, kind := range []string{"version", "repository", "name"} {
			t.Run(fmt.Sprintf("%s_%d", kind, delta), func(t *testing.T) {
				name, repo, version := "workflow-plugin-fixture", "example/workflow-plugin-fixture", "1.2.3"
				switch kind {
				case "version":
					version = strings.Repeat("1", maxTemplateVersionBytes-4+delta) + ".0.1"
				case "repository":
					repo = "a/" + strings.Repeat("r", maxTemplateRepositoryBytes-2+delta)
				case "name":
					name = strings.Repeat("p", maxTemplatePluginNameBytes+delta)
				}
				target, archive := fixtureIdentityTarget(t, name, repo, version)
				if delta == 0 {
					if _, err := VerifyTemplateArchive(t.Context(), target, bytes.NewReader(archive)); err != nil {
						t.Fatalf("identity at bound rejected: %v", err)
					}
				} else if proof, err := VerifyTemplateArchive(t.Context(), target, unreadArchive{t}); err == nil || proof != (Proof{}) {
					t.Fatalf("identity over bound admitted: proof=%+v err=%v", proof, err)
				}
			})
		}
	}
}

func TestTemplateArchiveFinalReadStatus(t *testing.T) {
	archive := fixtureManifestArchive(t, stampedManifest)
	target := fixtureTarget(archive)
	bad := finalStatusReader{bytes.NewReader(archive), errors.New("synthetic transport failure")}
	if proof, err := VerifyTemplateArchive(t.Context(), target, bad); err == nil || proof != (Proof{}) {
		t.Fatalf("matching complete bytes with terminal read error admitted: proof=%+v err=%v", proof, err)
	}
	valid := finalStatusReader{bytes.NewReader(archive), io.EOF}
	if proof, err := VerifyTemplateArchive(t.Context(), target, valid); err != nil || proof.ArchiveSHA256 != target.ArchiveSHA256 {
		t.Fatalf("matching complete bytes with EOF refused: proof=%+v err=%v", proof, err)
	}
}

func TestTemplateArchiveWholeStreamCustody(t *testing.T) {
	tarBytes := fixtureTar(t, fixtureEntry{name: "plugin.json", content: stampedManifest})
	archive := fixtureGzip(t, tarBytes)
	cases := map[string][]byte{
		"missing manifest":        fixtureGzip(t, fixtureTar(t, fixtureEntry{name: "other", content: "x"})),
		"no tar end blocks":       fixtureGzip(t, tarBytes[:len(tarBytes)-1024]),
		"one tar end block":       fixtureGzip(t, tarBytes[:len(tarBytes)-512]),
		"tar header truncation":   fixtureGzip(t, tarBytes[:40]),
		"tar data truncation":     fixtureGzip(t, tarBytes[:513]),
		"trailing tar bytes":      fixtureGzip(t, append(bytes.Clone(tarBytes), 1)),
		"excess zero tar padding": fixtureGzip(t, append(bytes.Clone(tarBytes), make([]byte, 19*512)...)),
		"second gzip member":      append(bytes.Clone(archive), archive...),
		"trailing gzip bytes":     append(bytes.Clone(archive), 0),
		"truncated gzip checksum": bytes.Clone(archive[:len(archive)-1]),
	}
	hidden := bytes.Clone(tarBytes)
	hidden[len("plugin.json")+1] = 'x'
	fixtureChecksum(hidden)
	cases["hidden tar name suffix"] = fixtureGzip(t, hidden)
	badCRC := bytes.Clone(archive)
	badCRC[len(badCRC)-8] ^= 1
	cases["bad gzip CRC"] = badCRC
	badPad := bytes.Clone(tarBytes)
	badPad[512+len(stampedManifest)] = 1
	cases["nonzero member padding"] = fixtureGzip(t, badPad)
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			if proof, err := VerifyTemplateArchive(t.Context(), fixtureTarget(body), bytes.NewReader(body)); err == nil || proof != (Proof{}) {
				t.Fatalf("malformed stream admitted: proof=%+v err=%v", proof, err)
			}
		})
	}
	// One complete zero record is a valid bounded trailing pad.
	padded := fixtureGzip(t, append(bytes.Clone(tarBytes), make([]byte, 512)...))
	if _, err := VerifyTemplateArchive(t.Context(), fixtureTarget(padded), bytes.NewReader(padded)); err != nil {
		t.Fatalf("whole zero padding: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if proof, err := VerifyTemplateArchive(ctx, fixtureTarget(archive), bytes.NewReader(archive)); err == nil || proof != (Proof{}) {
		t.Fatal("canceled invocation admitted")
	}
}

func TestTemplateArchiveIndependentLimits(t *testing.T) {
	archive := fixtureManifestArchive(t, stampedManifest)
	normal := archiveLimits{compressed: 64 << 20, expanded: 256 << 20, entry: 128 << 20, metadata: 1 << 20, members: 512}
	changes := map[string]func(*archiveLimits){
		"compressed": func(l *archiveLimits) { l.compressed = int64(len(archive)) - 1 },
		"expanded":   func(l *archiveLimits) { l.expanded = 512 },
		"entry":      func(l *archiveLimits) { l.entry = int64(len(stampedManifest)) - 1 },
		"metadata":   func(l *archiveLimits) { l.metadata = int64(len(sourceManifest)) - 1 },
		"members":    func(l *archiveLimits) { l.members = 1 },
	}
	// A valid semantic member can still exceed the independent metadata limit.
	padded := fixtureManifestArchive(t, stampedManifest+strings.Repeat(" ", 1024))
	l := normal
	l.metadata = int64(max(len(sourceManifest), len(stampedManifest))) + 5
	if proof, err := verifyTemplateArchive(t.Context(), fixtureTarget(padded), bytes.NewReader(padded), l); err == nil || proof != (Proof{}) {
		t.Fatal("archive metadata limit not enforced")
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			l := normal
			change(&l)
			if proof, err := verifyTemplateArchive(t.Context(), fixtureTarget(archive), bytes.NewReader(archive), l); err == nil || proof != (Proof{}) {
				t.Fatalf("limit not enforced: proof=%+v err=%v", proof, err)
			}
		})
	}
}

func TestVersionedTemplateArchiveExactStamp(t *testing.T) {
	const name = "workflow-plugin-fixture"
	const origin = "https://github.com/example/" + name
	manifest := func(version, directoryVersion, filenameVersion string) string {
		downloads := []string{}
		for _, os := range []string{"linux", "darwin", "windows"} {
			for _, arch := range []string{"amd64", "arm64"} {
				downloads = append(downloads, fmt.Sprintf(`{"os":%q,"arch":%q,"url":%q}`,
					os, arch, origin+"/releases/download/v"+directoryVersion+"/"+name+"_"+filenameVersion+"_"+os+"_"+arch+".tar.gz"))
			}
		}
		return fmt.Sprintf(`{"name":%q,"version":%q,"repository":%q,"private":true,"license":"Proprietary","downloads":[%s]}`,
			name, version, origin, strings.Join(downloads, ","))
	}
	source := manifest("0.0.0", "0.0.0", "0.0.0")
	stamped := manifest("1.2.3", "1.2.3", "1.2.3")
	for _, tc := range []struct {
		name, source, stamped string
		mode                  TemplateStampMode
		ok                    bool
	}{
		{"exact", source, stamped, TemplateStampGoReleaserVersioned, true},
		{"directory_only", source, manifest("1.2.3", "1.2.3", "0.0.0"), TemplateStampGoReleaserVersioned, false},
		{"filename_only", source, manifest("1.2.3", "0.0.0", "1.2.3"), TemplateStampGoReleaserVersioned, false},
		{"legacy_contract", source, stamped, TemplateStampDirectoryOnly, false},
		{"unknown_contract", source, stamped, TemplateStampMode(99), false},
		{"foreign_source", strings.Replace(source, origin+"/releases", "https://github.com/foreign/fixture/releases", 1), stamped, TemplateStampGoReleaserVersioned, false},
		{"wrong_source_basename", strings.Replace(source, name+"_0.0.0_linux_amd64", "foreign_0.0.0_linux_amd64", 1), stamped, TemplateStampGoReleaserVersioned, false},
		{"duplicate_platform", strings.Replace(source, `"arch":"arm64"`, `"arch":"amd64"`, 1), stamped, TemplateStampGoReleaserVersioned, false},
		{"private_drift", source, strings.Replace(stamped, `"private":true`, `"private":false`, 1), TemplateStampGoReleaserVersioned, false},
		{"license_drift", source, strings.Replace(stamped, "Proprietary", "MIT", 1), TemplateStampGoReleaserVersioned, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := fixtureManifestArchive(t, tc.stamped)
			target := fixtureTarget(archive)
			target.SourceManifest = []byte(tc.source)
			target.Stamp = tc.mode
			proof, err := VerifyTemplateArchive(t.Context(), target, bytes.NewReader(archive))
			if tc.ok {
				if err != nil || proof.ManifestSHA256 != digest([]byte(stamped)) || proof.SourceSHA256 != digest([]byte(source)) || proof.ArchiveSHA256 != digest(archive) {
					t.Fatalf("versioned template proof invalid: %+v %v", proof, err)
				}
			} else if err == nil || proof != (Proof{}) {
				t.Fatalf("invalid versioned template admitted: %+v %v", proof, err)
			}
		})
	}
}
