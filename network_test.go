package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestNetwork(t *testing.T) {
	dbg := cargoProject(t,
		"Cargo.toml", manifest("net-app", ""),
		"src/lib.rs", "pub mod listen;\n",
		"src/listen.rs", "// TcpListener::bind in a comment\npub fn open() -> u16 {\n    let l = std::net::TcpListener::bind(\"127.0.0.1:0\").unwrap();\n    l.local_addr().unwrap().port()\n}\n",
		"src/bin/server.rs", "fn main() { println!(\"{}\", net_app::listen::open() > 0); }\n",
		"src/bin/client.rs", "use std::net::TcpStream;\nfn main() { println!(\"{}\", TcpStream::connect(\"127.0.0.1:1\").is_ok()); }\n",
		"src/bin/plain.rs", "fn main() { println!(\"TcpListener::bind\"); }\n#[cfg(test)]\nmod tests {\n    #[test]\n    fn listens() { std::net::TcpListener::bind(\"127.0.0.1:0\").unwrap(); }\n}\n",
		"src/bin/unix.rs", "use std::os::unix::net::UnixListener;\nfn main() { println!(\"{}\", UnixListener::bind(\"/no/such\").is_ok()); }\n",
		"src/bin/hidden.rs", "use std::net::TcpListener as L;\nfn main() { println!(\"{}\", L::bind(\"127.0.0.1:0\").is_ok()); }\n")
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	type want struct{ listens, connects, sure bool }
	check := func(when, name string, want want, places ...string) {
		t.Helper()
		i := slices.IndexFunc(targets, func(t target) bool { return t.Label == name })
		n, err := dbg.network(t.Context(), targets[i])
		if err != nil {
			t.Fatal(err)
		}
		if n.Listens != want.listens || n.Connects != want.connects || n.Sure != want.sure {
			t.Errorf("%s, %s: %+v", when, name, n)
		}
		var got []string
		for _, p := range n.Places {
			got = append(got, p.Path+":"+p.Text)
		}
		if !slices.Equal(got, places) {
			t.Errorf("%s, %s: the places are %q", when, name, got)
		}
	}
	bind := `src/listen.rs:let l = std::net::TcpListener::bind("127.0.0.1:0").unwrap();`
	connect := `src/bin/client.rs:fn main() { println!("{}", TcpStream::connect("127.0.0.1:1").is_ok()); }`
	test := `src/bin/plain.rs:fn listens() { std::net::TcpListener::bind("127.0.0.1:0").unwrap(); }`
	check("source", "server", want{true, false, false}, bind)
	check("source", "client", want{false, true, false}, connect)
	check("source", "plain", want{})
	check("source", "unix", want{})
	check("source", "hidden", want{}) // it has another name there
	check("source", "tests::listens", want{true, false, false}, test)

	if out, err := cargo(t.Context(), dbg.folder, "build").CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	check("built", "server", want{true, false, true}, bind)
	check("built", "client", want{false, true, true}, connect)
	check("built", "plain", want{false, false, true})
	check("built", "unix", want{false, false, true})
	check("built", "hidden", want{true, false, true})

	// The program is older now.
	path := filepath.Join(dbg.folder, "src/bin/plain.rs")
	source, _ := os.ReadFile(path)
	os.WriteFile(path, []byte(strings.Replace(string(source), "println!(\"TcpListener::bind\")", "std::net::TcpStream::connect(\"127.0.0.1:1\").ok()", 1)), 0o644)
	check("edited", "plain", want{false, true, false}, `src/bin/plain.rs:fn main() { std::net::TcpStream::connect("127.0.0.1:1").ok(); }`)
}
