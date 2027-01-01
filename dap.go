package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/textproto"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"syscall"
)

var errAdapterClosed = errors.New("the debug adapter exited")

// dapMessage holds the fields used from DAP responses and events.
type dapMessage struct {
	Type       string          `json:"type"`
	Event      string          `json:"event"`
	RequestSeq int             `json:"request_seq"`
	Success    bool            `json:"success"`
	Message    string          `json:"message"`
	Body       json.RawMessage `json:"body"`
}

// adapter is a running debug adapter that speaks DAP on stdin and stdout.
type adapter struct {
	cmd     *exec.Cmd
	log     *tail // what it printed on stderr
	stdin   io.WriteCloser
	onEvent func(dapMessage)
	closed  chan struct{} // closed once the adapter's stdout ends

	mu      sync.Mutex // guards seq, pending and writes to stdin
	seq     int
	pending map[int]chan dapMessage
}

// tail keeps the end of what is written to it. The adapter logs every failed
// variable lookup, so its log is only worth showing if it crashes.
type tail struct {
	mu   sync.Mutex
	data []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.data = append(t.data, p...)
	t.data = t.data[max(0, len(t.data)-4096):]
	return len(p), nil
}

func (t *tail) bytes() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.data)
}

// startAdapter runs the adapter. onEvent is called from the goroutine that
// reads the adapter's output, so it must not wait for a response.
func startAdapter(command string, onEvent func(dapMessage)) (*adapter, error) {
	cmd := exec.Command(command)
	log := &tail{}
	cmd.Stderr = log
	// A separate process group keeps Ctrl+C from reaching the adapter, so agd
	// can shut it down in order.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	a := &adapter{
		cmd:     cmd,
		log:     log,
		stdin:   stdin,
		onEvent: onEvent,
		closed:  make(chan struct{}),
		pending: map[int]chan dapMessage{},
	}
	go a.read(stdout)
	return a, nil
}

func (a *adapter) read(stdout io.Reader) {
	defer close(a.closed)
	reader := textproto.NewReader(bufio.NewReader(stdout))
	for {
		header, err := reader.ReadMIMEHeader()
		if err != nil {
			return
		}
		length, err := strconv.Atoi(header.Get("Content-Length"))
		if err != nil || length < 0 {
			return
		}
		data := make([]byte, length)
		if _, err := io.ReadFull(reader.R, data); err != nil {
			return
		}
		var msg dapMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			return
		}
		switch msg.Type {
		case "event":
			a.onEvent(msg)
		case "response":
			a.mu.Lock()
			reply := a.pending[msg.RequestSeq]
			delete(a.pending, msg.RequestSeq)
			a.mu.Unlock()
			if reply != nil {
				reply <- msg
			}
		}
	}
}

// send writes a request and returns the channel its response arrives on.
func (a *adapter) send(command string, args any) (<-chan dapMessage, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seq++
	data, err := json.Marshal(map[string]any{
		"seq": a.seq, "type": "request", "command": command, "arguments": args,
	})
	if err != nil {
		return nil, err
	}
	reply := make(chan dapMessage, 1)
	a.pending[a.seq] = reply
	if _, err := fmt.Fprintf(a.stdin, "Content-Length: %d\r\n\r\n%s", len(data), data); err != nil {
		delete(a.pending, a.seq)
		return nil, errAdapterClosed
	}
	return reply, nil
}

// wait waits for a response and decodes its body into result, if not nil.
func (a *adapter) wait(reply <-chan dapMessage, result any) error {
	select {
	case msg := <-reply:
		if !msg.Success {
			return errors.New(msg.Message)
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(msg.Body, result)
	case <-a.closed:
		return errAdapterClosed
	}
}

func (a *adapter) request(command string, args, result any) error {
	reply, err := a.send(command, args)
	if err != nil {
		return err
	}
	return a.wait(reply, result)
}

// kill ends the adapter's process group.
func (a *adapter) kill() {
	syscall.Kill(-a.cmd.Process.Pid, syscall.SIGKILL)
	a.cmd.Wait() // also closes stdout, which ends read
	<-a.closed
}
