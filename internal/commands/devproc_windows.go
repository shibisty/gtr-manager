package commands

import (
	"os"
	"os/exec"
	"syscall"
)

// devProcAttr starts an instance in its own process group, so that
// devInterrupt can send it CTRL_BREAK_EVENT (Go programs see os.Interrupt)
// and the console's Ctrl+C reaches gtr dev alone.
func devProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

var procGenerateConsoleCtrlEvent = syscall.NewLazyDLL("kernel32.dll").NewProc("GenerateConsoleCtrlEvent")

// devInterrupt asks an instance to stop gracefully: CTRL_BREAK_EVENT to its
// process group. Without a console (gtr dev started by an IDE) that fails
// and the caller kills the process.
func devInterrupt(p *os.Process) error {
	const ctrlBreakEvent = 1
	r, _, err := procGenerateConsoleCtrlEvent.Call(ctrlBreakEvent, uintptr(p.Pid))
	if r == 0 {
		return err
	}
	return nil
}
