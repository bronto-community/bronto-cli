//go:build !windows

package cli

import "os"

// trotEnableVT is a no-op: Unix terminals process escape sequences.
func trotEnableVT(*os.File) func() { return func() {} }
