//go:build linux

package cmd

import (
	"os"
	"syscall"
)

func execNodeBinary(path string) error {
	return syscall.Exec(path, os.Args, os.Environ())
}
