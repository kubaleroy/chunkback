//go:build windows

package world

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func lockedByOther(path string) (bool, error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	return lockFile(f) != nil, nil
}

func lockFile(f *os.File) error {
	return windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 0xffffffff, 0x7fffffff, new(windows.Overlapped))
}
