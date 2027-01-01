package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const rustTypesSource = `use std::collections::{HashMap,BTreeMap,HashSet,VecDeque}; use std::rc::Rc; use std::sync::{Arc,Mutex}; use std::cell::RefCell;
mod inner { #[derive(Clone)] pub struct Point { pub x: u64, pub y: usize, pub z: i64, pub w: isize, pub f: f32 } pub enum E { A, B(u64, usize), C { n: isize } } pub struct G<T> { pub v: T } pub struct T(pub usize, pub u64); }
use inner::*;
fn go(a: usize, b: u64, s: &str, sl: &[u64], mu: &mut usize) {
    let i8_ = 1i8; let u8_ = 2u8; let i16_ = 3i16; let u16_ = 1u16; let i32_ = 1i32; let u32_ = 2u32; let i64_ = 1i64; let isize_ = 1isize; let i128_ = 1i128; let u128_ = 1u128;
    let f32_ = 1f32; let f64_ = 1f64; let c = 'x'; let bo = true; let unit = ();
    let arr = [1usize, 2]; let arr2 = [[1.5f64; 2]; 3]; let v = vec![1u64]; let vu = vec![1usize, 2]; let tup = (1usize, 2u64, 'c');
    let p = Point { x: 1, y: 2, z: 3, w: 4, f: 1.0 }; let e = E::B(1, 2); let e2 = E::C { n: 4 }; let e0 = E::A; let g = G { v: 7usize }; let t = T(1, 2);
    let bx = Box::new(5usize); let bp = Box::new(p.clone()); let rc = Rc::new(6u64); let am = Arc::new(Mutex::new(1usize)); let rf = Rc::new(RefCell::new(vec![1u8]));
    let o = Some(3usize); let n: Option<u64> = None; let os = Some(String::from("a")); let r: Result<usize, String> = Ok(1);
    let mut h: HashMap<String, usize> = HashMap::new(); h.insert("k".into(), 1); let mut bt = BTreeMap::new(); bt.insert(1u64, 2usize); let hs: HashSet<u64> = HashSet::new(); let vd: VecDeque<usize> = VecDeque::new();
    let st = String::from("s"); let raw = &p as *const Point; let dy: Box<dyn Fn(usize) -> usize> = Box::new(|x| x + 1); let fp: fn(usize) -> u64 = |x| x as u64; let cl = |x: usize| x + a; let rs = &vu[..]; let sh = { let a = 1u64; a };
    let twice = 1u64; let twice = twice as usize;
    println!("{a}{b}{s}{}", sl.len());
    let _ = (i8_,u8_,i16_,u16_,i32_,u32_,i64_,isize_,i128_,u128_,f32_,f64_,c,bo,unit,arr,arr2,&v,&vu,tup); let _ = (&e,&e2,&e0,&g,&t,&bx,&bp,&rc,&am,&rf,&o,&n,&os,&r,&h,&bt,&hs,&vd,&st,raw,&dy,fp,cl(1),rs,mu,sh);
}
fn main() { let mut m = 1usize; go(1, 2, "s", &[1, 2], &mut m); }
`

