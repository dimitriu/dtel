package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/dimitriu/dtel/telemetry"
)

type supervisor struct {
	terminal     bool
	hooks        string
	hookTimeout  time.Duration
	stderr       io.Writer
	signals      <-chan os.Signal
	interruption error
	watcher      *exec.Cmd
	pipe         *os.File
	firstFailure sync.Once
	failure      error
}

// Only the wrapper holds the write end. Even SIGKILL closes it. Keep
// one copy of dtel outside the job's process group to clean up on EOF.
const watcherName = "dtel:watch"

func (s *supervisor) watch(bin, dir string) error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd := exec.Command(bin)
	cmd.Args[0] = watcherName
	cmd.Dir = dir
	cmd.ExtraFiles = []*os.File{r}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return errors.Join(err, r.Close(), w.Close())
	}
	s.recordError(r.Close())
	s.watcher, s.pipe = cmd, w
	return nil
}

// Hook waiters also write to the watcher pipe. Keep the first failure
// until every child has been reaped. A signal can race normal exit.
func (s *supervisor) recordError(err error) {
	if err != nil && !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
		s.firstFailure.Do(func() { s.failure = err })
	}
}

// Negative targets identify isolated process groups. For terminal jobs
// only the direct child belongs to us.
func (s *supervisor) track(target int, active bool) {
	_, err := fmt.Fprintln(s.pipe, target, active)
	s.recordError(err)
}

func (s *supervisor) close() error {
	err := errors.Join(s.failure, s.pipe.Close(), s.watcher.Wait())
	if err != nil {
		return fmt.Errorf("process supervision: %v", err)
	}
	return nil
}

func watchParent() error {
	pipe := os.NewFile(3, "parent")
	if info, err := pipe.Stat(); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return errors.Join(err, pipe.Close())
	}
	in := bufio.NewReader(pipe)
	active := make(map[int]bool)
	for {
		var target int
		var running bool
		if _, err := fmt.Fscan(in, &target, &running); err != nil {
			break
		}
		if running {
			active[target] = true
		} else {
			delete(active, target)
		}
	}
	err := errors.Join(pipe.Close(), telemetry.MarkIncomplete("."))
	for target := range active {
		if target < -1 || target > 1 {
			if killErr := syscall.Kill(target, syscall.SIGKILL); killErr != nil && !errors.Is(killErr, syscall.ESRCH) {
				err = errors.Join(err, killErr)
			}
		}
	}
	return err
}

// A signal received during drain, seal or report publication belongs to
// dtel. Leave a second signal queued so it can force a pending hook to stop.
func (s *supervisor) recordPendingSignal() {
	if s.interruption != nil {
		return
	}
	select {
	case sig := <-s.signals:
		s.interruption = interrupted(sig.(syscall.Signal))
	default:
	}
}

const shutdownGrace = 5 * time.Second

func (s *supervisor) waitForChild(cmd *exec.Cmd, started func()) error {
	// Redirecting stdin does not detach a controlling terminal. Keep its
	// foreground group so a command can still read /dev/tty.
	tty, err := os.OpenFile("/dev/tty", os.O_RDONLY|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	s.terminal = err == nil
	if !s.terminal {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	} else {
		s.recordError(tty.Close())
	}
	select {
	case sig := <-s.signals:
		s.interruption = interrupted(sig.(syscall.Signal))
		return s.interruption
	default:
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	target := cmd.Process.Pid
	if !s.terminal {
		target = -target
	}
	s.track(target, true)
	defer s.track(target, false)
	started()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case received := <-s.signals:
		sig := received.(syscall.Signal)
		s.interruption = interrupted(sig)
		if s.terminal {
			return s.stopTerminalChild(cmd.Process, done, sig)
		}
		s.recordError(syscall.Kill(target, sig))
	}

	// Give the entire group one grace period. A shell can exit well
	// before a descendant finishes flushing its last batch.
	deadline := time.After(shutdownGrace)
	select {
	case err := <-done:
		for syscall.Kill(target, 0) == nil {
			select {
			case <-time.After(25 * time.Millisecond):
				continue
			case <-s.signals:
			case <-deadline:
			}
			s.recordError(syscall.Kill(target, syscall.SIGKILL))
			break
		}
		return err
	case <-s.signals:
	case <-deadline:
	}
	s.recordError(syscall.Kill(target, syscall.SIGKILL))
	return <-done
}

// The terminal normally delivered INT or QUIT to both processes. Go does
// not tell us whether only dtel was signaled. Allow a full cleanup window
// before forwarding to a surviving child. Never signal the shared group.
func (s *supervisor) stopTerminalChild(child *os.Process, done <-chan error, sig syscall.Signal) error {
	if sig == syscall.SIGINT || sig == syscall.SIGQUIT {
		select {
		case err := <-done:
			return err
		case <-s.signals:
			s.recordError(child.Kill())
			return <-done
		case <-time.After(shutdownGrace):
		}
	}
	s.recordError(child.Signal(sig))
	select {
	case err := <-done:
		return err
	case <-s.signals:
	case <-time.After(shutdownGrace):
	}
	s.recordError(child.Kill())
	return <-done
}
