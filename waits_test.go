package main

import (
	"os"
	"testing"
	"time"
)

const waitingProgram = `use std::sync::{mpsc, Arc, Condvar, Mutex, RwLock};
use std::thread;
use std::time::{Duration, Instant};

fn spin(ms: u64) {
    let start = Instant::now();
    while start.elapsed() < Duration::from_millis(ms) { std::hint::black_box(0); }
}

#[inline(never)]
fn flush(db: &Mutex<u64>) {
    let mut db = db.lock().unwrap();
    *db += 1;
    spin(100);
} // the lock is released here

#[inline(never)]
fn quick(db: &Mutex<u64>) -> u64 {
    let db = db.lock().unwrap();
    *db
}

#[inline(never)]
fn produce(to: mpsc::Sender<u64>) {
    spin(60);
    to.send(5).unwrap();
}

#[inline(never)]
fn rename(names: &RwLock<u64>) {
    let mut names = names.write().unwrap();
    spin(40);
    *names += 1;
}

#[inline(never)]
fn open(gate: &(Mutex<bool>, Condvar)) {
    spin(30);
    *gate.0.lock().unwrap() = true;
    gate.1.notify_all();
}

fn main() {
    let db = Arc::new(Mutex::new(0));
    let writer = { let db = db.clone(); thread::spawn(move || flush(&db)) };
    thread::sleep(Duration::from_millis(20));
    thread::scope(|s| {
        for _ in 0..3 {
            s.spawn(|| quick(&db));
        }
    });
    writer.join().unwrap();

    let (to, from) = mpsc::channel();
    let producer = thread::spawn(move || produce(to));
    let got = from.recv().unwrap();
    producer.join().unwrap();

    let names = RwLock::new(got);
    thread::scope(|s| {
        s.spawn(|| rename(&names));
        thread::sleep(Duration::from_millis(10));
        println!("{}", names.read().unwrap());
    });

    let gate = (Mutex::new(false), Condvar::new());
    thread::scope(|s| {
        s.spawn(|| open(&gate));
        let mut ready = gate.0.lock().unwrap();
        while !*ready {
            ready = gate.1.wait(ready).unwrap();
        }
    });
}
`

func TestWaits(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dbg := cargoProject(t, "Cargo.toml", manifest("waiting", ""), "src/main.rs", waitingProgram)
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
	type want struct {
		reason  string
		ms      float64
		threads int
		by      int // the line that ended it, or 0
	}
	wants := map[int]want{
		19: {"a lock", 240, 3, 15},
		46: {"a pause", 20, 1, 0},
		47: {"a thread", 80, 1, 0},
		56: {"a message", 60, 1, 26},
		63: {"a lock", 30, 1, 34},
		71: {"a signal", 30, 1, 40},
	}
	got := dbg.hotspots(root)
	if !got.Threads || len(got.Waits) < len(wants) || got.Waits[0].At != 19 || got.Waits[1].For != "a lock" {
		t.Errorf("%+v", got.Waits)
	}
	for _, w := range got.Waits {
		want, ok := wants[w.At]
		if !ok {
			continue
		}
		delete(wants, w.At)
		by := append(w.Holders, w.Wakers...)
		if w.For != want.reason || w.Ms < 0.7*want.ms || w.Ms > 1.6*want.ms || w.Threads != want.threads || (want.by == 0) != (len(by) == 0) || want.by > 0 && (by[0].At != want.by || by[0].Percent < 90) {
			t.Errorf("line %d: %+v, want %+v", w.At, w, want)
		}
	}
	if len(wants) > 0 {
		t.Errorf("missing: %+v", wants)
	}
	profile := dbg.profileOf(root, "src/main.rs")
	for line, blocked := range map[int]float64{11: 240, 30: 30} { // flush and rename
		if w := lineOf(profile.Functions, line).Waits; w == nil || !w.Shown || w.Count != 0 || w.BlockedMs < 0.7*blocked || w.BlockedMs > 1.6*blocked {
			t.Errorf("line %d: %+v", line, w)
		}
	}
	if w := lineOf(profile.Lines, 19).Waits; w == nil || !w.Shown || w.Count != 3 {
		t.Errorf("the line with the lock: %+v", w)
	}
}

