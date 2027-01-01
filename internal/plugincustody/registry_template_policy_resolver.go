package plugincustody

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// RegistryTemplatePolicyPath is the fixed tracked root declaration path.
const RegistryTemplatePolicyPath = registryTemplatePolicyPath

// RegistryTemplateLocalBase is consistency input from the Registry checkout's
// existing clean tracked Git capture. It is not an authorization assertion:
// the resolver independently observes canonical signed Registry main, its
// complete root tree and exact policy blob.
type RegistryTemplateLocalBase struct {
	Commit      string
	Tree        string
	PolicyBlob  string
	PolicyBytes []byte
}

// RegistryTemplatePolicyBinding is evidence describing the selected role and
// observed exact base; copying the binding cannot create a verified role.
type RegistryTemplatePolicyBinding = registryTemplatePolicyBinding

// VerifiedRegistryTemplateRole is opaque and valid only after the fixed-origin
// resolver has checked the canonical Registry and publisher identity. It
// authorizes no registry mutation, report adoption, or runtime execution.
type VerifiedRegistryTemplateRole struct {
	candidate registryTemplatePolicyCandidate
	verified  bool
}

// Role returns a fresh copy of the observed declaration. The zero value is
// invalid. A later trusted caller must retain and recheck the binding before
// any prospective local write and keep independent reviewed pins separate.
func (v VerifiedRegistryTemplateRole) Role() (TemplateOwnerRole, bool) {
	if !v.verified {
		return TemplateOwnerRole{}, false
	}
	role := v.candidate.role
	versioned := *role.VersionedPolicy
	versioned.Platforms = slices.Clone(versioned.Platforms)
	members := *role.MemberPolicy
	members.Required = slices.Clone(members.Required)
	members.Executables = slices.Clone(members.Executables)
	role.VersionedPolicy, role.MemberPolicy = &versioned, &members
	return role, true
}

func (v VerifiedRegistryTemplateRole) Binding() (RegistryTemplatePolicyBinding, bool) {
	if !v.verified {
		return RegistryTemplatePolicyBinding{}, false
	}
	return v.candidate.binding, true
}

// ReadCanonicalRegistryTemplateRole observes the existing public canonical
// Registry owner using the same fixed-origin anonymous TLS transport as
// public template metadata. No arbitrary API URL, policy path, credential,
// caller-provided role, or signature assertion is accepted.
func ReadCanonicalRegistryTemplateRole(ctx context.Context, catalog string, local RegistryTemplateLocalBase) (VerifiedRegistryTemplateRole, error) {
	tr := newPublicAssetTransport()
	defer tr.CloseIdleConnections()
	return readCanonicalRegistryTemplateRole(ctx, catalog, local, tr)
}

var errRegistryTemplateAuthority = errors.New("invalid or unavailable canonical Registry template policy authority")

