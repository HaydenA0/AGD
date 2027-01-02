package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// command is what the user runs as a client of the server, such as curl.
type command struct {
	Text    string `json:"text"`
	Output  string `json:"output"`
	Running bool   `json:"running"`
	Code    int    `json:"code"` // -1 if it was killed

	terminal *os.File
	pid      int
	stopping bool
}

const mostCommandOutput = 256 << 10

// openTerminal returns both ends of a new pseudo terminal. Programs write at
// once to a terminal, and curl doesn't print its progress.
func openTerminal() (agd, program *os.File, err error) {
	agd, err = os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	control := func(f *os.File, request uintptr, argument unsafe.Pointer) error {
		raw, err := f.SyscallConn()
		if err != nil {
			return err
		}
		var failed syscall.Errno
		err = raw.Control(func(fd uintptr) {
			_, _, failed = syscall.Syscall(syscall.SYS_IOCTL, fd, request, uintptr(argument))
		})
		if failed != 0 {
			return failed
		}
		return err
	}
	var number, locked int32
	size := [4]uint16{24, 200}
	if err = control(agd, syscall.TIOCGPTN, unsafe.Pointer(&number)); err == nil {
		err = control(agd, syscall.TIOCSPTLCK, unsafe.Pointer(&locked))
	}
	if err == nil {
		err = control(agd, syscall.TIOCSWINSZ, unsafe.Pointer(&size))
	}
	if err == nil {
		program, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	}
	if err != nil {
		agd.Close()
		return nil, nil, err
	}
	return agd, program, nil
}

// runCommand runs a shell command in the folder.
func (d *debugger) runCommand(text string) error {
	if strings.TrimSpace(text) == "" {
		return errors.New("there is no command")
	}
	agd, program, err := openTerminal()
	if err != nil {
		return err
	}
	defer program.Close()
	cmd := exec.Command("sh", "-c", text)
	cmd.Dir = d.folder
	cmd.Env = append(os.Environ(), "TERM=dumb", "NO_COLOR=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = program, program, program
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}

	d.mu.Lock()
	if d.client != nil && d.client.Running {
		d.mu.Unlock()
		agd.Close()
		return errors.New("the last command still runs")
	}
	if err := cmd.Start(); err != nil {
		d.mu.Unlock()
		agd.Close()
		return err
	}
	c := &command{Text: text, Running: true, terminal: agd, pid: cmd.Process.Pid}
	d.client = c
	d.mu.Unlock()
	change := func(change func()) {
		d.update(func(*debugState) {
			change()
			d.commanded++
		})
	}
	change(func() {})

	read := make(chan struct{})
	go func() {
		defer close(read)
		buffer := make([]byte, 32<<10)
		for {
			n, err := agd.Read(buffer)
			if n > 0 {
				change(func() {
					c.Output += string(buffer[:n])
					c.Output = c.Output[max(0, len(c.Output)-mostCommandOutput):]
				})
			}
			if err != nil { // EIO when the last program has closed it
				return
			}
		}
	}()
	go func() {
		cmd.Wait()
		// Something that it left in the background can keep the terminal.
		select {
		case <-read:
		case <-time.After(200 * time.Millisecond):
		}
		change(func() { c.Running, c.Code = false, cmd.ProcessState.ExitCode() })
		agd.Close()
	}()
	return nil
}

func (d *debugger) runningCommand() (*command, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.client == nil || !d.client.Running {
		return nil, errors.New("no command is running")
	}
	return d.client, nil
}

// typeToCommand gives the command a line, or the end of the input.
func (d *debugger) typeToCommand(line string, end bool) error {
	c, err := d.runningCommand()
	if err != nil {
		return err
	}
	if len(line) > maxInputLine {
		return fmt.Errorf("the line is longer than %d bytes", maxInputLine)
	}
	text := line + "\n"
	if end {
		text = "\x04" // Ctrl+D
	}
	c.terminal.SetWriteDeadline(time.Now().Add(time.Second))
	_, err = c.terminal.WriteString(text)
	return err
}

// stopCommand ends the command like Ctrl+C, and kills it if that doesn't help.
func (d *debugger) stopCommand() error {
	c, err := d.runningCommand()
	if err != nil {
		return err
	}
	syscall.Kill(-c.pid, syscall.SIGINT)
	time.AfterFunc(time.Second, func() {
		// While it runs, its id can't belong to something else.
		d.mu.Lock()
		defer d.mu.Unlock()
		if c.Running {
			syscall.Kill(-c.pid, syscall.SIGKILL)
		}
	})
	return nil
}

// lastCommand returns a copy of the last command, or nil.
func (d *debugger) lastCommand() *command {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.client == nil {
		return nil
	}
	c := *d.client
	return &c
}

// fromOwnUser tells whether a request to agd comes from a program of the user
// who runs it. Other users of the computer can reach agd's port too, and must
// not run commands.
func fromOwnUser(r *http.Request) bool {
	end, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	_, user, ok := ownSocket(netip.AddrPortFrom(end.Addr().Unmap(), end.Port()))
	return ok && user == os.Getuid()
}
