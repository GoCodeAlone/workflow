package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// Synthetic fixture only: a deliberate read-only foreign ACE on a public
// tracked target. It must be preserved, not silently widened or normalized,
// and may never be accepted as private fresh report authority.
func registryStageFixturePublicACL(t *testing.T, f *os.File) string {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid.String()
	sddl := "D:P(A;;FA;;;" + sid + ")(A;;FR;;;BU)"
	if !user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		sddl += "(A;;FA;;;SY)"
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	security, err := registrySyncV2ReadSecurity(f)
	if err != nil {
		t.Fatal(err)
	}
	if registrySyncV2PrivateStage(f) {
		t.Fatal("foreign read ACE admitted as private")
	}
	return security
}

func TestRegistryV2StageWindowsExplicitAccessAndDrift(t *testing.T) {
	parent := t.TempDir()
	target, err := registrySyncV2CreatePrivateStage(parent)
	if err != nil {
		t.Fatal(err)
	}
	targetName := target.Name()
	defer os.Remove(targetName)
	if !registrySyncV2PrivateStage(target) {
		_ = target.Close()
		t.Fatal("fresh target not owner-private")
	}
	if _, err := target.Write([]byte("public fixture\n")); err != nil {
		_ = target.Close()
		t.Fatal(err)
	}
	want := registryStageFixturePublicACL(t, target)
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	before, err := registrySyncV2ReadFile(targetName, false)
	if err != nil || before.security != want {
		t.Fatal("target ACL readback")
	}
	stage, err := registrySyncV2Stage(targetName, []byte("public successor\n"), before.info.Mode(), before.security)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if !stage.cleanup(os.Remove) {
			t.Fatal("owned public stage cleanup failed")
		}
	}()
	if stage.file.security != want || !stage.unchanged() {
		t.Fatal("explicit original descriptor was not preserved")
	}
	if err := os.Rename(stage.path, targetName); err != nil {
		t.Fatal(err)
	}
	after, err := registrySyncV2ReadFile(targetName, false)
	if err != nil || !registrySyncV2SameFile(after, stage.file) || after.security != want {
		t.Fatal("native public replacement lost exact access descriptor")
	}
	private, err := registrySyncV2Stage(filepath.Join(parent, "report.json"), []byte("synthetic report\n"), 0600, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if !private.cleanup(os.Remove) {
			t.Fatal("owned private stage cleanup failed")
		}
	}()
	ptr, err := windows.UTF16PtrFromString(private.path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(ptr, windows.GENERIC_READ|windows.WRITE_DAC, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(handle), private.path)
	if f == nil {
		_ = windows.CloseHandle(handle)
		t.Fatal("owned fixture handle unavailable")
	}
	registryStageFixturePublicACL(t, f)
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if private.unchanged() {
		t.Fatal("same bytes and identity admitted after access drift")
	}
}

func TestRegistryV2StageWindowsAccessProjection(t *testing.T) {
	// These flags query the access-relevant SACL fields through READ_CONTROL,
	// without asking for ACCESS_SYSTEM_SECURITY or a full audit SACL.
	const wantInformation = windows.OWNER_SECURITY_INFORMATION | windows.GROUP_SECURITY_INFORMATION |
		windows.DACL_SECURITY_INFORMATION | windows.LABEL_SECURITY_INFORMATION |
		windows.ATTRIBUTE_SECURITY_INFORMATION | windows.SCOPE_SECURITY_INFORMATION
	if registryStageAccessInformation != wantInformation {
		t.Fatal("incomplete native access projection")
	}
	parent := t.TempDir()
	for _, tc := range []struct {
		name   string
		create func(string) (*os.File, error)
	}{
		{"private", registrySyncV2CreatePrivateStage},
		{"inherited", func(parent string) (*os.File, error) { return os.CreateTemp(parent, "inherited-*") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := tc.create(parent)
			if err != nil {
				t.Fatal(err)
			}
			defer os.Remove(f.Name())
			defer f.Close()
			// The expected query is independent of the production mask and uses
			// the actual ordinary current-user handle.
			sd, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT, wantInformation)
			if err != nil || sd == nil || !sd.IsValid() || sd.String() == "" {
				t.Fatal("native access projection unavailable")
			}
			got, err := registrySyncV2ReadSecurity(f)
			if err != nil || got != sd.String() {
				t.Fatal("native access projection differs")
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if got, err := registrySyncV2ReadSecurity(f); err == nil || got != "" {
				t.Fatal("unavailable native security admitted")
			}
		})
	}
}

func TestRegistryV2StageWindowsScopedResourceMismatch(t *testing.T) {
	// Synthetic descriptors only: the access-relevant fields are never set
	// on the filesystem, and the test requires no elevated token.
	for _, tc := range []struct {
		name string
		ace  string
	}{
		{"resource_attribute", `(RA;;;;;S-1-1-0;("RegistryFixture",TS,0,"fixture"))`},
		{"central_access_policy", "(SP;;;;;S-1-17-1-2-3-4)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, err := registrySyncV2CreatePrivateStage(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer os.Remove(f.Name())
			defer f.Close()
			before, err := registrySyncV2ReadSecurity(f)
			if err != nil {
				t.Fatal(err)
			}
			expected := before
			if !strings.Contains(expected, "S:") {
				expected += "S:"
			}
			sd, err := windows.SecurityDescriptorFromString(expected + tc.ace)
			if err != nil || sd == nil || !sd.IsValid() || sd.String() == "" || sd.String() == before {
				t.Fatal("synthetic access descriptor was not distinct")
			}
			// Finalization may copy ordinary owner/group/DACL only. A scope
			// or attribute difference must never authorize the replacement.
			if got, err := registrySyncV2FinalizeStageSecurity(f, sd.String()); err == nil || got != "" {
				t.Fatal("unequal scoped/resource access descriptor admitted")
			}
			after, err := registrySyncV2ReadSecurity(f)
			if err != nil || after == sd.String() {
				t.Fatal("synthetic access field unexpectedly applied")
			}
		})
	}
}
