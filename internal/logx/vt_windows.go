package logx

import (
	"os"

	"golang.org/x/sys/windows"
)

// EnableVT turns on ANSI escape processing in the Windows console. Windows
// Terminal has it on already; the classic console needs it switched on.
func EnableVT(f *os.File) bool {
	h := windows.Handle(f.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) != nil {
		return false
	}
	if mode&windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING != 0 {
		return true
	}
	return windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}
