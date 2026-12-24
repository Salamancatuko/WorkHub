//go:build windows

package proc

import (
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ManagedProcess wraps a hidden child process attached to a Windows Job Object
// configured with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so descendants are always
// terminated together with the parent.
type ManagedProcess struct {
	cmd    *exec.Cmd
	job    windows.Handle
	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser

	mu     sync.Mutex
	killed bool
}

// Start launches command with args and env completely hidden (no console window)
// and assigns it to a fresh kill-on-close Job Object.
func Start(command string, args []string, env []string) (*ManagedProcess, error) {
	cmd := exec.Command(command, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW,
	}
	if len(env) > 0 {
		cmd.Env = env
	}

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("stderr pipe: %w", err)
	}

	job, err := createKillOnCloseJob()
	if err != nil {
		job = 0
	}

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		if job != 0 {
			_ = windows.CloseHandle(job)
		}
		return nil, fmt.Errorf("start %q: %w", command, err)
	}

	if job != 0 {
		procHandle, err := windows.OpenProcess(
			windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE,
			false,
			uint32(cmd.Process.Pid),
		)
		if err != nil {
			_ = windows.CloseHandle(job)
			job = 0
		} else {
			if err := windows.AssignProcessToJobObject(job, procHandle); err != nil {
				_ = windows.CloseHandle(job)
				job = 0
			}
			_ = windows.CloseHandle(procHandle)
		}
	}

	return &ManagedProcess{
		cmd:    cmd,
		job:    job,
		stdin:  stdin,
		stdout: stdout,
		stderr: stderr,
	}, nil
}

func createKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{
			LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE,
		},
	}
	_, err = windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	)
	if err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

func (p *ManagedProcess) Stdin() io.WriteCloser { return p.stdin }
func (p *ManagedProcess) Stdout() io.ReadCloser { return p.stdout }
func (p *ManagedProcess) Stderr() io.ReadCloser { return p.stderr }
func (p *ManagedProcess) Wait() error           { return p.cmd.Wait() }

func (p *ManagedProcess) Pid() int {
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Pid
	}
	return 0
}

// Kill atomically terminates the process and all descendant processes via the
// Job Object (or falls back to Process.Kill if no Job Object was assigned).
func (p *ManagedProcess) Kill() error {
	p.mu.Lock()
	if p.killed {
		p.mu.Unlock()
		return nil
	}
	p.killed = true
	job := p.job
	p.job = 0
	p.mu.Unlock()

	var firstErr error
	if job != 0 {
		if err := windows.TerminateJobObject(job, 1); err != nil {
			firstErr = err
		}
		if err := windows.CloseHandle(job); err != nil && firstErr == nil {
			firstErr = err
		}
	} else if p.cmd != nil && p.cmd.Process != nil {
		if err := p.cmd.Process.Kill(); err != nil {
			firstErr = err
		}
	}
	return firstErr
}

// MergeEnv merges override key/value pairs into base environment entries
// case-insensitively (matching Windows environment semantics).
func MergeEnv(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		out := make([]string, len(base))
		copy(out, base)
		return out
	}

	result := make([]string, 0, len(base)+len(overrides))
	indexByUpper := make(map[string]int, len(base)+len(overrides))

	for _, entry := range base {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			result = append(result, entry)
			continue
		}
		upper := strings.ToUpper(k)
		if idx, exists := indexByUpper[upper]; exists {
			result[idx] = entry
		} else {
			indexByUpper[upper] = len(result)
			result = append(result, entry)
		}
	}

	for k, v := range overrides {
		entry := k + "=" + v
		upper := strings.ToUpper(k)
		if idx, exists := indexByUpper[upper]; exists {
			result[idx] = entry
		} else {
			indexByUpper[upper] = len(result)
			result = append(result, entry)
		}
	}

	return result
}
