//go:build !windows

package p2pcrypto

import (
	"fmt"
	"os"
)

func restrictIdentityFilePermissions(path string) error {
	if err := os.Chmod(path, IdentityFileMode); err != nil {
		return fmt.Errorf("p2pcrypto: chmod key file: %w", err)
	}
	return nil
}

func checkIdentityFilePermissions(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("p2pcrypto: stat key file: %w", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return ErrInsecureFileMode
	}
	return nil
}
