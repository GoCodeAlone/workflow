package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
)

// B2a is the local file custody primitive. The caller must supply a fresh
// actual trusted-Git observation (B2b), not a cached or asserted state.
// Single writer in an isolated trusted checkout only: not a transaction across
// two files, crash recovery service, or hostile concurrent filesystem defense.
type registrySyncV2GitState struct {
	Head        string
	IndexDigest string
	Tree        string
}

// The observer must admit only the exact supplied owned staged files as
// transient untracked paths, and refuse other changes.
type registrySyncV2ObserveGit func(context.Context, []registrySyncV2Staged) (registrySyncV2GitState, error)

var errRegistrySyncV2CustodyHold = errors.New("registry v2 local custody uncertain; discard isolated checkout, do not retry")

type registrySyncV2File struct {
	info     os.FileInfo
	data     []byte
	security string // native access contract; empty on POSIX
}

func registrySyncV2ReadFile(path string, optional bool) (registrySyncV2File, error) {
	var out registrySyncV2File
	before, err := os.Lstat(path)
	if optional && os.IsNotExist(err) {
		return out, nil
	}
	if err != nil || !before.Mode().IsRegular() || before.Size() < 0 || before.Size() > 1<<20 || before.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
		return out, fmt.Errorf("registry v2 file not bounded regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return out, err
	}
	opened, statErr := f.Stat()
	if statErr != nil || !os.SameFile(before, opened) {
		_ = f.Close()
		return out, fmt.Errorf("registry v2 file identity changed")
	}
	security, securityErr := registrySyncV2ReadSecurity(f)
	data, readErr := io.ReadAll(io.LimitReader(f, 1<<20+1))
	securityAfter, securityAfterErr := registrySyncV2ReadSecurity(f)
	closeErr := f.Close()
	after, statErr := os.Lstat(path)
	if securityErr != nil || securityAfterErr != nil || security != securityAfter || readErr != nil || closeErr != nil || statErr != nil || !after.Mode().IsRegular() ||
		!os.SameFile(before, after) || before.Mode() != after.Mode() || int64(len(data)) != before.Size() || after.Size() != before.Size() || len(data) > 1<<20 {
		return out, fmt.Errorf("registry v2 file readback changed")
	}
	return registrySyncV2File{info: after, data: data, security: security}, nil
}
func registrySyncV2SameFile(a, b registrySyncV2File) bool {
	if a.info == nil || b.info == nil {
		return a.info == nil && b.info == nil
	}
	return os.SameFile(a.info, b.info) && a.info.Mode() == b.info.Mode() && a.security == b.security && bytes.Equal(a.data, b.data)
}

type registrySyncV2Dir struct {
	path string
	info os.FileInfo
}

func registrySyncV2CaptureDirs(path string) ([]registrySyncV2Dir, error) {
	var out []registrySyncV2Dir
	// Resolve only the originally supplied root/parent in the capture caller.
	// Every captured canonical ancestor must itself be a real directory.
	for p := filepath.Dir(path); ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("registry v2 parent not a regular directory")
		}
		out = append(out, registrySyncV2Dir{p, info})
		if filepath.Dir(p) == p {
			break
		}
	}
	return out, nil
}

type registrySyncV2LocalFiles struct {
	root, manifestPath, reportPath string
	plugin                         string
	manifest, report               registrySyncV2File
	dirs                           []registrySyncV2Dir
	base                           registrySyncV2GitState
	observe                        registrySyncV2ObserveGit
	active                         []registrySyncV2Staged
	remove                         func(string) error
	freshReport                    bool
	linkReport                     func(string, string) error
	used                           atomic.Bool
}

func (c *registrySyncV2LocalFiles) parentsMatch() bool {
	for _, d := range c.dirs {
		info, err := os.Lstat(d.path)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || !os.SameFile(d.info, info) {
			return false
		}
	}
	return true
}
func (c *registrySyncV2LocalFiles) matches(ctx context.Context, manifest, report registrySyncV2File, tree string) bool {
	if ctx.Err() != nil || !c.parentsMatch() {
		return false
	}
	m, err := registrySyncV2ReadFile(c.manifestPath, false)
	if err != nil || !registrySyncV2SameFile(m, manifest) {
		return false
	}
	r, err := registrySyncV2ReadFile(c.reportPath, true)
	if err != nil || !registrySyncV2SameFile(r, report) {
		return false
	}
	state, err := c.observe(ctx, slices.Clone(c.active))
	if err != nil || state.Head != c.base.Head || state.IndexDigest != c.base.IndexDigest || state.Tree != tree || !c.parentsMatch() {
		return false
	}
	// Observe actual files again after the external Git observation.
	m, err = registrySyncV2ReadFile(c.manifestPath, false)
	if err != nil || !registrySyncV2SameFile(m, manifest) {
		return false
	}
	r, err = registrySyncV2ReadFile(c.reportPath, true)
	return err == nil && registrySyncV2SameFile(r, report)
}

