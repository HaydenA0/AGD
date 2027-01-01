package main

import (
	"net/url"
	"os"
	"testing"
	"time"
)

const threadedProgram = `use std::sync::Mutex;
use std::thread;
use std::time::{Duration, Instant};

fn spin(ms: u64) {
    let start = Instant::now();
    while start.elapsed() < Duration::from_millis(ms) { std::hint::black_box(0); }
}

#[inline(never)]
fn short() {
    spin(100);
}

#[inline(never)]
fn long() {
    spin(400);
}

#[inline(never)]
fn locked(lock: &Mutex<u32>) {
    let mut n = lock.lock().unwrap();
    *n += 1;
    spin(150);
}

fn main() {
    let lock = Mutex::new(0);
    thread::scope(|s| {
        s.spawn(short);
        thread::Builder::new().name("slow one".into()).spawn_scoped(s, long).unwrap();
        for _ in 0..2 {
            s.spawn(|| locked(&lock));
        }
    });
    println!("{}", lock.lock().unwrap());
}
`

func TestThreads(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dbg := cargoProject(t, "Cargo.toml", manifest("threaded", ""), "src/main.rs", threadedProgram)
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	if err := dbg.startProfile("", &targets[0], nil, ""); err != nil {
		t.Fatal(err)
	}
	t.Log(waitFor(t, dbg, "idle").Message)
	root, _ := os.OpenRoot(dbg.folder)
	defer root.Close()
	p := dbg.threadPicture()
	if len(p.Threads) != 5 || p.Hidden != 0 || len(p.Busy) != timeBuckets {
		t.Fatalf("got %d threads, %d hidden", len(p.Threads), p.Hidden)
	}
	near := func(what string, got, want float64) {
		t.Helper()
		if got < want*0.8-10 || got > want*1.5+20 {
			t.Errorf("%s is %.0f ms, want about %.0f", what, got, want)
		}
	}
	// The two with the lock come in any order.
	first, second := p.Threads[3], p.Threads[4]
	if first.LockedMs > second.LockedMs {
		first, second = second, first
	}
	for _, want := range []struct {
		one                    drawnThread
		busy, locked, finished float64
	}{
		{p.Threads[0], 0, 0, 400}, {p.Threads[1], 100, 0, 100}, {p.Threads[2], 400, 0, 400},
		{first, 150, 0, 150}, {second, 150, 150, 300},
	} {
		near(want.one.Name+" busy", want.one.BusyMs, want.busy)
		near(want.one.Name+" locked", want.one.LockedMs, want.locked)
		near(want.one.Name+" finished", want.one.FinishedMs, want.finished)
	}
	if p.Threads[0].Name != "main" || p.Threads[2].Name != "slow one" || p.Threads[1].Name != "thread 2" {
		t.Errorf("names are %s, %s and %s", p.Threads[0].Name, p.Threads[1].Name, p.Threads[2].Name)
	}
	onCores := 0.0
	for _, c := range p.Cores {
		onCores += c.BusyMs
	}
	near("time on all cores", onCores, 800)

	if g := p.Gains; len(g.Lost) == 0 || g.Busy < 1.5 || g.Busy > 2.5 {
		t.Errorf("wrong gains: %+v", g)
	} else {
		sum := g.BestMs
		for _, l := range g.Lost {
			sum += l.Ms
		}
		if sum > p.Ms*1.001 || sum < p.Ms*0.85 { // without the small ones
			t.Errorf("the gains are %.0f of %.0f ms", sum, p.Ms)
		}
	}

	function := func(name string, s selection) *timing {
		for _, f := range dbg.profileOf(root, "src/main.rs", s).Functions {
			if f.Name == name {
				return &f
			}
		}
		return nil
	}
	slow := selection{thread: 2, core: -1, to: everything.to}
	if f := function("long", slow); f == nil {
		t.Error("the slow thread didn't run long()")
	} else {
		near("long()", f.Ms, 400)
		if f.Calls != 0 || f.Allocations != nil {
			t.Error("the counts are those of all threads")
		}
	}
	if function("short", slow) != nil || function("locked", slow) != nil {
		t.Error("the slow thread has the functions of others")
	}
	if f := function("locked", selection{thread: second.Index, core: -1, to: everything.to}); f == nil || f.Waits == nil {
		t.Error("the thread that waited has no wait")
	} else {
		near("the wait", f.Waits.Ms, 150)
	}
	if f := function("locked", selection{thread: first.Index, core: -1, to: everything.to}); f == nil || f.Waits != nil && f.Waits.Shown {
		t.Error("the other one waited")
	}
	slow.from, slow.to = 100*time.Millisecond, 200*time.Millisecond
	if f := function("long", slow); f == nil {
		t.Error("long() didn't run in the stretch")
	} else {
		near("long() in the stretch", f.Ms, 100)
	}
	if f := function("locked", selection{-1, -1, 350 * time.Millisecond, 390 * time.Millisecond}); f != nil {
		t.Error("locked() ran after both were finished")
	}
	if f := function("spin", everything); f == nil || len(f.Threads) != 4 {
		t.Errorf("spin() is %+v, want the parts of 4 threads", f)
	}
	if place, err := dbg.lineAt(root, slow, 150*time.Millisecond); err != nil || place.Path != "src/main.rs" || place.Name != "spin" {
		t.Errorf("the line is %+v, %v", place, err)
	}
	if h := dbg.hotspots(root, slow); len(h.Functions) == 0 || h.Functions[0].Name != "spin" || h.Functions[0].Percent < 99 {
		t.Errorf("the hottest are %+v", h.Functions)
	}
}

func TestSelectionOf(t *testing.T) {
	for query, want := range map[string]selection{
		"":                          everything,
		"thread=2":                  {2, -1, 0, everything.to},
		"core=0&from=1.5&to=3":      {-1, 0, 1500 * time.Microsecond, 3 * time.Millisecond},
		"thread=-1&from=NaN&to=Inf": everything,
		"thread=x&to=1e300":         everything,
	} {
		values, err := url.ParseQuery(query)
		if err != nil {
			t.Fatal(err)
		}
		if got := selectionOf(values); got != want {
			t.Errorf("%q is %+v, want %+v", query, got, want)
		}
	}
}
