package main

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// An echo server for lines, which can also answer like a web server.
const echoServer = `use std::io::{BufRead, BufReader, Write};
use std::net::TcpListener;

fn main() {
    let wanted = std::env::args().nth(1).unwrap();
    let listener = match TcpListener::bind(&wanted) {
        Ok(listener) => listener,
        Err(err) => {
            println!("error {}", err.raw_os_error().unwrap());
            return;
        }
    };
    println!("I am at {}", listener.local_addr().unwrap());
    for stream in listener.incoming() {
        std::thread::spawn(move || {
            let mut stream = stream.unwrap();
            let same = stream.local_addr().unwrap();
            for line in BufReader::new(stream.try_clone().unwrap()).lines() {
                let Ok(line) = line else { return };
                if line == "where" {
                    writeln!(stream, "{same}").unwrap();
                } else if line == "" {
                    write!(stream, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok").unwrap();
                } else if !line.contains(": ") && !line.contains("HTTP") {
                    writeln!(stream, "echo {line}").unwrap();
                }
            }
        });
    }
}
`

func echoProject(t *testing.T) (*debugger, func(wanted string) debugState, func(what string, done func() bool)) {
	t.Helper()
	dbg := cargoProject(t, "Cargo.toml", manifest("echo", ""), "src/main.rs", echoServer)
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	until := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(3 * time.Millisecond) {
			if done() {
				return
			}
		}
		t.Fatalf("waiting for %s: %+v, %+v, %+v", what, dbg.snapshot(), dbg.sentRequests(), dbg.lastCommand())
	}
	serve := func(wanted string) debugState {
		t.Helper()
		if err := dbg.buildAndStartIn(modeTCP, targets[0], nil, wanted); err != nil {
			t.Fatal(err)
		}
		until("the server", func() bool { st := dbg.snapshot(); return len(st.Listening) == 1 || st.Status == "idle" })
		return dbg.snapshot()
	}
	return dbg, serve, until
}