// report is external to the trusted checkout, in an existing canonical parent
// such as RUNNER_TEMP. Existing V1 placement/overwrite semantics are untouched.
func captureRegistrySyncV2LocalFiles(ctx context.Context, root, plugin, report string, observe registrySyncV2ObserveGit) (*registrySyncV2LocalFiles, error) {
	return captureRegistrySyncTemplateLocalFiles(ctx, root, plugin, report, observe, false)
}

// A declared role uses a fresh external report only. V2 keeps its exact prior
// report validation and replacement semantics.
func captureRegistrySyncTemplateLocalFiles(ctx context.Context, root, plugin, report string, observe registrySyncV2ObserveGit, freshReport bool) (*registrySyncV2LocalFiles, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if observe == nil || !validRegistryReportPlugin(plugin) || report == "" {
		return nil, fmt.Errorf("invalid registry v2 local custody inputs")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	root, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, err
	}
	report, err = filepath.Abs(report)
	if err != nil {
		return nil, err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(report))
	if err != nil {
		return nil, err
	}
	report = filepath.Join(parent, filepath.Base(report))
	rel, err := filepath.Rel(root, report)
	if err != nil || filepath.IsLocal(rel) {
		return nil, fmt.Errorf("registry v2 report must be outside checkout")
	}
	manifestPath := filepath.Join(root, "plugins", plugin, "manifest.json")
	dirs, err := registrySyncV2CaptureDirs(manifestPath)
	if err != nil {
		return nil, err
	}
	rd, err := registrySyncV2CaptureDirs(report)
	if err != nil {
		return nil, err
	}
	dirs = append(dirs, rd...)
	m, err := registrySyncV2ReadFile(manifestPath, false)
	if err != nil {
		return nil, err
	}
	prior, err := registrySyncV2ReadFile(report, true)
	if err != nil {
		return nil, err
	}
	if prior.info != nil {
		if freshReport {
			return nil, fmt.Errorf("declared template report must be fresh")
		}
		previous, err := decodeRegistrySyncVersionedOperation(prior.data)
		if err != nil {
			return nil, err
		}
		if (previous.V1 != nil && previous.V1.Plugin != plugin) || (previous.V2 != nil && previous.V2.Plugin != plugin) || os.SameFile(m.info, prior.info) {
			return nil, fmt.Errorf("prior report does not belong to the selected catalog")
		}
	}
	base, err := observe(ctx, nil)
	if err != nil || !registrySyncValidGitSHA(base.Head) || !registryReportDigest(base.IndexDigest) || !registrySyncValidGitSHA(base.Tree) {
		return nil, fmt.Errorf("invalid registry v2 Git custody observation")
	}
	c := &registrySyncV2LocalFiles{root: root, manifestPath: manifestPath, reportPath: report, plugin: plugin, manifest: m, report: prior, dirs: dirs, base: base, observe: observe, remove: os.Remove, freshReport: freshReport, linkReport: os.Link}
	if !c.matches(ctx, m, prior, base.Tree) {
		return nil, fmt.Errorf("registry v2 local base changed during capture")
	}
	return c, nil
}

type registrySyncV2Staged struct {
	path string
	file registrySyncV2File
}

