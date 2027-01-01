package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

type graphRow struct {
	Path, Name, Text       string
	Cells                  []string
	Unset, Invalid, Hidden bool
	To                     *struct{ Box, Path string }
}

type graphBox struct {
	Key, Title, Region string
	Open, Links        bool
	Rows               []graphRow
	Bytes, Needed      int
	Allocated, Freed   *place
}

type graphData struct {
	Calls []struct {
		Name      string
		Variables []graphBox
	}
	Objects            []graphBox
	Truncated, Tracked bool
}

func getGraph(t *testing.T, dbg *debugger, opened, closed []string) graphData {
	t.Helper()
	data, err := dbg.graph(opened, closed)
	if err != nil {
		t.Fatal(err)
	}
	var g graphData
	if err := json.Unmarshal(data, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func (g graphData) variable(t *testing.T, call int, name string) graphBox {
	t.Helper()
	for _, v := range g.Calls[call].Variables {
		if v.Rows[0].Name == name {
			return v
		}
	}
	t.Fatalf("no variable %s in %+v", name, g.Calls[call])
	return graphBox{}
}

func (g graphData) object(t *testing.T, row graphRow) graphBox {
	t.Helper()
	if row.To == nil {
		t.Fatalf("%+v leads nowhere", row)
	}
	for _, o := range g.Objects {
		if o.Key == row.To.Box {
			return o
		}
	}
	t.Fatalf("no object %s", row.To.Box)
	return graphBox{}
}

func (b graphBox) row(t *testing.T, name string) graphRow {
	t.Helper()
	for _, r := range b.Rows {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("no row %s in %+v", name, b)
	return graphRow{}
}

func (g graphData) count(title string) int {
	n := 0
	for _, o := range g.Objects {
		if o.Title == title {
			n++
		}
	}
	return n
}

func TestGraphExample(t *testing.T) {
	t.Parallel()
	source, err := os.ReadFile("example/main.c")
	if err != nil {
		t.Fatal(err)
	}
	line := 1 + strings.Count(strings.Split(string(source), `printf("box at`)[0], "\n")
	dbg := build(t, "main.c", string(source), "gcc", "-g", "-O0")
	if err := dbg.start("prog", map[string][]int{"main.c": {line}}, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")

	// At first, only what the variables point to is drawn.
	g := getGraph(t, dbg, nil, nil)
	if len(g.Calls) != 1 || len(g.Objects) != 3 {
		t.Fatalf("%d calls, %d objects", len(g.Calls), len(g.Objects))
	}
	if color := g.variable(t, 0, "box").row(t, "color"); color.Text != `"red"` {
		t.Errorf("color: %+v", color)
	}
	if keys := g.variable(t, 0, "keys").Rows[0].Cells; len(keys) != 7 || keys[6] != "80" {
		t.Errorf("keys: %v", keys)
	}
	list := g.object(t, g.variable(t, 0, "list").Rows[0])
	tree := g.object(t, g.variable(t, 0, "tree").Rows[0])
	ages := g.object(t, g.variable(t, 0, "ages").Rows[0])
	if !list.Links || list.Open || !list.row(t, "next").Hidden {
		t.Errorf("list: %+v", list)
	}

	// Opening one shows everything that can be reached from it.
	g = getGraph(t, dbg, []string{list.Key, tree.Key, ages.Key}, nil)
	if n := g.count("node"); n != 4 {
		t.Errorf("%d list nodes", n)
	}
	if n := g.count("tree"); n != 7 {
		t.Errorf("%d tree nodes", n)
	}
	if n := g.count("entry"); n != 5 {
		t.Errorf("%d map entries", n)
	}
	// The length comes from the capacity field.
	buckets := g.object(t, g.object(t, g.variable(t, 0, "ages").Rows[0]).row(t, "buckets"))
	if buckets.Title != "entry *[4]" || buckets.Region != "heap" {
		t.Errorf("buckets: %q in %s", buckets.Title, buckets.Region)
	}
	values := ""
	for o := g.object(t, g.variable(t, 0, "list").Rows[0]); ; o = g.object(t, o.row(t, "next")) {
		values += o.row(t, "value").Text + " "
		if o.row(t, "next").Text == "NULL" {
			break
		}
	}
	if values != "10 20 30 40 " {
		t.Errorf("list: %s", values)
	}

	// Closing a node hides what comes after it.
	second := g.object(t, g.object(t, g.variable(t, 0, "list").Rows[0]).row(t, "next"))
	g = getGraph(t, dbg, []string{list.Key}, []string{second.Key})
	if n := g.count("node"); n != 2 {
		t.Errorf("%d list nodes after closing the second", n)
	}
}

const tricksSource = `#include <stdlib.h>
struct node { int value; struct node *next; };
struct node global = {9, 0};
int *dangling(void) { int local = 5; int *p = &local; return p; }
void callee(struct node **where, struct node *inner) {
    (*where)->value = inner->value;
}
int main(void) {
    struct node *loop = malloc(sizeof *loop);
    loop->value = 1;
    loop->next = loop;
    int *numbers = malloc(100 * sizeof(int));
    for (int i = 0; i < 100; i++) numbers[i] = i;
    int *middle = &numbers[40];
    struct node *array = calloc(5, sizeof(struct node));
    struct node *third = &array[2];
    int *field = &array[1].value;
    struct node *outside = &global;
    struct node *wild = (struct node *)0x1234;
    int *big = malloc(1 << 20);
    void *nothing = numbers;
    int *gone = dangling();
    struct node local = {3, loop};
    callee(&loop, &local);
    struct node *later = loop;
    return later->value + *middle + third->value + *field + outside->value + big[0] + (wild == nothing) + (gone == 0);
}
`

func TestGraphPointers(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", tricksSource, "gcc", "-g", "-O0", "-w")
	if err := dbg.start("prog", map[string][]int{"main.c": {6}}, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	g := getGraph(t, dbg, nil, nil)
	if len(g.Calls) != 2 || g.Calls[0].Name != "callee" || g.Calls[1].Name != "main" {
		t.Fatalf("calls: %+v", g.Calls)
	}
	// Pointers to variables of another call.
	loopBox, localBox := g.variable(t, 1, "loop"), g.variable(t, 1, "local")
	if to := g.variable(t, 0, "where").Rows[0].To; to == nil || to.Box != loopBox.Key {
		t.Errorf("where leads to %+v", to)
	}
	if to := g.variable(t, 0, "inner").Rows[0].To; to == nil || to.Box != localBox.Key {
		t.Errorf("inner leads to %+v", to)
	}
	// A list that loops back to itself.
	loop := g.object(t, loopBox.Rows[0])
	if to := loop.row(t, "next").To; to == nil || to.Box != loop.Key {
		t.Errorf("loop leads to %+v", to)
	}
	// Pointers into the middle of an array lead to the one box of that array.
	numbers, middle := g.variable(t, 1, "numbers").Rows[0], g.variable(t, 1, "middle").Rows[0]
	if g.object(t, numbers).Key != g.object(t, middle).Key {
		t.Error("middle doesn't lead to the same array as numbers")
	}
	array, third := g.variable(t, 1, "array").Rows[0], g.variable(t, 1, "third").Rows[0]
	if g.object(t, array).Key != g.object(t, third).Key || third.To.Path != "/2" {
		t.Errorf("third leads to %+v", third.To)
	}
	if field := g.variable(t, 1, "field").Rows[0]; field.To == nil || field.To.Box != array.To.Box || !strings.HasPrefix(field.To.Path, "/1") {
		t.Errorf("field leads to %+v", field.To)
	}
	if outside := g.object(t, g.variable(t, 1, "outside").Rows[0]); outside.Region != "static" || outside.row(t, "value").Text != "9" {
		t.Errorf("outside: %+v", outside)
	}
	if wild := g.variable(t, 1, "wild").Rows[0]; !wild.Invalid || wild.To != nil {
		t.Errorf("wild: %+v", wild)
	}
	if big := g.object(t, g.variable(t, 1, "big").Rows[0]); big.Region != "heap" {
		t.Errorf("big: %s in %s", big.Title, big.Region)
	}
	if later := g.variable(t, 1, "later").Rows[0]; !later.Unset || later.To != nil {
		t.Errorf("later: %+v", later)
	}
}

func TestGraphLimit(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", `#include <stdlib.h>
struct node { int value; struct node *next; };
int main(void) {
    struct node *head = 0;
    for (int i = 0; i < 5000; i++) {
        struct node *n = malloc(sizeof *n);
        n->value = i;
        n->next = head;
        head = n;
    }
    return head->value;
}
`, "gcc", "-g", "-O0")
	if err := dbg.start("prog", map[string][]int{"main.c": {11}}, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	key := getGraph(t, dbg, nil, nil).Objects[0].Key
	g := getGraph(t, dbg, []string{key}, nil)
	if len(g.Objects) != 150 || !g.Truncated {
		t.Errorf("%d objects, truncated: %v", len(g.Objects), g.Truncated)
	}
}
