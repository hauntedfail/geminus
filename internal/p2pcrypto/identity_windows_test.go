//go:build windows

package p2pcrypto

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

const (
	protectedDaclSecurityInformation   = 0x80000000
	unprotectedDaclSecurityInformation = 0x20000000
)

var (
	procSetNamedSecurityInfoW     = modAdvapi32.NewProc("SetNamedSecurityInfoW")
	procGetSecurityDescriptorDacl = modAdvapi32.NewProc("GetSecurityDescriptorDacl")
)

func setFileDACLFromSDDL(t *testing.T, path, sddl string, protected bool) {
	t.Helper()
	sddlPtr, err := syscall.UTF16PtrFromString(sddl)
	if err != nil {
		t.Fatalf("UTF16PtrFromString(sddl): %v", err)
	}
	var sd unsafe.Pointer
	r1, _, callErr := procConvertStringSDToSD.Call(
		uintptr(unsafe.Pointer(sddlPtr)),
		sddlRevision1,
		uintptr(unsafe.Pointer(&sd)),
		0,
	)
	runtime.KeepAlive(sddlPtr)
	if r1 == 0 || sd == nil {
		t.Fatalf("ConvertStringSecurityDescriptorToSecurityDescriptorW(%q): %v", sddl, callErr)
	}
	defer syscall.LocalFree(syscall.Handle(uintptr(sd)))

	var daclPresent int32
	var dacl unsafe.Pointer
	var daclDefaulted int32
	r1, _, callErr = procGetSecurityDescriptorDacl.Call(
		uintptr(sd),
		uintptr(unsafe.Pointer(&daclPresent)),
		uintptr(unsafe.Pointer(&dacl)),
		uintptr(unsafe.Pointer(&daclDefaulted)),
	)
	if r1 == 0 || daclPresent == 0 {
		t.Fatalf("GetSecurityDescriptorDacl: present=%d err=%v", daclPresent, callErr)
	}

	pathPtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		t.Fatalf("UTF16PtrFromString(path): %v", err)
	}
	secInfo := uintptr(daclSecurityInformation | unprotectedDaclSecurityInformation)
	if protected {
		secInfo = uintptr(daclSecurityInformation | protectedDaclSecurityInformation)
	}
	ret, _, _ := procSetNamedSecurityInfoW.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		seFileObject,
		secInfo,
		0,
		0,
		uintptr(dacl),
		0,
	)
	runtime.KeepAlive(pathPtr)
	if ret != 0 {
		t.Fatalf("SetNamedSecurityInfoW: %v", syscall.Errno(ret))
	}
}

func TestWindowsIdentityForeignAllowACEAndUnprotectedDACLRejected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "peer.key")

	id, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveIdentity(path, id); err != nil {
		t.Fatalf("SaveIdentity: %v", err)
	}

	// Positive round-trip control.
	loaded, err := LoadIdentity(path)
	if err != nil {
		t.Fatalf("positive LoadIdentity failed: %v", err)
	}
	if !loaded.Public().Equal(id.Public()) {
		t.Fatalf("reloaded identity public key mismatch")
	}

	ownerSID, err := currentUserSID()
	if err != nil {
		t.Fatalf("currentUserSID: %v", err)
	}
	ownerStr, err := ownerSID.String()
	runtime.KeepAlive(ownerSID)
	if err != nil {
		t.Fatalf("ownerSID.String: %v", err)
	}

	// Protected DACL with owner + foreign allow ACE (Everyone S-1-1-0) must be rejected.
	foreignSDDL := "D:P(A;;FA;;;" + ownerStr + ")(A;;FR;;;S-1-1-0)"
	setFileDACLFromSDDL(t, path, foreignSDDL, true)

	if _, err := ReadPrivateFileChecked(path); err != ErrInsecureFileMode {
		t.Fatalf("ReadPrivateFileChecked with Everyone ACE = %v, want ErrInsecureFileMode", err)
	}
	if _, err := LoadIdentity(path); err != ErrInsecureFileMode {
		t.Fatalf("LoadIdentity with Everyone ACE = %v, want ErrInsecureFileMode", err)
	}

	// Unprotected DACL (missing SE_DACL_PROTECTED) must also be rejected.
	unprotectedSDDL := "D:(A;;FA;;;" + ownerStr + ")"
	setFileDACLFromSDDL(t, path, unprotectedSDDL, false)

	if _, err := ReadPrivateFileChecked(path); err != ErrInsecureFileMode {
		t.Fatalf("ReadPrivateFileChecked with unprotected DACL = %v, want ErrInsecureFileMode", err)
	}
	if _, err := LoadIdentity(path); err != ErrInsecureFileMode {
		t.Fatalf("LoadIdentity with unprotected DACL = %v, want ErrInsecureFileMode", err)
	}
}

func TestWindowsSaveIdentitySharingConflictPreservesExisting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sharing.key")

	idA, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	idB, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveIdentity(path, idA); err != nil {
		t.Fatalf("initial SaveIdentity: %v", err)
	}

	// Hold path open via os.Open (omits FILE_SHARE_DELETE on Windows).
	reader, err := os.Open(path)
	if err != nil {
		t.Fatalf("os.Open: %v", err)
	}
	if err := SaveIdentity(path, idB); err != nil {
		if !isSharingViolation(err) {
			_ = reader.Close()
			t.Fatalf("expected sharing violation while reader holds handle, got %v", err)
		}
		// Existing identity must remain intact and uncorrupted.
		loaded, loadErr := LoadIdentity(path)
		if loadErr != nil {
			_ = reader.Close()
			t.Fatalf("LoadIdentity after sharing conflict failed: %v", loadErr)
		}
		if !loaded.Public().Equal(idA.Public()) {
			_ = reader.Close()
			t.Fatalf("existing identity was altered during sharing conflict")
		}
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("close reader: %v", err)
	}

	// After the reader closes, SaveIdentity must succeed cleanly.
	if err := SaveIdentity(path, idB); err != nil {
		t.Fatalf("SaveIdentity after reader closed failed: %v", err)
	}
	loaded, err := LoadIdentity(path)
	if err != nil {
		t.Fatalf("LoadIdentity after replacement failed: %v", err)
	}
	if !loaded.Public().Equal(idB.Public()) {
		t.Fatalf("loaded identity mismatch after replacement")
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".p2p-id-") {
			t.Fatalf("leaked temporary identity file: %s", ent.Name())
		}
	}
}