func TestClients(t *testing.T) {
	dbg, serve, until := echoProject(t)
	// A free port, which the server then wants.
	free, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := free.Addr().String()

	if st := serve(address); st.Status != "idle" || !strings.Contains(st.Output, "error 98") {
		t.Errorf("with a port that is in use: %+v", st)
	}
	free.Close()
	st := serve(address)
	if st.Listening[0] != (listeningAt{Address: address}) {
		t.Fatalf("it listens on %+v, want %s", st.Listening, address)
	}
	until("the output", func() bool { return strings.Contains(dbg.snapshot().Output, "I am at "+address) })

	dial := func() (net.Conn, func(want string)) {
		t.Helper()
		client, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		return client, func(want string) {
			t.Helper()
			client.SetReadDeadline(time.Now().Add(5 * time.Second))
			got := make([]byte, len(want))
			if _, err := io.ReadFull(client, got); err != nil || string(got) != want {
				t.Errorf("the client got %q, %v, want %q", got, err, want)
			}
		}
	}
	silent := func(client net.Conn) {
		t.Helper()
		client.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
		if n, err := client.Read(make([]byte, 10)); err == nil {
			t.Errorf("the client got %d bytes", n)
		}
	}
	last := func() request { return dbg.sentRequests()[0] }
	describe := func(r request) string {
		return fmt.Sprintf("%s %q %q %q %v", r.State, r.Sent, r.Held, r.Answer, r.Partial)
	}
	is := func(want string) {
		t.Helper()
		until(want, func() bool { return len(dbg.sentRequests()) > 0 && describe(last()) == want })
	}

	// Two requests on one connection.
	client, gets := dial()
	io.WriteString(client, "one\n")
	gets("echo one\n")
	io.WriteString(client, "where\n")
	gets(address + "\n")
	is(fmt.Sprintf(`open "where\n" "" %q false`, address+"\n"))
	if list := dbg.sentRequests(); len(list) != 2 || describe(list[1]) != `answered "one\n" "" "echo one\n" false` || list[1].From != filepath.Base(os.Args[0]) {
		t.Errorf("%+v", list)
	}

	// Held, changed, and let go.
	dbg.setHold(true)
	io.WriteString(client, "two\n")
	is(`open "" "two\n" "" false`)
	silent(client)
	if err := dbg.releaseRequest(last().ID, 4, []byte("changed\n")); err != nil {
		t.Fatal(err)
	}
	gets("echo changed\n")
	is(`open "changed\n" "" "echo changed\n" false`)
	if err := dbg.releaseRequest(last().ID, 0, nil); err == nil {
		t.Error("it let something go that isn't held")
	}
	// What comes after the user looked isn't lost.
	io.WriteString(client, "a")
	is(`open "" "a" "" false`)
	io.WriteString(client, "b\n")
	is(`open "" "ab\n" "" false`)
	dbg.releaseRequest(last().ID, 1, []byte("X"))
	is(`open "X" "b\n" "" false`)
	dbg.setHold(false)
	gets("echo Xb\n")
	// Dropped.
	dbg.setHold(true)
	io.WriteString(client, "three\n")
	is(`open "" "three\n" "" false`)
	dbg.closeRequest(last().ID)
	is(`dropped "three\n" "" "" false`)
	if r := last(); !r.Unsent {
		t.Error("a dropped request looks like it was sent")
	}
	client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err == nil {
		t.Error("a dropped client is still connected")
	}
	// The server doesn't see a client whose first request is held.
	client, _ = dial()
	io.WriteString(client, "first\n")
	is(`open "" "first\n" "" false`)
	dbg.mu.Lock()
	pid := dbg.session.pid
	dbg.mu.Unlock()
	time.Sleep(clientsFirst + 50*time.Millisecond)
	if _, clients := socketsOf(pid); len(clients) != 0 {
		t.Errorf("the server has the connections %v", clients)
	}
	dbg.closeRequest(last().ID)
	// A client that says nothing is there too.
	dbg.setHold(false)
	client, gets = dial()
	is(`open "" "" "" false`)
	io.WriteString(client, "late\n")
	gets("echo late\n")
	is(`open "late\n" "" "echo late\n" false`)
	client.Close()
	dbg.setHold(true)
	// HTTP that arrives in parts.
	client, gets = dial()
	io.WriteString(client, "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 4\r\n\r\nx: ")
	is(`open "" "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 4\r\n\r\nx: " "" true`)
	io.WriteString(client, "y")
	is(`open "" "POST / HTTP/1.1\r\nHost: a\r\nContent-Length: 4\r\n\r\nx: y" "" false`)
	client.Close()
	until("the end of the client", func() bool { return last().Ended })
	dbg.setHold(false)
	until("the end of the connection", func() bool { return last().State != "open" })

	// Many at once, with more than fits into the buffers.
	big := strings.Repeat("z", 3<<20)
	failed := make(chan error, 8)
	for i := range 8 {
		go func() {
			connection, err := net.Dial("tcp", address)
			if err != nil {
				failed <- err
				return
			}
			line := fmt.Sprintf("%d%s\n", i, big)
			go func() { io.WriteString(connection, line); connection.(*net.TCPConn).CloseWrite() }()
			got, err := io.ReadAll(connection)
			if err == nil && string(got) != "echo "+line {
				err = fmt.Errorf("client %d got %d bytes", i, len(got))
			}
			failed <- err
		}()
	}
	for range 8 {
		if err := <-failed; err != nil {
			t.Error(err)
		}
	}

	dbg.stop()
	if client, err := net.Dial("tcp", address); err == nil {
		client.Close()
		t.Error("the port is still taken after the server was stopped")
	}
	// The port can be used again at once, and one that the system picks stays.
	if st := serve(address); len(st.Listening) != 1 || st.Listening[0].Address != address {
		t.Errorf("the second time: %+v", st)
	}
	dbg.stop()
	first := serve("127.0.0.1:0").Listening
	dbg.stop()
	if second := serve("127.0.0.1:0").Listening; first[0] != second[0] {
		t.Errorf("the port changed from %v to %v", first, second)
	}
	dbg.stop()
	// All addresses, in both families.
	st = serve("[::]:0")
	for _, host := range []string{"127.0.0.1", "[::1]"} {
		_, port, _ := net.SplitHostPort(st.Listening[0].Address)
		client, err := net.Dial("tcp", host+":"+port)
		if err != nil {
			t.Error(host, err)
			continue
		}
		io.WriteString(client, host+"\n")
		got := make([]byte, 5)
		if io.ReadFull(client, got); string(got) != "echo " {
			t.Errorf("from %s: %q", host, got)
		}
		client.Close()
	}
	dbg.stop()
}

