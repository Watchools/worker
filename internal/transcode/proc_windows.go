//go:build windows

package transcode

import (
	"fmt"
	"os"
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

// startFFmpeg runs the ffmpeg on PATH inside a Job object that kills it, and
// anything it started, when the job is terminated or its last handle closes,
// which a crash of the worker does too. Windows has no fd passing: ffmpeg
// opens the verified path given in args, so input is not handed over. Its
// stdout is discarded and the tail of its stderr goes into a failed exit's
// error: the LAN server writes no log line.
func startFFmpeg(args []string, _ *os.File) (Process, error) {
	// 1. The job, set to kill its processes when it closes.
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create job object: %w", err)
	}

	limits := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE

	_, err = windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&limits)),
		uint32(unsafe.Sizeof(limits)),
	)
	if err != nil {
		_ = windows.CloseHandle(job)

		return nil, fmt.Errorf("limit job object: %w", err)
	}

	// 2. Start ffmpeg and put it in the job.
	stderr := newStderrTail()

	command := exec.Command("ffmpeg", args...)
	command.Stderr = stderr

	if err := command.Start(); err != nil {
		_ = windows.CloseHandle(job)

		return nil, err
	}

	if err := assign(job, command.Process.Pid); err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		_ = windows.CloseHandle(job)

		return nil, err
	}

	// 3. Closing the job's last handle once ffmpeg exited ends whatever it
	// left in the job.
	return supervise(command, func() {
		_ = windows.TerminateJobObject(job, 1)
	}, func() {
		_ = windows.CloseHandle(job)
	}, stderr), nil
}

func assign(job windows.Handle, pid int) error {
	handle, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return fmt.Errorf("open ffmpeg process: %w", err)
	}
	defer windows.CloseHandle(handle)

	if err := windows.AssignProcessToJobObject(job, handle); err != nil {
		return fmt.Errorf("assign ffmpeg to its job: %w", err)
	}

	return nil
}
