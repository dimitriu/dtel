package main

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"syscall"
)

type supervisor struct {
	*options
	signals      chan os.Signal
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
	if _, err := os.Stat("manifest.json"); os.IsNotExist(err) {
		_ = publish("incomplete", true)
	}
	for target := range active {
		if target < -1 || target > 1 {
			_ = syscall.Kill(target, syscall.SIGKILL)
		}
	}
}
