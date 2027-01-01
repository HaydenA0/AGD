package main

import (
	"os"
	"strings"
	"testing"
)

const missingProgram = `use std::hint::black_box;

fn random(x: &mut u64) -> u64 {
    *x ^= *x << 13;
    *x ^= *x >> 7;
    *x ^= *x << 17;
    *x
}

#[inline(never)]
fn predictable(data: &[u32]) -> u64 {
    let mut sum = 0;
    for &x in data {
        if x < 1000 {
            sum = black_box(sum + 1);
        }
    }
    sum
}

#[inline(never)]
fn guess(data: &[u32]) -> u64 {
    let mut sum = 0;
    for &x in data {
        if x & 1 == 0 {
            sum = black_box(sum + 1);
        }
    }
    sum
}

#[inline(never)]
fn chase(next: &[u32], steps: usize) -> u32 {
    let mut at = 0;
    for _ in 0..steps {
        at = next[at as usize];
    }
    at
}

fn main() {
    let mut x = 88172645463325252;
    let data: Vec<u32> = (0..1 << 20).map(|_| random(&mut x) as u32 >> 8 | 4096).collect();
    let mut sum = 0;
    for _ in 0..100 {
        sum += predictable(&data) + guess(&data);
    }
    // One cycle through 128 MB, in a random order
    let mut next: Vec<u32> = (0..1 << 25).collect();
    for i in (1..next.len()).rev() {
        next.swap(i, random(&mut x) as usize % i);
    }
    println!("{}", sum + chase(&next, 5_000_000) as u64);
}
`

func TestMisses(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dbg := cargoProject(t, "Cargo.toml", manifest("missing", ""), "src/main.rs", missingProgram)
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	if err := dbg.startProfile("", &targets[0], nil, ""); err != nil {
		t.Fatal(err)
	}
	state := waitFor(t, dbg, "idle")
	if strings.Contains(state.Message, errNoCounters.Error()) {
		t.Skip(state.Message)
	}
	root, _ := os.OpenRoot(dbg.folder)
	defer root.Close()
	p := dbg.profileOf(root, "src/main.rs")
	near := func(what string, got, want float64) {
		t.Helper()
		if got < 0.75*want || got > 1.3*want {
			t.Errorf("%s: %.3g, want about %.3g", what, got, want)
		}
	}
	of := func(line int) *misses {
		t.Helper()
		m := lineOf(p.Details, line).Misses
		if m == nil {
			t.Fatalf("line %d has none: %+v", line, p.Details)
		}
		return m
	}
	const tests = 100 << 20
	// The sign of random numbers can't be guessed, that of equal ones can.
	guess, predictable, chase := of(22), of(11), of(33)
	near("wrong guesses", guess.Mispredicted, tests/2)
	near("wrong guesses on the line", of(25).Mispredicted, tests/2)
	near("branches", guess.Branches, 2*tests)
	if !guess.BranchesMatter || guess.MemoryMatters || !of(25).BranchesMatter || guess.LostMs < 50 || guess.LostMs > 1000 {
		t.Errorf("guess: %+v", guess)
	}
	if predictable.Mispredicted > tests/50 || predictable.BranchesMatter || predictable.MemoryMatters {
		t.Errorf("predictable: %+v", predictable)
	}
	near("loads from RAM", chase.Memory, 5_000_000)
	if !chase.MemoryMatters || chase.BranchesMatter || !of(36).MemoryMatters {
		t.Errorf("chase: %+v", chase)
	}
	if line := lineOf(p.Lines, 36); line.Misses == nil {
		t.Error("the line with the loads is not shown")
	}
	for _, f := range dbg.hotspots(root).Functions {
		if f.Name == "guess" && (f.Misses == nil || !f.Misses.BranchesMatter) {
			t.Errorf("%+v", f)
		}
	}
}
