package plugincustody

import (
	"errors"
	"strings"
)

// TemplateArchiveMember declares one required ordinary archive entry. Mode is
// the exact POSIX archive header permission value, not a host ACL or runtime
// execution grant. Directories use canonical names without a trailing slash.
type TemplateArchiveMember struct {
	Name      string
	Mode      int64
	Directory bool
}

// TemplateExecutableMember declares the exact nonempty executable member for
// one publisher-declared platform. It does not authorize running those bytes.
type TemplateExecutableMember struct {
	Platform TemplatePlatform
	Name     string
	Mode     int64
}

// TemplateMemberPolicy declares the entire ordinary and per-platform executable
// inventory. Trusted catalog state must independently authorize this policy.
type TemplateMemberPolicy struct {
	Required    []TemplateArchiveMember
	Executables []TemplateExecutableMember
}

type templateMemberExpectation struct {
	member     TemplateArchiveMember
	executable bool
}

func expectedTemplateArchiveMembers(policy *TemplateMemberPolicy, platforms *VersionedTemplatePolicy, target TemplatePlatform) (map[string]templateMemberExpectation, error) {
	if policy == nil || len(policy.Required) == 0 || len(policy.Required) >= 512 {
		return nil, errors.New("missing or oversized template member policy")
	}
	allowed, _, err := versionedTemplatePlatformSet(platforms)
	if err != nil || len(policy.Executables) != len(allowed) {
		return nil, errors.New("template executable policy differs from declared platforms")
	}
	ordinary := make(map[string]templateMemberExpectation, len(policy.Required))
	seen := make(map[string]observedEntry)
	for _, member := range policy.Required {
		if len(member.Name) > 256 || strings.HasSuffix(member.Name, "/") ||
			member.Mode < 0 || member.Mode > 0777 || !recordEntry(seen, member.Name, member.Directory) {
			return nil, errors.New("invalid or duplicate ordinary template member declaration")
		}
		ordinary[member.Name] = templateMemberExpectation{member: member}
	}
	manifest, found := ordinary["plugin.json"]
	if !found || manifest.member.Directory {
		return nil, errors.New("template member policy requires ordinary plugin.json")
	}
	executablePlatforms := make(map[TemplatePlatform]bool, len(allowed))
	var selected map[string]templateMemberExpectation
	for _, executable := range policy.Executables {
		if !allowed[executable.Platform] || executablePlatforms[executable.Platform] ||
			len(executable.Name) > 256 || strings.HasSuffix(executable.Name, "/") ||
			executable.Mode < 0 || executable.Mode > 0777 ||
			(executable.Platform.OS != "windows" && executable.Mode&0100 == 0) ||
			(executable.Platform.OS == "windows" && !strings.HasSuffix(executable.Name, ".exe")) {
			return nil, errors.New("invalid or duplicate platform executable declaration")
		}
		executablePlatforms[executable.Platform] = true
		paths := make(map[string]observedEntry, len(seen)+1)
		for k, v := range seen {
			paths[k] = v
		}
		if !recordEntry(paths, executable.Name, false) {
			return nil, errors.New("platform executable conflicts with ordinary member")
		}
		if executable.Platform == target {
			selected = make(map[string]templateMemberExpectation, len(ordinary)+1)
			for k, v := range ordinary {
				selected[k] = v
			}
			selected[executable.Name] = templateMemberExpectation{
				member: TemplateArchiveMember{Name: executable.Name, Mode: executable.Mode}, executable: true,
			}
		}
	}
	if selected == nil {
		return nil, errors.New("template archive platform outside declared member policy")
	}
	return selected, nil
}

func validateTemplateMemberPolicy(policy *TemplateMemberPolicy, platforms *VersionedTemplatePolicy) error {
	allowed, _, err := versionedTemplatePlatformSet(platforms)
	if err != nil {
		return err
	}
	for platform := range allowed {
		// One evaluation checks the entire declaration, not just the selected
		// platform. The first map key is sufficient; no output depends on it.
		_, err := expectedTemplateArchiveMembers(policy, platforms, platform)
		return err
	}
	return errors.New("empty template member policy platform set")
}