func TestWaitsC(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dbg := build(t, "main.c", `#include <pthread.h>
#include <stdio.h>
#include <unistd.h>
pthread_mutex_t lock = PTHREAD_MUTEX_INITIALIZER;
pthread_cond_t ready = PTHREAD_COND_INITIALIZER;
int done;
void *slow(void *x) {
  pthread_mutex_lock(&lock);
  usleep(80000);
  done = 1;
  pthread_cond_signal(&ready);
  pthread_mutex_unlock(&lock);
  return x;
}
int main(void) {
  pthread_t t;
  pthread_create(&t, NULL, slow, NULL);
  usleep(20000);
  pthread_mutex_lock(&lock);
  while (!done) pthread_cond_wait(&ready, &lock);
  pthread_mutex_unlock(&lock);
  pthread_join(t, NULL);
  puts("end");
}
`, "cc", "-g", "-O2", "-pthread")
	if err := dbg.startProfile("prog", nil, nil, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "idle")
	root, _ := os.OpenRoot(dbg.folder)
	defer root.Close()
	waits := dbg.hotspots(root).Waits
	if len(waits) == 0 || waits[0].At != 19 || waits[0].For != "a lock" || waits[0].Ms < 40 || waits[0].Ms > 90 || len(waits[0].Holders) != 1 || waits[0].Holders[0].Name != "slow" || waits[0].Holders[0].At != 12 {
		t.Errorf("%+v\n%+v", waits, dbg.snapshot())
	}
}

// A thread that waits while others take turns with the lock.
func TestWaitsManyHolders(t *testing.T) {
	stacks := map[uint32]recordedStack{1: {callers: []uint64{1}}, 2: {callers: []uint64{2}}, 3: {callers: []uint64{3}}}
	places := &codePlaces{folder: "/p", inFolder: map[string]string{}, locations: map[uint64]codeLocation{}, places: map[string]map[uint64][]sourcePlace{"x": {}}}
	for i, name := range []string{"waiter", "a", "b"} {
		address := uint64(i + 1)
		places.locations[address] = codeLocation{"x", address}
		places.places["x"][address] = []sourcePlace{{"/p/m.c", 10*i + 5, function{name, "/p/m.c", 10*i + 1}}}
	}
	ms := func(n uint64) uint64 { return n * 1e6 }
	const lock = 64
	events := []waitEvent{
		{ms(50), 0, lock, 2, 2, waitWake}, // out of order, as threads race for the next entry
		{ms(10), ms(100), lock, 1, 1, waitMutex},
		{ms(30), 0, lock, 3, 3, waitWake},
		{ms(5), 0, lock, 2, 2, waitWake},         // before
		{ms(60), 0, 128, 3, 3, waitWake},         // another lock
		{ms(99), 0, lock, 3, 3, waitWake},        // the end of the wait
		{ms(101), 0, lock, 2, 2, waitWake},       // after
		{ms(200), ms(210), 256, 1, 4, waitMutex}, // nobody is known
	}
	got := addWaits(places, stacks, events, time.Second, nil)
	w := got.lines[sourceLine{"m.c", 5}]
	if w.Ms != 100 || w.Count != 2 || w.Threads != 2 || len(w.Holders) != 2 || w.Holders[0].Name != "b" || w.Holders[0].Ms != 70 || w.Holders[0].Percent != 70 || w.Holders[1].Ms != 20 {
		t.Errorf("%+v", w)
	}
	if blocked := got.functions[sourceLine{"m.c", 21}].BlockedMs; blocked != 70 {
		t.Errorf("b made others wait %v ms", blocked)
	}
}
