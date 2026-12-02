//go:build !unix

package p2p

import "os/exec"

func configureBridgeCmd(_ *exec.Cmd) {}

func killBridgeProcess(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
