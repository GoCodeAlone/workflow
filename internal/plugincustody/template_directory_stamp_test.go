package plugincustody

import (
	"archive/tar"
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestDeclaredDirectoryTemplatePolicyAndProjection(t *testing.T) {
	wire := registryTemplatePolicyFixture()
	wire.Roles[0].Stamp = "goreleaser-directory"
	wire.Roles[0].SourceDownloadVersion = "1.0.2"
	raw := registryTemplatePolicyBytes(t, wire)
	selected, err := bindRegistryTemplatePolicyCandidate(registryTemplatePolicyFixtureObservation(t, raw), wire.Roles[0].Catalog)
	if err != nil || selected.role.Stamp != TemplateStampGoReleaserDirectory || selected.role.VersionedPolicy.SourceDownloadVersion != "1.0.2" {
		t.Fatalf("declared directory policy: %+v %v", selected, err)
	}
	if _, ok := RegisteredTemplateOwner(selected.role.Repository); ok {
		t.Fatal("declaration registered a legacy role")
	}
	// Independently pinned source/role bytes still matter. A different
	// canonical declaration must not retain the original binding.
	oldBinding := selected.binding
	wire.Roles[0].Stamp = "goreleaser-versioned"
	other, err := bindRegistryTemplatePolicyCandidate(registryTemplatePolicyFixtureObservation(t, registryTemplatePolicyBytes(t, wire)), wire.Roles[0].Catalog)
	if err != nil || other.binding.RoleDigest == oldBinding.RoleDigest || other.binding.PolicyDigest == oldBinding.PolicyDigest {
		t.Fatal("changing stamp did not change policy and role binding")
	}
	for _, stamp := range []string{"directory", "Goreleaser-directory", "goreleaser-directory ", ""} {
		wire.Roles[0].Stamp = stamp
		if _, err := parseRegistryTemplateOwnerPolicy(registryTemplatePolicyBytes(t, wire)); err == nil {
			t.Fatalf("unrecognized stamp admitted: %q", stamp)
		}
	}

	const name = "workflow-plugin-fixture"
	const repo = "example/" + name
	const origin = "https://github.com/" + repo
	platforms := []TemplatePlatform{
		{OS: "darwin", Arch: "amd64"}, {OS: "darwin", Arch: "arm64"},
		{OS: "linux", Arch: "amd64"}, {OS: "linux", Arch: "arm64"},
		{OS: "windows", Arch: "amd64"}, {OS: "windows", Arch: "arm64"},
	}
	policy := &VersionedTemplatePolicy{Platforms: platforms, SourceDownloadVersion: "1.0.2"}
	members := &TemplateMemberPolicy{Required: []TemplateArchiveMember{
		{Name: "plugin.contracts.json", Mode: 0644}, {Name: "plugin.json", Mode: 0644},
	}}
	manifest := func(version, directory string, targets []TemplatePlatform) string {
		var rows []string
		for _, platform := range targets {
			// Fixture names are independent of the implementation under test.
			asset := name + "-" + platform.OS + "-" + platform.Arch + ".tar.gz"
			rows = append(rows, fmt.Sprintf(`{"os":%q,"arch":%q,"url":%q}`, platform.OS, platform.Arch, origin+"/releases/download/v"+directory+"/"+asset))
		}
		return fmt.Sprintf(`{"name":%q,"version":%q,"repository":%q,"downloads":[%s]}`, name, version, origin, strings.Join(rows, ","))
	}
	source, stamped := manifest("0.0.0", "1.0.2", platforms), manifest("1.1.7", "1.1.7", platforms)
	for _, platform := range platforms {
		executable := name
		if platform.OS == "windows" {
			executable += ".exe"
		}
		members.Executables = append(members.Executables, TemplateExecutableMember{Platform: platform, Name: executable, Mode: 0755})
	}
	for i, platform := range platforms {
		t.Run(platform.OS+"/"+platform.Arch, func(t *testing.T) {
			asset, ok := TemplateArchiveNameForStamp(TemplateStampGoReleaserDirectory, name, "1.1.7", platform.OS, platform.Arch)
			if !ok || asset != name+"-"+platform.OS+"-"+platform.Arch+".tar.gz" {
				t.Fatal("unexpected directory-stamped archive name")
			}
			if err := ValidateTemplateSourceWithPolicy(name, repo, "1.1.7", TemplateStampGoReleaserDirectory, policy, []byte(source)); err != nil {
				t.Fatal(err)
			}
			entries := []declaredMemberFixture{
				{"plugin.json", 0644, tar.TypeReg, stamped},
				{"plugin.contracts.json", 0644, tar.TypeReg, "{}"},
				{members.Executables[i].Name, 0755, tar.TypeReg, "not executed"},
			}
			verify := func(raw string, entries []declaredMemberFixture, memberPolicy *TemplateMemberPolicy) (Proof, error) {
				archive := declaredMemberArchive(t, entries)
				target := fixtureTarget(archive)
				target.SourceManifest = []byte(raw)
				target.Stamp = TemplateStampGoReleaserDirectory
				target.Version = "1.1.7"
				target.VersionedPolicy = policy
				target.Platform = platform
				target.MemberPolicy = memberPolicy
				return VerifyTemplateArchive(t.Context(), target, bytes.NewReader(archive))
			}
			proof, err := verify(source, entries, members)
			if err != nil || proof.ManifestSHA256 != digest([]byte(stamped)) {
				t.Fatalf("actual archive fixture proof: %+v %v", proof, err)
			}
			if proof, err := verify(source, entries, nil); err == nil || proof != (Proof{}) {
				t.Fatal("directory archive without declared members admitted")
			}
			if proof, err := verify(source, entries[:2], members); err == nil || proof != (Proof{}) {
				t.Fatal("directory archive without executable admitted")
			}
			wrong := append([]declaredMemberFixture(nil), entries...)
			wrong[1].mode = 0600
			if proof, err := verify(source, wrong, members); err == nil || proof != (Proof{}) {
				t.Fatal("directory archive with wrong contract mode admitted")
			}
			wrong = append([]declaredMemberFixture(nil), entries...)
			wrong[0].body = strings.Replace(stamped, "/v1.1.7/", "/v1.0.2/", 1)
			if proof, err := verify(source, wrong, members); err == nil || proof != (Proof{}) {
				t.Fatal("directory archive with changed stamp admitted")
			}
		})
	}
	duplicate := append([]TemplatePlatform(nil), platforms...)
	duplicate[0] = duplicate[1]
	for _, invalid := range []string{
		manifest("0.0.0", "1.0.3", platforms), manifest("0.0.0", "1.0.2", platforms[:5]),
		manifest("0.0.0", "1.0.2", duplicate),
		strings.Replace(source, name+"-darwin-amd64.tar.gz", name+"_1.0.2_darwin_amd64.tar.gz", 1),
		strings.Replace(source, origin+"/releases", "https://github.com/foreign/fixture/releases", 1),
	} {
		if err := ValidateTemplateSourceWithPolicy(name, repo, "1.1.7", TemplateStampGoReleaserDirectory, policy, []byte(invalid)); err == nil {
			t.Fatal("invalid directory template source admitted")
		}
	}
	if err := ValidateTemplateSourceWithPolicy(name, repo, "1.1.7", TemplateStampGoReleaserDirectory, nil, []byte(source)); err == nil {
		t.Fatal("new stamp without declared platform policy admitted")
	}
}
