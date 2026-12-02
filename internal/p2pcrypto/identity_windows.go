//go:build windows

package p2pcrypto

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	seFileObject             = 1
	ownerSecurityInformation = 0x00000001
	daclSecurityInformation  = 0x00000004
	aclSizeInformationClass  = 2
	accessAllowedAceType     = 0
	accessDeniedAceType      = 1
	inheritOnlyAce           = 0x08

	seDaclPresent   uint16 = 0x0004
	seDaclProtected uint16 = 0x1000

	sddlRevision1 = 1

	movefileReplaceExisting = 0x1

	errSharingViolation syscall.Errno = 32
	errLockViolation    syscall.Errno = 33

	maxTempCreateAttempts = 100
	maxReplaceAttempts    = 20
)

var (
	modAdvapi32                          = syscall.NewLazyDLL("advapi32.dll")
	procGetSecurityInfo                  = modAdvapi32.NewProc("GetSecurityInfo")
	procGetSecurityDescriptorControl     = modAdvapi32.NewProc("GetSecurityDescriptorControl")
	procConvertStringSDToSD              = modAdvapi32.NewProc("ConvertStringSecurityDescriptorToSecurityDescriptorW")
	procGetAclInformation                = modAdvapi32.NewProc("GetAclInformation")
	procGetAce                           = modAdvapi32.NewProc("GetAce")
	procEqualSid                         = modAdvapi32.NewProc("EqualSid")
	modKernel32                          = syscall.NewLazyDLL("kernel32.dll")
	procMoveFileExW                      = modKernel32.NewProc("MoveFileExW")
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

func ownerOnlySecurityDescriptor() (unsafe.Pointer, error) {
	ownerSID, err := currentUserSID()
	if err != nil {
		return nil, fmt.Errorf("p2pcrypto: resolve current user sid: %w", err)
	}
	ownerStr, err := ownerSID.String()
	runtime.KeepAlive(ownerSID)
	if err != nil {
		return nil, fmt.Errorf("p2pcrypto: format current user sid: %w", err)
	}
	// O:<sid> sets the file owner explicitly to TokenUser (even under UAC elevation);
	// D:P(...) creates a protected DACL blocking parent directory inheritance with
	// a single GENERIC_ALL allow ACE for the owner SID.
	sddl := fmt.Sprintf("O:%sD:P(A;;GA;;;%s)", ownerStr, ownerStr)
	sddlPtr, err := syscall.UTF16PtrFromString(sddl)
	if err != nil {
		return nil, fmt.Errorf("p2pcrypto: encode owner sddl: %w", err)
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
		return nil, fmt.Errorf("p2pcrypto: build owner security descriptor: %w", callErr)
	}
	return sd, nil
}

func expandTempPattern(pattern string) (string, error) {
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", fmt.Errorf("p2pcrypto: random temp suffix: %w", err)
	}
	suffix := hex.EncodeToString(rnd[:])
	if idx := strings.LastIndexByte(pattern, '*'); idx >= 0 {
		return pattern[:idx] + suffix + pattern[idx+1:], nil
	}
	return pattern + suffix, nil
}

// createPrivateTempFile creates a new staging file on Windows with a protected
// owner-only security descriptor in place at file creation time so no inherited
// permissive DACL ever exists on the file handle.
func createPrivateTempFile(dir, pattern string) (*os.File, error) {
	sd, err := ownerOnlySecurityDescriptor()
	if err != nil {
		return nil, err
	}
	defer syscall.LocalFree(syscall.Handle(uintptr(sd)))

	sa := syscall.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(syscall.SecurityAttributes{})),
		SecurityDescriptor: uintptr(sd),
		InheritHandle:      0,
	}

	var lastErr error
	for i := 0; i < maxTempCreateAttempts; i++ {
		name, err := expandTempPattern(pattern)
		if err != nil {
			return nil, err
		}
		candidate := filepath.Join(dir, name)
		pathPtr, err := syscall.UTF16PtrFromString(candidate)
		if err != nil {
			return nil, fmt.Errorf("p2pcrypto: encode temp key path: %w", err)
		}
		h, err := syscall.CreateFile(
			pathPtr,
			syscall.GENERIC_READ|syscall.GENERIC_WRITE,
			0, // Exclusive access while staging private material.
			&sa,
			syscall.CREATE_NEW,
			syscall.FILE_ATTRIBUTE_NORMAL,
			0,
		)
		runtime.KeepAlive(pathPtr)
		runtime.KeepAlive(sa)
		if err == nil {
			return os.NewFile(uintptr(h), candidate), nil
		}
		if err == syscall.ERROR_FILE_EXISTS || err == syscall.ERROR_ALREADY_EXISTS {
			lastErr = err
			continue
		}
		return nil, fmt.Errorf("p2pcrypto: create temp private file: %w", err)
	}
	return nil, fmt.Errorf("p2pcrypto: create temp private file: %w", lastErr)
}

