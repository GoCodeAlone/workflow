package plugincustody

import "errors"

// TemplatePlatform names one exact publisher-declared full-plugin target.
type TemplatePlatform struct {
	OS   string
	Arch string
}

// VersionedTemplatePolicy is the declared GoReleaser template stamp contract.
// It is not authority to register a publisher. The trusted catalog owner must
// independently bind this declaration to a registered repository and catalog.
// The nil policy preserves the existing six-platform, v0.0.0 URL contract.
type VersionedTemplatePolicy struct {
	Platforms             []TemplatePlatform
	SourceDownloadVersion string
	// SourceManifestVersion is separately declared for the directory
	// stamp only. Legacy versioned roles retain the 0.0.0 manifest sentinel.
	SourceManifestVersion string
}

// The manifest version and the URL directory version are different
// independently reviewed inputs. Never infer either from the archive.
func templateSourceManifestVersion(stamp TemplateStampMode, policy *VersionedTemplatePolicy) (string, error) {
	if stamp == TemplateStampGoReleaserDirectory {
		if policy == nil || len(policy.SourceManifestVersion) > maxTemplateVersionBytes || !stableVersion.MatchString(policy.SourceManifestVersion) {
			return "", errors.New("invalid declared directory source manifest version")
		}
		return policy.SourceManifestVersion, nil
	}
	if policy != nil && policy.SourceManifestVersion != "" {
		return "", errors.New("source manifest version requires declared directory stamp")
	}
	return "0.0.0", nil
}

func versionedTemplatePlatformSet(policy *VersionedTemplatePolicy) (map[TemplatePlatform]bool, string, error) {
	if policy == nil {
		policy = &VersionedTemplatePolicy{
			Platforms: []TemplatePlatform{
				{OS: "darwin", Arch: "amd64"}, {OS: "darwin", Arch: "arm64"},
				{OS: "linux", Arch: "amd64"}, {OS: "linux", Arch: "arm64"},
				{OS: "windows", Arch: "amd64"}, {OS: "windows", Arch: "arm64"},
			},
			SourceDownloadVersion: "0.0.0",
		}
	}
	if len(policy.Platforms) == 0 || len(policy.Platforms) > 6 ||
		len(policy.SourceDownloadVersion) > maxTemplateVersionBytes || !stableVersion.MatchString(policy.SourceDownloadVersion) {
		return nil, "", errors.New("invalid versioned template platform policy")
	}
	platforms := make(map[TemplatePlatform]bool, len(policy.Platforms))
	for _, platform := range policy.Platforms {
		if _, ok := VersionedTemplateArchiveName("policy", policy.SourceDownloadVersion, platform.OS, platform.Arch); !ok || platforms[platform] {
			return nil, "", errors.New("invalid or duplicate declared template platform")
		}
		platforms[platform] = true
	}
	return platforms, policy.SourceDownloadVersion, nil
}

// VersionedTemplatePlatformSet returns an invocation-owned exact platform
// set for selection. It is a structural check, not a registration authority.
func VersionedTemplatePlatformSet(policy *VersionedTemplatePolicy) (map[TemplatePlatform]bool, error) {
	platforms, _, err := versionedTemplatePlatformSet(policy)
	return platforms, err
}
