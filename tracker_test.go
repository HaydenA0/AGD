package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const trackedSource = `#define _GNU_SOURCE
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
struct node { int value; struct node *next; };
struct node *make(int value) {
    struct node *n = malloc(sizeof *n);
    n->value = value; n->next = 0;
    return n;
}
int main(void) {
    struct node *kept = make(1);
    kept->next = make(2);
    struct node *gone = make(3);
    free(gone);
    int *numbers = malloc(5 * sizeof(int));
    numbers = realloc(numbers, 9 * sizeof(int));
    struct node *small = malloc(sizeof(struct node *));
    small->value = 4;
    char *name = strdup("agd");
    printf("%d %s\n", numbers[0] * 0, name);
    free(numbers);
    return 0;
}
`

func TestTrackedGraphAndLeaks(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", trackedSource, "gcc", "-g", "-O0")
	if err := dbg.start("prog", map[string][]int{"main.c": {21}}, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	g := getGraph(t, dbg, nil, nil)
	if !g.Tracked {
		t.Fatal("not tracked")
	}
	kept := g.object(t, g.variable(t, 0, "kept").Rows[0])
	if kept.Bytes != 16 || kept.Freed != nil || kept.Allocated == nil || kept.Allocated.String() != "main.c:7 in make" {
		t.Errorf("kept: %+v", kept)
	}
	gone := g.object(t, g.variable(t, 0, "gone").Rows[0])
	if gone.Freed == nil || gone.Freed.String() != "main.c:15 in main" || gone.Links {
		t.Errorf("gone: %+v", gone)
	}
	if numbers := g.object(t, g.variable(t, 0, "numbers").Rows[0]); numbers.Title != "int[9]" {
		t.Errorf("numbers: %q", numbers.Title)
	}
	if small := g.object(t, g.variable(t, 0, "small").Rows[0]); small.Bytes != 8 || small.Needed != 16 {
		t.Errorf("small: %+v", small)
	}
	if err := dbg.resume("continue", "", 0); err != nil {
		t.Fatal(err)
	}
	state := waitFor(t, dbg, "idle")
	if state.Message != "Program exited with code 0" {
		t.Errorf("message %q", state.Message)
	}
	want := `agd: memory that was never freed:
  main.c:7 in make: 2 blocks, 32 bytes
  main.c:18 in main: 1 block, 8 bytes
  main.c:20 in main: 1 block, 4 bytes
`
	if !strings.Contains(state.Output, want) {
		t.Errorf("output %q", state.Output)
	}
}

func TestBadFree(t *testing.T) {
	for _, tt := range []struct{ name, code, want string }{
		{"double", "int *p = malloc(4);\nfree(p);\nfree(p);", "Stopped: double free, this memory was already freed at main.c:4 in main"},
		{"invalid", "int *p = malloc(40);\np++;\nfree(p);", "Stopped: invalid free, "},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dbg := build(t, "main.c", "#include <stdlib.h>\nint main(void) {\n"+tt.code+"\nreturn 0; }\n", "gcc", "-g", "-O0", "-w")
			if err := dbg.start("prog", nil, true); err != nil {
				t.Fatal(err)
			}
			state := waitFor(t, dbg, "stopped")
			if !strings.HasPrefix(state.Message, tt.want) || state.Line != 5 {
				t.Errorf("line %d: %q", state.Line, state.Message)
			}
			if !strings.Contains(state.Output, strings.TrimPrefix(tt.want, "Stopped: ")) {
				t.Errorf("output %q", state.Output)
			}
		})
	}
}

// Stepping must work the same with the tracker, also off the end of main.
func TestTrackedStepping(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", trackedSource, "gcc", "-g", "-O0")
	if err := dbg.start("prog", map[string][]int{"main.c": {14}}, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "stopped")
	resumeTo(t, dbg, 7, "stepIn", "", 0)
	resumeTo(t, dbg, 8, "stepIn", "", 0) // not into the tracker's malloc
	resumeTo(t, dbg, 14, "stepOut", "", 0)
	resumeTo(t, dbg, 15, "next", "", 0)
	resumeTo(t, dbg, 16, "next", "", 0)
	resumeTo(t, dbg, 23, "continue", "main.c", 23)
	resumeTo(t, dbg, 24, "next", "", 0)
	if err := dbg.resume("next", "", 0); err != nil {
		t.Fatal(err)
	}
	if state := waitFor(t, dbg, "idle"); !strings.Contains(state.Output, "never freed") {
		t.Errorf("output %q", state.Output)
	}
}

func TestTrackerStress(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", `#include <pthread.h>
#include <stdlib.h>
#include <string.h>
#include <unistd.h>
#include <sys/wait.h>
void *work(void *seed) {
    unsigned state = (unsigned)(size_t)seed;
    void *kept[64] = {0};
    for (int i = 0; i < 100000; i++) {
        int slot = rand_r(&state) % 64;
        if (i % 3 == 0) kept[slot] = realloc(kept[slot], 1 + rand_r(&state) % 500);
        else { free(kept[slot]); kept[slot] = calloc(1, 1 + rand_r(&state) % 500); }
    }
    for (int i = 0; i < 64; i++) free(kept[i]);
    return 0;
}
int main(void) {
    pthread_t threads[4];
    for (size_t i = 0; i < 4; i++) pthread_create(&threads[i], 0, work, (void *)(i + 1));
    for (int i = 0; i < 4; i++) pthread_join(threads[i], 0);
    void *aligned;
    if (posix_memalign(&aligned, 64, 100) || (size_t)aligned % 64) return 3;
    free(aligned);
    if (getenv("LD_PRELOAD")) return 4;
    return 0;
}
`, "gcc", "-g", "-O0", "-pthread")
	if err := dbg.start("prog", nil, true); err != nil {
		t.Fatal(err)
	}
	state := waitFor(t, dbg, "idle")
	if state.Message != "Program exited with code 0" || !strings.Contains(state.Output, "all memory that your code allocated was freed") {
		t.Errorf("%q, output %q", state.Message, state.Output)
	}
}

func TestTrackerStaticProgram(t *testing.T) {
	t.Parallel()
	dbg := build(t, "main.c", trackedSource, "gcc", "-g", "-O0")
	if out, err := exec.Command("gcc", "-static", filepath.Join(dbg.folder, "main.c"), "-o", filepath.Join(dbg.folder, "prog")).CombinedOutput(); err != nil {
		t.Skipf("can't link statically: %s", out)
	}
	if err := dbg.start("prog", nil, true); err != nil {
		t.Fatal(err)
	}
	if state := waitFor(t, dbg, "idle"); !strings.Contains(state.Output, "no report") {
		t.Errorf("output %q", state.Output)
	}
}
