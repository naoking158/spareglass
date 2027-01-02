package media

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// ffmpegWaitDelay bounds cmd.Wait once ffmpeg was canceled or has exited.
const ffmpegWaitDelay = 5 * time.Second

// startFFmpeg starts cmd in a job object, so that canceling its context also
// ends its descendants: ffmpeg on PATH can be a .cmd wrapper, and killing
// only cmd.exe leaves ffmpeg.exe capturing with our pipes open. The caller
// calls release after cmd.Wait; it ends any descendant still running, and so
// does the exit of spareglass.
func startFFmpeg(cmd *exec.Cmd) (release func(), err error) {
	job, err := newKillOnCloseJob()
	if err != nil {
		return nil, err
	}
	release = func() { _ = windows.CloseHandle(job) }

	cmd.Cancel = func() error {
		// Kill covers a cancel that comes before the process is in the job.
		return errors.Join(windows.TerminateJobObject(job, 1), cmd.Process.Kill())
	}
	cmd.WaitDelay = ffmpegWaitDelay
	// Suspended, cmd.exe cannot start ffmpeg.exe before it is in the job.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	if err := cmd.Start(); err != nil {
		release()
		return nil, err
	}
	if err := resumeInJob(cmd.Process, job); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		release()
		return nil, fmt.Errorf("start ffmpeg in a job object: %w", err)
	}
	return release, nil
}

func newKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, fmt.Errorf("create job object: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		_ = windows.CloseHandle(job)
		return 0, fmt.Errorf("configure job object: %w", err)
	}
	return job, nil
}

func resumeInJob(p *os.Process, job windows.Handle) error {
	var assignErr error
	if err := p.WithHandle(func(h uintptr) {
		assignErr = windows.AssignProcessToJobObject(job, windows.Handle(h))
	}); err != nil {
		return err
	}
	if assignErr != nil {
		return assignErr
	}
	return resumeThreads(uint32(p.Pid))
}

// resumeThreads resumes the process pid. os/exec does not expose the main
// thread's handle, so it is looked up.
func resumeThreads(pid uint32) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snap)
	resumed := false
	entry := windows.ThreadEntry32{Size: uint32(unsafe.Sizeof(windows.ThreadEntry32{}))}
	for err = windows.Thread32First(snap, &entry); err == nil; err = windows.Thread32Next(snap, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if err != nil {
			return err
		}
		_, err = windows.ResumeThread(thread)
		_ = windows.CloseHandle(thread)
		if err != nil {
			return err
		}
		resumed = true
	}
	if !errors.Is(err, windows.ERROR_NO_MORE_FILES) {
		return err
	}
	if !resumed {
		return errors.New("no thread to resume")
	}
	return nil
}
