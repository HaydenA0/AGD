package main

import (
	"bufio"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// agd sits between a server in the TCP mode and its clients. It listens where
// the server wants to, and passes on what they send to each other.

//go:embed tracker/ports.c
var portsSource []byte

// door is an address where agd takes connections for the server.
type door struct {
	address  string
	beside   bool           // it is an additional address, as the server kept its own
	server   netip.AddrPort // where the server really listens
	listener net.Listener
}

// listeningAt is an address for the clients of the server.
type listeningAt struct {
	Address string `json:"address"`
	// The server's own address, if agd could not take that. Clients that use it
	// are not seen by agd.
	Beside string `json:"beside"`
}

// clientLink is a connection of a client to the server, in two halves. Its fields
// are guarded by debugger.mu.
type clientLink struct {
	client  *net.TCPConn // nil if agd itself is the client
	server  *net.TCPConn // nil until agd has connected
	session *session
	port    uint16 // of agd's end of the connection to the server
	from    string // the name of the client's program
	address string
	current *request
	held    []byte // came from the client, and waits for the user
	out     []byte // goes to the server next
	ended   bool   // the client sends nothing more
	over    bool
	changed *sync.Cond // for held, out, ended and over
}

// openDoors prepares taking the server's ports. It returns what to add to the
// server's environment.
func (d *debugger) openDoors(s *session) (map[string]string, error) {
	library, err := buildLibrary("ports", portsSource, "-ldl")
	if err != nil {
		return nil, err
	}
	folder, err := os.MkdirTemp("", "agd-")
	if err != nil {
		return nil, err
	}
	path := filepath.Join(folder, "ports")
	listener, err := net.Listen("unix", path)
	if err != nil {
		os.RemoveAll(folder)
		return nil, err
	}
	go func() {
		<-s.done
		listener.Close()
		os.RemoveAll(folder)
	}()
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go d.movePort(s, connection)
		}
	}()
	return map[string]string{"AGD_PORTS": path, "LD_PRELOAD": strings.TrimSuffix(library+":"+os.Getenv("LD_PRELOAD"), ":")}, nil
}

// movePort answers ports.c, when the server binds a socket.
func (d *debugger) movePort(s *session, connection net.Conn) {
	defer connection.Close()
	input := bufio.NewReader(connection)
	var ip string
	var port uint16
	var only6 int
	if _, err := fmt.Fscanf(input, "%s %d %d\n", &ip, &port, &only6); err != nil {
		return
	}
	address, err := netip.ParseAddr(ip)
	if err != nil {
		return
	}
	listener, err := d.listenFor(netip.AddrPortFrom(address, port), only6 != 0)
	if err != nil {
		number := syscall.EADDRINUSE
		errors.As(err, &number)
		fmt.Fprintf(connection, "%d 0\n", int(number))
		return
	}
	shown := listener.Addr().(*net.TCPAddr).AddrPort().Port()
	fmt.Fprintf(connection, "0 %d\n", shown)
	var real uint16
	if _, err := fmt.Fscanf(input, "%d\n", &real); err != nil {
		listener.Close()
		return
	}
	d.addDoor(s, &door{address: netip.AddrPortFrom(address, shown).String(), server: netip.AddrPortFrom(address, real), listener: listener})
	fmt.Fprintln(connection, "ok")
}

// listenFor listens where the server wants to. If it leaves the port to the
// system, it gets the one of the last time, so that the user can repeat a command.
func (d *debugger) listenFor(wanted netip.AddrPort, only6 bool) (net.Listener, error) {
	network := "tcp"
	if wanted.Addr().Is4() {
		network = "tcp4"
	} else if only6 {
		network = "tcp6"
	}
	if wanted.Port() != 0 {
		return net.Listen(network, wanted.String())
	}
	d.mu.Lock()
	last := d.ports[wanted.Addr()]
	d.mu.Unlock()
	listener, err := net.Listen(network, netip.AddrPortFrom(wanted.Addr(), last).String())
	if err != nil && last != 0 {
		listener, err = net.Listen(network, wanted.String())
	}
	if err == nil {
		d.mu.Lock()
		if d.ports == nil {
			d.ports = map[netip.Addr]uint16{}
		}
		d.ports[wanted.Addr()] = listener.Addr().(*net.TCPAddr).AddrPort().Port()
		d.mu.Unlock()
	}
	return listener, err
}

func (d *debugger) addDoor(s *session, o *door) {
	d.mu.Lock()
	s.doors = append(s.doors, o)
	d.mu.Unlock()
	go func() {
		<-s.done
		o.listener.Close()
	}()
	go func() {
		for {
			client, err := o.listener.Accept()
			if err != nil {
				return
			}
			go d.connect(s, o, client.(*net.TCPConn))
		}
	}()
}

