// Command osv-exact-adjudication applies one temporary, source-bound
// false-positive adjudication to OSV-Scanner JSON. The scanner and reporter
// remain the vulnerability detector and gate. Raw scanner results are retained.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	advisory     = "GHSA-fjhj-hvgg-j937"
	aliasCVE     = "CVE-2026-162186"
	parent       = "go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	version      = "1.48.0"
	advisoryURL  = "https://github.com/advisories/GHSA-fjhj-hvgg-j937"
	maxScanBytes = 64 << 20
)

var expires = time.Date(2027, 1, 7, 0, 0, 0, 0, time.UTC)
var reviewedModified = time.Date(2026, 12, 29, 23, 30, 5, 842783448, time.UTC)
var commitRE = regexp.MustCompile("^[0-9a-f]{40}$")

// Exact reviewed manifests and adjacent lock bytes on signed Workflow main
// 38407769. A changed source is not covered by this narrow adjudication,
// even if its scanner result reports the same package version.
var reviewedManifests = map[string]map[string]string{
	"go.mod": {
		"go.mod": "6fcef7a14b5ed4183674f15d5bb4e050c4ff93e449cb6ee5c99f5bad72ed99db",
		"go.sum": "526c2695f739355f8e48672ceac3c7fcd4fe2d08c449a3c0f334164880252205",
	},
	"example/go.mod": {
		"example/go.mod": "31448e353f466c5a122347c66ae5257299e779dbf8b78c77bc5e6aee8d188363",
		"example/go.sum": "7eae82f73c91c86a436439ed110449ae10600ea6fe1b9d0e3f5e7a31a6c5b869",
	},
}

type object map[string]json.RawMessage

type exclusion struct {
	Manifest  string `json:"manifest"`
	Ecosystem string `json:"ecosystem"`
	Package   string `json:"package"`
	Version   string `json:"version"`
	Advisory  string `json:"advisory"`
}

type report struct {
	SourceRef  string      `json:"source_ref"`
	ExpiryUTC  string      `json:"expiry_utc"`
	RawSHA256  string      `json:"raw_sha256"`
	GateSHA256 string      `json:"gate_sha256"`
	Reason     string      `json:"reason"`
	Source     string      `json:"source"`
	Excluded   []exclusion `json:"excluded"`
}

func digest(raw []byte) string {
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func parseObject(raw []byte) (object, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	t, err := d.Token()
	if err != nil || t != json.Delim('{') {
		return nil, errors.New("invalid scanner object")
	}
	out := object{}
	for d.More() {
		t, err := d.Token()
		k, ok := t.(string)
		if err != nil || !ok {
			return nil, errors.New("duplicate or invalid scanner field")
		}
		// encoding/json also matches struct keys case-insensitively.
		// Refuse ambiguous aliases before interpreting or rewriting fields.
		for prior := range out {
			if strings.EqualFold(prior, k) {
				return nil, errors.New("duplicate or invalid scanner field")
			}
		}
		var v json.RawMessage
		if err = d.Decode(&v); err != nil {
			return nil, errors.New("invalid scanner value")
		}
		out[k] = v
	}
	t, err = d.Token()
	if err != nil || t != json.Delim('}') || d.Decode(new(json.RawMessage)) != io.EOF {
		return nil, errors.New("invalid scanner object boundary")
	}
	return out, nil
}

func array(raw json.RawMessage) ([]json.RawMessage, error) {
	var v []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &v) != nil || v == nil {
		return nil, errors.New("invalid scanner array")
	}
	return v, nil
}
func str(o object, key string) (string, error) {
	var v string
	raw := o[key]
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &v) != nil {
		return "", errors.New("invalid scanner string")
	}
	return v, nil
}
func text(o object, k string) string { v, _ := str(o, k); return v }
func setArray(o object, key string, a []json.RawMessage) error {
	raw, err := json.Marshal(a)
	if err == nil {
		o[key] = raw
	}
	return err
}

func canonicalManifest(path string) string {
	switch path {
	case "go.mod", "./go.mod", "/github/workspace/go.mod":
		return "go.mod"
	case "example/go.mod", "./example/go.mod", "/github/workspace/example/go.mod":
		return "example/go.mod"
	default:
		return ""
	}
}

