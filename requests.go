package main

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// The TCP mode runs a server in the debugger, and sends it requests that the
// user writes. The server stops where one makes it panic or crash.

const (
	mostRequests = 20      // that are remembered
	mostAnswer   = 1 << 20 // bytes
	mostRequest  = 1 << 20
)

// panicFunction is called by every panic in Rust, after the message was
// printed. It exists so that debuggers can stop there.
const panicFunction = "rust_panic"

// request is one that agd sent to the server, with what came back.
type request struct {
	ID       int       `json:"id"`
	Address  string    `json:"address"`
	Sent     []byte    `json:"sent"`
	Answer   []byte    `json:"answer"`
	CutOff   bool      `json:"cutOff"` // there was more than Answer
	Began    time.Time `json:"began"`
	AnswerMs float64   `json:"answerMs"` // until the first byte of the answer
	// open; or how the connection ended: closed or reset by the server, left by
	// the user, ended with the program, or failed.
	State string       `json:"state"`
	Ended bool         `json:"ended"` // the server was told that no more input comes
	Error string       `json:"error"`
	Broke *brokenPlace `json:"broke"` // where the server stopped because of an error meanwhile

	connection *net.TCPConn
	port       uint16 // of agd's end
	session    *session
}

type brokenPlace struct {
	Message string `json:"message"`
	Path    string `json:"path"` // empty if it is outside the folder
	Line    int    `json:"line"`
	Sure    bool   `json:"sure"` // the server had no other request of agd's at that moment
}

// socketsOf returns the addresses that a process listens on, and the ports of the
// clients whose connections it has accepted and not closed.
func socketsOf(pid int) (listening []string, clients map[uint16]bool) {
	links, _ := filepath.Glob(fmt.Sprintf("/proc/%d/fd/*", pid))
	sockets := map[string]bool{}
	for _, link := range links {
		if name, err := os.Readlink(link); err == nil && strings.HasPrefix(name, "socket:[") {
			sockets[strings.Trim(name[len("socket:"):], "[]")] = true
		}
	}
	listening, clients = []string{}, map[uint16]bool{}
	if len(sockets) == 0 {
		return listening, clients
	}
	for _, name := range []string{"tcp", "tcp6"} {
		table, _ := os.ReadFile(fmt.Sprintf("/proc/%d/net/%s", pid, name))
		for line := range strings.Lines(string(table)) {
			// number: local remote state queues timer retransmits uid timeout inode
			fields := strings.Fields(line)
			if len(fields) < 10 || !sockets[fields[9]] {
				continue
			}
			local, ok := parseAddress(fields[1])
			remote, ok2 := parseAddress(fields[2])
			if !ok || !ok2 {
				continue
			}
			if fields[3] == "0A" {
				listening = append(listening, local.String())
			} else {
				clients[remote.Port()] = true
			}
		}
	}
	slices.SortFunc(listening, strings.Compare)
	return listening, clients
}

// parseAddress reads an address of /proc/net/tcp, such as 0100007F:1F90. The
// kernel prints each group of four bytes as a number.
func parseAddress(text string) (netip.AddrPort, bool) {
	address, port, _ := strings.Cut(text, ":")
	a, err := hex.DecodeString(address)
	p, err2 := hex.DecodeString(port)
	if err != nil || err2 != nil || len(a)%4 != 0 || len(p) != 2 {
		return netip.AddrPort{}, false
	}
	for i := 0; i < len(a); i += 4 {
		slices.Reverse(a[i : i+4])
	}
	ip, ok := netip.AddrFromSlice(a)
	return netip.AddrPortFrom(ip.Unmap(), binary.BigEndian.Uint16(p)), ok
}

// watchListening keeps state.Listening up to date until the session ends.
func (d *debugger) watchListening(s *session) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
		}
		d.mu.Lock()
		pid, known := s.pid, d.state.Listening
		d.mu.Unlock()
		if pid == 0 {
			continue
		}
		if now, _ := socketsOf(pid); !slices.Equal(now, known) {
			d.update(func(st *debugState) {
				if d.session == s {
					st.Listening = now
				}
			})
		}
	}
}

// sentRequests returns the requests so far, the latest first.
func (d *debugger) sentRequests() []request {
	d.mu.Lock()
	defer d.mu.Unlock()
	list := []request{}
	for _, r := range slices.Backward(d.requests) {
		one := *r
		one.Answer = slices.Clone(r.Answer)
		list = append(list, one)
	}
	return list
}

// changeRequest changes r, and tells the page about it.
func (d *debugger) changeRequest(r *request, change func()) {
	d.update(func(*debugState) {
		change()
		d.requested++
	})
}

