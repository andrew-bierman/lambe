// SPDX-License-Identifier: GPL-3.0-or-later

//go:build windows

package proc

import (
	"errors"
	"math"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const stillActive = 259 // Win32 STILL_ACTIVE (STATUS_PENDING)

// jobObjectBasicAccountingInformation matches Win32 JOBOBJECT_BASIC_ACCOUNTING_INFORMATION.
type jobObjectBasicAccountingInformation struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

var (
	jobsMu sync.RWMutex
	jobs   = map[int]windows.Handle{}
)

// PrepareGroup starts cmd in its own Windows process group so console break
// signals do not bleed across processes and can target the group by PID.
func PrepareGroup(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NEW_PROCESS_GROUP
}

// AttachGroup assigns a started child to an unnamed Windows Job Object so
// Kill(pgid, SIGKILL) and CancelGroup terminate the child and all descendants.
// Call the returned release function after cmd.Wait completes.
func AttachGroup(cmd *exec.Cmd) func() {
	if cmd == nil || cmd.Process == nil {
		return func() {}
	}
	pid := cmd.Process.Pid
	if pid <= 0 || pid > math.MaxUint32 {
		return func() {}
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid)) // #nosec G115 -- bounded above
	if err != nil {
		return func() {}
	}
	defer func() { _ = windows.CloseHandle(h) }()
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return func() {}
	}
	if err := windows.AssignProcessToJobObject(job, h); err != nil {
		_ = windows.CloseHandle(job)
		return func() {}
	}
	jobsMu.Lock()
	jobs[pid] = job
	jobsMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			jobsMu.Lock()
			if jobs[pid] == job {
				delete(jobs, pid)
			}
			jobsMu.Unlock()
			_ = windows.CloseHandle(job)
		})
	}
}

func jobActiveProcesses(job windows.Handle) (uint32, error) {
	var info jobObjectBasicAccountingInformation
	err := windows.QueryInformationJobObject(
		job,
		windows.JobObjectBasicAccountingInformation,
		uintptr(unsafe.Pointer(&info)), // #nosec G103 -- required by Win32 QueryInformationJobObject ABI
		uint32(unsafe.Sizeof(info)),
		nil,
	)
	if err != nil {
		return 0, err
	}
	return info.ActiveProcesses, nil
}

func probeProcess(pid int) (bool, error) {
	if pid <= 0 || pid > math.MaxUint32 {
		return false, syscall.EINVAL
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid)) // #nosec G115 -- bounded above
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return false, syscall.ESRCH
		}
		return false, err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false, err
	}
	if code == stillActive {
		return true, nil
	}
	return false, syscall.ESRCH
}

func terminateProcess(pid int) error {
	if pid <= 0 || pid > math.MaxUint32 {
		return syscall.EINVAL
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid)) // #nosec G115 -- bounded above
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return syscall.ESRCH
		}
		return err
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err == nil && code != stillActive {
		return syscall.ESRCH
	}
	if err := windows.TerminateProcess(h, 1); err != nil {
		// A process that exited between GetExitCodeProcess and TerminateProcess
		// reports ERROR_ACCESS_DENIED; re-check exit status before failing.
		if err2 := windows.GetExitCodeProcess(h, &code); err2 == nil && code != stillActive {
			return syscall.ESRCH
		}
		return err
	}
	return nil
}

// Kill delivers sig to the process group identified by pgid.
// Signal 0 probes liveness, SIGINT/SIGTERM send CTRL_BREAK_EVENT to the
// console process group, and SIGKILL terminates the tracked Job Object and
// leader process.
func Kill(pgid int, sig syscall.Signal) error {
	if pgid <= 0 || pgid > math.MaxUint32 {
		return syscall.EINVAL
	}
	switch sig {
	case 0:
		jobsMu.RLock()
		job, ok := jobs[pgid]
		if ok {
			active, err := jobActiveProcesses(job)
			jobsMu.RUnlock()
			if err == nil {
				if active > 0 {
					return nil
				}
				return syscall.ESRCH
			}
		} else {
			jobsMu.RUnlock()
		}
		alive, err := probeProcess(pgid)
		if alive {
			return nil
		}
		return err

	case syscall.SIGINT, syscall.SIGTERM:
		if err := Kill(pgid, 0); err != nil {
			return err
		}
		return windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(pgid)) // #nosec G115 -- bounded above

	default:
		var jobErr error
		terminatedJob := false
		jobsMu.RLock()
		if job, ok := jobs[pgid]; ok {
			active, qerr := jobActiveProcesses(job)
			if qerr != nil || active > 0 {
				jobErr = windows.TerminateJobObject(job, 1)
				terminatedJob = jobErr == nil
			}
		}
		jobsMu.RUnlock()

		procErr := terminateProcess(pgid)
		if terminatedJob || procErr == nil {
			return nil
		}
		if jobErr != nil {
			return jobErr
		}
		return procErr
	}
}

// KillProcess delivers sig to a single process on Windows.
func KillProcess(pid int, sig syscall.Signal) error {
	if pid <= 0 || pid > math.MaxUint32 {
		return syscall.EINVAL
	}
	switch sig {
	case 0:
		alive, err := probeProcess(pid)
		if alive {
			return nil
		}
		return err
	case syscall.SIGINT, syscall.SIGTERM:
		alive, err := probeProcess(pid)
		if !alive {
			return err
		}
		if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(pid)); err == nil { // #nosec G115 -- bounded above
			return nil
		}
		return terminateProcess(pid)
	default:
		return terminateProcess(pid)
	}
}

// GroupAlive reports whether any process in the tracked Job Object or leader
// PID is still running.
func GroupAlive(pgid int) bool {
	return Kill(pgid, 0) == nil
}

// ProcessAlive reports whether a single process is still running.
func ProcessAlive(pid int) bool {
	alive, _ := probeProcess(pid)
	return alive
}

// ProcessGone reports whether pid is provably no longer running.
func ProcessGone(pid int) bool {
	alive, err := probeProcess(pid)
	return !alive && errors.Is(err, syscall.ESRCH)
}

// CancelGroup terminates cmd's Job Object / process for use as exec.Cmd.Cancel,
// mapping an already-gone process to os.ErrProcessDone.
func CancelGroup(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return os.ErrProcessDone
	}
	err := Kill(cmd.Process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

// IsBrokenPipe reports whether err is a broken-pipe write error on Windows.
func IsBrokenPipe(err error) bool {
	return errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, windows.ERROR_BROKEN_PIPE) ||
		errors.Is(err, windows.ERROR_NO_DATA)
}

// killGroupGraceful attempts CTRL_BREAK_EVENT for the console process group.
// When no console is attached (for example under Windows SCM), it reports
// handled=false so TerminateGroup proceeds immediately to TerminateJobObject.
func killGroupGraceful(pgid int) (bool, error) {
	if err := Kill(pgid, 0); err != nil {
		return true, err
	}
	if err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(pgid)); err == nil { // #nosec G115 -- pgid validated by Kill(pgid, 0)
		return true, nil
	}
	return false, nil
}
