//go:build !windows

package cli

import (
	"context"
	"os/exec"
)

// shellCommand runs line through the shell, as the agents run their helpers.
func shellCommand(ctx context.Context, line string) *exec.Cmd {
	return exec.CommandContext(ctx, "/bin/sh", "-c", line) // #nosec G204 -- the user's own settings, run as the agent runs them
}
