package generator

import (
	"os/exec"
	"syscall"
)

// allowInterrupt puts cmd in a process group, because Windows interrupts whole
// groups.
func allowInterrupt(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

// interrupt sends cmd a Ctrl-Break. Go programs treat it as a Ctrl-C, which
// Windows can't send to a single group.
func interrupt(cmd *exec.Cmd) error {
	sent, _, err := syscall.NewLazyDLL("kernel32.dll").NewProc("GenerateConsoleCtrlEvent").
		Call(syscall.CTRL_BREAK_EVENT, uintptr(cmd.Process.Pid))
	if sent == 0 {
		return err
	}
	return nil
}
