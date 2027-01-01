package plugincustody

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestVersionedTemplateDeclaredPlatformPolicy(t *testing.T) {
	const name = "workflow-plugin-fixture"
	const origin = "https://github.com/example/" + name
	platforms := []TemplatePlatform{
		{OS: "darwin", Arch: "amd64"}, {OS: "darwin", Arch: "arm64"},
		{OS: "linux", Arch: "amd64"}, {OS: "linux", Arch: "arm64"},
	}
	windows := TemplatePlatform{OS: "windows", Arch: "amd64"}
	policy := &VersionedTemplatePolicy{Platforms: platforms, SourceDownloadVersion: "0.2.12"}
	manifest := func(version, directoryVersion, filenameVersion string, targets []TemplatePlatform) string {
		var downloads []string
		for _, p := range targets {
			downloads = append(downloads, fmt.Sprintf(`{"os":%q,"arch":%q,"url":%q}`,
				p.OS, p.Arch, origin+"/releases/download/v"+directoryVersion+"/"+name+"_"+filenameVersion+"_"+p.OS+"_"+p.Arch+".tar.gz"))
		}
		return fmt.Sprintf(`{"name":%q,"version":%q,"repository":%q,"private":false,"license":"MIT","downloads":[%s]}`,
			name, version, origin, strings.Join(downloads, ","))
	}
	source := manifest("0.0.0", "0.2.12", "0.2.12", platforms)
	stamped := manifest("1.2.3", "1.2.3", "1.2.3", platforms)
	more := append(append([]TemplatePlatform(nil), platforms...), windows)
	wrong := append([]TemplatePlatform(nil), platforms...)
	wrong[0] = windows
	duplicate := append([]TemplatePlatform(nil), platforms...)
	duplicate[0] = duplicate[1]
	for _, tc := range []struct {
		name, source, stamped string
		policy                *VersionedTemplatePolicy
		mode                  TemplateStampMode
		preflight, proof      bool
	}{
		{"declared_four", source, stamped, policy, TemplateStampGoReleaserVersioned, true, true},
		{"missing", manifest("0.0.0", "0.2.12", "0.2.12", platforms[:3]), stamped, policy, TemplateStampGoReleaserVersioned, false, false},
		{"extra", manifest("0.0.0", "0.2.12", "0.2.12", more), stamped, policy, TemplateStampGoReleaserVersioned, false, false},
		{"same_count_wrong", manifest("0.0.0", "0.2.12", "0.2.12", wrong), stamped, policy, TemplateStampGoReleaserVersioned, false, false},
		{"duplicate", manifest("0.0.0", "0.2.12", "0.2.12", duplicate), stamped, policy, TemplateStampGoReleaserVersioned, false, false},
		{"wrong_source_dir", manifest("0.0.0", "0.2.11", "0.2.12", platforms), stamped, policy, TemplateStampGoReleaserVersioned, false, false},
		{"wrong_source_name", manifest("0.0.0", "0.2.12", "0.2.11", platforms), stamped, policy, TemplateStampGoReleaserVersioned, false, false},
		{"foreign_source", strings.Replace(source, origin+"/releases", "https://github.com/foreign/fixture/releases", 1), stamped, policy, TemplateStampGoReleaserVersioned, false, false},
		{"wrong_stamp", source, manifest("1.2.3", "1.2.3", "0.2.12", platforms), policy, TemplateStampGoReleaserVersioned, true, false},
		{"extra_shipped", source, manifest("1.2.3", "1.2.3", "1.2.3", more), policy, TemplateStampGoReleaserVersioned, true, false},
		{"changed_metadata", source, strings.Replace(stamped, "MIT", "Other", 1), policy, TemplateStampGoReleaserVersioned, true, false},
		{"nil_legacy", source, stamped, nil, TemplateStampGoReleaserVersioned, false, false},
		{"empty_policy", source, stamped, &VersionedTemplatePolicy{SourceDownloadVersion: "0.2.12"}, TemplateStampGoReleaserVersioned, false, false},
		{"duplicate_policy", source, stamped, &VersionedTemplatePolicy{Platforms: duplicate, SourceDownloadVersion: "0.2.12"}, TemplateStampGoReleaserVersioned, false, false},
		{"invalid_policy_version", source, stamped, &VersionedTemplatePolicy{Platforms: platforms, SourceDownloadVersion: "latest"}, TemplateStampGoReleaserVersioned, false, false},
		{"wrong_mode", source, stamped, policy, TemplateStampDirectoryOnly, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateTemplateSourceWithPolicy(name, "example/"+name, "1.2.3", tc.mode, tc.policy, []byte(tc.source))
			if (err == nil) != tc.preflight {
				t.Fatalf("unexpected preflight result: %v", err)
			}
			archive := fixtureManifestArchive(t, tc.stamped)
			target := fixtureTarget(archive)
			target.SourceManifest = []byte(tc.source)
			target.Stamp = tc.mode
			target.VersionedPolicy = tc.policy
			proof, err := VerifyTemplateArchive(t.Context(), target, bytes.NewReader(archive))
			if tc.proof {
				if err != nil || proof.ManifestSHA256 != digest([]byte(tc.stamped)) || proof.SourceSHA256 != digest([]byte(tc.source)) || proof.ArchiveSHA256 != digest(archive) {
					t.Fatalf("declared template proof invalid: %+v %v", proof, err)
				}
			} else if err == nil || proof != (Proof{}) {
				t.Fatalf("invalid declared template admitted: %+v %v", proof, err)
			}
		})
	}
}
