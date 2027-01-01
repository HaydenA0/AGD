package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFunctionText(t *testing.T) {
	for source, want := range map[string]string{
		"fn a<'a>(x: &'a str) -> char {\n  // }\n  let c = '}'; \"}\\\"}\";\n  '\\''\n}\nfn b() {}": "fn a<'a>(x: &'a str) -> char {\n  // }\n  let c = '}'; \"}\\\"}\";\n  '\\''\n}",
		"fn a(x: [u8; 4]) { r#\"}\"}\"#; /* } */ }\nrest":                                           "fn a(x: [u8; 4]) { r#\"}\"}\"#; /* } */ }",
		"int a(void)\n{\n  if (x) { y(); }\n}\nint b;":                                              "int a(void)\n{\n  if (x) { y(); }\n}",
		"fn a();\nfn b() {}":  "fn a();",
		"fn a() { \"open":     "fn a() { \"open",
		"fn a() { 'é'; '{' }": "fn a() { 'é'; '{' }",
	} {
		if got := functionText(strings.Split(source, "\n"), 1); got != want {
			t.Errorf("%q: got %q", source, got)
		}
	}
}

func code(line int, name, text string) savedCode {
	return savedCode{Name: name, Text: text, timing: timing{Line: line}}
}

func TestMatch(t *testing.T) {
	before := []savedCode{code(1, "new", "A"), code(5, "new", "B"), code(9, "run", "R"), code(12, "gone", "G")}
	now := []savedCode{code(2, "new", "B"), code(8, "new", "A2"), code(11, "run", "R2"), code(20, "added", "G")}
	got := matchFunctions(now, before)
	if got[2] != &before[1] || got[8] != &before[0] || got[11] != &before[2] || got[20] != nil {
		t.Errorf("%v", got)
	}
	if got := matchFunctions(now[:1], []savedCode{code(1, "new", "X"), code(5, "new", "Y")}); len(got) != 0 {
		t.Errorf("guessed %v", got)
	}
	before = []savedCode{code(1, "", "a"), code(2, "", "x"), code(3, "", "b"), code(4, "", "x"), code(5, "", "z")}
	now = []savedCode{code(1, "", "a"), code(2, "", "new"), code(3, "", "b"), code(7, "", "x"), code(8, "", "c"), code(9, "", "z")}
	got = matchLines(now, before)
	for line, want := range map[int]*savedCode{1: &before[0], 2: nil, 3: &before[2], 7: &before[3], 8: nil, 9: &before[4]} {
		if got[line] != want {
			t.Errorf("line %d: %v", line, got[line])
		}
	}
}

func TestClearChange(t *testing.T) {
	for _, c := range []struct {
		ms       float64
		samples  int
		old      float64
		oldN     int
		repeated bool
		want     int
	}{
		{449, 449, 689, 689, false, 0}, {300, 300, 689, 689, false, -1}, {480, 480, 560, 560, false, 0}, {200, 200, 100, 100, false, 1}, {5, 5, 9, 9, false, 0},
		{0, 0, 50, 50, false, -1}, {0, 0, 0, 0, true, 0}, {0.007, 700, 0.0095, 950, true, -1}, {0.007, 70, 0.0076, 76, true, 0},
	} {
		if got := clearChange(c.ms, c.samples, c.old, c.oldN, c.repeated); got != c.want {
			t.Errorf("%+v: %d", c, got)
		}
	}
}

const comparedProgram = `use std::hint::black_box;

#[inline(never)]
fn join(n: u64) -> usize {
    let mut all = String::new();
    for i in 0..n {
        all += &black_box(i).to_string();
    }
    all.len()
}

#[inline(never)]
fn same(n: u64) -> u64 {
    (0..n).map(|x| black_box(x)).sum()
}

fn main() {
    let n: u64 = std::env::args().nth(1).unwrap().parse().unwrap();
    let mut total = 0;
    for _ in 0..n {
        total += join(40_000);
    }
    println!("{total} {}", same(100_000_000));
}
`

