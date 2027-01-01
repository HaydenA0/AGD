package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// cargoProject writes the files, given as path and content, and opens them.
func cargoProject(t *testing.T, files ...string) *debugger {
	t.Helper()
	for _, tool := range []string{"codelldb", "cargo"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool, "is not installed")
		}
	}
	folder := t.TempDir()
	for i := 0; i < len(files); i += 2 {
		path := filepath.Join(folder, files[i])
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(files[i+1]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dbg, err := newDebugger(folder, "codelldb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dbg.stop)
	return dbg
}

func manifest(name, more string) string {
	return "[package]\nname = \"" + name + "\"\nversion = \"0.1.0\"\nedition = \"2021\"\n" + more
}

func labels(t *testing.T, folder string) string {
	t.Helper()
	targets, err := cargoTargets(folder)
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for _, x := range targets {
		all = append(all, x.Label)
	}
	return strings.Join(all, ", ")
}

func TestCargoTargets(t *testing.T) {
	t.Parallel()
	dbg := cargoProject(t,
		"Cargo.toml", "[workspace]\nmembers = [\"one\", \"two\"]\nresolver = \"2\"\n",
		"one/Cargo.toml", manifest("one", "default-run = \"main_tool\"\n"),
		"one/src/lib.rs", "",
		"one/src/bin/helper.rs", "fn main() {}\n",
		"one/src/bin/main_tool.rs", "fn main() {}\n",
		"one/examples/demo.rs", "fn main() {}\n",
		"two/Cargo.toml", manifest("two", ""),
		"two/src/main.rs", "fn main() {}\n",
		"two/src/bin/extra.rs", "fn main() {}\n",
		"two/examples/demo.rs", "fn main() {}\n",
	)
	if got := labels(t, filepath.Join(dbg.folder, "one", "src")); got != "main_tool, helper, one: demo (example), extra, two, two: demo (example)" {
		t.Errorf("from one: %s", got)
	}
	if got := labels(t, filepath.Join(dbg.folder, "two")); got != "extra, two, two: demo (example), main_tool, helper, one: demo (example)" {
		t.Errorf("from two: %s", got)
	}
	if _, err := cargoTargets(t.TempDir()); err == nil || !strings.Contains(err.Error(), "Cargo.toml") {
		t.Errorf("without a project: %v", err)
	}
}

func TestBuildAndStart(t *testing.T) {
	t.Parallel()
	dbg := cargoProject(t, "Cargo.toml", manifest("hello", ""), "src/main.rs", "fn main() {\n    println!(\"one\");\n}\n")
	run := func() {
		t.Helper()
		targets, err := cargoTargets(dbg.folder)
		if err != nil || len(targets) != 1 {
			t.Fatalf("%+v, %v", targets, err)
		}
		if err := dbg.buildAndStart(targets[0], map[string][]int{"src/main.rs": {2}}); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if err := dbg.start("anything", nil, false); err != errBusy {
		t.Errorf("starting during the build: %v", err)
	}
	if state := waitFor(t, dbg, "stopped"); state.Path != "src/main.rs" || state.Line != 2 || state.Output != "" {
		t.Errorf("%+v", state)
	}
	dbg.stop()

	// The next run has the changed code, or says what is wrong with it.
	source := filepath.Join(dbg.folder, "src", "main.rs")
	if err := os.WriteFile(source, []byte("fn main() {\n    let x: i32 = \"text\";\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run()
	state := waitFor(t, dbg, "idle")
	if state.Message != "Build failed" || !strings.Contains(state.Output, "mismatched types") || !strings.Contains(state.Output, "src/main.rs:2") {
		t.Errorf("%q, output %q", state.Message, state.Output)
	}
}

func TestStopBuild(t *testing.T) {
	t.Parallel()
	dbg := cargoProject(t, "Cargo.toml", manifest("slow", ""), "src/main.rs", "fn main() {}\n",
		"build.rs", "fn main() { std::thread::sleep(std::time::Duration::from_secs(60)); }\n")
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	if err := dbg.buildAndStart(targets[0], nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond) // the build script runs by then
	start := time.Now()
	dbg.stop()
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("stopping took %v", took)
	}
	if state := dbg.snapshot(); state.Status != "idle" || state.Message != "Stopped" {
		t.Errorf("%+v", state)
	}
	if out, _ := exec.Command("pgrep", "-f", dbg.folder).Output(); len(out) > 0 {
		t.Errorf("still running: %s", out)
	}
}
