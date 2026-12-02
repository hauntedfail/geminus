//go:build windows

package p2pcrypto

import (
	"fmt"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

const (
	seFileObject                     = 1
	ownerSecurityInformation         = 0x00000001
	daclSecurityInformation          = 0x00000004
	protectedDaclSecurityInformation = 0x80000000
	aclRevision                      = 2
	aclSizeInformationClass          = 2
	fileAllAccess                    = 0x001F01FF
	accessAllowedAceType             = 0
	accessDeniedAceType              = 1
	inheritOnlyAce                   = 0x08
)

var (
	modAdvapi32              = syscall.NewLazyDLL("advapi32.dll")
	procGetNamedSecurityInfo = modAdvapi32.NewProc("GetNamedSecurityInfoW")
	procSetNamedSecurityInfo = modAdvapi32.NewProc("SetNamedSecurityInfoW")
	procInitializeAcl        = modAdvapi32.NewProc("InitializeAcl")
	procAddAccessAllowedAce  = modAdvapi32.NewProc("AddAccessAllowedAce")
	procGetAclInformation    = modAdvapi32.NewProc("GetAclInformation")
	procGetAce               = modAdvapi32.NewProc("GetAce")
	procEqualSid             = modAdvapi32.NewProc("EqualSid")
)

type winACLSizeInfo struct {
	AceCount      uint32
	AclBytesInUse uint32
	AclBytesFree  uint32
}

type winACEHeader struct {
	AceType  uint8
	AceFlags uint8
	AceSize  uint16
}

func currentUserSID() (*syscall.SID, error) {
	tok, err := syscall.OpenCurrentProcessToken()
	if err != nil {
		return nil, err
	}
	defer tok.Close()

	tu, err := tok.GetTokenUser()
	if err != nil {
		return nil, err
	}
	return tu.User.Sid.Copy()
}

func equalSID(a, b *syscall.SID) bool {
	if a == nil || b == nil {
		return false
	}
	r1, _, _ := procEqualSid.Call(uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(b)))
	return r1 != 0
}

// restrictIdentityFilePermissions applies a protected owner-only DACL on Windows
// so inherited ACEs (e.g. BUILTIN\Users or Everyone) are stripped and only the
// current user SID holds access to the private key file.
func restrictIdentityFilePermissions(path string) error {
	ownerSID, err := currentUserSID()
	if err != nil {
		return fmt.Errorf("p2pcrypto: resolve current user sid: %w", err)
	}
	pathPtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("p2pcrypto: encode key path: %w", err)
	}

	// ACL buffer size = sizeof(ACL)[8] + sizeof(ACCESS_ALLOWED_ACE)[12] - sizeof(DWORD)[4] + sidLen,
	// rounded up to a 4-byte boundary.
	aclSize := ((16 + ownerSID.Len() + 3) / 4) * 4
	aclBuf := make([]byte, aclSize)

	r1, _, callErr := procInitializeAcl.Call(uintptr(unsafe.Pointer(&aclBuf[0])), uintptr(aclSize), aclRevision)
	if r1 == 0 {
		return fmt.Errorf("p2pcrypto: initialize owner acl: %w", callErr)
	}
	r1, _, callErr = procAddAccessAllowedAce.Call(
		uintptr(unsafe.Pointer(&aclBuf[0])),
		aclRevision,
		fileAllAccess,
		uintptr(unsafe.Pointer(ownerSID)),
	)
	if r1 == 0 {
		return fmt.Errorf("p2pcrypto: add owner ace: %w", callErr)
	}

	ret, _, _ := procSetNamedSecurityInfo.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		seFileObject,
		daclSecurityInformation|protectedDaclSecurityInformation,
		0,
		0,
		uintptr(unsafe.Pointer(&aclBuf[0])),
		0,
	)
	runtime.KeepAlive(aclBuf)
	runtime.KeepAlive(ownerSID)
	runtime.KeepAlive(pathPtr)
	if ret != 0 {
		return fmt.Errorf("p2pcrypto: set key file acl: %w", syscall.Errno(ret))
	}
	return nil
}

// checkIdentityFilePermissions verifies on Windows that the private key file
// exists, is owned by the current user, has a non-NULL DACL, and grants effective
// access solely to the current user SID (rejecting any non-owner ACE).
func checkIdentityFilePermissions(path string) error {
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("p2pcrypto: stat key file: %w", err)
	}
	curSID, err := currentUserSID()
	if err != nil {
		return fmt.Errorf("p2pcrypto: resolve current user sid: %w", err)
	}
	pathPtr, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return fmt.Errorf("p2pcrypto: encode key path: %w", err)
	}

	var ownerSID *syscall.SID
	var dacl unsafe.Pointer
	var sd unsafe.Pointer
	ret, _, _ := procGetNamedSecurityInfo.Call(
		uintptr(unsafe.Pointer(pathPtr)),
		seFileObject,
		ownerSecurityInformation|daclSecurityInformation,
		uintptr(unsafe.Pointer(&ownerSID)),
		0,
		uintptr(unsafe.Pointer(&dacl)),
		0,
		uintptr(unsafe.Pointer(&sd)),
	)
	runtime.KeepAlive(pathPtr)
	if ret != 0 {
		return fmt.Errorf("p2pcrypto: inspect key file acl: %w", syscall.Errno(ret))
	}
	if sd != nil {
		defer syscall.LocalFree(syscall.Handle(uintptr(sd)))
	}

	// A NULL DACL grants unrestricted access to Everyone.
	if dacl == nil {
		return ErrInsecureFileMode
	}
	if ownerSID == nil || !equalSID(ownerSID, curSID) {
		return ErrInsecureFileMode
	}

	var info winACLSizeInfo
	r1, _, callErr := procGetAclInformation.Call(
		uintptr(dacl),
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
		aclSizeInformationClass,
	)
	if r1 == 0 {
		return fmt.Errorf("p2pcrypto: read acl size info: %w", callErr)
	}

	for i := uint32(0); i < info.AceCount; i++ {
		var acePtr unsafe.Pointer
		r1, _, callErr := procGetAce.Call(uintptr(dacl), uintptr(i), uintptr(unsafe.Pointer(&acePtr)))
		if r1 == 0 || acePtr == nil {
			return fmt.Errorf("p2pcrypto: read ace %d: %w", i, callErr)
		}
		hdr := (*winACEHeader)(acePtr)
		if hdr.AceFlags&inheritOnlyAce != 0 {
			continue
		}
		switch hdr.AceType {
		case accessDeniedAceType:
			// Explicit deny ACEs do not grant access to other principals.
			continue
		case accessAllowedAceType:
			// ACCESS_ALLOWED_ACE: Header (4B) + AccessMask (4B) + SidStart (offset 8).
			aceSID := (*syscall.SID)(unsafe.Add(acePtr, 8))
			if !equalSID(aceSID, curSID) {
				return ErrInsecureFileMode
			}
		default:
			// Fail closed on unrecognized or callback/object allow ACE types.
			return ErrInsecureFileMode
		}
	}
	runtime.KeepAlive(curSID)
	return nil
}
