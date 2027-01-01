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
	if err := dbg.startProfile("", &targets[0], []string{"60000000"}, ""); err != nil {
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
	checkTimes(t, "function", p.Functions, map[int]float64{3: 100, 11: 33, 15: 11, 21: 11, 25: 0, 28: 78})
	checkTimes(t, "line", p.Lines, map[int]float64{12: 33, 18: 11, 23: 11, 30: 33, 31: 11, 32: 11, 33: 0, 35: 22})
	// It only sleeps.
	if w := lineOf(p.Functions, 25).Waits; w == nil || w.For != "a pause" || w.Count != 1 || w.Ms < 290 || w.Ms > 400 {
		t.Errorf("idle waited %+v", w)
	}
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
	if err := dbg.startProfile("prog", nil, nil, ""); err != nil {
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
	if err := dbg.startProfile("", &targets[0], nil, ""); err != nil {
		t.Fatal(err)
	}
	if state := waitFor(t, dbg, "idle"); !strings.HasPrefix(state.Message, "Exited with code 3. Ran ") || state.CanRepeat {
		t.Errorf("short: %q", state.Message)
	}
	if err := os.WriteFile(filepath.Join(dbg.folder, "src", "main.rs"), []byte("fn main() { x }"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := dbg.startProfile("", &targets[0], nil, ""); err != nil {
		t.Fatal(err)
	}
	if state := waitFor(t, dbg, "idle"); state.Message != "Build failed" || !strings.Contains(state.Output, "cannot find value") {
		t.Errorf("broken: %q, %q", state.Message, state.Output)
	}
	if err := dbg.startProfile("missing", nil, nil, ""); err == nil {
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
	if err := dbg.startProfile("prog", nil, nil, ""); err != nil {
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
	// Every run got the input. Three more were not measured.
	log, _ := os.ReadFile(filepath.Join(dbg.folder, "runs"))
	if string(log) != strings.Repeat("x\n", runs+3) {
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
	if err := dbg.startProfile("prog", nil, nil, ""); err != nil {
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
		if err := dbg.startProfile("", &binary, nil, ""); err != nil {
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
	if state.Counted != 4 || strings.Contains(state.Message, "not counted") {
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
		// A fast function can have no samples, and then it is only in here.
		for _, f := range dbg.profileOf(root, path).Details {
			if f.IsFunction {
				got[f.Line] = f.Calls
			}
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
	if state := profile(); state.Counted != 8 { // everything is built already
		t.Errorf("%+v", state)
	}
}

const allocatingProgram = `use std::hint::black_box;

#[inline(never)]
fn names(n: usize) -> Vec<String> {
    let mut all = Vec::with_capacity(n);
    for i in 0..n {
        let name = black_box("a name of 23 characters").to_string();
        if i % 4 == 0 {
            all.push(name);
        }
    }
    all
}

fn grow(n: u32) -> usize {
    let mut list: Vec<u32> = Vec::new();
    for i in 0..n {
        list.push(black_box(i));
    }
    list.len()
}

#[inline(never)]
fn calculate(n: u64) -> u64 {
    (0..n).map(|x| black_box(x)).sum()
}

fn deep(n: u32) -> usize {
    if n == 0 { return 0; }
    black_box(Box::new(n)); deep(n - 1) + 1
}

fn main() {
    let mut total = 0;
    for _ in 0..1000 {
        total += names(4000).len();
    }
    total += calculate(200_000_000) as usize;
    total += grow(1000);
    let threads: Vec<_> = (0..4).map(|_| std::thread::spawn(|| deep(500))).collect();
    for t in threads { total += t.join().unwrap(); }
    if total == 1 {
        println!("never");
    }
    println!("{total}");
}
`

func lineOf(timings []timing, line int) timing {
	for _, t := range timings {
		if t.Line == line {
			return t
		}
	}
	return timing{}
}

func TestAllocations(t *testing.T) {
	dbg := cargoProject(t, "Cargo.toml", manifest("allocating", ""), "src/main.rs", allocatingProgram)
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := os.OpenRoot(dbg.folder)
	defer root.Close()
	profile := func() fileProfile {
		t.Helper()
		if err := dbg.startProfile("", &targets[0], nil, ""); err != nil {
			t.Fatal(err)
		}
		if state := waitFor(t, dbg, "idle"); strings.Contains(state.Message, "not counted") {
			t.Fatal(state.Message)
		}
		return dbg.profileOf(root, "src/main.rs")
	}
	p := profile()
	for line, want := range map[int]allocations{
		4:  {4_001_000, 1000 * (4000*23 + 4000*24), 0},
		15: {9, 4 * (4 + 8 + 16 + 32 + 64 + 128 + 256 + 512 + 1024), 8},
		28: {2000, 8000, 0},
	} {
		if got := lineOf(p.Functions, line).Allocations; got == nil || *got != want {
			t.Errorf("function on line %d: %+v, want %+v", line, got, want)
		}
	}
	if got := lineOf(p.Functions, 24); got.Allocations != nil || got.AllocatingMs > got.Ms/20 || got.Ms < 20 {
		t.Errorf("calculate: %+v", got)
	}
	names := lineOf(p.Functions, 4)
	if part := names.AllocatingMs / names.Ms; part < 0.4 || part > 1 {
		t.Errorf("names takes %.0f ms, and %.0f ms of it for allocations", names.Ms, names.AllocatingMs)
	}
	if got := lineOf(p.Details, 7).Allocations; got == nil || got.Count != 4_000_000 {
		t.Errorf("line 7: %+v", got)
	}
	for line, want := range map[int]lineRuns{
		5: {1000, 1000, false}, 7: {4_000_000, 4_000_000, false}, 9: {1_000_000, 1_000_000, false}, 12: {1000, 1000, false}, 18: {1000, 1000, false},
		25: {1, 200_000_000, false}, 36: {1000, 1000, false}, 43: {0, 0, false}, 45: {1, 1, false},
	} {
		if got := lineOf(p.Details, line).Runs; got == nil || *got != want {
			t.Errorf("line %d ran %+v, want %+v", line, got, want)
		}
	}
	if got := lineOf(p.Details, 14); got.Line != 0 {
		t.Errorf("an empty line has details: %+v", got)
	}

	// An allocator of its own works in the same way if it uses the system's.
	wrapped := "use std::alloc::{GlobalAlloc, Layout, System};\nstruct A;\n#[global_allocator]\nstatic ALLOCATOR: A = A;\n" +
		"unsafe impl GlobalAlloc for A {\n    unsafe fn alloc(&self, l: Layout) -> *mut u8 { System.alloc(l) }\n    unsafe fn dealloc(&self, p: *mut u8, l: Layout) { System.dealloc(p, l) }\n}\n"
	if err := os.WriteFile(filepath.Join(dbg.folder, "src/main.rs"), []byte(wrapped+allocatingProgram), 0o644); err != nil {
		t.Fatal(err)
	}
	got := lineOf(profile().Functions, 4+8)
	if got.Allocations == nil || got.Allocations.Count != 4_001_000 || got.AllocatingMs < got.Ms*0.4 {
		t.Errorf("with a wrapped allocator: %+v", got)
	}
}

func TestAllocationsC(t *testing.T) {
	dbg := build(t, "main.c", `#include <stdlib.h>
#include <string.h>
void *volatile sink;
__attribute__((noinline)) void fill(int n) {
  for (int i = 0; i < n; i++) {
    sink = malloc(100);
    free(sink);
  }
}
int main(void) {
  fill(3000000);
  sink = strdup("text");
  sink = realloc(sink, 5000);
  return 0;
}
`, "gcc", "-g", "-O2")
	if err := dbg.startProfile("prog", nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	state := waitFor(t, dbg, "idle")
	root, _ := os.OpenRoot(dbg.folder)
	defer root.Close()
	p := dbg.profileOf(root, "main.c")
	fill, main := lineOf(p.Functions, 4), lineOf(p.Functions, 10)
	if fill.Allocations == nil || *fill.Allocations != (allocations{3_000_000, 300_000_000, 0}) || fill.AllocatingMs < fill.Ms/2 {
		t.Errorf("%+v %+v", state, fill)
	}
	// Almost all samples are in the C library, which is loaded after the start.
	if fill.Percent < 80 {
		t.Errorf("fill takes %.0f%%", fill.Percent)
	}
	if main.Allocations == nil || *main.Allocations != (allocations{3_000_002, 300_005_005, 1}) {
		t.Errorf("%+v", main.Allocations)
	}
}

// Allocations that don't reach the system's allocator must not look like none.
func TestOwnAllocator(t *testing.T) {
	dbg := cargoProject(t, "Cargo.toml", manifest("own", ""), "src/main.rs", `use std::alloc::{GlobalAlloc, Layout};
use std::sync::atomic::{AtomicUsize, Ordering};
struct Bump;
static NEXT: AtomicUsize = AtomicUsize::new(0);
static mut POOL: [u128; 1 << 16] = [0; 1 << 16];
unsafe impl GlobalAlloc for Bump {
    unsafe fn alloc(&self, l: Layout) -> *mut u8 {
        (&raw mut POOL as *mut u8).add(NEXT.fetch_add((l.size() + 15) & !15, Ordering::Relaxed))
    }
    unsafe fn dealloc(&self, _: *mut u8, _: Layout) {}
}
#[global_allocator]
static ALLOCATOR: Bump = Bump;
fn main() {
    let v: Vec<String> = (0..1000).map(|i| i.to_string()).collect();
    println!("{}", v.len());
}
`)
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	if err := dbg.startProfile("", &targets[0], nil, ""); err != nil {
		t.Fatal(err)
	}
	state := waitFor(t, dbg, "idle")
	if !strings.Contains(state.Message, "allocations were not counted: this program has its own allocator") || state.Counted != 2 {
		t.Errorf("%+v", state)
	}
}

func TestDecisions(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dbg := cargoProject(t, "Cargo.toml", manifest("deciding", ""), "src/main.rs", `fn hit(n: u32) -> bool {
    for axis in 0..3 {
        if n % 10 == axis {
            return false; // "}" and return true
        }
    }
    true
}

fn computed(n: u32) -> bool {
    if n < 25 { return false; }
    n % 2 == 0
}

fn find(n: u32) -> Option<u32> {
    let big = (0..n).any(|x| { if x > 1000 { return true; } false });
    if big { return None }
    if n % 4 == 0 {
        return Some(n + 1);
    }
    None
}

fn parse(text: &str) -> Result<u32, String> {
    let n: u32 = text.parse().map_err(|_| "x".to_string())?;
    if n == 7 && text != "é{" { return Err(format!("no {n}")); }
    Ok(n)
}

fn number(n: u32) -> u32 { if n > 90 { 1 } else { 2 } }

fn main() {
    let mut sum = 0;
    for n in 0..100 {
        if hit(n) {
            sum += 1;
        } else if computed(n) {
            sum += 2;
        }
        sum += find(n).unwrap_or(0) + number(n);
        sum += parse(if n < 60 { "7" } else { "8" }).unwrap_or(0);
    }
    println!("{sum}");
}
`)
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	if err := dbg.startProfile("", &targets[0], nil, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "idle")
	root, _ := os.OpenRoot(dbg.folder)
	defer root.Close()
	details := dbg.profileOf(root, "src/main.rs").Details
	// computed gets the 30 that are not hit, of which 9 are below 25.
	for line, want := range map[int]*returned{
		1:  {"false", 30, 100, true},
		10: {"false", 9, 30, false},
		15: {"None", 75, 100, true},
		24: {"Err", 60, 100, true},
		30: nil,
		32: nil,
	} {
		if got := lineOf(details, line).Returned; (got == nil) != (want == nil) || got != nil && *got != *want {
			t.Errorf("line %d returned %+v, want %+v", line, got, want)
		}
	}
	for line, want := range map[int]condition{
		3:  {30, 270},
		11: {9, 30},
		17: {0, 100},
		18: {25, 100},
		26: {60, 100},
		35: {70, 100},
		37: {14, 30},
	} {
		if got := lineOf(details, line).Conditions; len(got) != 1 || got[0] != want {
			t.Errorf("the if on line %d: %+v, want %+v", line, got, want)
		}
	}
}

func TestBlankTexts(t *testing.T) {
	for source, want := range map[string]string{
		`a("}\"", '{', '\'', b'x') // }`:           `a("   ", ' ', '  ', b' ')     `,
		`/* a /* b */ c */ r#"x " }"# &'a str`:     `                  r#"     "# &'a str`,
		"\"é\n{\" '€' \"open":                      "\"  \n \" '   ' \"    ",
		"match c { '\\u{7d}' => 1 } // a\nif b {}": "match c { '      ' => 1 }     \nif b {}",
	} {
		if got := blankTexts(source); got != want {
			t.Errorf("%q: %q, want %q", source, got, want)
		}
	}
}
