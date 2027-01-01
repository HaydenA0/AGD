package main

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testNavigator(t *testing.T, server string, files ...string) *navigator {
	t.Helper()
	if exec.Command(server, "--version").Run() != nil {
		t.Skip(server, "is not installed")
	}
	folder := t.TempDir()
	for i := 0; i < len(files); i += 2 {
		path := filepath.Join(folder, files[i])
		os.MkdirAll(filepath.Dir(path), 0o755)
		if err := os.WriteFile(path, []byte(files[i+1]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	n := newNavigator(folder)
	t.Cleanup(func() {
		n.stop()
		for _, s := range n.servers {
			select {
			case <-s.closed:
			case <-time.After(5 * time.Second):
				t.Errorf("%s didn't end", s.name)
			}
		}
	})
	return n
}

// at returns the position of the | in the line.
func at(path string, line int, text string) codePosition {
	return codePosition{Path: path, Line: line, Column: strings.Index(text, "|") + 1}
}

func TestDefinitionRust(t *testing.T) {
	n := testNavigator(t, "rust-analyzer", "Cargo.toml", manifest("go", ""), "src/main.rs", `mod other;
fn main() {
    let total = other::five();
    let é = 1; println!("{}", total + é);
    String::from("x").push_str("y");
}
`, "src/other.rs", "pub fn five() -> u64 {\n    5\n}\n")
	check := func(from, want codePosition) {
		t.Helper()
		got, err := n.definition(t.Context(), from)
		if err != nil || got != want {
			t.Errorf("%+v: %+v, %v, want %+v", from, got, err, want)
		}
	}
	check(at("src/main.rs", 3, "    let total = other::fi|ve();"), codePosition{Path: "src/other.rs", Line: 1, Column: 8})
	check(codePosition{Path: "src/main.rs", Line: 4, Column: 32}, codePosition{Path: "src/main.rs", Line: 3, Column: 9})
	check(codePosition{Path: "src/main.rs", Line: 4, Column: 39}, codePosition{Path: "src/main.rs", Line: 4, Column: 9})
	if _, err := n.definition(t.Context(), codePosition{Path: "src/main.rs", Line: 2, Column: 9}); !errors.Is(err, errNoDefinition) {
		t.Errorf("a brace: %v", err)
	}
	library, err := n.definition(t.Context(), at("src/main.rs", 5, `    String::from("x").push|_str("y");`))
	if err != nil {
		t.Skip("the source of the standard library is not installed:", err)
	}
	if !library.Outside || filepath.Base(library.Path) != "string.rs" || !n.isOutside(library.Path) {
		t.Errorf("%+v", library)
	}
	// From there to another place in the library
	if got, err := n.definition(t.Context(), library); err != nil || got.Line != library.Line {
		t.Errorf("%+v, %v", got, err)
	}
	// An edit counts at once.
	if err := os.WriteFile(filepath.Join(n.folder, "src/other.rs"), []byte("\n\n\npub fn five() -> u64 {\n    5\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	n.servers["rust"].asking.Lock()
	n.servers["rust"].sync(filepath.Join(n.folder, "src/other.rs"))
	n.servers["rust"].asking.Unlock()
	check(at("src/main.rs", 3, "    let total = other::fi|ve();"), codePosition{Path: "src/other.rs", Line: 4, Column: 8})
	for _, path := range []string{"../x.rs", "/etc/x.rs"} {
		if _, err := n.definition(t.Context(), codePosition{Path: path, Line: 1, Column: 1}); !errors.Is(err, fs.ErrPermission) {
			t.Errorf("%s: %v", path, err)
		}
	}
	if _, err := n.definition(t.Context(), codePosition{Path: "/etc/passwd", Outside: true, Line: 1, Column: 1}); !errors.Is(err, fs.ErrPermission) {
		t.Errorf("a file that no definition was in: %v", err)
	}
}

func TestDefinitionC(t *testing.T) {
	n := testNavigator(t, "clangd", "main.c", "#include \"list.h\"\nint main(void) {\n  int count = add(1);\n  return count;\n}\n",
		"list.h", "int add(int);\n", "list.c", "#include \"list.h\"\n\nint add(int x) { return x + 1; }\n")
	got, err := n.definition(t.Context(), at("main.c", 3, "  int count = a|dd(1);"))
	if err != nil || got != (codePosition{Path: "list.c", Line: 3, Column: 5}) {
		t.Errorf("%+v, %v", got, err)
	}
	if got, err = n.definition(t.Context(), at("main.c", 4, "  return co|unt;")); err != nil || got.Line != 3 {
		t.Errorf("%+v, %v", got, err)
	}
	if entries, _ := os.ReadDir(n.folder); len(entries) != 3 {
		t.Errorf("clangd wrote into the folder: %v", entries)
	}
}
