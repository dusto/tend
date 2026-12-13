//go:build unix

package main

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// setProcessGroup puts the provider in its own process group so teardown can
// signal it together with every descendant (MCP servers, shells, helpers).
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// killProcessGroup SIGKILLs the provider's whole process group.
func killProcessGroup(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	// The group id equals the leader's pid because of Setpgid.
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}

// waitProcessGroupGone re-signals the provider's process group after the leader
// has been reaped (closing the fork-before-death race), reaps any reparented
// group members (e.g. when tend-runner is PID 1 in a container), and waits up
// to a bounded deadline until no process remains in the group.
func waitProcessGroupGone(pgid int) {
	if pgid <= 0 {
		return
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		for {
			wp, err := syscall.Wait4(-pgid, nil, syscall.WNOHANG, nil)
			if wp <= 0 || err != nil {
				break
			}
		}
		if errors.Is(syscall.Kill(-pgid, syscall.SIGKILL), syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}
