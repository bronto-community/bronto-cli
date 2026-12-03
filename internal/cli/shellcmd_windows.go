//go:build windows

package cli

import (
	"context"
	"os"
	"os/exec"
	"syscall"
)

// shellCommand runs line through cmd.exe as written. Go's argument quoting
// would break a quoted path with spaces, so the command line is set raw: /S
// strips exactly the outer quotes added here.
func shellCommand(ctx context.Context, line string) *exec.Cmd {
	comspec := os.Getenv("COMSPEC")
	if comspec == "" {
		comspec = "cmd.exe"
	}
	c := exec.CommandContext(ctx, comspec) // #nosec G204 -- the user's own settings, run as the agent runs them
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd /D /S /C "` + line + `"`}
	return c
}
