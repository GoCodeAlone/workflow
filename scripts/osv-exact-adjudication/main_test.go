package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const finding = `{"id":"GHSA-fjhj-hvgg-j937","aliases":["CVE-2026-162186"],"modified":"2026-12-29T23:30:05.842783448Z","affected":[{"package":{"name":"go.opentelemetry.io/otel/exporters/otlp/otlptrace","ecosystem":"Go"},"ranges":[{"type":"SEMVER","events":[{"introduced":"1.0.0-RC1"}]}],"databaseSpecific":{"last_known_affected_version_range":"< 1.3.0"}}]}`
const grouping = `{"ids":["GHSA-fjhj-hvgg-j937"],"aliases":["CVE-2026-162186","GHSA-fjhj-hvgg-j937"],"max_severity":"6.9"}`

func fixture(path, name, ver, eco, v, group string) string {
	return `{"results":[{"source":{"path":"` + path + `","type":"lockfile"},"packages":[{"package":{"name":"` + name + `","version":"` + ver + `","ecosystem":"` + eco + `"},"vulnerabilities":[` + v + `],"groups":[` + group + `],"licenses":["MIT"],"future":{"keep":1}}]}]}`
}
func TestAdjudicationExactTuple(t *testing.T) {
	good := expires.Add(-time.Hour)
	proof := map[string]bool{"go.mod": true, "example/go.mod": true}
	for _, path := range []string{"/github/workspace/go.mod", "/github/workspace/example/go.mod"} {
		t.Run(path, func(t *testing.T) {
			raw := fixture(path, parent, version, "Go", finding, grouping)
			gate, got, err := adjudicate([]byte(raw), proof, good, 1)
			if err != nil || len(got) != 1 || got[0].Manifest != canonicalManifest(path) {
				t.Fatalf("expected exact exclusion: %v %v", got, err)
			}
			if strings.Contains(string(gate), advisory) || !strings.Contains(string(gate), `"licenses":["MIT"]`) || !strings.Contains(string(gate), `"future":{"keep":1}`) {
				t.Fatal(string(gate))
			}
			if !strings.Contains(raw, advisory) || !json.Valid(gate) {
				t.Fatal("raw altered or gate invalid")
			}
		})
	}
}
func TestAdjudicationNegativeTuple(t *testing.T) {
	good := expires.Add(-time.Hour)
	yes := map[string]bool{"go.mod": true}
	tests := []struct {
		name, raw string
		proof     map[string]bool
		now       time.Time
	}{
		{"wrong_path", fixture("other/go.mod", parent, version, "Go", finding, grouping), yes, good},
		{"wrong_package", fixture("go.mod", parent+"/otlptracehttp", version, "Go", finding, grouping), yes, good},
		{"wrong_version", fixture("go.mod", parent, "1.2.0", "Go", finding, grouping), yes, good},
		{"wrong_ecosystem", fixture("go.mod", parent, version, "npm", finding, grouping), yes, good},
		{"wrong_advisory", fixture("go.mod", parent, version, "Go", strings.ReplaceAll(finding, advisory, "GHSA-new"), strings.ReplaceAll(grouping, advisory, "GHSA-new")), yes, good},
		{"expired", fixture("go.mod", parent, version, "Go", finding, grouping), yes, expires},
		{"source_drift", fixture("go.mod", parent, version, "Go", finding, grouping), nil, good},
		{"modified_metadata", fixture("go.mod", parent, version, "Go", strings.Replace(finding, "23:30:05", "23:30:06", 1), grouping), yes, good},
		{"bounded_range", fixture("go.mod", parent, version, "Go", strings.Replace(finding, `"introduced":"1.0.0-RC1"`, `"fixed":"1.3.0"`, 1), grouping), yes, good},
		{"mixed_group", fixture("go.mod", parent, version, "Go", finding, strings.Replace(grouping, `"ids":["GHSA-fjhj-hvgg-j937"]`, `"ids":["GHSA-fjhj-hvgg-j937","GHSA-other"]`, 1)), yes, good},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gate, got, err := adjudicate([]byte(tt.raw), tt.proof, tt.now, 1)
			if err != nil || len(got) != 0 || string(gate) != tt.raw {
				t.Fatalf("nonmatching result changed: %v %v", got, err)
			}
		})
	}
}
func TestAdjudicationPreservesUnrelatedFinding(t *testing.T) {
	raw := fixture("go.mod", parent, version, "Go", finding+`,{"id":"GHSA-other","aliases":["CVE-other"]}`, grouping+`,{"ids":["GHSA-other"],"aliases":["GHSA-other","CVE-other"]}`)
	gate, got, err := adjudicate([]byte(raw), map[string]bool{"go.mod": true}, expires.Add(-time.Hour), 1)
	if err != nil || len(got) != 1 || strings.Contains(string(gate), advisory) || strings.Count(string(gate), "GHSA-other") != 3 || strings.Count(string(gate), "CVE-other") != 2 {
		t.Fatalf("%s %v %v", gate, got, err)
	}
}
func TestAdjudicationRejectsScannerFailures(t *testing.T) {
	for _, tt := range []struct {
		raw    string
		status int
	}{{`{"results":[]}`, 127}, {`{"results":null}`, 1}, {`{"results":[]}`, 1}, {`{"results":[],"results":[]}`, 0}, {`{"results":[]}` + "{}", 0}, {`{}`, 0}} {
		if _, _, err := adjudicate([]byte(tt.raw), nil, expires, tt.status); err == nil {
			t.Fatalf("accepted invalid input: %s %d", tt.raw, tt.status)
		}
	}
	for _, raw := range []string{`{"results":[]}`, `{"results":null}`} {
		gate, got, err := adjudicate([]byte(raw), nil, expires, 0)
		if err != nil || len(got) != 0 || string(gate) != raw {
			t.Fatal("clean scan changed")
		}
	}
}

