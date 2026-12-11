//go:build windows

package config

import (
	"os"

	"golang.org/x/sys/windows"
)

func flock(file *os.File) error {
	// Lock the first byte exclusively, blocking until available. Offset
	// and length zero with LOCKFILE_EXCLUSIVE_LOCK is the conventional
	// whole-file advisory form on Windows.
	var overlapped windows.Overlapped
	return windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &overlapped)
}

func funlock(file *os.File) error {
	var overlapped windows.Overlapped
	return windows.UnlockFileEx(windows.Handle(file.Fd()), 0, 1, 0, &overlapped)
}
