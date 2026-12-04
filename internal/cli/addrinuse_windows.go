//go:build windows

package cli

import (
	"errors"
	"syscall"
)

// wsaeAddrInUse is WSAEADDRINUSE; Windows reports it instead of EADDRINUSE.
const wsaeAddrInUse syscall.Errno = 10048

// isAddrInUse reports whether a bind failed because the port is taken.
func isAddrInUse(err error) bool { return errors.Is(err, wsaeAddrInUse) }