// watchListening keeps state.Listening up to date until the session ends.
func (d *debugger) watchListening(s *session) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	failed := map[uint16]bool{}
	for {
		select {
		case <-s.done:
			return
		case <-ticker.C:
		}
		d.mu.Lock()
		pid := s.pid
		d.mu.Unlock()
		if pid == 0 {
			continue
		}
		real, _ := socketsOf(pid)
		d.mu.Lock()
		doors := append([]*door{}, s.doors...)
		known := fmt.Sprint(d.state.Listening)
		d.mu.Unlock()
		now := []listeningAt{}
		for _, address := range real {
			at := listeningAt{Address: address.String(), Beside: address.String()}
			for _, o := range doors {
				if o.server.Port() == address.Port() {
					at.Address = o.address
					if !o.beside {
						at.Beside = ""
					}
				}
			}
			// A statically linked server, for example, can't be moved.
			if at.Address == at.Beside && !failed[address.Port()] {
				listener, err := net.Listen("tcp4", "127.0.0.1:0")
				if err != nil {
					failed[address.Port()] = true
				} else {
					at.Address = listener.Addr().String()
					d.addDoor(s, &door{address: at.Address, beside: true, server: address, listener: listener})
				}
			}
			now = append(now, at)
		}
		if fmt.Sprint(now) != known {
			d.update(func(st *debugState) {
				if d.session == s {
					st.Listening = now
				}
			})
		}
	}
}

// dialServer connects to where the server really listens.
func dialServer(to netip.AddrPort, patience time.Duration) (*net.TCPConn, error) {
	if to.Addr().IsUnspecified() { // it listens on all addresses
		local := netip.AddrFrom4([4]byte{127, 0, 0, 1})
		if to.Addr().Is6() {
			local = netip.IPv6Loopback()
		}
		to = netip.AddrPortFrom(local, to.Port())
	}
	for began := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		connection, err := net.DialTimeout("tcp", to.String(), 2*time.Second)
		if err == nil {
			return connection.(*net.TCPConn), nil
		}
		if time.Since(began) > patience {
			return nil, err
		}
	}
}

func (d *debugger) newLink(s *session, o *door, client *net.TCPConn) *clientLink {
	return &clientLink{client: client, session: s, address: o.address, changed: sync.NewCond(&d.mu)}
}

// reach connects the link to the server. The caller holds debugger.mu.
func (l *clientLink) reach(server *net.TCPConn) {
	l.server = server
	l.port = server.LocalAddr().(*net.TCPAddr).AddrPort().Port()
}

// clientsFirst is how long a client has to send its request, before agd takes
// it that the server speaks first.
const clientsFirst = 300 * time.Millisecond

// connect carries a client's connection until it ends.
func (d *debugger) connect(s *session, o *door, client *net.TCPConn) {
	l := d.newLink(s, o, client)
	l.from = clientName(client.RemoteAddr().(*net.TCPAddr).AddrPort())
	go d.fromClient(l)

	// While its first request is held, the server must not see the client at all.
	waited := false
	timer := time.AfterFunc(clientsFirst, func() {
		d.mu.Lock()
		silent := l.current == nil && !l.over
		waited = true
		l.changed.Broadcast()
		d.mu.Unlock()
		if silent { // show that it is there
			d.changeRequests(func() {
				if l.current == nil && !l.over {
					d.turn(l)
				}
			})
		}
	})
	defer timer.Stop() // when the connection ends
	d.mu.Lock()
	for !l.over && len(l.out) == 0 && (len(l.held) > 0 || d.hold && !waited && !l.ended) {
		l.changed.Wait()
	}
	over := l.over
	d.mu.Unlock()
	if over {
		return
	}
	// The server binds a port before it listens.
	server, err := dialServer(o.server, time.Second)
	if err != nil {
		d.finish(l, "failed", err.Error())
		return
	}
	d.mu.Lock()
	over = l.over
	l.reach(server)
	d.mu.Unlock()
	if over {
		server.Close()
		return
	}
	d.fromServer(l)
}

// fromClient reads what the client sends.
func (d *debugger) fromClient(l *clientLink) {
	buffer := make([]byte, 32<<10)
	for {
		d.mu.Lock()
		for len(l.out)+len(l.held) >= mostRequest && !l.over {
			l.changed.Wait()
		}
		over := l.over
		d.mu.Unlock()
		if over {
			return
		}
		n, err := l.client.Read(buffer)
		if err != nil && !errors.Is(err, io.EOF) {
			d.finish(l, "gone", "")
			return
		}
		d.changeRequests(func() {
			if l.over {
				return
			}
			if n > 0 {
				d.turn(l)
				l.held = append(l.held, buffer[:n]...)
				if !d.hold {
					l.release(nil)
				}
			}
			if err != nil {
				if l.current == nil { // it connected and sent nothing
					d.turn(l)
				}
				l.ended, l.current.Ended = true, true
			}
			l.changed.Broadcast()
		})
		if err != nil {
			return
		}
	}
}

// turn makes sure that the current request of the link has no answer yet. What
// a client sends after an answer is its next request. The caller holds debugger.mu.
func (d *debugger) turn(l *clientLink) {
	if l.current != nil && len(l.current.Answer) == 0 {
		return
	}
	if l.current != nil {
		l.current.State = "answered"
	}
	d.lastRequest++
	l.current = &request{ID: d.lastRequest, Address: l.address, From: l.from, Began: time.Now(), State: "open", link: l}
	d.requests = append(d.requests, l.current)
	if len(d.requests) > mostRequests {
		d.requests = d.requests[1:]
	}
}

