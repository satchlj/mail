// Package procrun runs commands in isolated process groups with bounded shutdown.
package procrun

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"syscall"
	"time"

	"github.com/satchlj/mail/internal/execenv"
)

// Runner applies one hard timeout and TERM-to-KILL grace period per command.
type Runner struct {
	Timeout time.Duration
	Grace   time.Duration
}

// Result describes a completed command. TimedOut commands always use code -1,
// matching the legacy mail-sync contract.
type Result struct {
	Code     int
	TimedOut bool
	Err      error
}

// Run starts argv as a new process group and combines stdout/stderr into output.
func (r Runner) Run(ctx context.Context, argv []string, cwd string, env []string, output io.Writer) Result {
	if len(argv) == 0 {
		return Result{Code: 1, Err: errors.New("empty command")}
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	grace := r.Grace
	if grace <= 0 {
		grace = 10 * time.Second
	}

	executable, err := execenv.LookPath(argv[0], env)
	if err != nil {
		return Result{Code: 1, Err: fmt.Errorf("find %q: %w", argv[0], err)}
	}
	cmd := exec.Command(executable, argv[1:]...)
	cmd.Args[0] = argv[0]
	cmd.Dir = cwd
	cmd.Env = env
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return Result{Code: 1, Err: fmt.Errorf("start %q: %w", argv[0], err)}
	}

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case err := <-done:
		return completed(err)
	case <-timer.C:
		return stopGroup(cmd.Process.Pid, done, grace, true, nil)
	case <-ctx.Done():
		return stopGroup(cmd.Process.Pid, done, grace, false, ctx.Err())
	}
}

func stopGroup(pid int, done <-chan error, grace time.Duration, timedOut bool, cause error) Result {
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	timer := time.NewTimer(grace)
	select {
	case <-done:
		if !timer.Stop() {
			<-timer.C
		}
	case <-timer.C:
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		<-done
	}

	// The group leader can exit promptly on TERM while descendants ignore it.
	// Always kill the group after the leader has been reaped, then wait until the
	// process group no longer exists before returning to callers that may release
	// a mailbox synchronization lock.
	_ = syscall.Kill(-pid, syscall.SIGKILL)
	for syscall.Kill(-pid, 0) == nil {
		time.Sleep(10 * time.Millisecond)
	}
	if timedOut {
		return Result{Code: -1, TimedOut: true, Err: context.DeadlineExceeded}
	}
	return Result{Code: -1, Err: cause}
}

func completed(err error) Result {
	if err == nil {
		return Result{Code: 0}
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return Result{Code: exit.ExitCode(), Err: err}
	}
	return Result{Code: 1, Err: err}
}
