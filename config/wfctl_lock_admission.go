package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/mod/semver"
)

var (
	ErrWfctlLockPolicy    = errors.New("unsupported lock policy or target")
	ErrWfctlLockReceipt   = errors.New("unapproved release receipt")
	ErrWfctlLockInput     = errors.New("invalid project documents or provenance")
	ErrWfctlLockSelection = errors.New("project selection disagrees with release receipt")
)

// WfctlLockPolicy must come from a trusted caller that has independently
// authenticated the issuer and approved this exact receipt for this invocation.
// No project file, registry lookup or ambient default supplies this policy.
// Revision r1 supports only install with retained-only or public-mock access.
type WfctlLockPolicy struct {
	Access                  string `json:"access"`
	AuthorizedReceiptSHA256 string `json:"authorized_receipt_sha256"`
	Consumer                string `json:"consumer"`
	Operation               string `json:"operation"`
	PinnedIssuer            string `json:"pinned_issuer"`
	Platform                string `json:"platform"`
	Revision                string `json:"revision"`
}

// WfctlLockAdmission is an explicit, in-memory opt-in. Platform is selected
// by the caller separately from the policy and canonical JSON receipt.
type WfctlLockAdmission struct {
	Policy   WfctlLockPolicy `json:"-" yaml:"-"`
	Platform string          `json:"-" yaml:"-"`
	Receipt  []byte          `json:"-" yaml:"-"`
}

// V1 fields are in canonical key order. Exact re-encoding below also rejects
// duplicates, unknown fields, missing keys and alternate spellings.
type lockReceipt struct {
	Consumer       string               `json:"consumer"`
	Issuer         string               `json:"issuer"`
	Operation      string               `json:"operation"`
	Platform       string               `json:"platform"`
	Plugins        []WfctlLockSelection `json:"plugins"`
	PolicyRevision string               `json:"policy_revision"`
	Schema         string               `json:"schema"`
}

// WfctlLockSelection binds one public asset to an immutable release and
// its installed identity. Size and provider identifiers are decimal strings.
type WfctlLockSelection struct {
	Asset struct {
		Filename string `json:"filename"`
		ID       string `json:"id"`
		SHA256   string `json:"sha256"`
		Size     string `json:"size"`
		URL      string `json:"url"`
	} `json:"asset"`
	Commit           string `json:"commit"`
	Compatibility    string `json:"compatibility"`
	ExecutableMember string `json:"executable_member"`
	Immutable        bool   `json:"immutable"`
	InstalledName    string `json:"installed_name"`
	Name             string `json:"name"`
	ReleaseID        string `json:"release_id"`
	Repository       string `json:"repository"`
	RepositoryID     string `json:"repository_id"`
	Role             string `json:"role"`
	Source           string `json:"source"`
	Tag              string `json:"tag"`
	Verification     string `json:"verification"`
	Version          string `json:"version"`
	Visibility       string `json:"visibility"`
}

// WfctlLockDigests binds both canonical digests and, only for byte inputs,
// the original document digests.
type WfctlLockDigests struct{ Manifest, Lock, RawManifest, RawLock string }

// WfctlLockPlan contains only detached values. Admission never acquires or
// verifies archive bytes and never authorizes private or historical access.
type WfctlLockPlan struct {
	policy     WfctlLockPolicy
	digests    WfctlLockDigests
	selections []WfctlLockSelection
}

func (p WfctlLockPlan) Policy() WfctlLockPolicy          { return p.policy }
func (p WfctlLockPlan) Digests() WfctlLockDigests        { return p.digests }
func (p WfctlLockPlan) Selections() []WfctlLockSelection { return slices.Clone(p.selections) }

var (
	lockPlatform   = regexp.MustCompile(`^(linux|darwin|windows)-(amd64|arm64)$`)
	lockPrincipal  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	lockName       = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)
	lockRepository = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)
	lockCommit     = regexp.MustCompile(`^[0-9a-f]{40}$`)
	lockSHA        = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func lockBytesDigest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func lockPositiveDecimal(s string) bool {
	n, err := strconv.ParseInt(s, 10, 64)
	return err == nil && n > 0 && strconv.FormatInt(n, 10) == s
}

func lockStableURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		u.Path != "" && path.Clean(u.Path) == u.Path && !strings.ContainsAny(s, "?#%\\") &&
		u.String() == s
}

func (p WfctlLockSelection) valid(platform string) bool {
	a := p.Asset
	base := p.Name + "-" + platform
	return p.Visibility == "public" && p.Immutable && p.Role == "plugin" &&
		p.Compatibility == "approved" && p.Verification == "none-requested" &&
		lockName.MatchString(p.Name) && p.InstalledName == p.Name && !strings.HasPrefix(p.Name, "workflow-plugin-") &&
		p.Tag == "v"+p.Version && semver.Canonical(p.Tag) == p.Tag && semver.Prerelease(p.Tag) == "" &&
		lockRepository.MatchString(p.Repository) && lockPositiveDecimal(p.RepositoryID) && lockCommit.MatchString(p.Commit) &&
		lockPositiveDecimal(p.ReleaseID) && lockStableURL(p.Source) &&
		lockPositiveDecimal(a.ID) && lockPositiveDecimal(a.Size) && lockSHA.MatchString(a.SHA256) &&
		a.Filename == base+".tar.gz" && p.ExecutableMember == base+"/"+p.InstalledName &&
		lockStableURL(a.URL) && strings.HasSuffix(a.URL, "/"+a.Filename)
}

