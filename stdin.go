package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// maxInputLine is below the 4096 bytes that a terminal accepts in one line.
const maxInputLine = 4000

// readsStdin reports whether a thread of the process is blocked in a read of
// file descriptor 0.
func readsStdin(pid int) bool {
	files, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/syscall", pid))
	for _, file := range files {
		data, _ := os.ReadFile(file)
		// The line is the system call's number followed by its arguments.
		if strings.HasPrefix(string(data), fmt.Sprintf("%d 0x0 ", syscall.SYS_READ)) ||
			strings.HasPrefix(string(data), fmt.Sprintf("%d 0x0 ", syscall.SYS_READV)) {
			return true
		}
	}
	return false
}

// watchInput keeps state.WaitingInput up to date until the session ends.
func (d *debugger) watchInput(s *session) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
		}
		d.mu.Lock()
		pid, running := s.pid, d.session == s && d.state.Status == "running"
		d.mu.Unlock()
		if pid == 0 || !running {
			continue
		}
		waiting := readsStdin(pid)
		if waiting == d.snapshot().WaitingInput {
			continue
		}
		d.update(func(st *debugState) {
			if d.session == s && st.Status == "running" {
				st.WaitingInput = waiting
			}
		})
	}
}

// input sends a line to the program's stdin, or the end of the input.
func (d *debugger) input(line string, end bool) error {
	if len(line) > maxInputLine {
		return fmt.Errorf("the line is longer than %d bytes", maxInputLine)
	}
	d.mu.Lock()
	s, b := d.session, d.build
	if b != nil && b.stdin != nil {
		stdin := b.stdin
		if !end {
			b.typed += line + "\n"
		}
		d.mu.Unlock()
		return inputToProfiled(stdin, line, end)
	}
	d.mu.Unlock()
	if s == nil {
		return errors.New("no program is running")
	}
	text := line + "\n"
	if end {
		text = "\x04" // Ctrl+D
	}
	// LLDB runs the program in a terminal, which also echoes the input. DAP has
	// no request for writing to it, but LLDB's Python API can. Hex needs no
	// quoting, so the line can't be taken for code. It must be
	// bytes: for a str, LLDB cuts off one byte per non-ASCII character.
	return s.script(fmt.Sprintf("lldb.debugger.GetSelectedTarget().GetProcess().PutSTDIN(bytes.fromhex('%x'))", text))
}
