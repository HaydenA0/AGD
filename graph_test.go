package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

type graphRow struct {
	Path, Name, Text       string
	Cells                  []string
	Unset, Invalid, Hidden bool
	To                     *struct{ Box, Path string }
	At                     []int
	Behind                 int
	Start                  string
	Gap                    *graphGap
}

type graphGap struct {
	Sequence        string
	From, To, Count int
}

type graphBox struct {
	Gap                *graphGap
	Index              *int
	Label              string
	Cut                bool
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
	Objects                     []graphBox
	Truncated, Tracked, Focused bool
}

func getGraph(t *testing.T, dbg *debugger, opened, closed []string) graphData {
	t.Helper()
	return getGraphWith(t, dbg, graphOptions{Opened: opened, Closed: closed})
}

func getGraphWith(t *testing.T, dbg *debugger, options graphOptions) graphData {
	t.Helper()
	data, err := dbg.graph(options)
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
	source, err := os.ReadFile("testdata/structures.c")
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

const bigSource = `#include <stdlib.h>
struct node { int value; struct node *next; };
struct twin { struct twin *next, *prev; int value; };
struct tree { int key; struct tree *left, *right; };
struct tree *grow(int low, int high) {
    if (low > high) return 0;
    struct tree *t = malloc(sizeof *t);
    t->key = (low + high) / 2;
    t->left = grow(low, t->key - 1);
    t->right = grow(t->key + 1, high);
    return t;
}
int main(void) {
    struct node *list = 0, *middle = 0;
    for (int i = 4999; i >= 0; i--) {
        struct node *n = malloc(sizeof *n);
        n->value = i;
        n->next = list;
        list = n;
        if (i == 3000) middle = n;
    }
    struct twin *first = 0;
    for (int i = 99; i >= 0; i--) {
        struct twin *n = calloc(1, sizeof *n);
        n->value = i;
        n->next = first;
        if (first) first->prev = n;
        first = n;
    }
    struct tree *tree = grow(1, 1023);
    struct node **buckets = calloc(1000, sizeof *buckets);
    buckets[0] = list;
    buckets[500] = middle;
    int *numbers = malloc(10000 * sizeof(int));
    for (int i = 0; i < 10000; i++) numbers[i] = i;
    int *inside = &numbers[7000];
    return *inside + first->value + tree->key;
}
`

func startBig(t *testing.T) *debugger {
	dbg := build(t, "main.c", bigSource, "gcc", "-g", "-O0")
	if err := dbg.start("prog", map[string][]int{"main.c": {37}}, false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	return dbg
}

func TestGraphLongLists(t *testing.T) {
	t.Parallel()
	dbg := startBig(t)
	list := getGraph(t, dbg, nil, nil).variable(t, 0, "list").Rows[0].To.Box

	// walk lists the values from the variable on, with gaps as from-to.
	walk := func(g graphData, name string) string {
		text := ""
		o := g.object(t, g.variable(t, 0, name).Rows[0])
		for {
			next := o.Rows[0]
			if o.Gap != nil {
				text += fmt.Sprintf("(%d-%d) ", o.Gap.From, o.Gap.To)
			} else {
				text += o.row(t, "value").Text + " "
				next = o.row(t, "next")
			}
			if next.To == nil {
				return text
			}
			o = g.object(t, next)
		}
	}
	g := getGraph(t, dbg, []string{list}, nil)
	want := "0 1 2 3 4 5 (6-2999) 2999 3000 3001 (3002-4997) 4997 4998 4999 "
	if got := walk(g, "list"); got != want {
		t.Errorf("list: %s", got)
	}
	// The order in which the two are found must not matter.
	middle := g.variable(t, 0, "middle").Rows[0].To.Box
	g = getGraph(t, dbg, []string{middle, list}, nil)
	if got := walk(g, "list"); got != want {
		t.Errorf("list with middle open: %s", got)
	}

	// Opening a part of the gap.
	var gap *graphGap
	for _, o := range g.Objects {
		if o.Gap != nil && o.Gap.From == 6 {
			gap = o.Gap
		}
	}
	if gap == nil || gap.Count != 5000 {
		t.Fatalf("gap: %+v", gap)
	}
	g = getGraphWith(t, dbg, graphOptions{Opened: []string{list}, Windows: map[string][][2]int{gap.Sequence: {{1000, 1003}}}})
	if got := walk(g, "list"); got != "0 1 2 3 4 5 (6-1000) 1000 1001 1002 (1003-2999) 2999 3000 3001 (3002-4997) 4997 4998 4999 " {
		t.Errorf("list with a window: %s", got)
	}

	// A doubly linked list isn't a tree.
	first := g.variable(t, 0, "first").Rows[0].To.Box
	g = getGraph(t, dbg, []string{first}, nil)
	if got := walk(g, "first"); got != "0 1 2 3 4 5 (6-97) 97 98 99 " {
		t.Errorf("doubly linked list: %s", got)
	}
}

func TestGraphStartInsideList(t *testing.T) {
	t.Parallel()
	dbg := startBig(t)
	first := getGraph(t, dbg, nil, nil).variable(t, 0, "first").Rows[0].To.Box
	g := getGraph(t, dbg, []string{first}, nil)
	third := ""
	for _, o := range g.Objects {
		if o.Title == "twin" && o.row(t, "value").Text == "3" {
			third = o.Key
		}
	}
	g = getGraphWith(t, dbg, graphOptions{Focus: third})
	start := g.Objects[0]
	if start.Key != third || g.count("twin") != 9 {
		t.Errorf("%d nodes, first %+v", g.count("twin"), start)
	}
	// The earlier nodes aren't drawn, but can be started from.
	prev := start.row(t, "prev")
	if prev.Behind != 3 || prev.Start == "" {
		t.Fatalf("prev: %+v", prev)
	}
	g = getGraphWith(t, dbg, graphOptions{Focus: prev.Start})
	if !g.Focused || g.Objects[0].row(t, "value").Text != "2" {
		t.Errorf("started at %+v", g.Objects[0])
	}
}

func TestGraphBigTree(t *testing.T) {
	t.Parallel()
	dbg := startBig(t)
	root := getGraph(t, dbg, nil, nil).variable(t, 0, "tree").Rows[0].To.Box
	g := getGraph(t, dbg, []string{root}, nil)
	if !g.Truncated || len(g.Objects) != defaultObjects {
		t.Errorf("%d objects, truncated: %v", len(g.Objects), g.Truncated)
	}
	drawn, hidden, cut := g.count("tree"), 0, ""
	for _, o := range g.Objects {
		for _, r := range o.Rows {
			if o.Title == "tree" {
				hidden += r.Behind
			}
		}
		if o.Cut {
			cut = o.Key
		}
	}
	if drawn+hidden != 1023 {
		t.Errorf("%d drawn and %d hidden tree nodes, want 1023 together", drawn, hidden)
	}

	// Starting from a node at the edge leaves the rest away.
	g = getGraphWith(t, dbg, graphOptions{Opened: []string{root}, Focus: cut})
	if !g.Focused || g.Objects[0].Key != cut || g.Objects[0].Cut || g.count("tree") != len(g.Objects) {
		t.Errorf("focused: %v, %d objects, first %+v", g.Focused, len(g.Objects), g.Objects[0])
	}
	if g := getGraphWith(t, dbg, graphOptions{Focus: "1234"}); g.Focused || len(g.Objects) == 0 {
		t.Errorf("an unknown start gave %d objects", len(g.Objects))
	}
	if g := getGraphWith(t, dbg, graphOptions{Opened: []string{root}, Limit: 100}); len(g.Objects) != 100 {
		t.Errorf("%d objects with a limit of 100", len(g.Objects))
	}
}

func TestGraphBigArrays(t *testing.T) {
	t.Parallel()
	dbg := startBig(t)
	g := getGraph(t, dbg, nil, nil)
	numbers := g.object(t, g.variable(t, 0, "numbers").Rows[0]).Rows[0]
	if at := fmt.Sprint(numbers.At[18:]); at != "[18 19 6999 7000 7001 9998 9999 10000 10001]" && at != "[18 19 6999 7000 7001 9996 9997 9998 9999]" {
		t.Errorf("numbers at %s", at)
	}
	if numbers.Cells[20] != "6999" {
		t.Errorf("numbers: %v", numbers.Cells)
	}
	names := ""
	for _, r := range g.object(t, g.variable(t, 0, "buckets").Rows[0]).Rows[1:] {
		names += r.Name + " "
	}
	if names != "[0] [1 … 499] [500] [501 … 999] " && names != "[0] [1 … 499] [500] [501 … 1000] " {
		t.Errorf("buckets: %s", names)
	}
}
