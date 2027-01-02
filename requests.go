package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The TCP mode runs a server in the debugger, and shows what its clients send
// to it. The server stops where one makes it panic or crash.

const (
	mostRequests = 50        // that are remembered
	mostAnswer   = 256 << 10 // bytes
	mostRequest  = 1 << 20
)

// panicFunction is called by every panic in Rust, after the message was
// printed. It exists so that debuggers can stop there.
const panicFunction = "rust_panic"

// request is what a client sent to the server, with what came back.
type request struct {
	ID       int       `json:"id"`
	Address  string    `json:"address"`
	From     string    `json:"from"` // the client's program, or empty
	Sent     []byte    `json:"sent"`
	Held     []byte    `json:"held"`    // waits for the user, and comes after Sent
	Partial  bool      `json:"partial"` // the end of Held has not arrived yet
	Unsent   bool      `json:"unsent"`  // the end of Sent never went to the server
	Answer   []byte    `json:"answer"`
	CutOff   bool      `json:"cutOff"` // there was more than Answer
	Began    time.Time `json:"began"`
	AnswerMs float64   `json:"answerMs"` // until the first byte of the answer
	// open; answered, if the client sent another one after it; or how the
	// connection ended: closed or reset by the server, gone with the client, left
	// or dropped by the user, ended with the program, or failed.
	State string       `json:"state"`
	Ended bool         `json:"ended"` // the server was told that no more input comes
	Error string       `json:"error"`
	Broke *brokenPlace `json:"broke"` // where the server stopped because of an error meanwhile

	link *clientLink
}

type brokenPlace struct {
	Message string `json:"message"`
	Path    string `json:"path"` // empty if it is outside the folder
	Line    int    `json:"line"`
	Sure    bool   `json:"sure"` // the server had no other request of agd's at that moment
}

// socketsOf returns the addresses that a process listens on, and the ports of the
// clients whose connections it has accepted and not closed.
func socketsOf(pid int) (listening []netip.AddrPort, clients map[uint16]bool) {
	links, _ := filepath.Glob(fmt.Sprintf("/proc/%d/fd/*", pid))
	sockets := map[string]bool{}
	for _, link := range links {
		if name, err := os.Readlink(link); err == nil && strings.HasPrefix(name, "socket:[") {
			sockets[strings.Trim(name[len("socket:"):], "[]")] = true
		}
	}
	listening, clients = nil, map[uint16]bool{}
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
				listening = append(listening, local)
			} else {
				clients[remote.Port()] = true
			}
		}
	}
	slices.SortFunc(listening, netip.AddrPort.Compare)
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

// sentRequests returns the requests so far, the latest first.
func (d *debugger) sentRequests() []request {
	d.mu.Lock()
	defer d.mu.Unlock()
	list := []request{}
	for _, r := range slices.Backward(d.requests) {
		one := *r
		one.Sent, one.Answer = slices.Clone(r.Sent), slices.Clone(r.Answer)
		if r.link.current == r && len(r.link.held) > 0 {
			one.Held = slices.Clone(r.link.held)
			one.Partial = !isWhole(one.Held)
		}
		list = append(list, one)
	}
	return list
}

// isWhole tells whether data has the end of its last HTTP request. For other
// protocols nobody knows, so it is true.
func isWhole(data []byte) bool {
	first, _, _ := bytes.Cut(data, []byte("\n"))
	if !httpRequest.Match(first) {
		return true
	}
	r, err := http.ReadRequest(bufio.NewReader(bytes.NewReader(data)))
	if err != nil {
		return !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF)
	}
	_, err = io.Copy(io.Discard, r.Body)
	return err == nil
}

var httpRequest = regexp.MustCompile(`^[A-Z]+ \S+ HTTP/1\.[01]\r?$`)

// requestSummary is a request in the list, without all of its bytes.
type requestSummary struct {
	request
	Sent   []byte `json:"sent"` // the beginning
	Answer []byte `json:"answer"`
	Held   bool   `json:"held"`
}

func (d *debugger) listRequests() []requestSummary {
	list := []requestSummary{}
	for _, r := range d.sentRequests() {
		first := slices.Concat(r.Sent, r.Held)
		list = append(list, requestSummary{r, first[:min(len(first), 200)], nil, len(r.Held) > 0})
	}
	return list
}

// changeRequests changes the requests, and tells the page about it.
func (d *debugger) changeRequests(change func()) {
	d.update(func(*debugState) {
		change()
		d.requested++
	})
}

