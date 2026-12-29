//go:build !linux

package cmd

import "fmt"

func execNodeBinary(string) error {
	return fmt.Errorf("node self-update is only supported on Linux")
}
