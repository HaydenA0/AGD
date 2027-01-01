package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestSplitArguments(t *testing.T) {
	for line, want := range map[string][]string{
		"":                       {},
		"  a  b ":                {"a", "b"},
		`--name "two words" ''`:  {"--name", "two words", ""},
		`a\ b "say \"hi\" \n"`:   {"a b", `say "hi" \n`},
		`'single \ "quotes"'end`: {`single \ "quotes"end`},
	} {
		if got, err := splitArguments(line); err != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %q, %v, want %q", line, got, err, want)
		}
	}
	if _, err := splitArguments(`a "b`); err == nil {
		t.Error("an open quote gave no error")
	}
}

func TestRememberProject(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", filepath.Join(t.TempDir(), "state"))
	folder := t.TempDir()
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(folder, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a.c", "one\n  two\nthree\ntwo\n")
	write("gone.c", "x\n")
	root, err := os.OpenRoot(folder)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	dbg, err := newDebugger(folder, "codelldb")
	if err != nil {
		t.Fatal(err)
	}
	load := func() string {
		t.Helper()
		lines, choices, err := dbg.loadProject(root)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%v %s", lines, choices)
	}
	if got := load(); got != "map[] null" && got != "map[] " {
		t.Errorf("nothing remembered: %s", got)
	}
	if err := dbg.saveProject(root, map[string][]int{"a.c": {2, 3, 99}, "gone.c": {1}, "../x": {1}}, nil, []byte(`{"program":"p"}`)); err != nil {
		t.Fatal(err)
	}
	if got := load(); got != `map[a.c:[2 3] gone.c:[1]] {"program": "p"}` && got != "map[a.c:[2 3] gone.c:[1]] {\n    \"program\": \"p\"\n  }" {
		t.Errorf("unchanged files: %s", got)
	}
	// Two lines were added above, and "three" was edited.
	write("a.c", "new\nnew\none\n  two\nthree!\ntwo\n")
	os.Remove(filepath.Join(folder, "gone.c"))
	lines, _, err := dbg.loadProject(root)
	if err != nil || fmt.Sprint(lines) != "map[a.c:[4 3]]" {
		t.Errorf("changed files: %v, %v", lines, err)
	}

	// The moves are remembered. An edit that the page doesn't show yet must not
	// give the lines other texts, and a file that is gone for a moment keeps its
	// breakpoints.
	save := func(lines map[string][]int, shown map[string]map[int]string) {
		t.Helper()
		if err := dbg.saveProject(root, lines, shown, nil); err != nil {
			t.Fatal(err)
		}
	}
	write("gone.c", "0\nx\n")
	write("a.c", "0\nnew\nnew\none\n  two\nthree!\n")
	save(map[string][]int{"a.c": {4, 6}}, map[string]map[int]string{"a.c": {6: "one"}})
	lines, _, err = dbg.loadProject(root)
	if err != nil || fmt.Sprint(lines) != "map[a.c:[5 4]]" {
		t.Errorf("after an edit that is not shown: %v, %v", lines, err)
	}
	save(map[string][]int{"gone.c": {2}}, nil)
	os.Remove(filepath.Join(folder, "gone.c"))
	save(map[string][]int{}, nil)
	write("gone.c", "")
	dbg.loadProject(root)
	write("gone.c", "0\n1\nx\n")
	if lines, _, err = dbg.loadProject(root); err != nil || fmt.Sprint(lines) != "map[gone.c:[3]]" {
		t.Errorf("after a file came back: %v, %v", lines, err)
	}
}