func (a WfctlLockAdmission) approvedReceipt() (*lockReceipt, error) {
	p := a.Policy
	if p.Revision != "r1" || p.Operation != "install" || (p.Access != "retained-only" && p.Access != "public-mock") ||
		!lockPrincipal.MatchString(p.PinnedIssuer) || !lockPrincipal.MatchString(p.Consumer) ||
		!lockPlatform.MatchString(a.Platform) || p.Platform != a.Platform || !lockSHA.MatchString(p.AuthorizedReceiptSHA256) {
		return nil, ErrWfctlLockPolicy
	}
	var r lockReceipt
	if len(a.Receipt) == 0 || lockBytesDigest(a.Receipt) != p.AuthorizedReceiptSHA256 ||
		json.Unmarshal(a.Receipt, &r) != nil || r.Schema != "plugin-release-receipt.v1" ||
		r.PolicyRevision != p.Revision || r.Issuer != p.PinnedIssuer || r.Consumer != p.Consumer ||
		r.Platform != p.Platform || r.Operation != p.Operation || len(r.Plugins) == 0 {
		return nil, ErrWfctlLockReceipt
	}
	// Match wfctl's number-free canonical JSON, including literal '&' in URLs.
	var canonical bytes.Buffer
	encoder := json.NewEncoder(&canonical)
	encoder.SetEscapeHTML(false)
	if encoder.Encode(r) != nil || !bytes.Equal(bytes.TrimSuffix(canonical.Bytes(), []byte{'\n'}), a.Receipt) {
		return nil, ErrWfctlLockReceipt
	}
	for i := range r.Plugins {
		if !r.Plugins[i].valid(a.Platform) {
			return nil, ErrWfctlLockReceipt
		}
	}
	return &r, nil
}

// AdmitWfctlLock checks typed semantic inputs. Use AdmitWfctlLockBytes for
// original YAML syntax checks. Keep inputs stable until the call returns.
// This first profile supports short lowercase plugin names, stable M.m.p
// pins with vM.m.p release tags, HTTPS sources and plugin archives for
// linux, darwin or windows on amd64 or arm64. It refuses local overrides,
// private delivery and releases requiring additional verification.
func AdmitWfctlLock(m WfctlManifest, l WfctlLockfile, a WfctlLockAdmission) (*WfctlLockPlan, error) {
	r, err := a.approvedReceipt()
	if err != nil {
		return nil, err
	}
	return r.admit(m, l, a.Policy)
}

func (r *lockReceipt) admit(m WfctlManifest, l WfctlLockfile, policy WfctlLockPolicy) (*WfctlLockPlan, error) {
	if m.Version != 1 || l.Version != 1 || ValidateWfctlLockfileProvenance(&m, &l) != nil {
		return nil, ErrWfctlLockInput
	}
	if len(m.Plugins) != len(r.Plugins) || len(l.Plugins) != len(r.Plugins) {
		return nil, ErrWfctlLockSelection
	}
	declared := make(map[string]WfctlPluginEntry, len(m.Plugins))
	for _, entry := range m.Plugins {
		declared[entry.Name] = entry
	}
	if len(declared) != len(m.Plugins) {
		return nil, ErrWfctlLockSelection
	}
	for i := range r.Plugins {
		p := &r.Plugins[i]
		source, ok := declared[p.Name]
		locked := l.Plugins[p.Name]
		for target, platform := range locked.Platforms {
			if !lockPlatform.MatchString(target) || !lockStableURL(platform.URL) || !lockSHA.MatchString(platform.SHA256) || platform.Compatibility != nil {
				return nil, ErrWfctlLockSelection
			}
		}
		asset := locked.Platforms[policy.Platform]
		if !ok || source.Auth != nil || source.Verify != nil || source.Version != p.Version || source.Source != p.Source ||
			locked.Version != p.Version || locked.Source != p.Source || locked.SHA256 != "" ||
			asset.URL != p.Asset.URL || asset.SHA256 != p.Asset.SHA256 {
			return nil, ErrWfctlLockSelection
		}
		delete(declared, p.Name)
	}
	slices.SortFunc(r.Plugins, func(a, b WfctlLockSelection) int { return strings.Compare(a.InstalledName, b.InstalledName) })
	return &WfctlLockPlan{policy: policy, digests: WfctlLockDigests{Manifest: l.SourceManifestSHA256, Lock: l.LockfileSHA256}, selections: r.Plugins}, nil
}
