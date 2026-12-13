//go:build !unix

package main

import "os/exec"

func setProcessGroup(*exec.Cmd) {}

// killProcessGroup kills only the provider where process groups are unavailable.
func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func waitProcessGroupGone(int) {}