func isSharingViolation(err error) bool {
	if err == nil {
		return false
	}
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	return errno == errSharingViolation || errno == errLockViolation || errno == syscall.ERROR_ACCESS_DENIED
}

// replacePrivateFile installs tmpPath over dstPath using MoveFileExW with
// MOVEFILE_REPLACE_EXISTING and bounded retries on transient sharing conflicts
// caused by concurrent readers that omit FILE_SHARE_DELETE.
func replacePrivateFile(tmpPath, dstPath string) error {
	srcPtr, err := syscall.UTF16PtrFromString(tmpPath)
	if err != nil {
		return fmt.Errorf("p2pcrypto: encode temp key path: %w", err)
	}
	dstPtr, err := syscall.UTF16PtrFromString(dstPath)
	if err != nil {
		return fmt.Errorf("p2pcrypto: encode key path: %w", err)
	}

	backoff := time.Millisecond
	var lastErr error
	for attempt := 0; attempt < maxReplaceAttempts; attempt++ {
		r1, _, callErr := procMoveFileExW.Call(
			uintptr(unsafe.Pointer(srcPtr)),
			uintptr(unsafe.Pointer(dstPtr)),
			movefileReplaceExisting,
		)
		runtime.KeepAlive(srcPtr)
		runtime.KeepAlive(dstPtr)
		if r1 != 0 {
			return nil
		}
		lastErr = callErr
		if !isSharingViolation(callErr) {
			break
		}
		if attempt+1 < maxReplaceAttempts {
			time.Sleep(backoff)
			if backoff < 25*time.Millisecond {
				backoff *= 2
				if backoff > 25*time.Millisecond {
					backoff = 25 * time.Millisecond
				}
			}
		}
	}
	return fmt.Errorf("p2pcrypto: install private file: %w", lastErr)
}

// checkPrivateFileHandle verifies on the already-open Windows file handle that
// the target is a regular file owned by the current user, has a non-NULL
// protected DACL (SE_DACL_PROTECTED), and grants effective access solely to
// the current user SID (rejecting any non-owner allow ACE).
func checkPrivateFileHandle(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("p2pcrypto: stat private file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return ErrInsecureFileMode
	}
	curSID, err := currentUserSID()
	if err != nil {
		return fmt.Errorf("p2pcrypto: resolve current user sid: %w", err)
	}

	var ownerSID *syscall.SID
	var dacl unsafe.Pointer
	var sd unsafe.Pointer
	ret, _, _ := procGetSecurityInfo.Call(
		f.Fd(),
		seFileObject,
		ownerSecurityInformation|daclSecurityInformation,
		uintptr(unsafe.Pointer(&ownerSID)),
		0,
		uintptr(unsafe.Pointer(&dacl)),
		0,
		uintptr(unsafe.Pointer(&sd)),
	)
	runtime.KeepAlive(f)
	if ret != 0 {
		return fmt.Errorf("p2pcrypto: inspect private file acl: %w", syscall.Errno(ret))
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

	var control uint16
	var revision uint32
	r1, _, callErr := procGetSecurityDescriptorControl.Call(
		uintptr(sd),
		uintptr(unsafe.Pointer(&control)),
		uintptr(unsafe.Pointer(&revision)),
	)
	if r1 == 0 {
		return fmt.Errorf("p2pcrypto: inspect security descriptor control: %w", callErr)
	}
	if control&seDaclPresent == 0 || control&seDaclProtected == 0 {
		return ErrInsecureFileMode
	}

	var aclInfo winACLSizeInfo
	r1, _, callErr = procGetAclInformation.Call(
		uintptr(dacl),
		uintptr(unsafe.Pointer(&aclInfo)),
		unsafe.Sizeof(aclInfo),
		aclSizeInformationClass,
	)
	if r1 == 0 {
		return fmt.Errorf("p2pcrypto: read acl size info: %w", callErr)
	}

	for i := uint32(0); i < aclInfo.AceCount; i++ {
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
