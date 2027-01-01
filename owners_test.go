package main

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The limits must not hide the owner, or the variables after a large one.
func TestOwnersOfMuch(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.rs", `use std::rc::Rc;
fn deep(n: u32, list: &Vec<Rc<u32>>) -> usize {
    if n > 0 { return deep(n - 1, list) + 1; }
    list.len()
}
fn main() {
    let list: Vec<Rc<u32>> = (0..5000).map(Rc::new).collect(); let small = vec![1u8];
    println!("{} {}", small.len(), deep(100, &list));
}
`, "rustc", "-g", "-A", "warnings")
	if err := dbg.start("prog", map[string][]int{"main.rs": {4, 8}}, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	owners, err := dbg.owners()
	if err != nil || !slices.ContainsFunc(owners, func(o ownership) bool { return o.Key == "Local/small" && o.Role == "owner" }) {
		t.Errorf("small is not an owner: %v, %v", owners, err)
	}
	if err := dbg.resume("continue", "", 0); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	owners, err = dbg.owners()
	if err != nil || len(owners) != 1 || owners[0].Owner != "list in main" {
		t.Errorf("in deep: %v, %v", owners, err)
	}
}

func TestOwners(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.rs", `use std::{cell::RefCell, collections::HashMap, rc::{Rc, Weak}, sync::Arc};
struct Shape<'a> { name: &'a str, sides: Vec<String>, shared: Rc<u32> }
enum Either { Text(String), Number(u64) }
fn grow(count: &mut usize, words: &[String], own: Vec<u8>, plain: u32) {
    *count += words.len() + own.len() + plain as usize;
}
fn main() {
    let words = vec![String::from("one"), String::from("two")];
    let first = &words[0]; let text: &str = &words[1][1..]; let literal = "literal";
    let mut count = 3usize; let bytes = vec![1u8];
    grow(&mut count, &words, bytes, 1);
    let shared = Rc::new(7u32); let weak: Weak<u32> = Rc::downgrade(&shared);
    let second = shared.clone(); let inside: &u32 = &shared; let arc = Arc::new(RefCell::new(vec![1u8]));
    let shape = Shape { name: &words[0], sides: vec!["a".into()], shared: shared.clone() };
    let maybe = Some(Box::new(5u32)); let none: Option<Box<u32>> = None; let either = Either::Text("t".into()); let number = Either::Number(1);
    let mut map = HashMap::new(); map.insert(1u8, &words); let iter = words.iter(); let cell = arc.borrow_mut();
    let boxed: Box<dyn Fn() -> usize> = Box::new(move || count); let slice: Box<[u32]> = vec![1, 2].into(); let in_slice = &slice[1];
    println!("here");
    drop(cell); let moved = words.clone(); let taken = moved;
    println!("{}", taken.len());
    drop(second); let mut early = Vec::new(); let late = vec![1u64]; println!("{}", early.len());
    early = late;
    println!("{} {}", early.len(), shared);
    let _ = (first, text, literal, weak, inside, shape.name, &shape.sides, &shape.shared, maybe, none, either, number, map, iter, boxed, in_slice);
}
`, "rustc", "-g", "-A", "warnings")
	if err := dbg.start("prog", map[string][]int{"main.rs": {5, 18, 20, 22, 23}}, false); err != nil {
		t.Fatal(err)
	}
	check := func(want ...string) {
		t.Helper()
		waitFor(t, dbg, "stopped")
		owners, err := dbg.owners()
		if err != nil {
			t.Fatal(err)
		}
		groups := map[string]string{}
		for _, o := range owners {
			if name, direct := strings.CutPrefix(o.Key, "Local/"); direct && groups[o.Group] == "" && (o.Role == "owner" || o.Role == "shared") {
				groups[o.Group] = name
			}
		}
		got := map[string]string{}
		for _, o := range owners {
			text := o.Role
			if o.Owner != "" {
				text += " " + o.Owner
			}
			if o.Strong > 0 {
				text += fmt.Sprintf(" %d+%d of %s", o.Strong, o.Weak, groups[o.Group])
			}
			got[strings.TrimPrefix(o.Key, "Local/")] = text
		}
		for _, line := range want {
			name, text, _ := strings.Cut(line, ": ")
			if got[name] != text {
				t.Errorf("%s: %q, want %q", name, got[name], text)
			}
		}
		if t.Failed() {
			t.Logf("all: %v", got)
		}
		if err := dbg.resume("continue", "", 0); err != nil {
			t.Fatal(err)
		}
	}
	check("count: borrowMut count in main", "words: borrow words in main", "own: owner", "plain: ")
	check("words: owner", "first: borrow words", "text: borrow words", "literal: borrow static data",
		"count: ", "bytes: moved own in grow", "shared: shared 3+1 of second", "second: shared 3+1 of second", "weak: weak 3+1 of second", "inside: borrow shared",
		"arc: shared 1+0 of arc", "shape: owner", "shape/name: borrow words", "shape/shared: shared 3+1 of second",
		"maybe: owner", "none: ", "either: owner", "number: ", "map: owner", "map/[0]/1: borrow words", "iter: borrow words",
		"cell: borrowMut arc", "boxed: owner", "slice: owner", "in_slice: borrow slice")
	check("moved: moved taken", "taken: owner", "words: owner")
	check("late: owner", "early: ")
	check("shared: shared 2+1 of second", "late: moved early", "early: owner")
}