func exactStrings(raw json.RawMessage, want ...string) bool {
	var got []string
	if json.Unmarshal(raw, &got) != nil || len(got) != len(want) {
		return false
	}
	seen := map[string]bool{}
	for _, v := range got {
		if seen[v] {
			return false
		}
		seen[v] = true
	}
	for _, v := range want {
		if !seen[v] {
			return false
		}
	}
	return true
}

func containsString(raw json.RawMessage, want string) (bool, error) {
	var got []string
	if json.Unmarshal(raw, &got) != nil || got == nil {
		return false, errors.New("invalid scanner ID group")
	}
	for _, v := range got {
		if v == want {
			return true, nil
		}
	}
	return false, nil
}

// Match the exact current machine-data defect, not merely a CVE or package.
// The official upstream human range for this parent is <1.3.0, while the
// currently imported OSV record has an open SEMVER interval with the
// bound stored separately in databaseSpecific.
func knownFalsePositive(v object) bool {
	if text(v, "id") != advisory || !exactStrings(v["aliases"], aliasCVE) {
		return false
	}
	modified, err := time.Parse(time.RFC3339Nano, text(v, "modified"))
	if err != nil || !modified.Equal(reviewedModified) {
		return false
	}
	affected, err := array(v["affected"])
	if err != nil {
		return false
	}
	matches := 0
	for _, raw := range affected {
		a, err := parseObject(raw)
		if err != nil {
			return false
		}
		p, err := parseObject(a["package"])
		if err != nil {
			return false
		}
		if text(p, "name") != parent || text(p, "ecosystem") != "Go" {
			continue
		}
		matches++
		// An explicit affected-version list is a separate source of adverse
		// evidence. The reviewed parent record has no enumerated versions.
		for key := range a {
			if strings.EqualFold(key, "versions") && key != "versions" {
				return false
			}
		}
		if rawVersions := a["versions"]; rawVersions != nil {
			versions, err := array(rawVersions)
			if err != nil || len(versions) != 0 {
				return false
			}
		}
		ranges, err := array(a["ranges"])
		if err != nil || len(ranges) != 1 {
			return false
		}
		rg, err := parseObject(ranges[0])
		if err != nil || text(rg, "type") != "SEMVER" {
			return false
		}
		events, err := array(rg["events"])
		if err != nil || len(events) != 1 {
			return false
		}
		ev, err := parseObject(events[0])
		if err != nil || len(ev) != 1 || text(ev, "introduced") != "1.0.0-RC1" {
			return false
		}
		// ProtoJSON uses databaseSpecific; the upstream OSV JSON spelling
		// is database_specific. Accept exactly one, never both.
		dbRaw := a["databaseSpecific"]
		if dbRaw != nil && a["database_specific"] != nil {
			return false
		}
		if dbRaw == nil {
			dbRaw = a["database_specific"]
		}
		db, err := parseObject(dbRaw)
		if err != nil || text(db, "last_known_affected_version_range") != "< 1.3.0" {
			return false
		}
	}
	return matches == 1
}