// send opens a connection to the server that is being debugged, and sends data
// to it. The answer arrives in sentRequests. The connection stays open until
// the server closes it or the next request is sent: a simple server serves one
// after the other, so an old one would block the new one.
func (d *debugger) send(address string, data []byte) error {
	if len(data) > mostRequest {
		return fmt.Errorf("the request is longer than %d bytes", mostRequest)
	}
	d.mu.Lock()
	session := d.session
	allowed := session != nil && slices.Contains(d.state.Listening, address)
	d.mu.Unlock()
	if !allowed { // agd only talks to the user's own server
		return errors.New("the server is not listening there")
	}
	d.leaveRequests("left")

	to, err := netip.ParseAddrPort(address)
	if err != nil {
		return err
	}
	if to.Addr().IsUnspecified() { // it listens on all addresses
		local := netip.AddrFrom4([4]byte{127, 0, 0, 1})
		if to.Addr().Is6() {
			local = netip.IPv6Loopback()
		}
		to = netip.AddrPortFrom(local, to.Port())
	}
	r := &request{Address: address, Sent: data, Answer: []byte{}, Began: time.Now(), State: "open", session: session}
	connection, err := net.DialTimeout("tcp", to.String(), 2*time.Second)
	if err != nil {
		r.State, r.Error = "failed", err.Error()
	} else {
		r.connection = connection.(*net.TCPConn)
		r.port = r.connection.LocalAddr().(*net.TCPAddr).AddrPort().Port()
	}
	d.changeRequest(r, func() {
		d.lastRequest++
		r.ID = d.lastRequest
		d.requests = append(d.requests, r)
		if len(d.requests) > mostRequests {
			d.requests = slices.Delete(d.requests, 0, 1)
		}
	})
	if err != nil {
		return nil
	}
	go r.connection.Write(data) // a server that is stopped doesn't read
	go d.receive(r)
	return nil
}

// receive reads the answer until the connection ends.
func (d *debugger) receive(r *request) {
	defer r.connection.Close()
	buffer := make([]byte, 32<<10)
	for {
		n, err := r.connection.Read(buffer)
		took := time.Since(r.Began).Seconds() * 1000
		d.changeRequest(r, func() {
			if n > 0 && len(r.Answer) == 0 {
				r.AnswerMs = took
			}
			keep := min(n, mostAnswer-len(r.Answer))
			r.Answer = append(r.Answer, buffer[:keep]...)
			r.CutOff = r.CutOff || keep < n
			if err == nil || r.State != "open" {
				return
			}
			switch {
			case errors.Is(err, io.EOF):
				r.State = "closed"
			case errors.Is(err, syscall.ECONNRESET):
				r.State = "reset"
			default:
				r.State, r.Error = "failed", err.Error()
			}
		})
		if err != nil {
			return
		}
	}
}

// leaveRequests closes the connections that are still open.
func (d *debugger) leaveRequests(state string) {
	d.mu.Lock()
	var open []*request
	for _, r := range d.requests {
		if r.State == "open" {
			open = append(open, r)
		}
	}
	d.mu.Unlock()
	for _, r := range open {
		d.changeRequest(r, func() {
			if r.State == "open" {
				r.State = state
			}
		})
		r.connection.Close()
	}
}

// endInput tells the server that the request has no more input. A server that
// reads until the end waits for that.
func (d *debugger) endInput() error {
	d.mu.Lock()
	var last *request
	if len(d.requests) > 0 {
		last = d.requests[len(d.requests)-1]
	}
	if last == nil || last.State != "open" || last.Ended {
		d.mu.Unlock()
		return errors.New("there is no open connection")
	}
	d.mu.Unlock()
	if err := last.connection.CloseWrite(); err != nil {
		return err
	}
	d.changeRequest(last, func() { last.Ended = true })
	return nil
}

// broke remembers where the server stopped because of an error, for the requests
// whose connections it still has. Those can be older ones: a server can work on
// a request after agd has closed the connection. clients is from socketsOf. The
// caller holds debugger.mu.
func (d *debugger) broke(message string, at call, clients map[uint16]bool) {
	var during []*request
	for _, r := range d.requests {
		if r.connection != nil && r.session == d.session && clients[r.port] {
			during = append(during, r)
		}
	}
	for _, r := range during {
		if r.Broke == nil {
			r.Broke = &brokenPlace{message, at.Path, at.Line, len(during) == 1}
			d.requested++
		}
	}
}

var panicMessage = regexp.MustCompile(`(?s)panicked at [^\n]*:\n(.*?)(\nstack backtrace:|\nnote: |\n$)`)

// takePanic returns what the panic printed, and forgets it. The output can
// arrive a little later than the stop.
func (d *debugger) takePanic(s *session) string {
	for deadline := time.Now().Add(300 * time.Millisecond); ; time.Sleep(5 * time.Millisecond) {
		d.mu.Lock()
		match := panicMessage.FindStringSubmatch(s.printed)
		if match != nil || time.Now().After(deadline) {
			s.printed = ""
			d.mu.Unlock()
			if match == nil {
				return "Panicked"
			}
			text, _, _ := strings.Cut(strings.TrimSpace(match[1]), "\n")
			return "Panicked: " + text
		}
		d.mu.Unlock()
	}
}