func registrySyncV2Stage(path string, data []byte, mode os.FileMode, security string) (registrySyncV2Staged, error) {
	var out registrySyncV2Staged
	if len(data) > 1<<20 {
		return out, fmt.Errorf("registry v2 staged bytes exceed limit")
	}
	f, err := registrySyncV2CreatePrivateStage(filepath.Dir(path))
	if err != nil {
		return out, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		// No captured identity means no authority to delete the path.
		return out, errRegistrySyncV2CustodyHold
	}
	out = registrySyncV2Staged{path: f.Name(), file: registrySyncV2File{info: info, data: bytes.Clone(data)}}
	if !registrySyncV2PrivateStage(f) {
		_ = f.Close()
		if !out.cleanup(os.Remove) {
			return out, errRegistrySyncV2CustodyHold
		}
		return registrySyncV2Staged{}, fmt.Errorf("registry v2 staging privacy unavailable")
	}
	n, writeErr := f.Write(data)
	modeErr := f.Chmod(mode.Perm())
	syncErr := f.Sync()
	// Existing targets preserve their captured native access contract; an
	// absent target retains the verified owner-private stage descriptor.
	var finalSecurity string
	var securityErr error
	if n == len(data) && writeErr == nil && modeErr == nil && syncErr == nil {
		finalSecurity, securityErr = registrySyncV2FinalizeStageSecurity(f, security)
	}
	closeErr := f.Close()
	if n != len(data) || writeErr != nil || modeErr != nil || syncErr != nil || securityErr != nil || closeErr != nil {
		if !out.cleanup(os.Remove) {
			return out, errRegistrySyncV2CustodyHold
		}
		return registrySyncV2Staged{}, fmt.Errorf("registry v2 staging failed")
	}
	readback, err := registrySyncV2ReadFile(out.path, false)
	if err != nil || !os.SameFile(info, readback.info) || !registrySyncV2StageModeMatches(readback.info.Mode(), mode) || readback.security != finalSecurity || !bytes.Equal(data, readback.data) {
		if !out.cleanup(os.Remove) {
			return out, errRegistrySyncV2CustodyHold
		}
		return registrySyncV2Staged{}, fmt.Errorf("registry v2 staged file changed")
	}
	out.file = readback
	return out, nil
}
func (s registrySyncV2Staged) cleanup(remove func(string) error) bool {
	if s.path == "" || s.file.info == nil {
		return true
	}
	info, err := os.Lstat(s.path)
	if os.IsNotExist(err) {
		return true
	}
	if err != nil || !info.Mode().IsRegular() || !os.SameFile(info, s.file.info) {
		return false
	}
	if remove == nil {
		return false
	}
	if err := remove(s.path); err != nil {
		return false
	}
	_, err = os.Lstat(s.path)
	return os.IsNotExist(err)
}
func (c *registrySyncV2LocalFiles) clearStages() bool {
	var unresolved []registrySyncV2Staged
	for _, s := range c.active {
		if !s.cleanup(c.remove) {
			unresolved = append(unresolved, s)
		}
	}
	c.active = unresolved
	return len(unresolved) == 0
}
func (s registrySyncV2Staged) unchanged() bool {
	got, err := registrySyncV2ReadFile(s.path, false)
	return err == nil && registrySyncV2SameFile(got, s.file)
}

type registrySyncV2Rename func(string, string) error

// Commit is intentionally private and inert until the trusted Git observer
// and exact report construction are wired. The injected rename exists only
// to qualify deterministic failure/ambiguous outcomes.
func (c *registrySyncV2LocalFiles) commit(ctx context.Context, after, receipt []byte, rename registrySyncV2Rename) error {
	return c.commitTemplate(ctx, after, receipt, rename, func(receipt []byte) (registrySyncTemplateDecodedReport, error) {
		o, err := decodeRegistrySyncOperationV2(receipt)
		if err != nil {
			return registrySyncTemplateDecodedReport{}, err
		}
		return registrySyncTemplateDecodedReport{
			operation:        o.registrySyncOperation,
			validateManifest: func(manifest []byte) error { return validateRegistrySyncOperationV2Manifest(o, manifest) },
		}, nil
	}, nil)
}

type registrySyncTemplateDecodedReport struct {
	operation        registrySyncOperation
	validateManifest func([]byte) error
}
type registrySyncTemplateReportDecoder func([]byte) (registrySyncTemplateDecodedReport, error)
type registrySyncTemplateBeforeWrite func(context.Context, []registrySyncV2Staged) error

