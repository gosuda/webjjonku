//go:build windows

package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	esContinuous     uintptr = 0x80000000
	esSystemRequired uintptr = 0x00000001
)

var (
	kernel32DLL             = windows.NewLazySystemDLL("kernel32.dll")
	setThreadExecutionState = kernel32DLL.NewProc("SetThreadExecutionState")
)

// NullDevice returns the Windows null device path.
func NullDevice() string {
	return "NUL"
}

func defaultBaseConfigDir() (string, error) {
	if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
		return filepath.Join(appData, "webjjonku"), nil
	}
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve windows config dir: %w", err)
	}
	return filepath.Join(cfgDir, "webjjonku"), nil
}

// InhibitSleep invokes kernel32!SetThreadExecutionState on a dedicated OS-locked goroutine
// until stop() is called or ctx is canceled, then resets the thread execution state.
func InhibitSleep(ctx context.Context) (func(), error) {
	if err := setThreadExecutionState.Find(); err != nil {
		return func() {}, fmt.Errorf("load SetThreadExecutionState: %w", err)
	}

	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	readyCh := make(chan error, 1)

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(doneCh)

		r1, _, callErr := setThreadExecutionState.Call(esContinuous | esSystemRequired)
		if r1 == 0 {
			readyCh <- fmt.Errorf("SetThreadExecutionState failed: %w", callErr)
			return
		}
		readyCh <- nil

		select {
		case <-stopCh:
		case <-ctx.Done():
		}
		_, _, _ = setThreadExecutionState.Call(esContinuous)
	}()

	if err := <-readyCh; err != nil {
		<-doneCh
		return func() {}, err
	}

	var once sync.Once
	stop := func() {
		once.Do(func() {
			close(stopCh)
			<-doneCh
		})
	}
	return stop, nil
}

// ProcessGroup manages a Windows child process tree via a Job Object (with taskkill fallback).
type ProcessGroup struct {
	mu   sync.Mutex // guards job handle and closed state
	pid  int
	proc *os.Process
	job  windows.Handle
}

// ConfigureProcessGroup hides console windows for background child commands on Windows.
func ConfigureProcessGroup(cmd *exec.Cmd) {
	HideConsole(cmd)
}

// HideConsole keeps Windows from opening a console window for a console program whose
// parent has no console, such as the Hub. Other systems have no such window.
func HideConsole(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_NO_WINDOW
}

// CancelChildren stops the child processes of cmd too when the context of cmd ends. Only
// Windows needs it: there, git.exe is often only a starter of the real git.exe.
func CancelChildren(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		return cmd.Process.WithHandle(func(h uintptr) { killTree(windows.Handle(h)) })
	}
}

// killTree ends a process and then its children. It waits for each end, because a process
// that still runs could start one more child.
func killTree(proc windows.Handle) {
	_ = windows.TerminateProcess(proc, 1)
	_, _ = windows.WaitForSingleObject(proc, 2000)
	pid, err := windows.GetProcessId(proc)
	if err != nil {
		return
	}
	for _, id := range childrenOf(pid) {
		child, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, id)
		if err != nil {
			continue
		}
		// Windows uses the number of an ended process again, so an older process has
		// another parent.
		if startOf(child) >= startOf(proc) {
			killTree(child)
		}
		_ = windows.CloseHandle(child)
	}
}

func childrenOf(pid uint32) []uint32 {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = windows.CloseHandle(snapshot) }()
	var children []uint32
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if entry.ParentProcessID == pid && entry.ProcessID != pid {
			children = append(children, entry.ProcessID)
		}
	}
	return children
}

func startOf(proc windows.Handle) int64 {
	var start, exit, kernel, user windows.Filetime
	if windows.GetProcessTimes(proc, &start, &exit, &kernel, &user) != nil {
		return 0
	}
	return start.Nanoseconds()
}

// StartProcessGroup starts cmd with CREATE_NO_WINDOW and binds it to a Windows Job Object
// configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE.
func StartProcessGroup(cmd *exec.Cmd) (*ProcessGroup, error) {
	if cmd == nil {
		return nil, errors.New("cmd is nil")
	}
	ConfigureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	if cmd.Process == nil {
		return nil, errors.New("started command has nil process")
	}

	pg := &ProcessGroup{
		pid:  cmd.Process.Pid,
		proc: cmd.Process,
	}

	job, err := createKillOnCloseJob(uint32(cmd.Process.Pid))
	if err == nil {
		pg.job = job
	}
	return pg, nil
}

func createKillOnCloseJob(pid uint32) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	procHandle, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	defer func() { _ = windows.CloseHandle(procHandle) }()

	if err := windows.AssignProcessToJobObject(job, procHandle); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// PID returns the root child process PID.
func (pg *ProcessGroup) PID() int {
	if pg == nil {
		return 0
	}
	return pg.pid
}

// Interrupt terminates the process tree on Windows (detached CREATE_NO_WINDOW processes have no console).
func (pg *ProcessGroup) Interrupt() error {
	return pg.Kill()
}

// Kill terminates the Windows Job Object or falls back to taskkill /T /F /PID.
func (pg *ProcessGroup) Kill() error {
	if pg == nil || pg.pid <= 0 {
		return nil
	}
	pg.mu.Lock()
	if pg.job != 0 {
		err := windows.TerminateJobObject(pg.job, 1)
		pg.mu.Unlock()
		if err == nil {
			return nil
		}
	} else {
		pg.mu.Unlock()
	}
	cmd := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pg.pid))
	ConfigureProcessGroup(cmd)
	if err := cmd.Run(); err != nil && pg.proc != nil {
		_ = pg.proc.Kill()
	}
	return nil
}

// Close closes the Job Object handle cleanly.
func (pg *ProcessGroup) Close() error {
	if pg == nil {
		return nil
	}
	pg.mu.Lock()
	defer pg.mu.Unlock()
	if pg.job == 0 {
		return nil
	}
	err := windows.CloseHandle(pg.job)
	pg.job = 0
	return err
}
