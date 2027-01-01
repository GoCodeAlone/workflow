package plugincustody

import (
	"archive/tar"
	"bytes"
	"testing"
)

type declaredMemberFixture struct {
	name string
	mode int64
	kind byte
	body string
}

func declaredMemberArchive(t *testing.T, entries []declaredMemberFixture) []byte {
	t.Helper()
	var raw bytes.Buffer
	w := tar.NewWriter(&raw)
	for _, e := range entries {
		if err := w.WriteHeader(&tar.Header{Name: e.name, Mode: e.mode, Typeflag: e.kind, Size: int64(len(e.body)), Format: tar.FormatUSTAR}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return fixtureGzip(t, raw.Bytes())
}

func TestTemplateArchiveDeclaredMembersExact(t *testing.T) {
	const source = `{"name":"workflow-plugin-fixture","version":"0.0.0","repository":"https://github.com/example/workflow-plugin-fixture","downloads":[{"os":"linux","arch":"amd64","url":"https://github.com/example/workflow-plugin-fixture/releases/download/v0.2.12/workflow-plugin-fixture_0.2.12_linux_amd64.tar.gz"},{"os":"windows","arch":"amd64","url":"https://github.com/example/workflow-plugin-fixture/releases/download/v0.2.12/workflow-plugin-fixture_0.2.12_windows_amd64.tar.gz"}]}`
	const stamped = `{"name":"workflow-plugin-fixture","version":"1.2.3","repository":"https://github.com/example/workflow-plugin-fixture","downloads":[{"os":"linux","arch":"amd64","url":"https://github.com/example/workflow-plugin-fixture/releases/download/v1.2.3/workflow-plugin-fixture_1.2.3_linux_amd64.tar.gz"},{"os":"windows","arch":"amd64","url":"https://github.com/example/workflow-plugin-fixture/releases/download/v1.2.3/workflow-plugin-fixture_1.2.3_windows_amd64.tar.gz"}]}`
	linux := TemplatePlatform{OS: "linux", Arch: "amd64"}
	windows := TemplatePlatform{OS: "windows", Arch: "amd64"}
	policy := &VersionedTemplatePolicy{Platforms: []TemplatePlatform{linux, windows}, SourceDownloadVersion: "0.2.12"}
	members := &TemplateMemberPolicy{
		Required: []TemplateArchiveMember{
			{Name: "plugin.json", Mode: 0644},
			{Name: "LICENSE", Mode: 0644},
			{Name: "contracts", Mode: 0755, Directory: true},
			{Name: "contracts/plugin.contracts.json", Mode: 0644},
		},
		Executables: []TemplateExecutableMember{
			{Platform: linux, Name: "workflow-plugin-fixture", Mode: 0755},
			{Platform: windows, Name: "workflow-plugin-fixture.exe", Mode: 0644},
		},
	}
	entries := func(p TemplatePlatform) []declaredMemberFixture {
		e := members.Executables[0]
		if p == windows {
			e = members.Executables[1]
		}
		return []declaredMemberFixture{
			{"plugin.json", 0644, tar.TypeReg, stamped},
			{"LICENSE", 0644, tar.TypeReg, "synthetic license"},
			{"contracts/", 0755, tar.TypeDir, ""},
			{"contracts/plugin.contracts.json", 0644, tar.TypeReg, "{}"},
			{e.Name, e.Mode, tar.TypeReg, "synthetic not executed"},
		}
	}
	for _, tc := range []struct {
		name     string
		platform TemplatePlatform
		change   func([]declaredMemberFixture) []declaredMemberFixture
		ok       bool
	}{
		{"linux_exact", linux, func(e []declaredMemberFixture) []declaredMemberFixture { return e }, true},
		{"windows_exact", windows, func(e []declaredMemberFixture) []declaredMemberFixture { return e }, true},
		{"missing_binary", linux, func(e []declaredMemberFixture) []declaredMemberFixture { return e[:4] }, false},
		{"missing_license", linux, func(e []declaredMemberFixture) []declaredMemberFixture { return append(e[:1], e[2:]...) }, false},
		{"missing_declared_directory", linux, func(e []declaredMemberFixture) []declaredMemberFixture { return append(e[:2], e[3:]...) }, false},
		{"extra_file", linux, func(e []declaredMemberFixture) []declaredMemberFixture {
			return append(e, declaredMemberFixture{"extra", 0644, tar.TypeReg, "unexpected"})
		}, false},
		{"wrong_platform_filename", linux, func(e []declaredMemberFixture) []declaredMemberFixture { e[4].name += ".exe"; return e }, false},
		{"wrong_binary_mode", linux, func(e []declaredMemberFixture) []declaredMemberFixture { e[4].mode = 0644; return e }, false},
		{"wrong_ordinary_mode", linux, func(e []declaredMemberFixture) []declaredMemberFixture { e[1].mode = 0600; return e }, false},
		{"empty_binary", linux, func(e []declaredMemberFixture) []declaredMemberFixture { e[4].body = ""; return e }, false},
		{"directory_binary", linux, func(e []declaredMemberFixture) []declaredMemberFixture {
			e[4].kind = tar.TypeDir
			e[4].body = ""
			return e
		}, false},
		{"case_alias", linux, func(e []declaredMemberFixture) []declaredMemberFixture { e[1].name = "license"; return e }, false},
		{"special_mode", linux, func(e []declaredMemberFixture) []declaredMemberFixture { e[4].mode |= 04000; return e }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := declaredMemberArchive(t, tc.change(entries(tc.platform)))
			target := fixtureTarget(archive)
			target.SourceManifest = []byte(source)
			target.Stamp = TemplateStampGoReleaserVersioned
			target.VersionedPolicy = policy
			target.Platform = tc.platform
			target.MemberPolicy = members
			proof, err := VerifyTemplateArchive(t.Context(), target, bytes.NewReader(archive))
			if tc.ok {
				if err != nil || proof.ManifestSHA256 != digest([]byte(stamped)) || proof.ArchiveSHA256 != digest(archive) {
					t.Fatalf("declared archive proof invalid: %+v %v", proof, err)
				}
			} else if err == nil || proof != (Proof{}) {
				t.Fatalf("undeclared archive accepted: %+v %v", proof, err)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		change func(*TemplateMemberPolicy)
	}{
		{"missing_platform", func(p *TemplateMemberPolicy) { p.Executables = p.Executables[:1] }},
		{"duplicate_platform", func(p *TemplateMemberPolicy) { p.Executables[1].Platform = linux }},
		{"nonexecuting_unix_mode", func(p *TemplateMemberPolicy) { p.Executables[0].Mode = 0644 }},
		{"windows_wrong_name", func(p *TemplateMemberPolicy) { p.Executables[1].Name = "not-exe" }},
		{"ordinary_collision", func(p *TemplateMemberPolicy) { p.Executables[0].Name = "LICENSE" }},
		{"directory_alias", func(p *TemplateMemberPolicy) { p.Required[2].Name = "contracts/" }},
		{"manifest_missing", func(p *TemplateMemberPolicy) { p.Required = p.Required[1:] }},
		{"ordinary_case_alias", func(p *TemplateMemberPolicy) {
			p.Required = append(p.Required, TemplateArchiveMember{Name: "license", Mode: 0644})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := &TemplateMemberPolicy{Required: append([]TemplateArchiveMember(nil), members.Required...), Executables: append([]TemplateExecutableMember(nil), members.Executables...)}
			tc.change(bad)
			if err := validateTemplateMemberPolicy(bad, policy); err == nil {
				t.Fatal("invalid declaration accepted")
			}
			archive := declaredMemberArchive(t, entries(linux))
			target := fixtureTarget(archive)
			target.SourceManifest, target.Stamp = []byte(source), TemplateStampGoReleaserVersioned
			target.VersionedPolicy, target.Platform, target.MemberPolicy = policy, linux, bad
			if proof, err := VerifyTemplateArchive(t.Context(), target, unreadArchive{t}); err == nil || proof != (Proof{}) {
				t.Fatal("invalid declaration reached archive")
			}
		})
	}
}
