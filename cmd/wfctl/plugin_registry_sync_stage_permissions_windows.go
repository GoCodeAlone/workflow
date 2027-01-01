package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

var errRegistryStageSecurity = errors.New("registry owned stage native security unavailable")

// These access-relevant SACL projections require READ_CONTROL, not audit
// SACL access or an elevated privilege. They are read, never set.
const registryStageAccessInformation = windows.OWNER_SECURITY_INFORMATION | windows.GROUP_SECURITY_INFORMATION | windows.DACL_SECURITY_INFORMATION | windows.LABEL_SECURITY_INFORMATION | windows.ATTRIBUTE_SECURITY_INFORMATION | windows.SCOPE_SECURITY_INFORMATION
const registryStageFullFileAccess = 0x001f01ff // FILE_ALL_ACCESS for a file ACE

func registryStageDescriptor(f *os.File) (*windows.SECURITY_DESCRIPTOR, error) {
	if f == nil {
		return nil, errRegistryStageSecurity
	}
	var info windows.ByHandleFileInformation
	h := windows.Handle(f.Fd())
	if windows.GetFileInformationByHandle(h, &info) != nil || info.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT) != 0 {
		return nil, errRegistryStageSecurity
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, registryStageAccessInformation)
	if err != nil || sd == nil || !sd.IsValid() {
		return nil, errRegistryStageSecurity
	}
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !owner.IsValid() {
		return nil, errRegistryStageSecurity
	}
	group, _, err := sd.Group()
	if err != nil || group == nil || !group.IsValid() {
		return nil, errRegistryStageSecurity
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return nil, errRegistryStageSecurity
	}
	if sd.String() == "" {
		return nil, errRegistryStageSecurity
	}
	return sd, nil
}

// Observe native owner, group, discretionary access, mandatory label,
// resource attributes and central access policy on the opened regular file.
// The native SDDL includes the selected access ACEs and is compared exactly
// after staging. Do not mistake Go's synthetic 0666 for an ACL. Full audit
// SACLs are neither queried nor modified here.
func registrySyncV2ReadSecurity(f *os.File) (string, error) {
	sd, err := registryStageDescriptor(f)
	if err != nil {
		return "", err
	}
	return sd.String(), nil
}

func registrySyncV2CreatePrivateStage(parent string) (*os.File, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || user == nil || user.User.Sid == nil || !user.User.Sid.IsValid() {
		return nil, errRegistryStageSecurity
	}
	sid := user.User.Sid.String()
	dacl := "D:P(A;;FA;;;" + sid + ")"
	if !user.User.Sid.IsWellKnown(windows.WinLocalSystemSid) {
		dacl += "(A;;FA;;;SY)"
	}
	sd, err := windows.SecurityDescriptorFromString("O:" + sid + dacl)
	if err != nil || sd == nil || !sd.IsValid() {
		return nil, errRegistryStageSecurity
	}
	sa := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	for range 16 {
		var nonce [16]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return nil, errRegistryStageSecurity
		}
		name := filepath.Join(parent, ".registry-v2-owned-"+hex.EncodeToString(nonce[:]))
		ptr, err := windows.UTF16PtrFromString(name)
		if err != nil {
			return nil, errRegistryStageSecurity
		}
		h, err := windows.CreateFile(ptr, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.READ_CONTROL|windows.WRITE_DAC|windows.WRITE_OWNER,
			windows.FILE_SHARE_READ, &sa, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		runtime.KeepAlive(sd)
		if err != nil {
			if errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
				continue
			}
			return nil, errRegistryStageSecurity
		}
		f := os.NewFile(uintptr(h), name)
		if f == nil {
			_ = windows.CloseHandle(h)
			return nil, errRegistryStageSecurity
		}
		return f, nil
	}
	return nil, errRegistryStageSecurity
}

