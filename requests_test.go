package main

import (
	"strings"
	"testing"
	"time"
)

// A server like a beginner would write it, and one with a thread for each
// connection, which goes on after a panic.
const requestServer = `use std::io::{BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};

fn handle(mut stream: TcpStream) {
    let mut line = String::new();
    BufReader::new(stream.try_clone().unwrap()).read_line(&mut line).unwrap();
    let words: Vec<&str> = line.split_whitespace().collect();
    match words[0] {
        "hello" => write!(stream, "hi {}", words[1]).unwrap(),
        "all" => {
            let mut rest = String::new();
            stream.read_to_string(&mut rest).unwrap();
            write!(stream, "end").unwrap();
        }
        "crash" => unsafe { *(words.len() as *mut u8) = 1 },
        _ => {}
    }
}

fn main() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let threads = std::env::args().count() > 1;
    for stream in listener.incoming() {
        let stream = stream.unwrap();
        if threads {
            std::thread::spawn(move || handle(stream));
        } else {
            handle(stream);
        }
    }
}
`

func TestRequests(t *testing.T) {
	dbg := cargoProject(t, "Cargo.toml", manifest("serve", ""), "src/main.rs", requestServer)
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	until := func(what string, done func(debugState) bool) debugState {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if st := dbg.snapshot(); done(st) {
				return st
			}
		}
		t.Fatalf("waiting for %s: %+v, %+v", what, dbg.snapshot(), dbg.sentRequests())
		return debugState{}
	}
	serve := func(arguments ...string) string {
		t.Helper()
		if err := dbg.buildAndStartIn(modeTCP, targets[0], nil, arguments...); err != nil {
			t.Fatal(err)
		}
		st := until("the server", func(st debugState) bool { return len(st.Listening) == 1 })
		if st.Mode != modeTCP || !strings.HasPrefix(st.Listening[0].Address, "127.0.0.1:") || st.Listening[0].Beside != "" {
			t.Fatalf("%+v", st)
		}
		return st.Listening[0].Address
	}
	send := func(address, data string) {
		t.Helper()
		if err := dbg.send(address, []byte(data), false); err != nil {
			t.Fatal(err)
		}
	}
	last := func() request { return dbg.sentRequests()[0] }
	ends := func(state, answer string) {
		t.Helper()
		until(state+" "+answer, func(debugState) bool { return last().State != "open" })
		if r := last(); r.State != state || string(r.Answer) != answer {
			t.Errorf("%q ended %s with %q, %s", r.Sent, r.State, r.Answer, r.Error)
		}
	}

	address := serve("threads")
	if err := dbg.send("127.0.0.1:1", nil, false); err == nil {
		t.Error("it sent something to another program")
	}
	send(address, "hello you\n")
	ends("closed", "hi you")
	send(address, "nothing\n")
	ends("closed", "")
	// Without a newline the server waits. The next request isn't held up.
	send(address, "hello")
	time.Sleep(100 * time.Millisecond)
	if r := last(); r.State != "open" {
		t.Errorf("without a newline: %+v", r)
	}
	send(address, "all\n")
	// The server now panics, because the one before had only one word.
	until("the panic", func(st debugState) bool { return st.Status == "stopped" })
	if list := dbg.sentRequests(); list[1].State != "left" || list[1].Broke == nil || list[0].Broke != nil && list[0].Broke.Sure {
		t.Errorf("the request before is %+v with %+v, and the last one has %+v", list[1], list[1].Broke, list[0].Broke)
	}
	if err := dbg.resume("continue", "", 0); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if r := last(); r.State != "open" {
		t.Errorf("before the end of the input: %+v", r)
	}
	if err := dbg.endInput(last().ID); err != nil {
		t.Fatal(err)
	}
	ends("closed", "end")

	// A panic only ends the thread. Twice, as the second must not get the
	// message of the first.
	for _, c := range []struct{ request, message string }{
		{"hello\n", "Panicked: index out of bounds: the len is 1 but the index is 1"},
		{"\n", "Panicked: index out of bounds: the len is 0 but the index is 0"},
	} {
		send(address, c.request)
		st := until("the panic", func(st debugState) bool { return st.Status == "stopped" })
		line := 1 + strings.Count(requestServer[:strings.Index(requestServer, map[string]string{"hello\n": "words[1]", "\n": "words[0]"}[c.request])], "\n")
		if st.Message != c.message || st.Path != "src/main.rs" || st.Line != line || !strings.HasSuffix(st.Function, "handle") {
			t.Errorf("%q: %s at %s:%d in %s, want line %d", c.request, st.Message, st.Path, st.Line, st.Function, line)
		}
		if r := last(); r.State != "open" || r.Broke == nil || *r.Broke != (brokenPlace{c.message, "src/main.rs", line, true}) {
			t.Errorf("the request is %+v, %+v", r, r.Broke)
		}
		if v, err := dbg.lookup("line"); err != nil || !strings.Contains(v.Value, strings.TrimSpace(c.request)) {
			t.Errorf("line is %+v, %v", v, err)
		}
		if err := dbg.resume("continue", "", 0); err != nil {
			t.Fatal(err)
		}
		ends("closed", "")
	}
	send(address, "hello again\n")
	ends("closed", "hi again")
	send(address, "crash\n")
	until("the crash", func(st debugState) bool { return st.Status == "stopped" })
	if r := last(); r.Broke == nil || r.Broke.Path != "src/main.rs" || !strings.Contains(requestServer, "crash") {
		t.Errorf("the crash: %+v", r.Broke)
	}
	dbg.stop()
	if r, st := last(), dbg.snapshot(); r.State != "ended" || st.Status != "idle" || len(st.Listening) != 0 || st.Mode != modeTCP {
		t.Errorf("after stopping: %+v, %+v", r, st)
	}

	// Without threads, the panic ends the server.
	address = serve()
	send(address, "hello")
	time.Sleep(50 * time.Millisecond)
	send(address, "hello you\n")
	until("the panic", func(st debugState) bool { return st.Status == "stopped" })
	if err := dbg.resume("continue", "", 0); err != nil {
		t.Fatal(err)
	}
	if st := waitFor(t, dbg, "idle"); st.Message != "Program exited with code 101" {
		t.Error(st.Message)
	}
	if list := dbg.sentRequests(); list[0].State == "open" || list[0].Broke != nil || list[1].Broke == nil || !list[1].Broke.Sure {
		t.Errorf("after the end: %+v", list[:2])
	}
	if err := dbg.send(address, nil, false); err == nil {
		t.Error("it sent something without a server")
	}
}

func TestParseAddress(t *testing.T) {
	for text, want := range map[string]string{
		"0100007F:1F90":                         "127.0.0.1:8080",
		"00000000:0050":                         "0.0.0.0:80",
		"00000000000000000000000001000000:1F90": "[::1]:8080",
		"0000000000000000FFFF00000100007F:0001": "127.0.0.1:1",
	} {
		if got, ok := parseAddress(text); got.String() != want || !ok {
			t.Errorf("%s is %s, want %s", text, got, want)
		}
	}
	if now, _ := socketsOf(1 << 30); len(now) != 0 {
		t.Error("a process that doesn't exist listens")
	}
}
