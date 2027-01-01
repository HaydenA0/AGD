package main

import (
	"encoding/binary"
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

type mapVariable struct {
	Address    uint64
	Size, Type int
	Name, Text string
	Unset      bool
}

type mapData struct {
	Calls []struct {
		Name       string
		Line       int
		Start, End uint64
		New        bool
		Variables  []mapVariable
	}
	Globals  []mapVariable
	Segments [][2]uint64
	Blocks   struct {
		Address                             []uint64
		Size, Flags, Type, Allocated, Freed []int
	}
	Types []struct {
		Name   string
		Size   int
		Fields [][]any
	}
	Places  []place
	Changes [][]any
	Tracked bool
}

const (
	mapFreed   = 1
	mapNew     = 2
	mapChanged = 4
)

func getMap(t *testing.T, dbg *debugger) mapData {
	t.Helper()
	data, err := dbg.memoryMap()
	if err != nil {
		t.Fatal(err)
	}
	var m mapData
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m mapData) variable(t *testing.T, call int, name string) mapVariable {
	t.Helper()
	for _, v := range m.Calls[call].Variables {
		if v.Name == name {
			return v
		}
	}
	t.Fatalf("no %s in %+v", name, m.Calls[call])
	return mapVariable{}
}

func (m mapData) typeName(i int) string {
	if i < 0 {
		return ""
	}
	return m.Types[i].Name
}

func readWord(t *testing.T, dbg *debugger, address uint64) uint64 {
	t.Helper()
	data, err := dbg.readMemory(address, 8)
	if err != nil || len(data) != 8 {
		t.Fatalf("%d bytes, %v", len(data), err)
	}
	return binary.LittleEndian.Uint64(data)
}

// block returns the index of the block that the variable points to.
func (m mapData) block(t *testing.T, dbg *debugger, v mapVariable) int {
	t.Helper()
	i := slices.Index(m.Blocks.Address, readWord(t, dbg, v.Address))
	if i < 0 {
		t.Fatalf("%s points to no block", v.Name)
	}
	return i
}

const mapSource = `#include <stdio.h>
#include <stdlib.h>
struct node { int value; struct node *next; };
struct mixed { char letter; double number; char name[8]; unsigned a : 3, b : 7; union { int i; float f; } u; short grid[2][2]; };
int counter = 7;
struct node *shared;
int leaf(int depth) {
    int local = depth;
    return local + 1;
}
int main(void) {
    struct mixed mixed = {'x', 2.5, "hello", 1, 2, {3}, {{1, 2}, {3, 4}}};
    struct node *list = malloc(sizeof *list);
    list->value = 40;
    list->next = malloc(sizeof *list);
    list->next->value = 50;
    list->next->next = 0;
    int *numbers = malloc(5 * sizeof(int));
    for (int i = 0; i < 5; i++) numbers[i] = i;
    char *big = malloc(1 << 20);
    void *hidden = malloc(100);
    numbers[2] = 99;
    struct node *extra = malloc(sizeof *extra);
    counter = leaf(1);
    free(list->next);
    shared = list;
    return 0;
}
`

func TestMap(t *testing.T) {
	for _, track := range []bool{false, true} {
		name := "untracked"
		if track {
			name = "tracked"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			testMap(t, track)
		})
	}
}