// A statically linked server keeps its port, so agd offers another one.
func TestStaticServer(t *testing.T) {
	dbg, _, until := echoProject(t)
	folder := dbg.folder
	out, err := exec.Command("rustc", "-g", "-C", "target-feature=+crt-static", "-o", filepath.Join(folder, "static"), filepath.Join(folder, "src/main.rs")).CombinedOutput()
	if err != nil {
		t.Skipf("no static build: %s", out)
	}
	if err := dbg.startProgram(filepath.Join(folder, "static"), nil, false, launchOptions{arguments: []string{"127.0.0.1:0"}, folder: folder, mode: modeTCP, language: languageRust}); err != nil {
		t.Fatal(err)
	}
	until("the server", func() bool { return len(dbg.snapshot().Listening) == 1 })
	at := dbg.snapshot().Listening[0]
	if at.Beside == "" || at.Beside == at.Address {
		t.Fatalf("%+v", at)
	}
	if err := dbg.runCommand("echo hi | nc " + strings.ReplaceAll(at.Address, ":", " ") + " & sleep 0.3"); err != nil {
		t.Fatal(err)
	}
	until("the request", func() bool {
		list := dbg.sentRequests()
		return len(list) == 1 && string(list[0].Answer) == "echo hi\n"
	})
	dbg.stop()
}

func TestCommand(t *testing.T) {
	dbg, serve, until := echoProject(t)
	address := serve("127.0.0.1:0").Listening[0].Address
	done := func() bool { return !dbg.lastCommand().Running }
	if _, err := exec.LookPath("curl"); err == nil {
		if err := dbg.runCommand("curl -i " + address + "/page"); err != nil {
			t.Fatal(err)
		}
		until("curl", done)
		if c := dbg.lastCommand(); c.Code != 0 || !strings.Contains(c.Output, "200 OK") || !strings.HasSuffix(c.Output, "ok") || strings.Contains(c.Output, "% Total") {
			t.Errorf("curl: %+v", c)
		}
		if r := dbg.sentRequests()[0]; r.From != "curl" || !bytes.HasPrefix(r.Sent, []byte("GET /page HTTP/1.1\r\n")) {
			t.Errorf("from %s: %q", r.From, r.Sent)
		}
	}
	// One that reads what the user types.
	if err := dbg.runCommand("pwd; read a; echo got $a; cat; exit 3"); err != nil {
		t.Fatal(err)
	}
	if err := dbg.runCommand("true"); err == nil {
		t.Error("two commands at once")
	}
	dbg.typeToCommand("hello", false)
	until("the line", func() bool { return strings.Contains(dbg.lastCommand().Output, "got hello") })
	dbg.typeToCommand("", true)
	until("the end", done)
	if c := dbg.lastCommand(); c.Code != 3 || !strings.Contains(c.Output, dbg.folder) {
		t.Errorf("%+v", c)
	}
	// One that ignores Ctrl+C, and its children.
	dbg.runCommand("trap '' INT; sleep 60 | sleep 61")
	time.Sleep(50 * time.Millisecond)
	dbg.stopCommand()
	until("the end", done)
	dbg.stop()
}

func TestFromOwnUser(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	own := make(chan bool, 1)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { own <- fromOwnUser(r) })}
	go server.Serve(listener)
	defer server.Close()
	if _, err := http.Get("http://" + listener.Addr().String()); err != nil || !<-own {
		t.Error("the own user is not recognized", err)
	}
	if fromOwnUser(&http.Request{RemoteAddr: "127.0.0.1:1"}) {
		t.Error("a socket that doesn't exist is the own user's")
	}
}