// Share the existing one-shot local stage/rename/rollback custody. Only a
// trusted typed decoder and optional authority re-observation differ.
func (c *registrySyncV2LocalFiles) commitTemplate(ctx context.Context, after, receipt []byte, rename registrySyncV2Rename, decode registrySyncTemplateReportDecoder, beforeWrite registrySyncTemplateBeforeWrite) (result error) {
	if c == nil || rename == nil || decode == nil || (c.freshReport && (c.report.info != nil || c.linkReport == nil)) {
		return fmt.Errorf("missing registry v2 custody")
	}
	if !c.used.CompareAndSwap(false, true) {
		return fmt.Errorf("registry v2 local custody is one-shot")
	}
	decoded, err := decode(receipt)
	if err != nil {
		return err
	}
	o := decoded.operation
	if o.Plugin != c.plugin || o.BaseTree != c.base.Tree {
		return fmt.Errorf("registry v2 operation differs from captured base")
	}
	if decoded.validateManifest == nil {
		return fmt.Errorf("missing registry template manifest validation")
	}
	if err := decoded.validateManifest(after); err != nil {
		return err
	}
	if !c.matches(ctx, c.manifest, c.report, c.base.Tree) {
		return fmt.Errorf("registry v2 local preimage changed")
	}
	manifestChanged := !bytes.Equal(after, c.manifest.data)
	reportChanged := !bytes.Equal(receipt, c.report.data) || c.report.info == nil
	if manifestChanged != (len(o.ChangedPaths) == 1) {
		return fmt.Errorf("registry v2 changed path differs from raw manifest change")
	}
	// Stage rollback preimage before any mutation. Stages are owned regular
	// temp files in their destination directories, never unowned replacements.
	var nextManifest, rollbackManifest, nextReport registrySyncV2Staged
	var failedStage registrySyncV2Staged
	cleanupAttempted := false
	clear := func() bool {
		// Cleanup is one-shot even if removal is refused or ambiguous.
		cleanupAttempted = true
		return c.clearStages()
	}
	defer func() {
		if !cleanupAttempted && !clear() {
			result = errRegistrySyncV2CustodyHold
		}
		if failedStage.path != "" {
			c.active = append(c.active, failedStage)
		}
	}()
	if manifestChanged {
		nextManifest, err = registrySyncV2Stage(c.manifestPath, after, c.manifest.info.Mode(), c.manifest.security)
		if err != nil {
			failedStage = nextManifest
			return err
		}
		c.active = append(c.active, nextManifest)
		rollbackManifest, err = registrySyncV2Stage(c.manifestPath, c.manifest.data, c.manifest.info.Mode(), c.manifest.security)
		if err != nil {
			failedStage = rollbackManifest
			return err
		}
		c.active = append(c.active, rollbackManifest)
	}
	if reportChanged {
		mode := os.FileMode(0644)
		if c.report.info != nil {
			mode = c.report.info.Mode()
		}
		nextReport, err = registrySyncV2Stage(c.reportPath, receipt, mode, c.report.security)
		if err != nil {
			failedStage = nextReport
			return err
		}
		c.active = append(c.active, nextReport)
	}
	if !c.matches(ctx, c.manifest, c.report, c.base.Tree) {
		return fmt.Errorf("registry v2 local preimage changed before mutation")
	}
	if beforeWrite != nil {
		if err := beforeWrite(ctx, slices.Clone(c.active)); err != nil {
			return err
		}
		if !c.matches(ctx, c.manifest, c.report, c.base.Tree) {
			return fmt.Errorf("declared template local preimage changed during authority re-observation")
		}
	}
	realizedManifest := c.manifest
	if manifestChanged {
		if !nextManifest.unchanged() {
			return fmt.Errorf("registry v2 staged manifest changed")
		}
		if err := rename(nextManifest.path, c.manifestPath); err != nil {
			if c.matches(ctx, c.manifest, c.report, c.base.Tree) {
				return fmt.Errorf("registry v2 manifest rename failed without mutation")
			}
			return errRegistrySyncV2CustodyHold
		}
		realizedManifest = nextManifest.file
	}
	if !c.matches(ctx, realizedManifest, c.report, o.ResultTree) {
		return errRegistrySyncV2CustodyHold
	}
	realizedReport := c.report
	if reportChanged {
		if !nextReport.unchanged() {
			return errRegistrySyncV2CustodyHold
		}
		publish := rename
		if c.freshReport {
			// The report stage is synced, owned and in the same directory.
			// Link creates the destination only if absent; unlike rename it
			// cannot overwrite a concurrent writer. Keep the stage until the
			// ordinary identity-checked cleanup/readback. No fallback.
			publish = c.linkReport
		}
		if err := publish(nextReport.path, c.reportPath); err != nil {
			// Only known unchanged report + exact owned manifest postimage + exact
			// current Git authority allows rollback. Unknown report or file identity
			// never authorizes deleting/replacing another writer's bytes.
			if !c.matches(ctx, realizedManifest, c.report, o.ResultTree) {
				return errRegistrySyncV2CustodyHold
			}
			if manifestChanged {
				if !rollbackManifest.unchanged() {
					return errRegistrySyncV2CustodyHold
				}
				if err := rename(rollbackManifest.path, c.manifestPath); err != nil {
					return errRegistrySyncV2CustodyHold
				}
				if !c.matches(ctx, rollbackManifest.file, c.report, c.base.Tree) {
					return errRegistrySyncV2CustodyHold
				}
				realizedManifest = rollbackManifest.file
			}
			if !clear() || !c.matches(ctx, realizedManifest, c.report, c.base.Tree) {
				return errRegistrySyncV2CustodyHold
			}
			if c.freshReport {
				return fmt.Errorf("declared template report publication failed; prior bytes verified")
			}
			return fmt.Errorf("registry v2 report rename failed; prior bytes verified")
		}
		realizedReport = nextReport.file
	}
	if !c.matches(ctx, realizedManifest, realizedReport, o.ResultTree) {
		return errRegistrySyncV2CustodyHold
	}
	if !clear() || !c.matches(ctx, realizedManifest, realizedReport, o.ResultTree) {
		return errRegistrySyncV2CustodyHold
	}
	return nil
}
