package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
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
}

// Only the wrapper holds the write end. Even SIGKILL closes it. Keep
// one copy of dtel outside the job's process group to clean up on EOF.
const watcherName = "dtel:watch"

func (s *supervisor) watch(bin, dir string) error {
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	defer r.Close()
	cmd := exec.Command(bin)
	cmd.Args[0] = watcherName
	cmd.Dir = dir
	cmd.ExtraFiles = []*os.File{r}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		w.Close()
		return err
	}
	s.watcher, s.pipe = cmd, w
	return nil
}

// Negative targets identify isolated process groups. For terminal jobs
// only the direct child belongs to us.
func (s *supervisor) track(target int, active bool) {
	fmt.Fprintln(s.pipe, target, active)
}

func (s *supervisor) close() error {
	s.pipe.Close()
	if err := s.watcher.Wait(); err != nil {
		return fmt.Errorf("process watcher: %v", err)
	}
	return nil
}

func watchParent() {
	pipe := os.NewFile(3, "parent")
	defer pipe.Close()
	if info, err := pipe.Stat(); err != nil || info.Mode()&os.ModeNamedPipe == 0 {
		return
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
	_ = telemetry.MarkIncomplete(".")
	for target := range active {
		if target < -1 || target > 1 {
			_ = syscall.Kill(target, syscall.SIGKILL)
		}
	}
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
		tty.Close()
	}
	select {
	case sig := <-s.signals:
		return interrupted(sig.(syscall.Signal))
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
		_ = syscall.Kill(target, sig)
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
			_ = syscall.Kill(target, syscall.SIGKILL)
			break
		}
		return err
	case <-s.signals:
	case <-deadline:
	}
	_ = syscall.Kill(target, syscall.SIGKILL)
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
			_ = child.Kill()
			return <-done
		case <-time.After(shutdownGrace):
		}
	}
	_ = child.Signal(sig)
	select {
	case err := <-done:
		return err
	case <-s.signals:
	case <-time.After(shutdownGrace):
	}
	_ = child.Kill()
	return <-done
}
