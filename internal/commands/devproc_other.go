//go:build !windows

package commands

import (
	"os"
	"os/exec"
)

// devProcAttr starts an instance of gtr dev; on Unix nothing special.
func devProcAttr(cmd *exec.Cmd) {}

// devInterrupt asks an instance to stop gracefully.
func devInterrupt(p *os.Process) error { return p.Signal(os.Interrupt) }

// devAdopt: on Unix the instances share gtr dev's process group, so the
// terminal's signals reach them.
func devAdopt(p *os.Process) {}
