//go:build windows

package ffhls

import (
	"fmt"
	"os"
	"syscall"
)

// Windows has no SIGSTOP: a process is frozen with NtSuspendProcess, the call Process
// Explorer's "Suspend" uses.
var (
	ntdll       = syscall.NewLazyDLL("ntdll.dll")
	ntSuspend   = ntdll.NewProc("NtSuspendProcess")
	ntResume    = ntdll.NewProc("NtResumeProcess")
	accessSusp  = uint32(0x0800) // PROCESS_SUSPEND_RESUME
	accessQuery = uint32(0x1000) // PROCESS_QUERY_LIMITED_INFORMATION
)

func ntProcess(p *os.Process, call *syscall.LazyProc) error {
	if p == nil {
		return nil
	}
	h, err := syscall.OpenProcess(accessSusp, false, uint32(p.Pid))
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(h)
	if r, _, _ := call.Call(uintptr(h)); r != 0 {
		return fmt.Errorf("NTSTATUS %#x", r)
	}
	return nil
}

func pauseProc(p *os.Process) error  { return ntProcess(p, ntSuspend) }
func resumeProc(p *os.Process) error { return ntProcess(p, ntResume) }

// cpuSeconds returns the CPU time (kernel+user) a process has used so far.
func cpuSeconds(pid int) (float64, bool) {
	h, err := syscall.OpenProcess(accessQuery, false, uint32(pid))
	if err != nil {
		return 0, false
	}
	defer syscall.CloseHandle(h)
	var created, exited, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return 0, false
	}
	secs := func(f syscall.Filetime) float64 { // 100 ns units
		return float64(uint64(f.HighDateTime)<<32|uint64(f.LowDateTime)) / 1e7
	}
	return secs(kernel) + secs(user), true
}
