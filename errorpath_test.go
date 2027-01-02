package main

import (
	"net"
	"strings"
	"testing"
	"time"
)

const failingServer = `use std::io::{self, Read};
use std::net::{TcpListener, TcpStream};

fn handled(stream: &mut TcpStream) -> io::Result<()> {
    let mut one = [0u8; 1];
    stream.read_exact(&mut one)?;
    std::fs::read("/nowhere")?;
    Ok(())
}

fn number(text: &str) -> Result<u32, std::num::ParseIntError> {
    let n: u32 = text.parse()?;
    Ok(n)
}

fn first(stream: &mut TcpStream) -> io::Result<u8> {
    let mut op = [0u8; 1];
    stream.read_exact(&mut op)?;
    Ok(op[0])
}

fn through(stream: &mut TcpStream) -> io::Result<u8> {
    first(stream).map_err(|e| e)
}

fn serve(listener: TcpListener) -> Result<(), Box<dyn std::error::Error>> {
    for stream in listener.incoming() {
        let mut stream = stream?;
        if let Err(e) = handled(&mut stream) {
            println!("handled {e}");
        }
        let _ = handled(&mut stream);
        number("x").ok();
        number("y").unwrap_or(1);
        match number("z") {
            Ok(_) => {}
            Err(_) => println!("matched"),
        }
        first(&mut stream)?;
        through(&mut stream)?;
    }
    Ok(())
}

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let listener = TcpListener::bind("127.0.0.1:0")?;
    serve(listener)
}
`

func lineWith(source, part string) int {
	return 1 + strings.Count(source[:strings.Index(source, part)], "\n")
}

// failing starts a server and returns what its clients need.
func failing(t *testing.T, source string) (*debugger, func(data string), func() debugState) {
	t.Helper()
	dbg := cargoProject(t, "Cargo.toml", manifest("failing", ""), "src/main.rs", source)
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	if err := dbg.buildAndStartIn(modeTCP, targets[0], nil); err != nil {
		t.Fatal(err)
	}
	wait := func(done func(debugState) bool) debugState {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(3 * time.Millisecond) {
			if st := dbg.snapshot(); done(st) {
				return st
			}
		}
		t.Fatalf("%+v", dbg.snapshot())
		return debugState{}
	}
	st := wait(func(st debugState) bool { return len(st.Listening) > 0 })
	client := func(data string) {
		t.Helper()
		c, err := net.Dial("tcp", st.Listening[0].Address)
		if err != nil {
			t.Fatal(err)
		}
		c.Write([]byte(data))
		c.Close()
		// The next one must not overtake it.
		wait(func(st debugState) bool {
			list := dbg.sentRequests()
			return st.Status != "running" || len(list) > 0 && len(list[0].Sent) == len(data) && list[0].State != "open"
		})
	}
	return dbg, client, func() debugState {
		t.Helper()
		return wait(func(st debugState) bool { return st.Status == "stopped" || st.Status == "idle" })
	}
}

func TestErrorPath(t *testing.T) {
	dbg, client, stops := failing(t, failingServer)
	client("123456") // all errors are handled
	client("12345")
	client("")
	st := stops()
	line, call := lineWith(failingServer, "stream.read_exact(&mut op)?"), lineWith(failingServer, "first(&mut stream)?")
	end := lineWith(failingServer, "    serve(listener)")
	if st.Status != "stopped" || st.Path != "src/main.rs" || st.Line != line || !strings.HasSuffix(st.Function, "first") {
		t.Fatalf("%s: %s at %s:%d in %s, output %s", st.Status, st.Message, st.Path, st.Line, st.Function, st.Output)
	}
	want := (&errorPath{"UnexpectedEof: failed to fill whole buffer", []errorPlace{{"src/main.rs", line}, {"src/main.rs", call}, {"src/main.rs", end}}}).String()
	if st.Failed == nil || st.Failed.String() != want || st.Message != "Stopped: this error ends the program" {
		t.Errorf("%s, %s, want %s", st.Message, st.Failed, want)
	}
	if n := strings.Count(st.Output, "matched"); n != 3 {
		t.Errorf("it stopped after %d clients: %s", n, st.Output)
	}
	if _, err := dbg.lookup("op"); err != nil {
		t.Error(err)
	}
	// The client that sent nothing is in the list, and is the one that did it.
	if r := dbg.sentRequests()[0]; len(r.Sent) != 0 || r.Broke == nil || r.Broke.Line != line || !r.Broke.Sure {
		t.Errorf("%+v %+v", r, r.Broke)
	}
	if err := dbg.resume("continue", "", 0); err != nil {
		t.Fatal(err)
	}
	if st := stops(); st.Status != "idle" || st.Message != "Program exited with code 1" || st.Failed == nil {
		t.Errorf("%+v", st)
	}

	// An error that main returns itself, and the text of one of the system.
	source := "use std::io;\nfn main() -> io::Result<()> {\n    let l = std::net::TcpListener::bind(\"127.0.0.1:0\")?;\n    l.accept()?;\n    std::fs::read(\"/nowhere\")?;\n    Ok(())\n}\n"
	dbg, client, stops = failing(t, source)
	client("x")
	if st := stops(); st.Line != 5 || st.Failed.String() != "No such file or directory: src/main.rs:5" {
		t.Errorf("%s, %s at line %d", st.Message, st.Failed, st.Line)
	}
	dbg.stop()
}

// The result of a future is not returned by the call, so agd only tells it
// after the program has ended.
func TestAsyncErrorPath(t *testing.T) {
	source := `use std::future::Future;
use std::io::{self, Read};

async fn first(stream: &mut std::net::TcpStream) -> io::Result<u8> {
    let mut op = [0u8; 1];
    stream.read_exact(&mut op)?;
    Ok(op[0])
}

async fn run(listener: std::net::TcpListener) -> io::Result<()> {
    loop {
        let (mut stream, _) = listener.accept()?;
        if first(&mut stream).await.is_err() {
            println!("handled");
        }
        first(&mut stream).await?;
    }
}

fn block_on<T>(future: impl Future<Output = T>) -> T {
    let mut future = Box::pin(future);
    match future.as_mut().poll(&mut std::task::Context::from_waker(std::task::Waker::noop())) {
        std::task::Poll::Ready(value) => value,
        std::task::Poll::Pending => panic!(),
    }
}

fn main() -> io::Result<()> {
    let listener = std::net::TcpListener::bind("127.0.0.1:0")?;
    block_on(async {
        run(listener).await?;
        Ok(())
    })
}
`
	_, client, stops := failing(t, source)
	client("1234")
	client("")
	st := stops()
	want := &errorPath{"UnexpectedEof: failed to fill whole buffer", []errorPlace{
		{"src/main.rs", lineWith(source, "stream.read_exact")}, {"src/main.rs", lineWith(source, "first(&mut stream).await?;")}, {"src/main.rs", lineWith(source, "run(listener)")},
	}}
	if st.Status != "idle" || st.Failed == nil || st.Failed.String() != want.String() {
		t.Errorf("%s %s, want %s", st.Status, st.Failed, want)
	}
}
