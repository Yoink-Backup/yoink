package terminal

import (
	"os"

	"golang.org/x/sys/windows"
)

// enableColor makes a Windows console interpret the color sequences; an old one that cannot gets none.
func enableColor(f *os.File) bool {
	var mode uint32
	handle := windows.Handle(f.Fd())
	if err := windows.GetConsoleMode(handle, &mode); err != nil {
		return false
	}
	return windows.SetConsoleMode(handle, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING) == nil
}
