package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/GoCodeAlone/workflow/config"
)

const maxBuildMetadataBytes = 1 << 20

var errBuildMetadata = errors.New("wfctl build: invalid or incomplete Buildx metadata")
var buildMetadataDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Opt-in only: do not silently omit selected targets from a complete receipt.
func validateBuildMetadataTargets(cfg *config.WorkflowConfig, opts buildOpts) error {
	if cfg == nil || cfg.CI == nil || cfg.CI.Build == nil || cfg.CI.Build.Security == nil || !cfg.CI.Build.Security.Hardened {
		return errors.New("wfctl build: metadata requires hardened Dockerfile targets")
	}
	seen := map[string]bool{}
	for _, ctr := range cfg.CI.Build.Containers {
		if !shouldInclude(ctr.Name, opts) {
			continue
		}
		if ctr.Name == "" || seen[ctr.Name] || ctr.External || (ctr.Method != "" && ctr.Method != "dockerfile") {
			return errors.New("wfctl build: metadata requires distinct named local Dockerfile targets")
		}
		seen[ctr.Name] = true
	}
	if len(seen) == 0 {
		return errors.New("wfctl build: metadata requires at least one selected container")
	}
	return nil
}

// The current build path uses cwd as its context. Resolve the existing parent
// before creating anything, so metadata cannot become an input to this build.
// The caller owns the parent directory; concurrent hostile filesystem changes
// by the same host user are outside this local recording contract.
func buildMetadataPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", errors.New("wfctl build: invalid metadata directory")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", errors.New("wfctl build: metadata parent must already exist")
	}
	abs = filepath.Join(parent, filepath.Base(abs))
	cwd, err := os.Getwd()
	if err != nil {
		return "", errors.New("wfctl build: cannot resolve build context")
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return "", errors.New("wfctl build: cannot resolve build context")
	}
	rel, err := filepath.Rel(cwd, abs)
	if err != nil || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
		return "", errors.New("wfctl build: metadata directory must be outside the build context")
	}
	if _, err := os.Lstat(abs); !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("wfctl build: metadata directory must be new")
	}
	return abs, nil
}

type buildMetadataDescriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

type buildMetadataTarget struct {
	Name       string                  `json:"name"`
	Tags       []string                `json:"tags"`
	File       string                  `json:"metadata_file"`
	Descriptor buildMetadataDescriptor `json:"root_descriptor"`
}

type buildMetadataSession struct {
	dir     string
	targets []buildMetadataTarget
}

func newBuildMetadataSession(path string, dryRun bool) (*buildMetadataSession, error) {
	dir, err := buildMetadataPath(path)
	if err != nil {
		return nil, err
	}
	if !dryRun {
		// No MkdirAll: an existing directory must never be reused as a receipt.
		if err := os.Mkdir(dir, 0o700); err != nil {
			return nil, errors.New("wfctl build: cannot create fresh metadata directory")
		}
	}
	return &buildMetadataSession{dir: dir}, nil
}

func (s *buildMetadataSession) nextPath() string {
	return filepath.Join(s.dir, fmt.Sprintf("build-%04d.json", len(s.targets)+1))
}

func (s *buildMetadataSession) record(name string, tags []string) error {
	path := s.nextPath()
	stat, err := os.Lstat(path)
	if err != nil || !stat.Mode().IsRegular() || stat.Size() <= 0 || stat.Size() > maxBuildMetadataBytes {
		return errBuildMetadata
	}
	file, err := os.Open(path)
	if err != nil {
		return errBuildMetadata
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBuildMetadataBytes+1))
	closeErr := file.Close()
	if err != nil || closeErr != nil || len(data) > maxBuildMetadataBytes {
		return errBuildMetadata
	}
	descriptor, err := parseBuildMetadata(data)
	if err != nil {
		return err
	}
	s.targets = append(s.targets, buildMetadataTarget{name, tags, filepath.Base(path), descriptor})
	return nil
}

// Buildx may add fields. Accept them but reject duplicate JSON keys, including
// escaped spellings, instead of letting last-key-wins choose an identity.
func parseBuildMetadata(data []byte) (buildMetadataDescriptor, error) {
	var result buildMetadataDescriptor
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := uniqueBuildMetadataJSON(decoder, 0); err != nil {
		return result, errBuildMetadata
	}
	if _, err := decoder.Token(); err != io.EOF {
		return result, errBuildMetadata
	}
	var metadata, descriptor map[string]json.RawMessage
	var digest string
	if json.Unmarshal(data, &metadata) != nil ||
		json.Unmarshal(metadata["containerimage.digest"], &digest) != nil ||
		json.Unmarshal(metadata["containerimage.descriptor"], &descriptor) != nil ||
		json.Unmarshal(descriptor["digest"], &result.Digest) != nil ||
		json.Unmarshal(descriptor["mediaType"], &result.MediaType) != nil ||
		json.Unmarshal(descriptor["size"], &result.Size) != nil ||
		!buildMetadataDigest.MatchString(digest) || result.Digest != digest || result.Size <= 0 {
		return buildMetadataDescriptor{}, errBuildMetadata
	}
	switch result.MediaType {
	case "application/vnd.oci.image.index.v1+json", "application/vnd.oci.image.manifest.v1+json",
		"application/vnd.docker.distribution.manifest.list.v2+json", "application/vnd.docker.distribution.manifest.v2+json":
		return result, nil
	default:
		return buildMetadataDescriptor{}, errBuildMetadata
	}
}

func uniqueBuildMetadataJSON(d *json.Decoder, depth int) error {
	if depth > 32 {
		return errBuildMetadata
	}
	token, err := d.Token()
	if err != nil {
		return err
	}
	delim, container := token.(json.Delim)
	if !container {
		return nil
	}
	seen := map[string]bool{}
	for d.More() {
		if delim == '{' {
			key, err := d.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok || seen[name] {
				return errBuildMetadata
			}
			seen[name] = true
		}
		if err := uniqueBuildMetadataJSON(d, depth+1); err != nil {
			return err
		}
	}
	_, err = d.Token()
	return err
}

// This is a local completion record for the selected container builds, not
// proof of registry availability, source identity, platform or signature trust.
// Partial raw files remain in the owned directory for diagnosis; no completion
// file is emitted. On Windows, access protection inherits the parent ACL.
func (s *buildMetadataSession) complete() error {
	if len(s.targets) == 0 {
		return errBuildMetadata
	}
	receipt := struct {
		Version  int                   `json:"version"`
		Complete bool                  `json:"complete"`
		Targets  []buildMetadataTarget `json:"targets"`
	}{1, true, s.targets}
	data, err := json.MarshalIndent(receipt, "", "  ")
	if err != nil {
		return errBuildMetadata
	}
	path := filepath.Join(s.dir, ".builds.json.tmp")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errBuildMetadata
	}
	_, writeErr := file.Write(append(data, '\n'))
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		return errBuildMetadata
	}
	if err := os.Rename(path, filepath.Join(s.dir, "builds.json")); err != nil {
		return errBuildMetadata
	}
	return nil
}