func TestCompare(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dbg := cargoProject(t, "Cargo.toml", manifest("compared", ""), "src/main.rs", comparedProgram, ".gitignore", "target\n")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dbg.folder, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	git("init", "-q")
	git("add", ".")
	git("commit", "-q", "-m", "first")
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := os.OpenRoot(dbg.folder)
	defer root.Close()
	profile := func(name string, arguments ...string) (string, fileProfile) {
		t.Helper()
		if err := dbg.startProfile("", &targets[0], arguments, name); err != nil {
			t.Fatal(err)
		}
		state := waitFor(t, dbg, "idle")
		return state.Message, dbg.profileOf(root, "src/main.rs")
	}
	write := func(source string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dbg.folder, "src/main.rs"), []byte(source), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if message, p := profile("", "60"); strings.Contains(message, "Compared") || lineOf(p.Functions, 4).Before != nil {
		t.Errorf("compared the first run: %s", message)
	}

	// Faster, without the allocations, and further down in the file
	faster := strings.Replace(comparedProgram, "all += &black_box(i).to_string();", "all.push(black_box(i) as u8 as char);", 1)
	write("// A new line\n\n" + faster)
	message, p := profile("", "60")
	t.Log(message)
	join, same := lineOf(p.Functions, 6), lineOf(p.Functions, 15)
	if b := join.Before; b == nil || b.Change != -1 || !b.Edited || b.Calls != 60 || b.Allocations == nil || b.Allocations.Count < 60*40_000 {
		t.Errorf("join: %+v %+v", join, join.Before)
	}
	if b := same.Before; b == nil || b.Change != 0 || b.Edited || b.Calls != 1 {
		t.Errorf("same: %+v %+v", same, same.Before)
	}
	if got := lineOf(p.Details, 23).Before; got == nil || got.Runs == nil || got.Runs.Count != 60 {
		t.Errorf("the line that calls join: %+v", got)
	}
	if got := lineOf(p.Details, 9).Before; got != nil {
		t.Errorf("the new line was compared: %+v", got)
	}
	if !strings.Contains(message, " allocations, was 2") || !strings.Contains(message, "Compared with ") || strings.Contains(message, "Careful") {
		t.Error(message)
	}

	// Other arguments are another benchmark, unless both have the same name.
	if message, _ = profile("", "30"); strings.Contains(message, "Compared") {
		t.Error(message)
	}
	profile("join", "60")
	message, p = profile("join", "20")
	t.Log(message)
	if !strings.Contains(message, "different arguments") || !strings.Contains(message, "join was called 20 times instead of 60") {
		t.Error(message)
	}

	// The baseline stays, also for a new agd.
	state := dbg.benchmark()
	if state.Name != "join" || len(state.Runs) != 2 || !state.Runs[0].Current || !strings.Contains(state.Runs[0].Label, " with changes") {
		t.Fatalf("%+v", state)
	}
	if err := dbg.changeBenchmark(root, nil, &state.Runs[1].ID); err != nil {
		t.Fatal(err)
	}
	if dbg, err = newDebugger(dbg.folder, "codelldb"); err != nil {
		t.Fatal(err)
	}
	profile("join", "60")
	if got := dbg.profile.base; got == nil || got.ID != state.Runs[1].ID {
		t.Errorf("compared with %+v", got)
	}
	current := dbg.profile.id
	if err := dbg.changeBenchmark(root, nil, &current); err != nil || dbg.profile.base != nil || !strings.HasPrefix(dbg.snapshot().Message, "This run is the baseline") {
		t.Errorf("%v, %s", err, dbg.snapshot().Message)
	}

	// A name moves the run on display, so that the next one has something to compare with.
	profile("", "10")
	name := "ten"
	if err := dbg.changeBenchmark(root, &name, nil); err != nil {
		t.Fatal(err)
	}
	if message, _ = profile("ten", "10"); !strings.Contains(message, "Compared with") {
		t.Error(message)
	}

	// Only the user can read the files, and nothing is in the folder.
	files, _ := filepath.Glob(filepath.Join(os.Getenv("XDG_STATE_HOME"), "agd", "*", "*", "*.json"))
	if len(files) != 8 {
		t.Errorf("%d files", len(files))
	}
	for _, path := range files {
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v", path, info.Mode())
		}
	}
}

