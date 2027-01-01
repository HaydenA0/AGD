package main

import (
	"fmt"
	"strings"
	"testing"
)

func TestProgressText(t *testing.T) {
	for _, c := range []struct {
		slowdown, seconds float64
		want              string
	}{
		{0, 0, "Counting calls in another run. Stop keeps the times"},
		{0, 3.21, "Counting calls in another run: 3.2 s so far, the timed run took 2.0 s. Stop keeps the times"},
		{5, 0, "Counting calls in another run: about 0% done. Stop keeps the times"},
		{5, 4.2, "Counting calls in another run: about 42% done. Stop keeps the times"},
		{5, 9.99, "Counting calls in another run: about 99% done. Stop keeps the times"},
		{5, 12, "Counting calls in another run: almost done. Stop keeps the times"},
	} {
		p := progress{what: "Counting calls", timed: 2, slowdown: c.slowdown}
		if got := p.text(c.seconds); got != c.want {
			t.Errorf("%q, want %q", got, c.want)
		}
	}
}

func TestProgress(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dbg := cargoProject(t, "Cargo.toml", manifest("slow", ""), "src/main.rs", `use std::hint::black_box;
fn step(x: u64) -> u64 { black_box(x).wrapping_mul(31) ^ 7 }
fn main() {
    let n: u64 = std::env::args().nth(1).unwrap().parse().unwrap();
    println!("{}", (0..n).fold(1, |s, i| step(s ^ i)));
}
`)
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	// Returns what the status line said about the calls.
	profile := func() []string {
		t.Helper()
		changed := make(chan struct{}, 1)
		dbg.mu.Lock()
		dbg.watchers[changed] = true
		dbg.mu.Unlock()
		if err := dbg.startProfile("", &targets[0], []string{"250000000"}, ""); err != nil {
			t.Fatal(err)
		}
		var texts []string
		for range changed {
			state := dbg.snapshot()
			if strings.HasPrefix(state.Message, "Counting calls") && (len(texts) == 0 || texts[len(texts)-1] != state.Message) {
				texts = append(texts, state.Message)
			}
			if state.Status == "idle" {
				break
			}
		}
		return texts
	}
	first := strings.Join(profile(), "\n")
	if !strings.Contains(first, " s so far, the timed run took ") || strings.Contains(first, "%") {
		t.Errorf("first run:\n%s", first)
	}
	last, steps := -1, 0
	for _, text := range profile() {
		percent := 0
		if _, err := fmt.Sscanf(text, "Counting calls in another run: about %d%% done", &percent); err != nil {
			if !strings.Contains(text, "almost done") {
				t.Errorf("second run: %s", text)
			}
			continue
		}
		if percent < last {
			t.Errorf("went from %d%% to %d%%", last, percent)
		}
		last = percent
		steps++
	}
	t.Logf("%d steps, the last was %d%%", steps, last)
	if steps < 3 || last < 50 {
		t.Errorf("%d steps, the last was %d%%", steps, last)
	}
}
