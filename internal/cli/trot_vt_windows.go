//go:build windows

package cli

import (
	"os"

	"golang.org/x/sys/windows"
)

// trotEnableVT turns on escape-sequence processing for the console, which
// older consoles leave off, and returns a func that puts it back.
func trotEnableVT(f *os.File) func() {
	h := windows.Handle(f.Fd())
	var mode uint32
	if err := windows.GetConsoleMode(h, &mode); err != nil {
		return func() {}
	}
	if err := windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING); err != nil {
		return func() {}
	}
	return func() { _ = windows.SetConsoleMode(h, mode) }
}
