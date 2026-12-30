package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type registryV2LocalFixture struct {
	root, manifestPath, reportPath string
	before, after, receipt, prior  []byte
	op                             registrySyncOperationV2
	state                          registrySyncV2GitState
	drift                          bool
	c                              *registrySyncV2LocalFiles
}

func registryV2FixtureWrite(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.WriteFile(p, b, 0644); err != nil {
		t.Fatal(err)
	}
}
func registryV2LocalFixtureNew(t *testing.T, existing, noOp bool) *registryV2LocalFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reportDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	op, after := registryTemplateReportFixture(t)
	before := bytes.Replace(after, []byte("1.2.3"), []byte("1.2.2"), 1)
	if bytes.Equal(before, after) {
		t.Fatal("fixture preimage not changed")
	}
	if noOp {
		before = bytes.Clone(after)
		op.OldVersion = op.NewVersion
		op.BaseTree = op.ResultTree
		op.ChangedPaths = []string{}
		op.DiffDigest = "sha256:" + registrySyncSHA256(nil)
	}
	receipt, err := encodeRegistrySyncOperationV2(op)
	if err != nil {
		t.Fatal(err)
	}
	f := &registryV2LocalFixture{root: root, manifestPath: filepath.Join(root, "plugins", "github", "manifest.json"), reportPath: filepath.Join(reportDir, "operation.json"), before: before, after: after, receipt: receipt, op: op, state: registrySyncV2GitState{Head: strings.Repeat("c", 40), IndexDigest: "sha256:" + registrySyncSHA256([]byte("synthetic index")), Tree: op.BaseTree}}
	if err := os.MkdirAll(filepath.Dir(f.manifestPath), 0755); err != nil {
		t.Fatal(err)
	}
	registryV2FixtureWrite(t, f.manifestPath, before)
	if existing {
		if noOp {
			f.prior = bytes.Clone(receipt)
		} else {
			v1 := op.registrySyncOperation
			v1.Schema = registrySyncOperationSchema
			f.prior, err = encodeRegistrySyncOperation(v1)
			if err != nil {
				t.Fatal(err)
			}
		}
		registryV2FixtureWrite(t, f.reportPath, f.prior)
	}
	return f
}

