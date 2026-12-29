//go:build !windows

package generator

import (
	"os"
	"os/exec"
)

func allowInterrupt(*exec.Cmd) {}

// interrupt sends cmd a Ctrl-C.
func interrupt(cmd *exec.Cmd) error { return cmd.Process.Signal(os.Interrupt) }
