//go:build !windows

package transfer

import (
	"errors"
	"os"
	"syscall"
)

// syncDir makes a change to a directory's entries durable: a rename into
// it, a link, a new file or folder.
func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		return err // file systems that cannot sync a directory say so with these
	}
	return nil
}

func isCrossDevice(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}