// This test-only observer deliberately models Git tree/index identities from
// actual file pre/postimages. It is not a real Git custody qualification.
func (f *registryV2LocalFixture) observe(ctx context.Context, stages []registrySyncV2Staged) (registrySyncV2GitState, error) {
	if err := ctx.Err(); err != nil {
		return registrySyncV2GitState{}, err
	}
	s := f.state
	if f.drift {
		s.Head = strings.Repeat("d", 40)
	}
	data, err := os.ReadFile(f.manifestPath)
	if err != nil {
		return s, err
	}
	switch {
	case bytes.Equal(data, f.before):
		s.Tree = f.op.BaseTree
	case bytes.Equal(data, f.after):
		s.Tree = f.op.ResultTree
	default:
		return s, errors.New("unexpected manifest image")
	}
	for _, stage := range stages {
		if _, err := os.Lstat(stage.path); err == nil {
			if !stage.unchanged() {
				return s, errors.New("stage owner changed")
			}
		} else if !os.IsNotExist(err) {
			return s, err
		}
	}
	return s, nil
}
func (f *registryV2LocalFixture) capture(t *testing.T) {
	t.Helper()
	c, err := captureRegistrySyncV2LocalFiles(t.Context(), f.root, "github", f.reportPath, f.observe)
	if err != nil {
		t.Fatal(err)
	}
	f.c = c
}
func (f *registryV2LocalFixture) assertFiles(t *testing.T, manifest, report []byte) {
	t.Helper()
	m, err := os.ReadFile(f.manifestPath)
	if err != nil || !bytes.Equal(m, manifest) {
		t.Fatalf("wrong manifest: %v", err)
	}
	r, err := os.ReadFile(f.reportPath)
	if report == nil {
		if !os.IsNotExist(err) {
			t.Fatal("unexpected report")
		}
	} else if err != nil || !bytes.Equal(r, report) {
		t.Fatalf("wrong report: %v", err)
	}
	for _, dir := range []string{filepath.Dir(f.manifestPath), filepath.Dir(f.reportPath)} {
		matches, err := filepath.Glob(filepath.Join(dir, ".registry-v2-owned-*"))
		if err != nil || len(matches) != 0 {
			t.Fatalf("owned stages left: %v", matches)
		}
	}
}
func TestRegistryV2LocalFileCustodySuccess(t *testing.T) {
	for _, name := range []string{"absent report", "replace prior v1 report", "noop new report", "noop unchanged report"} {
		t.Run(name, func(t *testing.T) {
			noOp := strings.HasPrefix(name, "noop")
			prior := name == "replace prior v1 report" || name == "noop unchanged report"
			f := registryV2LocalFixtureNew(t, prior, noOp)
			f.capture(t)
			modes := f.c.manifest.info.Mode()
			calls := 0
			err := f.c.commit(t.Context(), f.after, f.receipt, func(a, b string) error { calls++; return os.Rename(a, b) })
			if err != nil {
				t.Fatal(err)
			}
			want := 2
			if noOp {
				want = 1
			}
			if name == "noop unchanged report" {
				want = 0
			}
			if calls != want {
				t.Fatalf("rename calls=%d want=%d", calls, want)
			}
			f.assertFiles(t, f.after, f.receipt)
			info, err := os.Stat(f.manifestPath)
			if err != nil || info.Mode() != modes {
				t.Fatal("manifest mode changed")
			}
			if noOp && !os.SameFile(info, f.c.manifest.info) {
				t.Fatal("noop replaced manifest")
			}
			if err := f.c.commit(t.Context(), f.after, f.receipt, func(a, b string) error { t.Fatal("reused custody renamed"); return nil }); err == nil {
				t.Fatal("one-shot custody reused")
			}
		})
	}
}
func TestRegistryV2LocalFileCustodyKnownFailure(t *testing.T) {
	for _, name := range []string{"manifest rename refused", "report rename refused absent", "report rename refused prior v1"} {
		t.Run(name, func(t *testing.T) {
			f := registryV2LocalFixtureNew(t, name == "report rename refused prior v1", false)
			f.capture(t)
			calls := 0
			err := f.c.commit(t.Context(), f.after, f.receipt, func(a, b string) error {
				calls++
				if (name == "manifest rename refused" && calls == 1) || (strings.HasPrefix(name, "report") && calls == 2) {
					return errors.New("synthetic known failure")
				}
				return os.Rename(a, b)
			})
			if err == nil || errors.Is(err, errRegistrySyncV2CustodyHold) {
				t.Fatalf("known failure custody=%v", err)
			}
			want := 3
			if name == "manifest rename refused" {
				want = 1
			}
			if calls != want {
				t.Fatalf("rename calls=%d want=%d", calls, want)
			}
			f.assertFiles(t, f.before, f.prior)
		})
	}
}
func TestRegistryV2LocalFileCustodyUnknownHold(t *testing.T) {
	for _, name := range []string{"report rename actually happened", "report foreign replacement", "manifest rename actually happened", "rollback failed", "Git head changed", "final readback drift"} {
		t.Run(name, func(t *testing.T) {
			f := registryV2LocalFixtureNew(t, false, false)
			f.capture(t)
			calls := 0
			err := f.c.commit(t.Context(), f.after, f.receipt, func(a, b string) error {
				calls++
				if calls == 1 && name == "manifest rename actually happened" {
					if err := os.Rename(a, b); err != nil {
						return err
					}
					return errors.New("unknown manifest result")
				}
				if calls == 2 {
					switch name {
					case "report rename actually happened":
						if err := os.Rename(a, b); err != nil {
							return err
						}
						return errors.New("unknown report result")
					case "report foreign replacement":
						registryV2FixtureWrite(t, b, []byte("foreign"))
						return errors.New("not owned")
					case "rollback failed":
						return errors.New("report failed")
					case "Git head changed":
						f.drift = true
						return errors.New("authority drift")
					case "final readback drift":
						f.drift = true
						return os.Rename(a, b)
					}
				}
				if calls == 3 && name == "rollback failed" {
					return errors.New("rollback refused")
				}
				return os.Rename(a, b)
			})
			if !errors.Is(err, errRegistrySyncV2CustodyHold) {
				t.Fatalf("ambiguity not held: %v", err)
			}
			want := 2
			if name == "manifest rename actually happened" {
				want = 1
			}
			if name == "rollback failed" {
				want = 3
			}
			if calls != want {
				t.Fatalf("unexpected extra rename: %d want %d", calls, want)
			}
			var report []byte
			if name == "report rename actually happened" || name == "final readback drift" {
				report = f.receipt
			}
			if name == "report foreign replacement" {
				report = []byte("foreign")
			}
			f.assertFiles(t, f.after, report)
			if err := f.c.commit(t.Context(), f.after, f.receipt, func(a, b string) error { t.Fatal("unknown operation retried"); return nil }); err == nil {
				t.Fatal("ambiguous custody reused")
			}
		})
	}
}
func TestRegistryV2LocalFileCustodyRefusesPreimageDrift(t *testing.T) {
	for _, name := range []string{"manifest changed bytes", "manifest replaced same bytes", "report appeared", "Git head changed", "manifest symlink", "report inside checkout", "report symlink", "wrong prior receipt catalog"} {
		t.Run(name, func(t *testing.T) {
			f := registryV2LocalFixtureNew(t, false, false)
			switch name {
			case "manifest symlink":
				if err := os.Remove(f.manifestPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(f.reportPath, f.manifestPath); err != nil {
					t.Fatal(err)
				}
			case "report inside checkout":
				f.reportPath = filepath.Join(f.root, "operation.json")
			case "report symlink":
				if err := os.Symlink(f.manifestPath, f.reportPath); err != nil {
					t.Fatal(err)
				}
			case "wrong prior receipt catalog":
				legacy := f.op.registrySyncOperation
				legacy.Schema = registrySyncOperationSchema
				legacy.Plugin = "another"
				legacy.ChangedPaths = []string{"plugins/another/manifest.json"}
				data, err := encodeRegistrySyncOperation(legacy)
				if err != nil {
					t.Fatal(err)
				}
				registryV2FixtureWrite(t, f.reportPath, data)
			}
			if name == "manifest symlink" || strings.HasPrefix(name, "report ") && name != "report appeared" || name == "wrong prior receipt catalog" {
				if _, err := captureRegistrySyncV2LocalFiles(t.Context(), f.root, "github", f.reportPath, f.observe); err == nil {
					t.Fatal("bad capture accepted")
				}
				return
			}
			f.capture(t)
			switch name {
			case "manifest changed bytes":
				registryV2FixtureWrite(t, f.manifestPath, []byte("changed"))
			case "manifest replaced same bytes":
				replacement := f.manifestPath + ".replacement"
				registryV2FixtureWrite(t, replacement, f.before)
				if err := os.Rename(replacement, f.manifestPath); err != nil {
					t.Fatal(err)
				}
			case "report appeared":
				registryV2FixtureWrite(t, f.reportPath, []byte("foreign"))
			case "Git head changed":
				f.drift = true
			}
			if err := f.c.commit(t.Context(), f.after, f.receipt, func(a, b string) error { t.Fatal("stale custody renamed"); return nil }); err == nil {
				t.Fatal("stale custody accepted")
			}
		})
	}
}

// Cleanup failure after a known rename refusal must not become a known clean
// failure or trigger a second removal attempt.
func TestRegistryV2LocalFileCustodyCleanupHold(t *testing.T) {
	for _, name := range []string{"foreign stage replacement", "owned removal refused"} {
		t.Run(name, func(t *testing.T) {
			f := registryV2LocalFixtureNew(t, false, false)
			f.capture(t)
			var path string
			var retained os.FileInfo
			var retainedBytes []byte
			removals, renames := 0, 0
			f.c.remove = func(p string) error {
				if p == path {
					removals++
					return errors.New("synthetic removal refusal")
				}
				return os.Remove(p)
			}
			err := f.c.commit(t.Context(), f.after, f.receipt, func(a, b string) error {
				renames++
				path = f.c.active[1].path
				if name == "foreign stage replacement" {
					// Preserve the displaced inode in this fixture's owned tree
					// so the replacement cannot accidentally reuse its identity.
					if err := os.Rename(path, path+".displaced"); err != nil {
						t.Fatal(err)
					}
					registryV2FixtureWrite(t, path, []byte("foreign stage"))
				}
				var err error
				retained, err = os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				retainedBytes, err = os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				return errors.New("synthetic manifest rename refusal")
			})
			if !errors.Is(err, errRegistrySyncV2CustodyHold) || renames != 1 {
				t.Fatalf("cleanup ambiguity not held: %v, calls=%d", err, renames)
			}
			wantRemovals := 1
			if name == "foreign stage replacement" {
				wantRemovals = 0
			}
			if removals != wantRemovals || len(f.c.active) != 1 || f.c.active[0].path != path {
				t.Fatalf("cleanup retried or lost unresolved stage: removals=%d, active=%d", removals, len(f.c.active))
			}
			info, err := os.Stat(path)
			if err != nil || !os.SameFile(retained, info) {
				t.Fatal("retained stage identity changed")
			}
			data, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(data, retainedBytes) {
				t.Fatal("retained stage bytes changed")
			}
			m, err := os.ReadFile(f.manifestPath)
			if err != nil || !bytes.Equal(m, f.before) {
				t.Fatal("manifest changed")
			}
			if _, err := os.Lstat(f.reportPath); !os.IsNotExist(err) {
				t.Fatal("report unexpectedly created")
			}
			if err := f.c.commit(t.Context(), f.after, f.receipt, func(a, b string) error { t.Fatal("cleanup ambiguity retried"); return nil }); err == nil {
				t.Fatal("ambiguous custody reused")
			}
		})
	}
}