func testMap(t *testing.T, track bool) {
	dbg := build(t, "main.c", mapSource, "gcc", "-g", "-O0")
	if err := dbg.start("prog", map[string][]int{"main.c": {22, 9}}, track); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	m := getMap(t, dbg)
	if m.Tracked != track || len(m.Calls) != 1 || len(m.Changes) != 0 {
		t.Fatalf("tracked %v, %d calls, changes %v", m.Tracked, len(m.Calls), m.Changes)
	}

	// Every variable is inside its call, and none overlap.
	end := m.Calls[0].Start
	for _, v := range m.Calls[0].Variables {
		if v.Address < end || v.Address+uint64(v.Size) > m.Calls[0].End {
			t.Errorf("%s is at %x, the one before it ends at %x", v.Name, v.Address, end)
		}
		end = v.Address + uint64(v.Size)
	}
	if v := m.variable(t, 0, "return address"); v.Address != m.Calls[0].End-8 || !strings.Contains(v.Text, "libc") {
		t.Errorf("return address: %+v", v)
	}

	fields, _ := json.Marshal(m.Types[m.variable(t, 0, "mixed").Type].Fields)
	want := `[[0,1,"letter","char","char"],[8,8,"number","float","double"],[16,8,"name","text","char[8]"],` +
		`[24,2,"a:3, b:7","raw","bits"],[28,4,"u (i | f)","raw","(unnamed union)"],[32,2,"grid[0][0]","signed","short"],` +
		`[34,2,"grid[0][1]","signed","short"],[36,2,"grid[1][0]","signed","short"],[38,2,"grid[1][1]","signed","short"]]`
	if string(fields) != want {
		t.Errorf("fields of mixed: %s", fields)
	}
	if len(m.Globals) != 2 || readWord(t, dbg, m.Globals[slices.IndexFunc(m.Globals, func(v mapVariable) bool { return v.Name == "counter" })].Address)&0xffffffff != 7 {
		t.Errorf("globals: %+v", m.Globals)
	}

	for name, want := range map[string]struct {
		kind string
		size int
	}{"list": {"node", 16}, "numbers": {"int", 20}, "big": {"char", 1 << 20}, "hidden": {"", 100}} {
		b := m.block(t, dbg, m.variable(t, 0, name))
		got := m.Blocks.Size[b]
		if m.typeName(m.Blocks.Type[b]) != want.kind || got < want.size || (track && got != want.size) {
			t.Errorf("%s: %q with %d bytes", name, m.typeName(m.Blocks.Type[b]), got)
		}
		if track && m.Places[m.Blocks.Allocated[b]].Path != "main.c" {
			t.Errorf("%s: allocated at %v", name, m.Places[m.Blocks.Allocated[b]])
		}
	}

	// numbers[2] = 99
	numbers := m.Blocks.Address[m.block(t, dbg, m.variable(t, 0, "numbers"))]
	resumeTo(t, dbg, 23, "next", "", 0)
	m = getMap(t, dbg)
	if len(m.Changes) != 1 || uint64(m.Changes[0][0].(float64)) != numbers+8 || m.Changes[0][1] != "02" {
		t.Errorf("changes: %v", m.Changes)
	}
	if b := slices.Index(m.Blocks.Address, numbers); m.Blocks.Flags[b] != mapChanged {
		t.Errorf("numbers has flags %d", m.Blocks.Flags[b])
	}
	// The same stop again gives the same changes.
	if again := getMap(t, dbg); len(again.Changes) != 1 {
		t.Errorf("changes when asking again: %v", again.Changes)
	}

	resumeTo(t, dbg, 24, "next", "", 0)
	m = getMap(t, dbg)
	if b := m.block(t, dbg, m.variable(t, 0, "extra")); m.Blocks.Flags[b] != mapNew {
		t.Errorf("extra has flags %d", m.Blocks.Flags[b])
	}

	// leaf calls nothing, so its variables are below the stack pointer.
	resumeTo(t, dbg, 9, "continue", "", 0)
	m = getMap(t, dbg)
	if len(m.Calls) != 2 || !m.Calls[0].New || m.Calls[1].New || m.Calls[0].End != m.Calls[1].Start {
		t.Fatalf("calls: %+v", m.Calls)
	}
	m.variable(t, 0, "local")
	if v := m.variable(t, 0, "return address"); v.Text != "main, line 24" {
		t.Errorf("return address: %+v", v)
	}
	m.variable(t, 0, "saved frame pointer")

	resumeTo(t, dbg, 24, "stepOut", "", 0)
	resumeTo(t, dbg, 25, "next", "", 0)
	second := readWord(t, dbg, readWord(t, dbg, m.variable(t, 1, "list").Address)+8)
	getMap(t, dbg)
	resumeTo(t, dbg, 26, "next", "", 0)
	m = getMap(t, dbg)
	if track {
		b := slices.Index(m.Blocks.Address, second)
		if b < 0 || m.Blocks.Flags[b]&mapFreed == 0 || m.typeName(m.Blocks.Type[b]) != "node" || m.Places[m.Blocks.Freed[b]].Line != 25 {
			t.Errorf("freed block: %d %+v", b, m.Blocks)
		}
	}
}

func TestReadMemoryInvalid(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", mapSource, "gcc", "-g", "-O0")
	if err := dbg.start("prog", map[string][]int{"main.c": {22}}, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	if data, err := dbg.readMemory(0x1000, 16); err == nil && len(data) > 0 {
		t.Errorf("read %d bytes at an invalid address", len(data))
	}
	if _, err := dbg.readMemory(0x1000, maxRead+1); err == nil {
		t.Error("read too much")
	}
}