func TestAdjudicationConflictingVersions(t *testing.T) {
	proof := map[string]bool{"go.mod": true}
	for _, tt := range []struct {
		name, value string
		excluded    bool
	}{
		{"explicit_current", `["1.48.0"]`, false},
		{"explicit_other", `["1.2.0"]`, false},
		{"case_variant", `["1.48.0"]`, false},
		{"malformed", `"1.48.0"`, false},
		{"null", `null`, false},
		{"empty", `[]`, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			versionKey := `"versions":`
			if tt.name == "case_variant" {
				versionKey = `"Versions":`
			}
			v := strings.Replace(finding, `"ranges":`, versionKey+tt.value+`,"ranges":`, 1)
			raw := fixture("go.mod", parent, version, "Go", v, grouping)
			gate, got, err := adjudicate([]byte(raw), proof, expires.Add(-time.Hour), 1)
			if err != nil || (len(got) == 1) != tt.excluded || (!tt.excluded && string(gate) != raw) {
				t.Fatalf("inconsistent disposition: %v %v", got, err)
			}
		})
	}
}

func TestAdjudicationRejectsFoldedDuplicateFields(t *testing.T) {
	proof := map[string]bool{"go.mod": true}
	raw := fixture("go.mod", parent, version, "Go", finding, grouping)
	for _, tt := range []struct{ name, old, new string }{
		{"top", `"results":`, `"Results":[],"results":`},
		{"source", `"path":"go.mod"`, `"Path":"elsewhere/go.mod","path":"go.mod"`},
		{"package", `"name":"` + parent + `"`, `"Name":"different","name":"` + parent + `"`},
		{"finding", `"id":"` + advisory + `"`, `"ID":"GHSA-other","id":"` + advisory + `"`},
		{"group", `"ids":`, `"IDS":["GHSA-other"],"ids":`},
		{"vulnerability_list", `"vulnerabilities":`, `"Vulnerabilities":[],"vulnerabilities":`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			modified := strings.Replace(raw, tt.old, tt.new, 1)
			if modified == raw {
				t.Fatal("fixture did not change")
			}
			if gate, got, err := adjudicate([]byte(modified), proof, expires.Add(-time.Hour), 1); err == nil || gate != nil || len(got) != 0 {
				t.Fatalf("ambiguous fields accepted: %v %v", got, err)
			}
		})
	}
}

func TestAdjudicationRejectsInvalidUTF8(t *testing.T) {
	raw := fixture("go.mod", parent, version, "Go", finding, grouping)
	// A malformed byte in an otherwise valid JSON string must never be
	// normalized to U+FFFD by encoding/json before matching or rewriting.
	malformed := strings.Replace(raw, `"keep"`, `"ke`+string([]byte{0xff})+`ep"`, 1)
	if malformed == raw {
		t.Fatal("invalid UTF-8 fixture unchanged")
	}
	gate, got, err := adjudicate([]byte(malformed), map[string]bool{"go.mod": true}, expires.Add(-time.Hour), 1)
	if err == nil || gate != nil || len(got) != 0 {
		t.Fatalf("invalid UTF-8 accepted: %v %v", got, err)
	}
}
