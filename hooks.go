package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

type interrupted syscall.Signal

func (s interrupted) Error() string { return "interrupted by " + syscall.Signal(s).String() }

// A hook owns its process group. Only completion crosses back to the wrapper.
type hook struct {
	name    string
	process *os.Process
	done    chan error
}

func (s *supervisor) startHook(name string, env []string) *hook {
	if s.hooks == "" {
		return nil
	}
	path := filepath.Join(s.hooks, name)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	h := &hook{name: name, done: make(chan error, 1)}
	if err == nil && info.Mode()&os.ModeSymlink != 0 {
		err = errors.New("symlinks are not allowed")
	}
	if err == nil && (!info.Mode().IsRegular() || info.Mode()&0111 == 0) {
		err = errors.New("expected an executable file")
	}
	if err != nil {
		h.done <- err
		return h
	}
	cmd := exec.Command(path)
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = s.stderr, s.stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err = cmd.Start(); err != nil {
		h.done <- err
		return h
	}
	h.process = cmd.Process
	s.track(-cmd.Process.Pid, true)
	go func() {
		err := cmd.Wait()
		s.track(-cmd.Process.Pid, false)
		h.done <- err
	}()
	return h
}

func (s *supervisor) waitHook(h *hook) error {
	if h == nil {
		return nil
	}
	// A forwarded signal never extends the original hook deadline.
	timeout := time.After(s.hookTimeout)
	for {
		var err, cause error
		send := syscall.SIGKILL
		select {
		case err = <-h.done:
		case sig := <-s.signals:
			if s.interruption == nil {
				s.interruption = interrupted(sig.(syscall.Signal))
				// A terminal interrupt can reach dtel just after the
				// child exits. Let after-exit finish within its deadline.
				if s.terminal && h.name == "after-exit" && (sig == os.Interrupt || sig == syscall.SIGQUIT) {
					continue
				}
				// Let a running cleanup hook handle its first signal.
				// A second signal forces a stop.
				if h.name == "after-start" || h.name == "after-exit" {
					send = sig.(syscall.Signal)
				}
			}
			cause = s.interruption
		case <-timeout:
			cause = fmt.Errorf("timed out after %s", s.hookTimeout)
		}
		if cause != nil {
			// A completed hook keeps its result even if a signal was ready.
			select {
			case err = <-h.done:
			default:
				s.recordError(syscall.Kill(-h.process.Pid, send))
				if send != syscall.SIGKILL {
					continue
				}
				if <-h.done != nil {
					err = cause
				}
			}
		}
		if err != nil {
			return fmt.Errorf("%s hook: %v", h.name, err)
		}
		return nil
	}
}
