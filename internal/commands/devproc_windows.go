package commands

import (
	"os"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

// devProcAttr starts an instance in its own process group, so that
// devInterrupt can send it CTRL_BREAK_EVENT (Go programs see os.Interrupt)
// and the console's Ctrl+C reaches gtr dev alone.
func devProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

var (
	kernel32                     = syscall.NewLazyDLL("kernel32.dll")
	procGenerateConsoleCtrlEvent = kernel32.NewProc("GenerateConsoleCtrlEvent")
	procCreateJobObjectW         = kernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject  = kernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject = kernel32.NewProc("AssignProcessToJobObject")
)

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

// The instances' own process group keeps Ctrl+C from them, so when gtr dev
// dies hard (killed, its console closed) they would keep running and hold
// their ports. A job object with KILL_ON_JOB_CLOSE ends them with it: the
// job's only handle is gtr dev's, and Windows closes it when gtr dev goes.

type jobBasicLimits struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type jobExtendedLimits struct {
	Basic                 jobBasicLimits
	IoInfo                [6]uint64 // IO_COUNTERS
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

const (
	jobObjectExtendedLimitInformation = 9
	jobObjectLimitKillOnJobClose      = 0x2000
	processSetQuota                   = 0x0100
	processTerminate                  = 0x0001
)

var devJob = sync.OnceValue(func() syscall.Handle {
	h, _, _ := procCreateJobObjectW.Call(0, 0)
	if h == 0 {
		return 0
	}
	info := jobExtendedLimits{Basic: jobBasicLimits{LimitFlags: jobObjectLimitKillOnJobClose}}
	if r, _, _ := procSetInformationJobObject.Call(h, jobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info)); r == 0 {
		syscall.CloseHandle(syscall.Handle(h))
		return 0
	}
	return syscall.Handle(h)
})

// devAdopt puts an instance into gtr dev's job (best effort: without it the
// instance runs as before).
func devAdopt(p *os.Process) {
	job := devJob()
	if job == 0 || p == nil {
		return
	}
	h, err := syscall.OpenProcess(processSetQuota|processTerminate, false, uint32(p.Pid))
	if err != nil {
		return
	}
	defer syscall.CloseHandle(h)
	procAssignProcessToJobObject.Call(uintptr(job), uintptr(h))
}