// send opens a connection to the server that is being debugged, and sends data
// to it, to repeat a request. end tells the server that nothing more comes. The
// connection stays open until the server closes it or agd sends the next one:
// a simple server serves one after the other, so an old one would block the new one.
func (d *debugger) send(address string, data []byte, end bool) error {
	if len(data) > mostRequest {
		return fmt.Errorf("the request is longer than %d bytes", mostRequest)
	}
	d.mu.Lock()
	s := d.session
	var to *door
	if s != nil && slices.ContainsFunc(d.state.Listening, func(at listeningAt) bool { return at.Address == address }) {
		for _, o := range s.doors {
			if o.address == address {
				to = o
			}
		}
	}
	d.mu.Unlock()
	if to == nil { // agd only talks to the user's own server
		return errors.New("the server is not listening there")
	}
	for _, l := range d.openLinks(func(l *clientLink) bool { return l.client == nil }) {
		d.finish(l, "left", "")
	}
	server, err := dialServer(to.server, 0)
	if err != nil {
		return err
	}
	l := d.newLink(s, to, nil)
	l.from = "agd"
	l.reach(server)
	d.changeRequests(func() {
		d.turn(l)
		l.release(data)
		l.ended, l.current.Ended = end, end
	})
	go d.fromServer(l)
	return nil
}

func (d *debugger) openLinks(which func(l *clientLink) bool) []*clientLink {
	d.mu.Lock()
	defer d.mu.Unlock()
	var open []*clientLink
	for _, r := range d.requests {
		if l := r.link; l.current == r && !l.over && which(l) {
			open = append(open, l)
		}
	}
	return open
}

// leaveRequests closes the connections that are still open.
func (d *debugger) leaveRequests(state string) {
	for _, l := range d.openLinks(func(*clientLink) bool { return true }) {
		d.finish(l, state, "")
	}
}

// openRequest returns the link of a request whose connection is still open.
func (d *debugger) openRequest(id int) (*clientLink, error) {
	for _, l := range d.openLinks(func(l *clientLink) bool { return l.current.ID == id }) {
		return l, nil
	}
	return nil, errors.New("the connection of this request has ended")
}

// closeRequest drops a request that is held, or closes its connection.
func (d *debugger) closeRequest(id int) error {
	l, err := d.openRequest(id)
	if err != nil {
		return err
	}
	d.mu.Lock()
	state := "left"
	if len(l.held) > 0 {
		state = "dropped"
	}
	d.mu.Unlock()
	d.finish(l, state, "")
	return nil
}

// releaseRequest lets a request go that is held. data takes its place, unless
// it is nil. had is how much of it the user saw; what came since then stays.
func (d *debugger) releaseRequest(id, had int, data []byte) error {
	if len(data) > mostRequest {
		return fmt.Errorf("the request is longer than %d bytes", mostRequest)
	}
	l, err := d.openRequest(id)
	if err != nil {
		return err
	}
	err = errors.New("the request is not held")
	d.changeRequests(func() {
		if l.over || len(l.held) == 0 || had > len(l.held) {
			return
		}
		err = nil
		if data == nil {
			l.release(nil)
			return
		}
		rest := slices.Clone(l.held[had:])
		l.release(data)
		l.held = rest
	})
	return err
}

// setHold turns holding requests on or off. Turning it off lets all of them go.
func (d *debugger) setHold(on bool) {
	links := d.openLinks(func(l *clientLink) bool { return !on && len(l.held) > 0 })
	d.changeRequests(func() {
		d.hold = on
		for _, l := range links {
			if len(l.held) > 0 && !l.over {
				l.release(nil)
			}
		}
	})
}

// endInput tells the server that a request of agd has no more input. A server
// that reads until the end waits for that.
func (d *debugger) endInput(id int) error {
	l, err := d.openRequest(id)
	if err != nil {
		return err
	}
	if l.client != nil {
		return errors.New("only the client can end its input")
	}
	d.changeRequests(func() {
		l.ended, l.current.Ended = true, true
		l.changed.Broadcast()
	})
	return nil
}

// broke remembers where the server stopped because of an error, for the requests
// whose connections it still has. Those can be older ones: a server can work on
// a request after agd has closed the connection. clients is from socketsOf. The
// caller holds debugger.mu.
func (d *debugger) broke(message string, at call, clients map[uint16]bool) {
	var during []*request
	for _, r := range d.requests {
		if l := r.link; l.current == r && l.session == d.session && clients[l.port] {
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