func registrySyncV2PrivateStage(f *os.File) bool {
	sd, err := registryStageDescriptor(f)
	if err != nil {
		return false
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || user == nil || user.User.Sid == nil {
		return false
	}
	owner, defaulted, err := sd.Owner()
	if err != nil || defaulted || owner == nil || !owner.Equals(user.User.Sid) {
		return false
	}
	control, _, err := sd.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		return false
	}
	dacl, defaulted, err := sd.DACL()
	if err != nil || defaulted || dacl == nil || dacl.AceCount == 0 || dacl.AceCount > 2 {
		return false
	}
	seenOwner, seenSystem := false, false
	for n := uint32(0); n < uint32(dacl.AceCount); n++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(dacl, n, &ace) != nil || ace == nil || ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags != 0 || ace.Header.AceSize < 16 || ace.Mask != registryStageFullFileAccess {
			return false
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if !sid.IsValid() || uint32(ace.Header.AceSize) < 8+windows.GetLengthSid(sid) {
			return false
		}
		switch {
		case sid.Equals(owner):
			if seenOwner {
				return false
			}
			seenOwner = true
		case sid.IsWellKnown(windows.WinLocalSystemSid):
			if seenSystem {
				return false
			}
			seenSystem = true
		default:
			return false
		}
	}
	return seenOwner && (seenSystem || owner.IsWellKnown(windows.WinLocalSystemSid))
}

func registrySyncV2FinalizeStageSecurity(f *os.File, expected string) (string, error) {
	if !registrySyncV2PrivateStage(f) {
		return "", errRegistryStageSecurity
	}
	actual, err := registryStageDescriptor(f)
	if err != nil {
		return "", err
	}
	if expected == "" {
		return actual.String(), nil
	}
	target, err := windows.SecurityDescriptorFromString(expected)
	if err != nil || target == nil || !target.IsValid() {
		return "", errRegistryStageSecurity
	}
	owner, _, err := target.Owner()
	if err != nil || owner == nil || !owner.IsValid() {
		return "", errRegistryStageSecurity
	}
	group, _, err := target.Group()
	if err != nil || group == nil || !group.IsValid() {
		return "", errRegistryStageSecurity
	}
	dacl, _, err := target.DACL()
	if err != nil || dacl == nil {
		return "", errRegistryStageSecurity
	}
	control, _, err := target.Control()
	if err != nil {
		return "", errRegistryStageSecurity
	}
	flags := windows.SECURITY_INFORMATION(windows.DACL_SECURITY_INFORMATION)
	if control&windows.SE_DACL_PROTECTED != 0 {
		flags |= windows.PROTECTED_DACL_SECURITY_INFORMATION
	} else {
		flags |= windows.UNPROTECTED_DACL_SECURITY_INFORMATION
	}
	actualOwner, _, err := actual.Owner()
	if err != nil || actualOwner == nil {
		return "", errRegistryStageSecurity
	}
	actualGroup, _, err := actual.Group()
	if err != nil || actualGroup == nil {
		return "", errRegistryStageSecurity
	}
	if !actualOwner.Equals(owner) {
		flags |= windows.OWNER_SECURITY_INFORMATION
	} else {
		owner = nil
	}
	if !actualGroup.Equals(group) {
		flags |= windows.GROUP_SECURITY_INFORMATION
	} else {
		group = nil
	}
	// Preserve the original object's access descriptor only on this already
	// written owned stage. No changes to the original file, parent, or any
	// foreign ACL. Mandatory labels, resource attributes and central access
	// policy are never set here: an unequal readback refuses replacement.
	// No permissive fallback if Windows cannot reproduce it.
	if windows.SetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT, flags, owner, group, dacl, nil) != nil {
		return "", errRegistryStageSecurity
	}
	runtime.KeepAlive(target)
	got, err := registrySyncV2ReadSecurity(f)
	if err != nil || got != expected {
		return "", errRegistryStageSecurity
	}
	return got, nil
}

func registrySyncV2StageModeMatches(actual, expected os.FileMode) bool {
	// Go exposes only the Windows read-only attribute as permission bits.
	// The actual access descriptor above, not this projection, establishes
	// owner privacy or preserves an existing target's access contract.
	want := os.FileMode(0444)
	if expected.Perm()&0200 != 0 {
		want = 0666
	}
	return actual.Perm() == want
}
