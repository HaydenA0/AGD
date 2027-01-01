package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestFolderLanguage(t *testing.T) {
	folder := t.TempDir()
	if got := folderLanguage(folder); got != languageC {
		t.Errorf("empty folder: %q", got)
	}
	if err := os.WriteFile(filepath.Join(folder, "Cargo.toml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(folder, "src")
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{folder, src} {
		if got := folderLanguage(f); got != languageRust {
			t.Errorf("%s: %q", f, got)
		}
	}
}

func TestProgramLanguage(t *testing.T) {
	folder := t.TempDir()
	write := func(name, source string) {
		if err := os.WriteFile(filepath.Join(folder, name), []byte(source), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := func(command ...string) {
		t.Helper()
		if _, err := exec.LookPath(command[0]); err != nil {
			t.Skip(command[0], "is not installed")
		}
		cmd := exec.Command(command[0], command[1:]...)
		cmd.Dir = folder
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	check := func(program, want string) {
		t.Helper()
		if got := programLanguage(filepath.Join(folder, program)); got != want {
			t.Errorf("%s: %q, want %q", program, got, want)
		}
	}

	write("plain.c", "int main(void) { return 0; }\n")
	run("gcc", "-g", "plain.c", "-o", "plain")
	check("plain", languageC)
	run("gcc", "plain.c", "-s", "-o", "stripped")
	check("stripped", "")
	check("plain.c", "")
	check("missing", "")

	write("plain.rs", "fn main() { println!(\"hi\"); }\n")
	run("rustc", "-g", "plain.rs", "-o", "rust")
	check("rust", languageRust)

	// The language of main counts when a program has both.
	write("helper.c", "int helper(void) { return 1; }\n")
	run("gcc", "-g", "-c", "helper.c", "-o", "helper.o")
	write("calls_c.rs", "extern \"C\" { fn helper() -> i32; }\nfn main() { println!(\"{}\", unsafe { helper() }); }\n")
	run("rustc", "-g", "calls_c.rs", "-C", "link-arg=helper.o", "-o", "calls_c")
	check("calls_c", languageRust)

	write("library.rs", "#[no_mangle]\npub extern \"C\" fn answer() -> i32 { println!(\"x\"); 42 }\n")
	run("rustc", "-g", "--crate-type", "staticlib", "library.rs", "-o", "library.a")
	write("calls_rust.c", "int answer(void);\nint main(void) { return answer(); }\n")
	run("gcc", "-g", "calls_rust.c", "library.a", "-lpthread", "-ldl", "-lm", "-o", "calls_rust")
	check("calls_rust", languageC)
}

// The folder's language is only a guess until a program runs.
func TestLanguageOfSession(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.rs", "fn main() {\n    println!(\"hi\");\n}\n", "rustc", "-g")
	if got := dbg.snapshot().Language; got != languageC {
		t.Errorf("before running: %q", got)
	}
	if err := dbg.start("prog", map[string][]int{"main.rs": {2}}, false); err != nil {
		t.Fatal(err)
	}
	if got := waitFor(t, dbg, "stopped").Language; got != languageRust {
		t.Errorf("stopped: %q", got)
	}
	dbg.stop()
	if got := dbg.snapshot().Language; got != languageRust {
		t.Errorf("after running: %q", got)
	}
}