func adjudicate(raw []byte, proof map[string]bool, now time.Time, status int) ([]byte, []exclusion, error) {
	if !utf8.Valid(raw) {
		return nil, nil, errors.New("invalid scanner UTF-8")
	}
	top, err := parseObject(raw)
	if err != nil {
		return nil, nil, err
	}
	if status != 0 && status != 1 {
		return nil, nil, errors.New("invalid scanner exit status")
	}
	if status == 0 && bytes.Equal(bytes.TrimSpace(top["results"]), []byte("null")) {
		return raw, []exclusion{}, nil
	}
	results, err := array(top["results"])
	if err != nil {
		return nil, nil, err
	}
	if status == 1 && len(results) == 0 {
		return nil, nil, errors.New("scanner findings status without results")
	}
	excluded := make([]exclusion, 0, 2)
	seen := map[string]bool{}
	for i, sourceRaw := range results {
		source, err := parseObject(sourceRaw)
		if err != nil {
			return nil, nil, err
		}
		info, err := parseObject(source["source"])
		if err != nil {
			return nil, nil, err
		}
		path, err := str(info, "path")
		if err != nil {
			return nil, nil, err
		}
		typ, err := str(info, "type")
		if err != nil {
			return nil, nil, err
		}
		pkgs, err := array(source["packages"])
		if err != nil {
			return nil, nil, err
		}
		manifest := canonicalManifest(path)
		changed := false
		for j, pkgRaw := range pkgs {
			pkg, err := parseObject(pkgRaw)
			if err != nil {
				return nil, nil, err
			}
			pi, err := parseObject(pkg["package"])
			if err != nil {
				return nil, nil, err
			}
			name, err := str(pi, "name")
			if err != nil {
				return nil, nil, err
			}
			ver, err := str(pi, "version")
			if err != nil {
				return nil, nil, err
			}
			ecosystem, err := str(pi, "ecosystem")
			if err != nil {
				return nil, nil, err
			}
			if typ != "lockfile" || manifest == "" || !proof[manifest] || !now.Before(expires) ||
				name != parent || ver != version || ecosystem != "Go" {
				continue
			}
			// Duplicate target package appearances for a manifest are
			// ambiguous: do not allow one exclusion while hiding the other.
			if seen[manifest] {
				return nil, nil, errors.New("duplicate target scanner package")
			}
			seen[manifest] = true
			newPkg, removed, err := removeExact(pkg)
			if err != nil {
				return nil, nil, err
			}
			if !removed {
				continue
			}
			pkgs[j], err = json.Marshal(newPkg)
			if err != nil {
				return nil, nil, err
			}
			excluded = append(excluded, exclusion{manifest, "Go", parent, version, advisory})
			changed = true
		}
		if changed {
			if err := setArray(source, "packages", pkgs); err != nil {
				return nil, nil, err
			}
			results[i], err = json.Marshal(source)
			if err != nil {
				return nil, nil, err
			}
		}
	}
	if len(excluded) == 0 {
		return raw, excluded, nil
	}
	if err := setArray(top, "results", results); err != nil {
		return nil, nil, err
	}
	out, err := json.Marshal(top)
	return out, excluded, err
}

func removeExact(pkg object) (object, bool, error) {
	if pkg["vulnerabilities"] == nil || pkg["groups"] == nil {
		return pkg, false, nil
	}
	vulns, err := array(pkg["vulnerabilities"])
	if err != nil {
		return nil, false, err
	}
	groups, err := array(pkg["groups"])
	if err != nil {
		return nil, false, err
	}
	vi, gi := -1, -1
	for i, raw := range vulns {
		v, err := parseObject(raw)
		if err != nil {
			return nil, false, err
		}
		id, err := str(v, "id")
		if err != nil {
			return nil, false, err
		}
		if id != advisory {
			if v["aliases"] != nil && !bytes.Equal(bytes.TrimSpace(v["aliases"]), []byte("null")) {
				for _, alias := range []string{advisory, aliasCVE} {
					shared, err := containsString(v["aliases"], alias)
					if err != nil {
						return nil, false, err
					}
					if shared {
						return pkg, false, nil
					}
				}
			}
			continue
		}
		if vi != -1 || !knownFalsePositive(v) {
			return pkg, false, nil
		}
		vi = i
	}
	if vi < 0 {
		return pkg, false, nil
	}
	for i, raw := range groups {
		g, err := parseObject(raw)
		if err != nil {
			return nil, false, err
		}
		found, err := containsString(g["ids"], advisory)
		if err != nil {
			return nil, false, err
		}
		if !found {
			// A second group sharing the alias is ambiguous.
			shared, err := containsString(g["aliases"], aliasCVE)
			if err != nil {
				return nil, false, err
			}
			if shared {
				return pkg, false, nil
			}
			continue
		}
		if gi != -1 || !exactStrings(g["ids"], advisory) || !exactStrings(g["aliases"], advisory, aliasCVE) {
			return pkg, false, nil
		}
		gi = i
	}
	if gi < 0 {
		return pkg, false, nil
	}
	// Only the isolated exact advisory and its singleton alias group.
	// Keep package, license fields, every other finding/group and unknown
	// scanner fields intact; the actual reporter re-evaluates all of them.
	vulns = append(vulns[:vi], vulns[vi+1:]...)
	groups = append(groups[:gi], groups[gi+1:]...)
	if err := setArray(pkg, "vulnerabilities", vulns); err != nil {
		return nil, false, err
	}
	if err := setArray(pkg, "groups", groups); err != nil {
		return nil, false, err
	}
	return pkg, true, nil
}

