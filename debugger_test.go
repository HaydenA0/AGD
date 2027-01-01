package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
    let p = v.as_ptr();
    let r = &v;
    println!("{:?} {} {:?}", r, s, p);
}
`

const pointerSource = `#include <stdlib.h>
struct node { int value; struct node *next; };
int main(void) {
    int *a = malloc(100 * sizeof(int));
    for (int i = 0; i < 100; i++) a[i] = i * 2;
    struct node second = {2, 0}, first = {1, &second};
    struct node *head = &first;
    free(a);
    return head->value;
}
`

const stepSource = `#include <stdio.h>
int twice(int n) {
    int r = n * 2;
    return r;
}
int main(void) {
    int total = 0;
    for (int i = 0; i < 3; i++) {
        total += twice(i);
    }
    printf("%d\n", total);
    total = twice(total);

    return total;
}
`

const rustStepSource = `fn twice(n: i32) -> i32 {
    n * 2
}
fn main() {
    let v = vec![1, 2];
    let s = format!("{:?}", v);
    println!("{}", s);
    let t = twice(v[1]);
    println!("{}", t);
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
	timeout := time.After(30 * time.Second) // a profile runs the program several times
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
	if err := dbg.start("prog", map[string][]int{"main.c": {6}}, false); err != nil {
		t.Fatal(err)
	}
	state := waitFor(t, dbg, "stopped")
	if state.Path != "main.c" || state.Line != 6 {
		t.Errorf("stopped at %s:%d, want main.c:6", state.Path, state.Line)
	}
	if err := dbg.start("prog", nil, false); err != errBusy {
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
	if err := dbg.start("prog", map[string][]int{"main.rs": {6}}, false); err != nil {
		t.Fatal(err)
	}
	state := waitFor(t, dbg, "stopped")
	if state.Path != "main.rs" || state.Line != 6 {
		t.Errorf("stopped at %s:%d, want main.rs:6", state.Path, state.Line)
	}
	locals := state.Scopes[0].Ref
	if v := find(t, dbg, locals, "s"); v.Value != `"hello"` {
		t.Errorf("s is %+v", v)
	}
	if v := find(t, dbg, find(t, dbg, locals, "v").Ref, "[1]"); v.Value != "20" {
		t.Errorf("v[1] is %+v", v)
	}
	if v := find(t, dbg, find(t, dbg, locals, "r").Ref, "[1]"); v.Value != "20" {
		t.Errorf("r[1] is %+v", v)
	}
	p := find(t, dbg, locals, "p")
	elements, err := dbg.elements(p.Expr, 2)
	if err != nil || len(elements) != 2 || elements[1].Value != "20" {
		t.Errorf("elements of p (%+v): %+v, %v", p, elements, err)
	}
}

func TestPointers(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", pointerSource, "gcc", "-g", "-O0")
	if err := dbg.start("prog", map[string][]int{"main.c": {8}}, false); err != nil {
		t.Fatal(err)
	}
	locals := waitFor(t, dbg, "stopped").Scopes[0].Ref
	a := find(t, dbg, locals, "a")
	if !strings.HasPrefix(a.Value, "0x") {
		t.Errorf("a is %q, want an address", a.Value)
	}
	elements, err := dbg.elements(a.Expr, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(elements) != 100 || elements[99].Name != "[99]" || elements[99].Value != "198" {
		t.Errorf("elements of a: %+v", elements)
	}

	// Follow head->next through the expressions the adapter returns.
	nodes, err := dbg.elements(find(t, dbg, locals, "head").Expr, 1)
	if err != nil || len(nodes) != 1 {
		t.Fatal(nodes, err)
	}
	nodes, err = dbg.elements(find(t, dbg, nodes[0].Ref, "next").Expr, 1)
	if err != nil || len(nodes) != 1 {
		t.Fatal(nodes, err)
	}
	if v := find(t, dbg, nodes[0].Ref, "value"); v.Value != "2" {
		t.Errorf("head->next->value is %+v", v)
	}
	if _, err := dbg.elements(a.Expr, maxElements+1); err == nil {
		t.Error("too large a count was accepted")
	}
}

// resumeTo resumes the program and checks the line it stops at.
func resumeTo(t *testing.T, dbg *debugger, want int, action, target string, line int) debugState {
	t.Helper()
	if err := dbg.resume(action, target, line); err != nil {
		t.Fatalf("%s: %v", action, err)
	}
	state := waitFor(t, dbg, "stopped")
	if state.Line != want {
		t.Fatalf("%s stopped at %s:%d, want line %d", action, state.Path, state.Line, want)
	}
	return state
}

func TestStepping(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", stepSource, "gcc", "-g", "-O0")
	if err := dbg.start("prog", map[string][]int{"main.c": {9}}, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	resumeTo(t, dbg, 8, "next", "", 0)
	outer := resumeTo(t, dbg, 9, "next", "", 0)
	inner := resumeTo(t, dbg, 3, "stepIn", "", 0)
	if outer.Function != "main" || inner.Function != "twice" || inner.Depth != outer.Depth+1 {
		t.Errorf("stepped from %s (%d) into %s (%d)", outer.Function, outer.Depth, inner.Function, inner.Depth)
	}
	resumeTo(t, dbg, 4, "next", "", 0)
	resumeTo(t, dbg, 9, "continue", "", 0) // the breakpoint, third time

	// A line without code is refused and the program stays where it is.
	if err := dbg.resume("continue", "main.c", 99); err == nil {
		t.Error("skipping to a missing line succeeded")
	}
	if state := dbg.snapshot(); state.Status != "stopped" || state.Line != 9 {
		t.Errorf("after a refused skip: %+v", state)
	}
	resumeTo(t, dbg, 11, "continue", "main.c", 11)
	resumeTo(t, dbg, 12, "stepIn", "", 0) // printf has no source
	resumeTo(t, dbg, 14, "next", "", 0)
	if err := dbg.resume("continue", "", 0); err != nil {
		t.Fatal(err)
	}
	if state := waitFor(t, dbg, "idle"); state.Message != "Program exited with code 12" {
		t.Errorf("message %q", state.Message)
	}
	if err := dbg.resume("next", "", 0); err != errNotStopped {
		t.Errorf("next after the end: %v", err)
	}
}

func TestSkipIgnoresBreakpoints(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", stepSource, "gcc", "-g", "-O0")
	if err := dbg.start("prog", map[string][]int{"main.c": {7, 9, 3}}, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	resumeTo(t, dbg, 11, "continue", "main.c", 11)
	resumeTo(t, dbg, 3, "continue", "", 0) // the breakpoints are back
	// Stepping off the end of main runs the program to its exit.
	resumeTo(t, dbg, 14, "continue", "main.c", 14)
	for range 5 {
		if err := dbg.resume("next", "", 0); err != nil {
			t.Fatal(err)
		}
		for dbg.snapshot().Status == "running" {
			time.Sleep(10 * time.Millisecond)
		}
		if dbg.snapshot().Status == "idle" {
			return
		}
	}
	t.Errorf("did not exit: %+v", dbg.snapshot())
}

// A breakpoint inside a function interrupts stepping over its call. The rest of
// that step must not cause another stop later.
func TestInterruptedStep(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", stepSource, "gcc", "-g", "-O0")
	if err := dbg.start("prog", map[string][]int{"main.c": {3, 12}}, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	resumeTo(t, dbg, 12, "continue", "main.c", 12)
	resumeTo(t, dbg, 3, "next", "", 0)
	if err := dbg.resume("continue", "", 0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "idle")
}

// TestSkipToCurrentLine skips to the line the program is on, inside a loop.
// That must run one iteration, however the program got to that line.
func TestSkipToCurrentLine(t *testing.T) {
	for _, tt := range []struct {
		name       string
		breakpoint int
		byStep     bool
	}{
		{"stopped by its breakpoint", 9, false},
		{"stepped onto its breakpoint", 9, true},
		{"stepped there, no breakpoint", 7, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dbg := build(t, "main.c", stepSource, "gcc", "-g", "-O0")
			if err := dbg.start("prog", map[string][]int{"main.c": {tt.breakpoint}}, false); err != nil {
				t.Fatal(err)
			}
			state := waitFor(t, dbg, "stopped")
			if tt.byStep {
				resumeTo(t, dbg, 8, "next", "", 0)
				state = resumeTo(t, dbg, 9, "next", "", 0)
			}
			before := find(t, dbg, state.Scopes[0].Ref, "i")
			state = resumeTo(t, dbg, 9, "continue", "main.c", 9)
			after := find(t, dbg, state.Scopes[0].Ref, "i")
			b, _ := strconv.Atoi(before.Value)
			if after.Value != strconv.Itoa(b+1) {
				t.Errorf("i went from %s to %s", before.Value, after.Value)
			}
		})
	}
}

func TestSteppingRust(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.rs", rustStepSource, "rustc", "-g")
	if err := dbg.start("prog", map[string][]int{"main.rs": {5}}, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	resumeTo(t, dbg, 6, "next", "", 0)
	resumeTo(t, dbg, 7, "stepIn", "", 0) // not into the standard library
	resumeTo(t, dbg, 8, "next", "", 0)
	resumeTo(t, dbg, 2, "stepIn", "", 0)
}

func TestLookup(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", pointerSource, "gcc", "-g", "-O0")
	if err := dbg.start("prog", map[string][]int{"main.c": {8}}, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	for path, want := range map[string]string{
		"a[3]": "6", "a[first.value + 1]": "4", "head->next->value": "2", "first.value": "1", "*a": "0",
	} {
		if v, err := dbg.lookup(path); err != nil || v.Value != want {
			t.Errorf("%s is %q (%v), want %s", path, v.Value, err, want)
		}
	}
	for _, path := range []string{
		"", "missing", "main()", "free(a)", "first.value = 9", "first.value++", "a[first.value++]", "a[free(a)]", "/nat free(a)", "int i",
	} {
		if v, err := dbg.lookup(path); err == nil {
			t.Errorf("%q was evaluated to %+v", path, v)
		}
	}
	if v, _ := dbg.lookup("first.value"); v.Value != "1" {
		t.Errorf("a lookup changed first.value to %s", v.Value)
	}
}

func TestLookupRust(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.rs", `struct P { x: i32 }
fn main() {
    let p = P { x: 3 };
    let r = &p;
    let v = vec![10, 20];
    println!("{} {:?}", r.x, v);
}
`, "rustc", "-g")
	if err := dbg.start("prog", map[string][]int{"main.rs": {6}}, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	for path, want := range map[string]string{"p.x": "3", "r.x": "3", "v[1]": "20"} {
		if v, err := dbg.lookup(path); err != nil || v.Value != want {
			t.Errorf("%s is %q (%v), want %s", path, v.Value, err, want)
		}
	}
}

func TestCallStack(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", stepSource, "gcc", "-g", "-O0")
	if err := dbg.start("prog", map[string][]int{"main.c": {4}}, false); err != nil {
		t.Fatal(err)
	}
	state := waitFor(t, dbg, "stopped")
	if len(state.Calls) < 2 || state.Calls[0].Function != "twice" || state.Calls[1].Function != "main" {
		t.Fatalf("calls: %+v", state.Calls)
	}
	if err := dbg.selectCall(state.Calls[1].Depth); err != nil {
		t.Fatal(err)
	}
	outer := dbg.snapshot()
	if outer.Function != "main" || outer.Line != 9 || outer.Stop != state.Stop {
		t.Errorf("selected %s:%d", outer.Function, outer.Line)
	}
	find(t, dbg, outer.Scopes[0].Ref, "total")
	if _, err := dbg.lookup("total"); err != nil {
		t.Error(err)
	}
	if err := dbg.selectCall(999); err == nil {
		t.Error("selected a call that doesn't exist")
	}
	// Stepping goes on from the innermost call, whichever one is on screen.
	resumeTo(t, dbg, 5, "next", "", 0)
}

func TestStepOut(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", stepSource, "gcc", "-g", "-O0")
	if err := dbg.start("prog", map[string][]int{"main.c": {3, 4}}, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	resumeTo(t, dbg, 4, "next", "", 0) // onto a breakpoint
	if state := resumeTo(t, dbg, 9, "stepOut", "", 0); state.Function != "main" {
		t.Errorf("stepped out to %s", state.Function)
	}
	resumeTo(t, dbg, 12, "continue", "main.c", 12)
	resumeTo(t, dbg, 3, "stepIn", "", 0)
	resumeTo(t, dbg, 4, "stepOut", "", 0) // a breakpoint comes first
	resumeTo(t, dbg, 12, "stepOut", "", 0)
	if err := dbg.resume("stepOut", "", 0); err != nil { // out of main
		t.Fatal(err)
	}
	waitFor(t, dbg, "idle")
}

func TestRunawayRecursion(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", `int down(int n) { int r = down(n + 1); return r + n; }
int main(void) { return down(0); }
`, "gcc", "-g", "-O0", "-w")
	if err := dbg.start("prog", nil, false); err != nil {
		t.Fatal(err)
	}
	state := waitFor(t, dbg, "stopped")
	if state.Function != "down" || len(state.Calls) != maxCalls {
		t.Errorf("stopped in %s with %d calls", state.Function, len(state.Calls))
	}
}

func waitForInput(t *testing.T, dbg *debugger, output string) {
	t.Helper()
	for range 200 {
		if state := dbg.snapshot(); state.WaitingInput && strings.Contains(state.Output, output) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("not waiting for input after %q: %+v", output, dbg.snapshot())
}

const inputSource = `#include <stdio.h>
int main(void) {
    char name[50];
    int age;
    printf("Name: ");
    if (scanf("%49s", name) != 1) return 3;
    printf("Age: ");
    scanf("%d", &age);
    printf("%s is %d\n", name, age);
    return 0;
}
`

func TestInput(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", inputSource, "gcc", "-g", "-O0")
	if err := dbg.start("prog", map[string][]int{"main.c": {5}}, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	resumeTo(t, dbg, 6, "next", "", 0)
	if err := dbg.resume("next", "", 0); err != nil { // over the scanf
		t.Fatal(err)
	}
	waitForInput(t, dbg, "Name: ")
	if err := dbg.input("Bob", false); err != nil {
		t.Fatal(err)
	}
	if state := waitFor(t, dbg, "stopped"); state.Line != 7 || state.WaitingInput {
		t.Errorf("after the input: %+v", state)
	}
	if err := dbg.resume("continue", "", 0); err != nil {
		t.Fatal(err)
	}
	waitForInput(t, dbg, "Age: ")
	if err := dbg.input("42", false); err != nil {
		t.Fatal(err)
	}
	state := waitFor(t, dbg, "idle")
	if !strings.Contains(state.Output, "Name: Bob\nAge: 42\nBob is 42") || state.WaitingInput {
		t.Errorf("at the end: %+v", state)
	}
	if err := dbg.input("x", false); err == nil {
		t.Error("input was accepted without a program")
	}
}

func TestEndOfInput(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", inputSource, "gcc", "-g", "-O0")
	if err := dbg.start("prog", nil, false); err != nil {
		t.Fatal(err)
	}
	waitForInput(t, dbg, "Name: ")
	if err := dbg.input("", true); err != nil {
		t.Fatal(err)
	}
	if state := waitFor(t, dbg, "idle"); state.Message != "Program exited with code 3" {
		t.Errorf("message %q", state.Message)
	}
}

func TestInputRust(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.rs", `use std::io;
fn main() {
    let mut line = String::new();
    while io::stdin().read_line(&mut line).unwrap() > 0 {}
    println!("got {:?}", line);
}
`, "rustc", "-g")
	if err := dbg.start("prog", nil, false); err != nil {
		t.Fatal(err)
	}
	waitForInput(t, dbg, "")
	if err := dbg.input("one é", false); err != nil {
		t.Fatal(err)
	}
	if err := dbg.input("", true); err != nil {
		t.Fatal(err)
	}
	if state := waitFor(t, dbg, "idle"); !strings.Contains(state.Output, `got "one é\n"`) {
		t.Errorf("output %q", state.Output)
	}
}

func TestRunToExit(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", cSource, "gcc", "-O0") // no debug info
	if err := dbg.start("prog", map[string][]int{"main.c": {6}}, false); err != nil {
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
	if err := dbg.start("prog", nil, false); err != nil {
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
		if err := dbg.start(program, nil, false); err == nil {
			t.Errorf("start(%q) succeeded", program)
		}
	}
}

// Rust splits a line with a macro into pieces, and a breakpoint stops at each.
// That must still count as one stop.
func TestBreakpointOnMacroLine(t *testing.T) {
	t.Parallel()
	start := func(t *testing.T) *debugger {
		dbg := build(t, "main.rs", `fn show(n: i32) {
    println!("{} {}", n, n + 1);
}
fn main() {
    for i in 0..3 {
        println!("{} {}", i, i.to_string().len());
    }
    show(5); show(6);
    println!("end");
}
`, "rustc", "-g")
		if err := dbg.start("prog", map[string][]int{"main.rs": {2, 6}}, false); err != nil {
			t.Fatal(err)
		}
		waitFor(t, dbg, "stopped")
		return dbg
	}
	t.Run("continue", func(t *testing.T) {
		t.Parallel()
		dbg := start(t)
		for i, want := range []string{"0 1\r\n", "0 1\r\n1 1\r\n"} {
			resumeTo(t, dbg, 6, "continue", "", 0)
			if got := strings.ReplaceAll(dbg.snapshot().Output, "\r", ""); got != strings.ReplaceAll(want, "\r", "") {
				t.Errorf("after %d times: %q", i+1, got)
			}
		}
		// Two calls from the same line are two stops.
		resumeTo(t, dbg, 2, "continue", "", 0)
		resumeTo(t, dbg, 2, "continue", "", 0)
		if err := dbg.resume("continue", "", 0); err != nil {
			t.Fatal(err)
		}
		waitFor(t, dbg, "idle")
	})
	for _, action := range []string{"next", "stepIn"} {
		t.Run(action, func(t *testing.T) {
			t.Parallel()
			dbg := start(t)
			resumeTo(t, dbg, 5, action, "", 0)
			resumeTo(t, dbg, 6, action, "", 0)
			resumeTo(t, dbg, 5, action, "", 0)
		})
	}
}
