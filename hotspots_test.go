package main

import (
	"os"
	"path/filepath"
	"testing"
)

const hotProgram = `use std::hint::black_box;

#[inline(never)]
fn leaf(n: u64) -> u64 {
    let mut sum = 0u64;
    for i in 0..n { sum = sum.wrapping_add(black_box(i)); }
    sum
}

#[inline(never)]
fn left(n: u64) -> u64 { leaf(n * 3) + 1 }

#[inline(never)]
fn right(n: u64) -> u64 { leaf(n) + 1 }

#[inline(never)]
fn closures(n: u64) -> u64 {
    (0..n).map(|x| black_box(x) ^ 1).sum()
}

fn main() {
    println!("{}", left(50_000_000) + right(50_000_000) + closures(50_000_000));
}
`

func TestHotspots(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dbg := cargoProject(t, "Cargo.toml", manifest("hot", ""), "src/main.rs", hotProgram)
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := os.OpenRoot(dbg.folder)
	defer root.Close()
	if got := dbg.hotspots(root); got.Functions == nil || len(got.Functions) != 0 {
		t.Errorf("without a profile: %+v", got)
	}
	if err := dbg.startProfile("", &targets[0], nil, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "idle")
	got := dbg.hotspots(root).Functions
	if len(got) < 2 || got[0].Name != "leaf" || got[1].Name != "closures" {
		t.Fatalf("%+v", got)
	}
	leaf := got[0]
	if leaf.Line != 4 || leaf.At != 6 || leaf.Calls != 2 || leaf.Percent < 60 || leaf.Percent > 92 {
		t.Errorf("%+v", leaf)
	}
	// The way over left takes three times as long as the one over right.
	if len(leaf.Callers) != 2 || leaf.Callers[0] != (codeCaller{"src/main.rs", "main", 21, 22}) || leaf.Callers[1] != (codeCaller{"src/main.rs", "left", 11, 11}) {
		t.Errorf("%+v", leaf.Callers)
	}
	// main and left only wait for others.
	for _, f := range got {
		if (f.Name == "main" || f.Name == "left") && f.Percent > 3 {
			t.Errorf("%+v", f)
		}
	}
	if err := os.WriteFile(filepath.Join(dbg.folder, "src/main.rs"), []byte("// one\n// two\n"+hotProgram), 0o644); err != nil {
		t.Fatal(err)
	}
	if leaf = dbg.hotspots(root).Functions[0]; leaf.Line != 6 || leaf.At != 8 || leaf.Callers[0].At != 24 {
		t.Errorf("after an edit: %+v", leaf)
	}
}
