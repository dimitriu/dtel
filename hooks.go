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

// A hook owns its process group. Only completion crosses back to the wrapper.
type hook struct {
	name    string
	process *os.Process
	done    chan error
}

func (o *options) startHook(name string, env []string) *hook {
	if o.hooks == "" {
		return nil
	}
	path := filepath.Join(o.hooks, name)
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
	go func() { h.done <- cmd.Wait() }()
	return h
}

// The concurrent hook gets its shutdown allowance after the writer seals.
func (h *hook) wait(timeout time.Duration) error {
	if h == nil {
		return nil
	}
	select {
	case err := <-h.done:
		if err != nil {
			return fmt.Errorf("%s hook: %v", h.name, err)
		}
		return nil
	case <-time.After(timeout):
		if h.process != nil {
			_ = syscall.Kill(-h.process.Pid, syscall.SIGKILL)
		}
		<-h.done
		return fmt.Errorf("%s hook timed out after %s", h.name, timeout)
	}
}
