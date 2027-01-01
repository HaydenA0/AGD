package main

import (
	"debug/elf"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// timeOf returns the part of the time on a line, in percent, or -1.
func timeOf(timings []timing, line int) float64 {
	for _, t := range timings {
		if t.Line == line {
			return t.Percent
		}
	}
	return -1
}

func checkTimes(t *testing.T, what string, timings []timing, want map[int]float64) {
	t.Helper()
	for line, percent := range want {
		got := timeOf(timings, line)
		if percent < 0 && got >= 0 || percent >= 0 && math.Abs(got-percent) > 12 {
			t.Errorf("%s on line %d: %.0f%%, want about %.0f%%", what, line, got, percent)
		}
	}
	if t.Failed() {
		t.Logf("%s: %+v", what, timings)
	}
}

const profiledProgram = `use std::hint::black_box;
mod inner;
fn work(rounds: u64) -> u64 {
    let mut sum = 0u64;
    for i in 0..rounds {
        sum = black_box(sum.wrapping_mul(31) ^ i);
    }
    sum
}
#[inline(never)]
fn three(n: u64) -> u64 {
    work(3 * n)
}
#[inline(never)]
fn big_stack(n: u64) -> u64 {
    let mut big = [1u64; 20_000];
    black_box(&mut big);
    work(n) + big[5]
}
#[inline(never)]
fn recurse(depth: u32, n: u64) -> u64 {
    if depth == 0 { return work(n); }
    black_box(recurse(depth - 1, n)) + 1
}
fn idle() {
    std::thread::sleep(std::time::Duration::from_millis(300));
}
fn main() {
    let n: u64 = std::env::args().nth(1).unwrap().parse().unwrap();
    let mut total = three(n);
    total += big_stack(n);
    total += recurse(500, n);
    idle();
    total += (0..2).map(|_| {
        work(n)
    }).sum::<u64>();
    total += std::thread::spawn(move || inner::generic(n) + inner::generic(n as u32)).join().unwrap();
    println!("done {}", total != 1);
}
`

func TestProfile(t *testing.T) {
	dbg := cargoProject(t, "Cargo.toml", manifest("timed", "[profile.release]\nstrip = true\n"), "src/main.rs", profiledProgram,
		"src/inner.rs", "#[inline(never)]\npub fn generic<T: Into<u64>>(n: T) -> u64 {\n    super::work(n.into())\n}\n")
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	if err := dbg.startProfile("", &targets[0], []string{"60000000"}); err != nil {
		t.Fatal(err)
	}
	if err := dbg.start("anything", nil, false); err != errBusy {
		t.Errorf("starting during a profile: %v", err)
	}
	state := waitFor(t, dbg, "idle")
	if !strings.HasPrefix(state.Message, "Ran ") || state.Output == "" || !strings.HasSuffix(state.Output, "done true\n") || state.Profiles != 1 {
		t.Fatalf("%q, output %q", state.Message, state.Output)
	}
	root, err := os.OpenRoot(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	// work runs 9 times as long as its argument says for 1: 3 in three, 1 in
	// big_stack, 1 in recurse, 2 in the closure and 2 in the thread.
	p := dbg.profileOf(root, "src/main.rs")
	checkTimes(t, "function", p.Functions, map[int]float64{3: 100, 11: 33, 15: 11, 21: 11, 25: -1, 28: 78})
	checkTimes(t, "line", p.Lines, map[int]float64{12: 33, 18: 11, 23: 11, 30: 33, 31: 11, 32: 11, 33: -1, 35: 22})
	if six := timeOf(p.Lines, 5) + timeOf(p.Lines, 6); six < 85 {
		t.Errorf("the loop has %.0f%%", six)
	}
	if p.Hottest.Path != "src/main.rs" || p.Hottest.Line != 5 && p.Hottest.Line != 6 {
		t.Errorf("hottest: %+v", p.Hottest)
	}
	// Both versions of a generic function count together.
	checkTimes(t, "function", dbg.profileOf(root, "src/inner.rs").Functions, map[int]float64{2: 22})

	// Changed files don't match the profile any more.
	later := time.Now().Add(time.Second)
	if err := os.Chtimes(filepath.Join(dbg.folder, "src", "main.rs"), later, later); err != nil {
		t.Fatal(err)
	}
	if p := dbg.profileOf(root, "src/main.rs"); !p.Changed || len(p.Functions)+len(p.Lines) != 0 {
		t.Errorf("after a change: %+v", p)
	}
}

// C programs are measured as they are. This one has no frame pointers.
func TestProfileC(t *testing.T) {
	dbg := build(t, "main.c", `#include <stdio.h>
#include <stdlib.h>
volatile unsigned long sink;
__attribute__((noinline)) void work(unsigned long n) {
  for (unsigned long i = 0; i < n; i++)
    sink += i;
}
int compare(const void *a, const void *b) {
  work(200);
  return *(const int *)a - *(const int *)b;
}
int main(void) {
  char line[20];
  fgets(line, sizeof line, stdin);
  printf("got %s", line);
  fflush(stdout);
  work(200000000);
  static int numbers[50000];
  for (int i = 0; i < 50000; i++) numbers[i] = rand();
  qsort(numbers, 50000, sizeof *numbers, compare);
  for (;;)
    work(1000);
}
`, "gcc", "-g", "-O2", "-fomit-frame-pointer")
	if err := dbg.startProfile("prog", nil, nil); err != nil {
		t.Fatal(err)
	}
	wait := func(what string, ready func(debugState) bool) {
		t.Helper()
		for range 300 {
			if ready(dbg.snapshot()) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("%s: %+v", what, dbg.snapshot())
	}
	wait("no wait for input", func(st debugState) bool { return st.WaitingInput })
	if err := dbg.input("hello", false); err != nil {
		t.Fatal(err)
	}
	wait("no output", func(st debugState) bool { return st.Output == "got hello\n" })
	time.Sleep(1500 * time.Millisecond)
	dbg.stop()
	state := dbg.snapshot()
	if state.Status != "idle" || !strings.HasPrefix(state.Message, "Stopped. Ran ") {
		t.Errorf("%+v", state)
	}
	root, _ := os.OpenRoot(dbg.folder)
	defer root.Close()
	p := dbg.profileOf(root, "main.c")
	checkTimes(t, "function", p.Functions, map[int]float64{4: 100, 12: 100})
	compared := timeOf(p.Functions, 8)
	if compared < 3 || math.Abs(timeOf(p.Lines, 20)-compared) > 2 {
		t.Errorf("qsort has %.0f%%, and compare that it calls %.0f%%", timeOf(p.Lines, 20), compared)
	}
	if t.Failed() {
		fmt.Printf("%+v\n", p)
	}
}

func TestProfileFailures(t *testing.T) {
	t.Parallel()
	dbg := cargoProject(t, "Cargo.toml", manifest("short", ""), "src/main.rs", "fn main() {\n    std::process::exit(3);\n}\n")
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	if err := dbg.startProfile("", &targets[0], nil); err != nil {
		t.Fatal(err)
	}
	if state := waitFor(t, dbg, "idle"); !strings.HasPrefix(state.Message, "Exited with code 3. Ran ") || state.CanRepeat {
		t.Errorf("short: %q", state.Message)
	}
	if err := os.WriteFile(filepath.Join(dbg.folder, "src", "main.rs"), []byte("fn main() { x }"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := dbg.startProfile("", &targets[0], nil); err != nil {
		t.Fatal(err)
	}
	if state := waitFor(t, dbg, "idle"); state.Message != "Build failed" || !strings.Contains(state.Output, "cannot find value") {
		t.Errorf("broken: %q, %q", state.Message, state.Output)
	}
	if err := dbg.startProfile("missing", nil, nil); err == nil {
		t.Error("a missing program gave no error")
	}
}

// The weights must make up for the moments that random periods reach more often.
func TestSampleWeight(t *testing.T) {
	const shortest = 100 * time.Microsecond
	const end = 3 * time.Millisecond
	var parts [10]time.Duration
	const runs = 200_000
	for run := range runs {
		period := shortest + 2*shortest*time.Duration(run)/runs
		for at := period; at < end; at += period {
			parts[at*10/end] += weight(at, shortest)
		}
	}
	for i, sum := range parts {
		want := end / 10
		if i == 0 {
			want -= shortest // before the first possible sample
		}
		if got := sum / runs; got < want*97/100 || got > want*103/100 {
			t.Errorf("part %d: %v, want %v", i, got, want)
		}
	}
}

// Many runs of a program of about 1 ms. Its functions take far less time than
// passes between two samples.
func TestRepeatProfile(t *testing.T) {
	dbg := build(t, "main.c", `#include <stdio.h>
#include <stdlib.h>
volatile unsigned long sink;
__attribute__((noinline)) void spin(int n) {
  for (int i = 0; i < n; i++)
    sink += i;
}
__attribute__((noinline)) void a(void) { spin(10000); sink++; }
__attribute__((noinline)) void b(void) { spin(10000); sink++; }
__attribute__((noinline)) void c(void) { spin(20000); sink++; }
__attribute__((noinline)) void d(void) { spin(40000); sink++; }
int main(void) {
  char line[20];
  if (!fgets(line, sizeof line, stdin)) return 9;
  FILE *log = fopen("runs", "a");
  fputs(line, log);
  fclose(log);
  a();
  b();
  c();
  d();
  return 0;
}
`, "gcc", "-g", "-O1", "-fomit-frame-pointer")
	if err := dbg.repeatProfile(); err == nil {
		t.Error("repeating nothing gave no error")
	}
	if err := dbg.startProfile("prog", nil, nil); err != nil {
		t.Fatal(err)
	}
	for !dbg.snapshot().WaitingInput {
		time.Sleep(10 * time.Millisecond)
	}
	if err := dbg.input("x", false); err != nil {
		t.Fatal(err)
	}
	if state := waitFor(t, dbg, "idle"); !state.CanRepeat {
		t.Fatalf("%+v", state)
	}
	if err := dbg.repeatProfile(); err != nil {
		t.Fatal(err)
	}
	state := waitFor(t, dbg, "idle")
	var runs int
	if _, err := fmt.Sscanf(state.Message, "Average of %d runs:", &runs); err != nil || runs < 50 {
		t.Errorf("%q", state.Message)
	}
	// Every run got the input. Two more were not measured.
	log, _ := os.ReadFile(filepath.Join(dbg.folder, "runs"))
	if string(log) != strings.Repeat("x\n", runs+2) {
		t.Errorf("%d runs, but the program ran %d times", runs, len(log)/2)
	}
	root, _ := os.OpenRoot(dbg.folder)
	defer root.Close()
	p := dbg.profileOf(root, "main.c")
	checkTimes(t, "function", p.Functions, map[int]float64{4: 98, 8: 12, 9: 12, 10: 25, 11: 49, 12: 100})
	if d, a := timeOf(p.Functions, 11), timeOf(p.Functions, 8); d < 3*a || d > 5*a {
		t.Errorf("d takes %.0f%% and a %.0f%%, want 4 times as much", d, a)
	}
	main := p.Functions[len(p.Functions)-1]
	if main.Ms < 0.02 || main.Ms > 2 || !p.Average {
		t.Errorf("main takes %v ms", main.Ms)
	}
	t.Logf("%s %+v", state.Message, p.Functions)
}

// The program's own code takes a few nanoseconds here. And a run that fails
// ends the repeating.
func TestRepeatLimits(t *testing.T) {
	dbg := build(t, "main.c", `#include <unistd.h>
volatile int sink;
int main(void) {
  for (int i = 0; i < 30; i++) sink++;
  return access("stop", F_OK) == 0;
}
`, "gcc", "-g", "-O1")
	if err := dbg.startProfile("prog", nil, nil); err != nil {
		t.Fatal(err)
	}
	if state := waitFor(t, dbg, "idle"); !state.CanRepeat {
		t.Fatalf("%+v", state)
	}
	if err := dbg.repeatProfile(); err != nil {
		t.Fatal(err)
	}
	state := waitFor(t, dbg, "idle")
	t.Log(state.Message)
	if !strings.Contains(state.Message, "never took long enough") && !strings.Contains(state.Message, "the times are rough") {
		t.Errorf("%q", state.Message)
	}
	if err := dbg.repeatProfile(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(dbg.folder, "stop"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if state := waitFor(t, dbg, "idle"); !strings.HasPrefix(state.Message, "Stopped repeating, because run ") || !strings.HasSuffix(state.Message, "exited with code 1") {
		t.Errorf("%q", state.Message)
	}
	os.Remove(filepath.Join(dbg.folder, "stop"))
	if err := dbg.repeatProfile(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	dbg.stop()
	if state := dbg.snapshot(); state.Status != "idle" || state.Message != "Stopped" {
		t.Errorf("%+v", state)
	}
}

func TestCountCalls(t *testing.T) {
	dbg := cargoProject(t, "Cargo.toml", manifest("counted", "[lib]\nname = \"helper\"\n"), "src/lib.rs", `pub fn twice(x: u64) -> u64 { std::hint::black_box(x * 2) }
`, "src/main.rs", `use std::hint::black_box;
use std::io::Read;

fn work(n: u64) -> u64 {
    (0..n).map(|x| black_box(x * 3)).sum()
}

#[inline(always)]
fn inlined(n: u64) -> u64 {
    if n % 2 == 0 {
        return work(40_000);
    }
    work(20_000)
}

fn generic<T: Into<u64>>(x: T) -> u64 { work(x.into()) }

fn recursive(depth: u64) -> u64 {
    if depth == 0 { 0 } else { work(30_000) + recursive(depth - 1) }
}

fn looping(n: u64) -> u64 {
    let mut i = 0;
    while i < n {
        i += 1;
        if i % 3 == 0 {
            continue;
        }
        black_box(helper::twice(i));
    }
    i
}

fn main() {
    let mut input = String::new();
    std::io::stdin().read_to_string(&mut input).unwrap();
    let times: u64 = input.trim().parse().unwrap();
    let threads: Vec<_> = (0..4).map(|_| std::thread::spawn(move || (0..times).map(inlined).sum::<u64>())).collect();
    let mut sum: u64 = threads.into_iter().map(|t| t.join().unwrap()).sum();
    for _ in 0..50 {
        sum += generic(40_000u32) + generic(50_000u64);
    }
    sum += recursive(99) + looping(30_000_000);
    println!("ran {sum}");
    std::process::exit(3);
}
`)
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	binary := targets[slices.IndexFunc(targets, func(t target) bool { return t.Kind == "bin" })]
	profile := func() debugState {
		t.Helper()
		if err := dbg.startProfile("", &binary, nil); err != nil {
			t.Fatal(err)
		}
		for !dbg.snapshot().WaitingInput {
			if dbg.snapshot().Status == "idle" {
				t.Fatal(dbg.snapshot().Message)
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err := dbg.input("250", false); err != nil {
			t.Fatal(err)
		}
		if err := dbg.input("", true); err != nil {
			t.Fatal(err)
		}
		return waitFor(t, dbg, "idle")
	}
	state := profile()
	if state.Counted != 1 || strings.Contains(state.Message, "not counted") {
		t.Fatalf("%+v", state)
	}
	if n := strings.Count(state.Output, "ran "); n != 1 {
		t.Errorf("the output is there %d times: %s", n, state.Output)
	}
	root, _ := os.OpenRoot(dbg.folder)
	defer root.Close()
	check := func(path string, want map[int]uint64) {
		t.Helper()
		got := map[int]uint64{}
		for _, f := range dbg.profileOf(root, path).Functions {
			got[f.Line] = f.Calls
		}
		for line, calls := range want {
			if got[line] != calls {
				t.Errorf("%s:%d: %d calls, want %d (all: %v)", path, line, got[line], calls, got)
			}
		}
	}
	check("src/main.rs", map[int]uint64{4: 1000 + 100 + 99, 9: 1000, 16: 100, 18: 100, 22: 1, 34: 1})
	check("src/lib.rs", map[int]uint64{1: 20_000_000})

	// The program without counters is back in its place, and nothing else is left.
	file, err := elf.Open(filepath.Join(dbg.folder, "target/agd/counted"))
	if err != nil {
		t.Fatal(err)
	}
	if file.Section("__llvm_prf_cnts") != nil {
		t.Error("the program still has counters")
	}
	file.Close()
	if left, _ := filepath.Glob(filepath.Join(dbg.folder, "target/agd/*plain")); left != nil {
		t.Error(left)
	}
	if left, _ := filepath.Glob(filepath.Join(dbg.folder, "*.profraw")); left != nil {
		t.Error(left)
	}
	if state := profile(); state.Counted != 2 { // everything is built already
		t.Errorf("%+v", state)
	}
}
