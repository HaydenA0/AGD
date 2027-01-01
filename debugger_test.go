package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const cSource = `#include <stdio.h>
struct point { int x, y; };
int main(void) {
    struct point p = {3, 4};
    int sum = p.x + p.y;
    printf("sum %d\n", sum);
    return 5;
}
`

const rustSource = `fn main() {
    let v = vec![10, 20];
    let s = String::from("hello");
    println!("{:?} {}", v, s);
}
`

const loopSource = `#include <unistd.h>
int main(void) { for (;;) sleep(1); }
`

// build compiles source in a new folder and returns a debugger for it.
func build(t *testing.T, name, source string, compile ...string) *debugger {
	t.Helper()
	for _, tool := range []string{"codelldb", compile[0]} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool, "is not installed")
		}
	}
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, name), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(compile[0], append(compile[1:], name, "-o", "prog")...)
	cmd.Dir = folder
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	dbg, err := newDebugger(folder, "codelldb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dbg.stop)
	return dbg
}

func waitFor(t *testing.T, dbg *debugger, status string) debugState {
	t.Helper()
	changed, cancel := dbg.watch()
	defer cancel()
	timeout := time.After(20 * time.Second)
	for {
		state := dbg.snapshot()
		if state.Status == status {
			return state
		}
		select {
		case <-changed:
		case <-timeout:
			t.Fatalf("still not %s: %+v", status, state)
		}
	}
}

func find(t *testing.T, dbg *debugger, ref int, name string) variable {
	t.Helper()
	variables, err := dbg.variables(ref)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range variables {
		if v.Name == name {
			return v
		}
	}
	t.Fatalf("no variable %q in %+v", name, variables)
	return variable{}
}

func TestBreakpointC(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", cSource, "gcc", "-g", "-O0")
	if err := dbg.start("prog", map[string][]int{"main.c": {6}}); err != nil {
		t.Fatal(err)
	}
	state := waitFor(t, dbg, "stopped")
	if state.Path != "main.c" || state.Line != 6 {
		t.Errorf("stopped at %s:%d, want main.c:6", state.Path, state.Line)
	}
	if err := dbg.start("prog", nil); err != errBusy {
		t.Errorf("second start: %v, want %v", err, errBusy)
	}
	locals := state.Scopes[0].Ref
	if v := find(t, dbg, locals, "sum"); v.Value != "7" || v.Type != "int" {
		t.Errorf("sum is %+v", v)
	}
	if v := find(t, dbg, find(t, dbg, locals, "p").Ref, "y"); v.Value != "4" {
		t.Errorf("p.y is %+v", v)
	}
	dbg.stop()
	if state := dbg.snapshot(); state.Status != "idle" || state.Message != "Stopped" {
		t.Errorf("after stop: %+v", state)
	}
	if _, err := dbg.variables(locals); err != errNotStopped {
		t.Errorf("variables after stop: %v", err)
	}
}

func TestBreakpointRust(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.rs", rustSource, "rustc", "-g")
	if err := dbg.start("prog", map[string][]int{"main.rs": {4}}); err != nil {
		t.Fatal(err)
	}
	state := waitFor(t, dbg, "stopped")
	if state.Path != "main.rs" || state.Line != 4 {
		t.Errorf("stopped at %s:%d, want main.rs:4", state.Path, state.Line)
	}
	locals := state.Scopes[0].Ref
	if v := find(t, dbg, locals, "s"); v.Value != `"hello"` {
		t.Errorf("s is %+v", v)
	}
	if v := find(t, dbg, find(t, dbg, locals, "v").Ref, "[1]"); v.Value != "20" {
		t.Errorf("v[1] is %+v", v)
	}
}

func TestRunToExit(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", cSource, "gcc", "-O0") // no debug info
	if err := dbg.start("prog", map[string][]int{"main.c": {6}}); err != nil {
		t.Fatal(err)
	}
	state := waitFor(t, dbg, "idle")
	if state.Message != "Program exited with code 5" {
		t.Errorf("message %q", state.Message)
	}
	for _, want := range []string{"sum 7", "no code found for the breakpoint at main.c:6"} {
		if !strings.Contains(state.Output, want) {
			t.Errorf("output %q does not contain %q", state.Output, want)
		}
	}
}

func TestStopKillsRunningProgram(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", loopSource, "gcc", "-g")
	if err := dbg.start("prog", nil); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(dbg.folder, "prog")
	running := func() bool { return exec.Command("pgrep", "-f", "^"+program).Run() == nil }
	for range 100 {
		if running() {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !running() {
		t.Fatal("the program did not start")
	}
	dbg.stop()
	if running() {
		t.Error("the program is still running after stop")
	}
}

func TestStartErrors(t *testing.T) {
	dbg, err := newDebugger(t.TempDir(), "codelldb")
	if err != nil {
		t.Fatal(err)
	}
	for _, program := range []string{"", "missing"} {
		if err := dbg.start(program, nil); err == nil {
			t.Errorf("start(%q) succeeded", program)
		}
	}
}
