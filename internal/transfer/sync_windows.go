//go:build windows

package transfer

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// syncDir is a no-op on Windows: FlushFileBuffers does not support directory
// handles opened read-only, and NTFS metadata operations are journaled.
func syncDir(string) error { return nil }

func isCrossDevice(err error) bool {
	return errors.Is(err, syscall.EXDEV) || errors.Is(err, windows.ERROR_NOT_SAME_DEVICE)
}
