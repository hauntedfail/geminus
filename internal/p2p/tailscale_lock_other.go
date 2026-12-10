//go:build !unix && !windows && !notsnet

package p2p

import "os"

func acquireOSFileLock(_ *os.File) error {
	return nil
}

func releaseOSFileLock(_ *os.File) error {
	return nil
}
