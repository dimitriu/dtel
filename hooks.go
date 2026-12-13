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
	if err == nil && (!info.Mode().IsRegular() || info.Mode()&0111 == 0) {
		err = errors.New("expected an executable file")
	}
	if err != nil {
		h.done <- err
		return h
	}
	cmd := exec.Command(path)
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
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

// Once the receiver is draining, let after-start finish against the
// sealed run. A pending signal must not turn a successful hook into a failure.
func (s *supervisor) waitHook(h *hook) error {
	if h == nil {
		return nil
	}
	signals := s.signals
	if h.name == "after-start" {
		signals = nil
	}
	var err, cause error
	select {
	case err = <-h.done:
	case sig := <-signals:
		s.interruption = interrupted(sig.(syscall.Signal))
		cause = s.interruption
	case <-time.After(s.hookTimeout):
		cause = fmt.Errorf("timed out after %s", s.hookTimeout)
	}
	if cause != nil {
		select {
		case err = <-h.done:
		default:
			if h.process != nil {
				_ = syscall.Kill(-h.process.Pid, syscall.SIGKILL)
			}
			err = <-h.done
			if err != nil {
				return fmt.Errorf("%s hook: %v", h.name, cause)
			}
		}
	}
	if err != nil {
		return fmt.Errorf("%s hook: %v", h.name, err)
	}
	return nil
}