// Test-only transport seam. A future CLI integration must call the production
// reader with actual clean tracked checkout evidence and re-observe it before
// writing. The observation here is not an atomic snapshot or permission to
// publish; publisher identity also needs rechecking during release custody.
func readCanonicalRegistryTemplateRole(ctx context.Context, catalog string, local RegistryTemplateLocalBase, tr http.RoundTripper) (out VerifiedRegistryTemplateRole, result error) {
	if err := ctx.Err(); err != nil {
		return out, err
	}
	if tr == nil || !metadataGitSHA(local.Commit) || !metadataGitSHA(local.Tree) || !metadataGitSHA(local.PolicyBlob) ||
		len(local.PolicyBytes) == 0 || len(local.PolicyBytes) > registryTemplatePolicyMaxBytes ||
		!repoPart.MatchString(catalog) || catalog == "." || catalog == ".." || len(catalog) > maxTemplatePluginNameBytes {
		return out, errRegistryTemplateAuthority
	}
	localBytes := bytes.Clone(local.PolicyBytes)
	if metadataGitHash("blob", localBytes) != local.PolicyBlob {
		return out, errRegistryTemplateAuthority
	}
	ctx, cancel := context.WithTimeout(ctx, publicMetadataTimeout)
	defer cancel()
	defer func() {
		if result != nil {
			out = VerifiedRegistryTemplateRole{}
		}
	}()
	reader := publicMetadataReader{ctx: ctx, client: &http.Client{Transport: tr, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, remaining: publicMetadataMaxTotal}
	identity := canonicalTemplateRegistryIdentity()
	prefix := "/repos/" + identity.Repository
	if err := registryTemplateObserveRepository(&reader, identity.Repository, identity.RepositoryID, identity.OwnerID, true); err != nil {
		return out, err
	}
	if err := registryTemplateObserveMain(&reader, identity, local.Commit); err != nil {
		return out, err
	}
	commit, err := reader.object(prefix + "/git/commits/" + local.Commit)
	if err != nil {
		return out, err
	}
	verification, vok := commit["verification"].(map[string]any)
	tree, tok := commit["tree"].(map[string]any)
	if commit["sha"] != local.Commit || !vok || verification["verified"] != true || verification["reason"] != "valid" ||
		!tok || tree["sha"] != local.Tree {
		return out, errRegistryTemplateAuthority
	}
	root, err := reader.object(prefix + "/git/trees/" + local.Tree)
	if err != nil {
		return out, err
	}
	blob, ok := metadataRootTrackedRegular(root, local.Tree, registryTemplatePolicyPath)
	if !ok || blob != local.PolicyBlob {
		return out, errRegistryTemplateAuthority
	}
	object, err := reader.object(prefix + "/git/blobs/" + blob)
	if err != nil {
		return out, err
	}
	raw, ok := metadataManifestBlob(object, blob)
	if !ok || !bytes.Equal(raw, localBytes) {
		return out, errRegistryTemplateAuthority
	}
	candidate, err := bindRegistryTemplatePolicyCandidate(registryTemplatePolicyObservation{
		Registry: identity, BaseCommit: local.Commit, BaseTree: local.Tree, RootTree: root, PolicyBytes: raw,
	}, catalog)
	if err != nil {
		return out, err
	}
	if err := registryTemplateObserveRepository(&reader, candidate.role.Repository, candidate.binding.PublisherRepositoryID, candidate.binding.PublisherOwnerID, false); err != nil {
		return out, err
	}
	// Re-observe canonical owner and current main after selecting the role.
	// Matching commit/tree/blob objects are content-addressed; changed main
	// or repository identity must refuse before returning any verified role.
	if err := registryTemplateObserveRepository(&reader, identity.Repository, identity.RepositoryID, identity.OwnerID, true); err != nil {
		return out, err
	}
	if err := registryTemplateObserveMain(&reader, identity, local.Commit); err != nil {
		return out, err
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	return VerifiedRegistryTemplateRole{candidate: candidate, verified: true}, nil
}

func registryTemplateObserveRepository(reader *publicMetadataReader, repository, repositoryID, ownerID string, registry bool) error {
	if !validRepo(repository) || !registryTemplatePositiveID(repositoryID) || !registryTemplatePositiveID(ownerID) {
		return errRegistryTemplateAuthority
	}
	repo, err := reader.object("/repos/" + repository)
	if err != nil {
		return err
	}
	id, ok := metadataInt(repo["id"])
	owner, ownerOK := repo["owner"].(map[string]any)
	if !ok || !ownerOK || strconv.FormatInt(id, 10) != repositoryID {
		return errRegistryTemplateAuthority
	}
	oid, oidOK := metadataInt(owner["id"])
	login, _, _ := strings.Cut(repository, "/")
	if !oidOK || strconv.FormatInt(oid, 10) != ownerID || owner["login"] != login ||
		repo["full_name"] != repository || repo["private"] != false || repo["visibility"] != "public" ||
		(registry && repo["default_branch"] != "main") {
		return errRegistryTemplateAuthority
	}
	return nil
}

func registryTemplateObserveMain(reader *publicMetadataReader, identity registryTemplateIdentity, commit string) error {
	if identity != canonicalTemplateRegistryIdentity() {
		return errRegistryTemplateAuthority
	}
	ref, err := reader.object("/repos/" + identity.Repository + "/git/ref/heads/main")
	if err != nil {
		return err
	}
	object, ok := metadataGitObject(ref["object"])
	if ref["ref"] != identity.Ref || !ok || object.Type != "commit" || object.SHA != commit {
		return errRegistryTemplateAuthority
	}
	return nil
}

// ReadPublisherMetadata observes the same exact publisher identity before and
// after the existing signed-tag metadata reader. A verified declaration is
// required; neither the requested repository nor report data can change it.
func (v VerifiedRegistryTemplateRole) ReadPublisherMetadata(ctx context.Context, repository, tag string) (PublicTemplateMetadata, error) {
	tr := newPublicAssetTransport()
	defer tr.CloseIdleConnections()
	return v.readPublisherMetadata(ctx, repository, tag, tr)
}

func (v VerifiedRegistryTemplateRole) readPublisherMetadata(ctx context.Context, repository, tag string, tr http.RoundTripper) (out PublicTemplateMetadata, result error) {
	if err := ctx.Err(); err != nil {
		return out, err
	}
	role, ok := v.Role()
	binding, bound := v.Binding()
	if !ok || !bound || tr == nil || repository != role.Repository {
		return out, errRegistryTemplateAuthority
	}
	ctx, cancel := context.WithTimeout(ctx, publicMetadataTimeout)
	defer cancel()
	defer func() {
		if result != nil {
			out = PublicTemplateMetadata{}
		}
	}()
	reader := publicMetadataReader{ctx: ctx, client: &http.Client{Transport: tr, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, remaining: publicMetadataMaxTotal}
	if err := registryTemplateObserveRepository(&reader, repository, binding.PublisherRepositoryID, binding.PublisherOwnerID, false); err != nil {
		return out, err
	}
	observed, err := readPublicTemplateMetadataForRole(ctx, role, tag, tr)
	if err != nil {
		return out, err
	}
	if err := registryTemplateObserveRepository(&reader, repository, binding.PublisherRepositoryID, binding.PublisherOwnerID, false); err != nil {
		return out, err
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	return observed, nil
}