func TestRustTypes(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.rs", rustTypesSource, "rustc", "-g", "-A", "warnings")
	if err := dbg.start("prog", map[string][]int{"main.rs": {14}}, false); err != nil {
		t.Fatal(err)
	}
	state := waitFor(t, dbg, "stopped")
	got := map[string]string{}
	var show func(ref int, path string, depth int)
	show = func(ref int, path string, depth int) {
		variables, err := dbg.variables(ref)
		if err != nil {
			t.Fatal(path, err)
		}
		for _, v := range variables {
			name := path + v.Name
			if old, ok := got[name]; ok {
				got[name] = old + " then " + v.RustType
			} else {
				got[name] = v.RustType
			}
			if depth < 2 && v.Ref != 0 {
				show(v.Ref, name+" ", depth+1)
			}
		}
	}
	show(state.Scopes[0].Ref, "", 0)
	if testing.Verbose() {
		for name, kind := range got {
			if !strings.Contains(name, "[raw]") && strings.Count(name, " ") < 2 {
				fmt.Printf("%-20s %s\n", name, kind)
			}
		}
	}
	for name, want := range map[string]string{
		"a": "usize", "b": "u64", "s": "&str", "sl": "&[u64]", "sl [0]": "u64", "mu": "&mut usize",
		"i8_": "i8", "u8_": "u8", "i16_": "i16", "u16_": "u16", "i32_": "i32", "u32_": "u32", "i64_": "i64", "isize_": "isize",
		"i128_": "i128", "u128_": "u128", "f32_": "f32", "f64_": "f64", "c": "char", "bo": "bool", "unit": "()",
		"arr": "[usize; 2]", "arr [0]": "usize", "arr2": "[[f64; 2]; 3]", "arr2 [0]": "[f64; 2]", "arr2 [0] [1]": "f64",
		"v": "Vec<u64>", "v [0]": "u64", "vu": "Vec<usize>", "tup": "(usize, u64, char)", "tup 0": "usize", "tup 1": "u64",
		"p": "Point", "p x": "u64", "p y": "usize", "p z": "i64", "p w": "isize", "p f": "f32",
		"e": "E", "e 0": "u64", "e 1": "usize", "e2 n": "isize", "g": "G<usize>", "g v": "usize", "t 0": "usize", "t 1": "u64",
		"bx": "Box<usize>", "bp": "Box<Point>", "bp *bp": "Point", "bp *bp y": "usize", "rc": "Rc<u64>", "rc value": "u64",
		"am": "Arc<Mutex<usize>>", "am data": "Mutex<usize>", "rf": "Rc<RefCell<Vec<u8>>>",
		"o": "Option<usize>", "o 0": "usize", "n": "Option<u64>", "os": "Option<String>", "os 0": "String", "r": "Result<usize, String>", "r 0": "usize",
		"h": "HashMap<String, usize>", "h [0]": "(String, usize)", "bt": "BTreeMap<u64, usize>", "hs": "HashSet<u64>", "vd": "VecDeque<usize>",
		"st": "String", "st [0]": "u8", "raw": "*const Point", "dy": "Box<dyn Fn(usize) -> usize>", "fp": "fn(usize) -> u64", "cl": "closure",
		"rs": "&[usize]", "rs [0]": "usize", "sh": "u64",
	} {
		if got[name] != want {
			t.Errorf("%s: %q, want %q", name, got[name], want)
		}
	}
	for path, want := range map[string]string{"p.y": "usize", "tup.1": "u64", "a": "usize", "arr[1]": "usize", "twice": "usize", "*mu": "usize"} {
		if v, err := dbg.lookup(path); err != nil || v.RustType != want {
			t.Errorf("lookup %s: %q, want %q (%v)", path, v.RustType, want, err)
		}
	}
	if e, err := dbg.elements("mu", 1); err != nil || len(e) != 1 || e[0].RustType != "usize" {
		t.Errorf("elements of mu: %+v, %v", e, err)
	}
	t.Log("twice:", got["twice"])
}

// LLDB drops one of two types that look the same to it.
func TestSimilarRustTypes(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.rs", `use std::collections::HashMap;
struct Both { a: Vec<u64>, b: Vec<usize>, c: Vec<i64>, d: Vec<isize> }
fn main() {
    let both = Both { a: vec![1], b: vec![2, 3], c: vec![-4], d: vec![-5, 6] };
    let some = Some(vec![7usize]); let reference = &both.b;
    let mut map: HashMap<u8, Vec<usize>> = HashMap::new(); map.insert(1, vec![8]);
    println!("{:?} {:?} {:?} {:?} {:?} {:?} {:?}", both.a, both.b, both.c, both.d, some, reference, map);
}
`, "rustc", "-g", "-A", "warnings")
	program := filepath.Join(dbg.folder, "prog")
	// A path that needs quoting
	odd := filepath.Join(dbg.folder, `it's "a" \ é`)
	if err := os.Rename(program, odd); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(odd)
	if err := dbg.start(odd, map[string][]int{"main.rs": {7}}, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	for path, want := range map[string]string{
		"both.a": "size=1 Vec<u64> [0]=1 u64", "both.b": "size=2 Vec<usize> [0]=2 usize",
		"both.c": "size=1 Vec<i64> [0]=-4 i64", "both.d": "size=2 Vec<isize> [0]=-5 isize",
		"some": "Some(size=1) Option<Vec<usize>> 0=size=1 Vec<usize>", "reference": "size=2 &Vec<usize> [0]=2 usize",
		"map": "size=1 HashMap<u8, Vec<usize>> [0]=(1, size=1) (u8, Vec<usize>)",
	} {
		v, err := dbg.lookup(path)
		if err != nil {
			t.Errorf("%s: %v", path, err)
			continue
		}
		children, err := dbg.variables(v.Ref)
		if err != nil || len(children) == 0 {
			t.Errorf("%s: children %v, %v", path, children, err)
			continue
		}
		c := children[0]
		if got := fmt.Sprintf("%s %s %s=%s %s", v.Value, v.RustType, c.Name, c.Value, c.RustType); got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
	dbg.stop()
	if after, _ := os.ReadFile(odd); !bytes.Equal(before, after) {
		t.Error("the program's file was changed")
	}
}

func TestShortRustType(t *testing.T) {
	for full, want := range map[string]string{
		"alloc::vec::Vec<shapes::shape::Shape, alloc::alloc::Global>":                                                      "Vec<Shape>",
		"&mut core::option::Option<&str>":                                                                                  "&mut Option<&str>",
		"alloc::boxed::Box<(dyn core::ops::function::Fn<(usize,), Output=()> + core::marker::Send), alloc::alloc::Global>": "Box<(dyn Fn(usize,) + Send)>",
		"main::go::{closure_env#2}":                                                                                        "closure",
		"[u64; 3]":                                                                                                         "[u64; 3]",
	} {
		if got := shortRustType(full); got != want {
			t.Errorf("%s: %q, want %q", full, got, want)
		}
	}
}