// release lets what was held go to the server, or data instead of it. The
// caller holds debugger.mu.
func (l *clientLink) release(data []byte) {
	if data == nil {
		data = l.held
	}
	r := l.current
	if len(r.Sent) == 0 {
		r.Began = time.Now()
	}
	r.Sent = append(r.Sent, data[:min(len(data), mostRequest-len(r.Sent))]...)
	l.out = append(l.out, data...)
	l.held = nil
	l.changed.Broadcast()
}

// toServer writes to the server what was released.
func (d *debugger) toServer(l *clientLink) {
	for {
		d.mu.Lock()
		for len(l.out) == 0 && !(l.ended && len(l.held) == 0) && !l.over {
			l.changed.Wait()
		}
		data, over := l.out, l.over
		l.out = nil
		l.changed.Broadcast()
		d.mu.Unlock()
		if over {
			return
		}
		if len(data) == 0 {
			l.server.CloseWrite()
			return
		}
		if _, err := l.server.Write(data); err != nil {
			return // fromServer finds out why
		}
	}
}

// fromServer reads the answers, and ends the link when the server does.
func (d *debugger) fromServer(l *clientLink) {
	go d.toServer(l)
	buffer := make([]byte, 32<<10)
	for {
		n, err := l.server.Read(buffer)
		if n > 0 {
			d.changeRequests(func() {
				if l.over {
					return
				}
				if l.current == nil { // the server begins
					d.turn(l)
				}
				r := l.current
				if len(r.Answer) == 0 {
					r.AnswerMs = time.Since(r.Began).Seconds() * 1000
				}
				keep := min(n, mostAnswer-len(r.Answer))
				r.Answer = append(r.Answer, buffer[:keep]...)
				r.CutOff = r.CutOff || keep < n
			})
			if l.client != nil {
				if _, err := l.client.Write(buffer[:n]); err != nil {
					d.finish(l, "gone", "")
					return
				}
			}
		}
		switch {
		case err == nil:
			continue
		case errors.Is(err, io.EOF):
			d.finish(l, "closed", "")
		case errors.Is(err, syscall.ECONNRESET):
			d.finish(l, "reset", "")
		default:
			d.finish(l, "failed", err.Error())
		}
		return
	}
}

// finish ends a link, if it didn't end already. state is for its last request.
func (d *debugger) finish(l *clientLink, state, message string) {
	first := false
	var server *net.TCPConn
	d.changeRequests(func() {
		if l.over {
			return
		}
		first, server = true, l.server
		if l.current == nil {
			d.turn(l)
		}
		if l.current != nil {
			if len(l.held) > 0 { // keep it, to send it again
				l.current.Sent = append(l.current.Sent, l.held...)
				l.current.Unsent = true
			}
			l.current.State, l.current.Error = state, message
		}
		l.over, l.held, l.out = true, nil, nil
		l.changed.Broadcast()
	})
	if !first {
		return
	}
	if server != nil {
		server.Close()
	}
	if l.client == nil {
		return
	}
	if state == "closed" {
		// Closing with unread input would take back the end of the answer.
		l.client.CloseWrite()
		l.client.SetReadDeadline(time.Now().Add(time.Second))
		io.Copy(io.Discard, l.client)
	} else {
		l.client.SetLinger(0) // the client sees that it was broken off
	}
	l.client.Close()
}

// clientName returns the name of the program with this end of a connection.
func clientName(end netip.AddrPort) string {
	end = netip.AddrPortFrom(end.Addr().Unmap(), end.Port())
	inode, _, ok := ownSocket(end)
	if !ok {
		return ""
	}
	wanted := "socket:[" + inode + "]"
	processes, _ := filepath.Glob("/proc/[0-9]*")
	// A client is usually a program that was started lately.
	for i := len(processes) - 1; i >= 0; i-- {
		links, _ := os.ReadDir(processes[i] + "/fd") // only of the same user
		for _, file := range links {
			if name, _ := os.Readlink(processes[i] + "/fd/" + file.Name()); name == wanted {
				name, _ := os.ReadFile(processes[i] + "/comm")
				return strings.TrimSpace(string(name))
			}
		}
	}
	return ""
}

// ownSocket finds the socket at one end of a connection on this computer.
func ownSocket(end netip.AddrPort) (inode string, user int, ok bool) {
	for _, name := range []string{"tcp", "tcp6"} {
		table, _ := os.ReadFile("/proc/net/" + name)
		for line := range strings.Lines(string(table)) {
			fields := strings.Fields(line)
			if len(fields) < 10 {
				continue
			}
			if local, ok := parseAddress(fields[1]); ok && local == end {
				user, err := strconv.Atoi(fields[7])
				return fields[9], user, err == nil
			}
		}
	}
	return "", 0, false
}