func TestKeptRuns(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	info := runInfo{Target: "x"}
	folder, _ := info.folder("/project")
	for i := range keptRuns + 5 {
		if err := saveRun("/project", &savedRun{ID: fmt.Sprintf("%03d", i), runInfo: info}); err != nil {
			t.Fatal(err)
		}
		if i == 1 {
			if err := writePrivate(filepath.Join(folder, baselineFile), []byte("001")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(folder, "999.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	runs, baseline, err := loadRuns("/project", &info)
	if err != nil || baseline != "001" || len(runs) != keptRuns+1 || runs[0].ID != "054" || runs[keptRuns].ID != "001" {
		t.Errorf("%d runs, baseline %q, %v", len(runs), baseline, err)
	}
}

func TestCompareRepeated(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dbg := build(t, "main.c", `volatile unsigned long sink;
__attribute__((noinline)) void spin(int n) {
  for (int i = 0; i < n; i++) sink += i;
}
int main(void) { spin(60000); return 0; }
`, "gcc", "-g", "-O1")
	root, _ := os.OpenRoot(dbg.folder)
	defer root.Close()
	run := func() string {
		t.Helper()
		if err := dbg.startProfile("prog", nil, nil, ""); err != nil {
			t.Fatal(err)
		}
		waitFor(t, dbg, "idle")
		if err := dbg.repeatProfile(); err != nil {
			t.Fatal(err)
		}
		return waitFor(t, dbg, "idle").Message
	}
	run()
	time.Sleep(10 * time.Millisecond)
	if message := run(); !strings.Contains(message, "no clear change from ") {
		t.Error(message)
	}
	source, _ := os.ReadFile(filepath.Join(dbg.folder, "main.c"))
	os.WriteFile(filepath.Join(dbg.folder, "main.c"), []byte(strings.Replace(string(source), "60000", "180000", 1)), 0o644)
	cmd := exec.Command("gcc", "-g", "-O2", "main.c", "-o", "prog")
	cmd.Dir = dbg.folder
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	message := run()
	t.Log(message)
	if !strings.Contains(message, " µs, was ") || !strings.Contains(message, "different compiler or build options") {
		t.Error(message)
	}
	if p := dbg.profile; p.wall.Seconds()*1000 < p.ms || p.wall > time.Second {
		t.Errorf("an average run took %v, %v ms of it in the code", p.wall, p.ms)
	}
	if got := lineOf(dbg.profileOf(root, "main.c").Functions, 2); got.Before == nil || got.Before.Change != 1 || got.Before.Edited {
		t.Errorf("%+v %+v", got, got.Before)
	}
}

func TestIterations(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	info := runInfo{Target: "bin x  x", Arguments: []string{"60"}}
	line := 0
	function := func(name, text string, ms float64, calls uint64) savedCode {
		line++
		return savedCode{Name: name, Text: text, timing: timing{Line: line, Ms: ms, Samples: int(ms), Calls: calls, IsFunction: true, Allocations: &allocations{Count: calls}}}
	}
	save := func(id string, info runInfo, ms float64, functions ...savedCode) {
		t.Helper()
		run := &savedRun{ID: id, runInfo: info, Ms: ms, WallMs: ms / 2, Samples: int(ms), HasCalls: true, Allocations: &allocations{Count: 5}, Files: map[string]savedFile{"a.rs": {Functions: functions}}}
		if err := saveRun("/project", run); err != nil {
			t.Fatal(err)
		}
	}
	save("1", info, 1000, function("same", "s", 300, 1), function("faster", "old", 700, 10), function("gone", "g", 1, 1))
	save("2", info, 400, function("new", "n", 1, 1), function("same", "s", 290, 1), function("faster", "new", 100, 10))
	save("3", runInfo{Target: "bin x  x", Name: "other"}, 10)
	list, err := savedBenchmarks("/project")
	if err != nil || len(list) != 2 || list[0].Label != "other (x)" || list[1].Label != "x 60" || len(list[1].Runs) != 2 || list[1].Runs[0].Change != -1 || list[1].Runs[0].WallChange != -1 || list[1].Runs[1].Change != 0 {
		t.Fatalf("%+v, %v", list, err)
	}
	c, err := compareRuns("/project", list[1].Key, "1", "2")
	if err != nil || c.Change != -1 || c.WallChange != -1 || len(c.Different) != 0 || len(c.Functions) != 4 {
		t.Fatalf("%+v, %v", c, err)
	}
	if list[1].Runs[0].WallMs != 200 || c.Before.WallMs != 500 || c.After.WallMs != 200 {
		t.Errorf("wrong wall times: %+v", c)
	}
	if f := c.Functions[0]; f.Name != "faster" || f.Change != -1 || !f.Edited || f.Before.Text != "old" || f.After.Ms != 100 {
		t.Errorf("%+v", f)
	}
	for _, f := range c.Functions[1:] {
		if f.Change != 0 || f.Edited || (f.Name == "gone") != (f.After == nil) || (f.Name == "new") != (f.Before == nil) {
			t.Errorf("%+v", f)
		}
	}
	for _, names := range [][2]string{{"..", "1"}, {list[1].Key, "../" + list[1].Key + "/1"}, {list[1].Key, "9"}} {
		if _, err := compareRuns("/project", names[0], names[1], "2"); err == nil {
			t.Errorf("%v gave no error", names)
		}
	}
}

func TestClearWallChange(t *testing.T) {
	run := func(wall float64, repeated bool, input string) *savedRun {
		return &savedRun{WallMs: wall, Repeated: repeated, runInfo: runInfo{Input: input}}
	}
	for _, c := range []struct {
		now, before *savedRun
		want        int
	}{
		{run(73, false, ""), run(300, false, ""), -1},
		{run(300, false, ""), run(73, false, ""), 1},
		{run(73, false, ""), run(79, false, ""), 0},
		{run(2, false, ""), run(1, false, ""), 0}, // too short to tell
		{run(73, false, ""), run(0, false, ""), 0},
		{run(73, false, ""), run(300, true, ""), 0},
		{run(73, false, "ab"), run(300, false, "ab"), 0}, // has the time for typing
		{run(0.5, true, ""), run(1, true, ""), -1},
	} {
		if got := clearWallChange(c.now, c.before); got != c.want {
			t.Errorf("%v after %v ms is %d, want %d", c.now.WallMs, c.before.WallMs, got, c.want)
		}
	}
}