func proofAt(ref string) map[string]bool {
	proof := map[string]bool{}
	if !commitRE.MatchString(ref) {
		return proof
	}
	for manifest, files := range reviewedManifests {
		ok := true
		for path, want := range files {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			cmd := exec.CommandContext(ctx, "git", "show", ref+":"+path)
			pipe, err := cmd.StdoutPipe()
			if err != nil || cmd.Start() != nil {
				cancel()
				ok = false
				break
			}
			raw, readErr := io.ReadAll(io.LimitReader(pipe, 1<<20+1))
			if len(raw) > 1<<20 {
				_ = cmd.Process.Kill()
			}
			waitErr := cmd.Wait()
			cancel()
			if readErr != nil || waitErr != nil || len(raw) > 1<<20 || digest(raw) != want {
				ok = false
				break
			}
		}
		proof[manifest] = ok
	}
	return proof
}

func readBounded(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxScanBytes+1))
	if err != nil || len(raw) > maxScanBytes {
		return nil, errors.New("scanner input unavailable or oversized")
	}
	return raw, nil
}
func writeNew(path string, raw []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	n, writeErr := f.Write(raw)
	if writeErr == nil && n != len(raw) {
		writeErr = io.ErrShortWrite
	}
	return errors.Join(writeErr, f.Close())
}

func run(args []string, now time.Time) error {
	fs := flag.NewFlagSet("osv-exact-adjudication", flag.ContinueOnError)
	rawPath := fs.String("raw", "", "raw scanner JSON")
	gatePath := fs.String("gate", "", "new gating JSON (never raw)")
	reportPath := fs.String("report", "", "new adjudication receipt")
	statusPath := fs.String("status", "", "scanner exit receipt")
	ref := fs.String("ref", "", "exact scanned Git commit")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || !commitRE.MatchString(*ref) || *rawPath == "" || *gatePath == "" || *reportPath == "" || *statusPath == "" ||
		*rawPath == *gatePath || *rawPath == *reportPath || *gatePath == *reportPath {
		return errors.New("invalid adjudication inputs")
	}
	raw, err := readBounded(*rawPath)
	if err != nil {
		return err
	}
	statusRaw, err := readBounded(*statusPath)
	if err != nil {
		return err
	}
	status := 0
	switch string(statusRaw) {
	case "0\n":
	case "1\n":
		status = 1
	default:
		return errors.New("invalid scanner exit receipt")
	}
	gate, removed, err := adjudicate(raw, proofAt(*ref), now, status)
	if err != nil {
		return err
	}
	r := report{SourceRef: *ref, ExpiryUTC: expires.Format(time.RFC3339), RawSHA256: digest(raw), GateSHA256: digest(gate),
		Reason: "Exact parent OTLP trace module 1.48.0 is outside upstream affected <1.3.0; OSV imported open interval contradicts explicit historical bound.",
		Source: advisoryURL, Excluded: removed}
	receipt, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	if err = writeNew(*gatePath, gate); err != nil {
		return err
	}
	if err = writeNew(*reportPath, append(receipt, '\n')); err != nil {
		return err
	}
	fmt.Printf("OSV exact false-positive exclusions: %d; expires %s UTC\n", len(removed), expires.Format("2006-01-02"))
	for _, item := range removed {
		fmt.Printf("%s %s %s %s excluded from gate only (raw retained)\n", item.Manifest, item.Package, item.Version, item.Advisory)
	}
	return nil
}

func main() {
	if err := run(os.Args[1:], time.Now().UTC()); err != nil {
		fmt.Fprintln(os.Stderr, "OSV adjudication failed:", err)
		os.Exit(1)
	}
}
