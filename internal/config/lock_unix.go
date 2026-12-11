//go:build !windows

package config

import (
	"os"

	"golang.org/x/sys/unix"
)

func flock(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_EX)
}

func funlock(file *os.File) error {
	return unix.Flock(int(file.Fd()), unix.LOCK_UN)
}
