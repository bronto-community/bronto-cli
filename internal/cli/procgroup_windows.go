//go:build windows

package cli

import (
	"os/exec"
	"strconv"
	"syscall"
)

// ownProcessGroup starts cmd in a new process group, so Ctrl-C in the
// console doesn't reach it directly: bronto stops it.
func ownProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

// signalGroup kills cmd and every process it started (taskkill /T), as
// Windows has no SIGTERM to send; Process.Kill is the fallback when
// taskkill can't run.
func signalGroup(cmd *exec.Cmd, _ bool) {
	if cmd.Process == nil {
		return
	}
	kill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)) // #nosec G204 -- a pid we started
	if kill.Run() != nil {
		_ = cmd.Process.Kill()
	}
}
