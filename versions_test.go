package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const versionsProgram = `use helper::spin;

fn main() {
    let ms = 30;
    spin(ms);
    println!("done");
}
`

// versionsProject has a package outside of its folder, which it needs.
func versionsProject(t *testing.T) (*debugger, *os.Root, target) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	all := cargoProject(t,
		"app/Cargo.toml", manifest("app", "[dependencies]\nhelper = { path = \"../helper\" }\n"),
		"app/src/main.rs", versionsProgram,
		"helper/Cargo.toml", manifest("helper", ""),
		"helper/src/lib.rs", "pub fn spin(ms: u64) {\n    let start = std::time::Instant::now();\n    while start.elapsed().as_millis() < ms as u128 { std::hint::spin_loop(); }\n}\n")
	dbg, err := newDebugger(filepath.Join(all.folder, "app"), "codelldb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(dbg.stop)
	root, err := os.OpenRoot(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	targets, err := cargoTargets(dbg.folder)
	if err != nil {
		t.Fatal(err)
	}
	return dbg, root, targets[0]
}

func TestTryVersions(t *testing.T) {
	dbg, root, app := versionsProject(t)
	path := filepath.Join(dbg.folder, "src/main.rs")
	before, _ := os.Stat(path)
	source := func() string {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Error(err)
		}
		return string(data)
	}
	// The user's file must be the same all the time.
	stop, watched := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(watched)
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
				if source() != versionsProgram {
					t.Error("the file was changed")
					return
				}
			}
		}
	}()
	v := versions{Path: "src/main.rs", Line: 4, Runs: 8, Texts: []string{"    let ms = 30;", "    let ms = 20;", "    let ms = ;", "    let ms = 20 + 0;"}}
	if err := dbg.tryVersions(root, v, &app, nil); err != nil {
		t.Fatal(err)
	}
	message := waitFor(t, dbg, "idle").Message
	got := dbg.lastVersions()
	if !strings.HasPrefix(message, "1 version doesn't compile") || got.Results[2].State != "failed" || !strings.Contains(got.Results[2].Errors, "src/main.rs:4:14") || got.Results[1].State != "ready" || got.Verdict != "" {
		t.Fatalf("%s: %+v", message, got)
	}
	for _, r := range got.Results {
		if len(r.Runs) > 0 {
			t.Error("it ran although one doesn't compile")
		}
	}

	v.Texts[2] = "    println!(\"other\"); let ms = 40;"
	if err := dbg.tryVersions(root, v, &app, nil); err != nil {
		t.Fatal(err)
	}
	message = waitFor(t, dbg, "idle").Message
	got = dbg.lastVersions()
	if !slices.Equal(got.Fastest, []int{1, 3}) || !strings.HasPrefix(message, "Versions 2 and 4 are the fastest") || !strings.Contains(message, "less than version 1") {
		t.Fatalf("%s: %+v", message, got)
	}
	for i, want := range []float64{30, 20, 40, 20} {
		if r := got.Results[i]; len(r.Runs) != 8 || r.WallMs < want || r.WallMs > want+10 || (r.Note != "") != (i == 2) {
			t.Errorf("version %d: %+v", i+1, r)
		}
	}
	close(stop)
	<-watched
	if after, _ := os.Stat(path); !os.SameFile(before, after) || after.ModTime() != before.ModTime() {
		t.Error("the file was written")
	}
	if entries, _ := os.ReadDir(dbg.folder); len(entries) != 3 { // with Cargo.lock
		t.Logf("%v", entries)
	}
	backup, err := os.ReadFile(got.Backup)
	for _, text := range append(slices.Clone(v.Texts), got.Verdict) {
		if err != nil || !strings.Contains(string(backup), text) {
			t.Errorf("%q is not in the backup: %s, %v", text, backup, err)
		}
	}

	// Only now the file changes, and only these lines. Lines above may move.
	os.WriteFile(path, []byte("// new\n"+versionsProgram), 0o754)
	os.Chmod(path, 0o754)
	if err := dbg.useVersion(root, 1); err != nil {
		t.Fatal(err)
	}
	if source() != "// new\n"+strings.Replace(versionsProgram, "= 30", "= 20", 1) {
		t.Error(source())
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o754 {
		t.Error("the file has other permissions")
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Errorf("files were left behind: %v", entries)
	}
	if err := dbg.useVersion(root, 0); err != nil || source() != "// new\n"+versionsProgram {
		t.Error(source(), err)
	}
	edited := strings.Replace(versionsProgram, "= 30", "= 31", 1)
	os.WriteFile(path, []byte(edited), 0o644)
	if err := dbg.useVersion(root, 1); err == nil || source() != edited {
		t.Error("it replaced lines that the user has changed")
	}
}

// TestServe is agd itself for TestVersionsCrash, which kills it.
func TestServe(t *testing.T) {
	folder := os.Getenv("AGD_TEST_SERVE")
	if folder == "" {
		t.Skip("only for TestVersionsCrash")
	}
	if err := start([]string{"-no-browser", folder}); err != nil {
		t.Fatal(err)
	}
}

func TestVersionsCrash(t *testing.T) {
	dbg, _, app := versionsProject(t)
	path := filepath.Join(dbg.folder, "src/main.rs")
	v := versions{Path: "src/main.rs", Line: 4, Runs: 500, Texts: []string{"    let ms = 30;", "    let ms = 77; // half"}, Open: true}
	for _, signal := range []syscall.Signal{syscall.SIGKILL, syscall.SIGINT} {
		for _, when := range []string{"Compiling", "Round"} {
			cmd := exec.Command(os.Args[0], "-test.run=^TestServe$", "-test.v")
			cmd.Env = append(os.Environ(), "AGD_TEST_SERVE="+dbg.folder)
			out, _ := cmd.StdoutPipe()
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			lines := bufio.NewScanner(out)
			url := ""
			for url == "" && lines.Scan() {
				url = regexp.MustCompile(`http://\S+/`).FindString(lines.Text())
			}
			go io.Copy(io.Discard, out)
			body, _ := json.Marshal(struct {
				versions
				Target target `json:"target"`
			}{v, app})
			answer, err := http.Post(url+"api/versions/try", "application/json", bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			if text, _ := io.ReadAll(answer.Body); answer.StatusCode != 200 {
				t.Fatalf("%s", text)
			}
			events, err := http.Get(url + "api/debug/events")
			if err != nil {
				t.Fatal(err)
			}
			states := bufio.NewScanner(events.Body)
			states.Buffer(nil, 1<<20)
			for states.Scan() && !strings.Contains(states.Text(), `"message":"`+when) {
			}
			cmd.Process.Signal(signal)
			cmd.Wait()
			events.Body.Close()

			if data, err := os.ReadFile(path); err != nil || string(data) != versionsProgram {
				t.Errorf("%v while %s: the file is %s, %v", signal, when, data, err)
			}
			if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
				t.Errorf("%v while %s: files were left behind: %v", signal, when, entries)
			}
			again, err := newDebugger(dbg.folder, "codelldb")
			if err != nil {
				t.Fatal(err)
			}
			if got := again.lastVersions(); got == nil || !slices.Equal(got.Texts, v.Texts) || got.Results != nil || !got.Open {
				t.Errorf("%v while %s: the versions are %+v", signal, when, got)
			} else if backup, err := os.ReadFile(got.Backup); err != nil || !strings.Contains(string(backup), v.Texts[1]) {
				t.Errorf("%v while %s: the backup is %s, %v", signal, when, backup, err)
			}
			// No version goes on without agd.
			cache, _ := os.UserCacheDir()
			for range 50 {
				if left, _ := exec.Command("pgrep", "-f", cache+".*/programs/").Output(); len(left) == 0 {
					break
				} else {
					time.Sleep(20 * time.Millisecond)
				}
			}
			if left, _ := exec.Command("pgrep", "-af", cache+".*/programs/").Output(); len(left) > 0 {
				t.Errorf("%v while %s: still running: %s", signal, when, left)
			}
		}
	}
}

func TestLocateVersions(t *testing.T) {
	v := versions{Line: 2, Texts: []string{"b", "b\nc", "x"}}
	for _, c := range []struct {
		file        string
		applied     int
		line, which int
	}{
		{"a\nb\nd\n", 0, 2, 0},
		{"a\nb\nc\n", 1, 2, 1},
		{"a\nb\nc\n", 2, 2, 1}, // the longest
		{"a\nx", 0, 2, 2},
		{"a\r\nb\r\n", 0, 2, 0},
		{"new\na\nb\n", 0, 3, 0},
		{"b\na\nb\n", 0, 0, 0}, // it could be either
		{"a\nz\n", 0, 0, 0},
	} {
		v.Applied = c.applied
		line, which, err := v.locate(c.file)
		if line != c.line || which != c.which || (err != nil) != (c.line == 0) {
			t.Errorf("%q: version %d at line %d, %v", c.file, which, line, err)
		}
	}
	if got := v.with("a\r\nb\r\nc\r\n", 2, 0, 1); got != "a\r\nb\r\nc\r\nc\r\n" {
		t.Errorf("%q", got)
	}
	if got := v.with("a\nb", 2, 0, 2); got != "a\nx" {
		t.Errorf("%q", got)
	}
}

func TestJudge(t *testing.T) {
	runs := func(base float64, spread ...float64) versionResult {
		r := versionResult{}
		for i := range 20 {
			r.Runs = append(r.Runs, versionRun{WallMs: base + spread[i%len(spread)]})
		}
		r.WallMs = median(r.Runs, func(r versionRun) float64 { return r.WallMs })
		return r
	}
	for _, c := range []struct {
		results []versionResult
		want    []int
		text    string
	}{
		{[]versionResult{runs(100, 1, 2, 3, 4), runs(80, 1, 2, 3, 4)}, []int{1}, "Version 2 is the fastest: 82 ms, 20% less than version 1 (102 ms)"},
		{[]versionResult{runs(80, 1, 2, 3, 4), runs(100, 1, 2, 3, 4)}, []int{0}, "Version 1 is still the fastest"},
		{[]versionResult{runs(100, -9, 5, 0, 7), runs(101, 3, -8, 6, 0)}, []int{0, 1}, "No clear difference: both versions"},
		{[]versionResult{runs(100, 0, 0.1), runs(100.5, 0, 0.1)}, []int{0, 1}, "No clear difference"}, // under 1%
		{[]versionResult{runs(100, 1, 2), runs(80, 1, 2, 900), runs(80, 2, 1)}, []int{1, 2}, "Versions 2 and 3 are the fastest"},
		{[]versionResult{runs(5, 0), runs(5, 0)}, []int{0, 1}, "No clear difference"},
	} {
		if fastest, text := judge(c.results); !slices.Equal(fastest, c.want) || !strings.Contains(text, c.text) {
			t.Errorf("%v: %s, want %v %s", fastest, text, c.want, c.text)
		}
	}
}

func TestVersionsMemory(t *testing.T) {
	dbg, root, app := versionsProject(t)
	source := `fn main() {
    let mut total = 0;
    for i in 0..300_000u64 {
        let b = std::hint::black_box([i; 4]);
        total += b[1];
    }
    println!("{total}");
}
`
	writeFiles(t, filepath.Join(dbg.folder, "src/main.rs"), source)
	v := versions{Path: "src/main.rs", Line: 4, Runs: 8, Texts: []string{"        let b = std::hint::black_box([i; 4]);", "        let b = std::hint::black_box(Box::new([i; 4]));"}}
	if err := dbg.tryVersions(root, v, &app, nil); err != nil {
		t.Fatal(err)
	}
	message := waitFor(t, dbg, "idle").Message
	got := dbg.lastVersions()
	without, with := got.Results[0].Memory, got.Results[1].Memory
	if without == nil || with == nil {
		t.Fatalf("%s: %+v", message, got)
	}
	if with.Count-without.Count != 300_000 || with.Bytes-without.Bytes != 32*300_000 || without.Count > 50 {
		t.Errorf("counted %+v and %+v", without, with)
	}
	// Each iteration does little else than to allocate.
	if with.Unknown != "" || with.AtMost || with.Part < 0.4 || with.Ms > got.Results[1].CPUMs {
		t.Errorf("the time is %+v of %f ms", with, got.Results[1].CPUMs)
	}
	if without.Unknown == "" && without.Part > 0.2 {
		t.Errorf("without allocations it is %+v", without)
	}
	if !slices.Equal(got.Fastest, []int{0}) || strings.Contains(message, "allocat") {
		t.Errorf("%s: %+v", message, got)
	}
	if text := read(t, got.Backup); !strings.Contains(text, " allocations, ") || !strings.Contains(text, "allocating took") {
		t.Error(text)
	}

	// The other way round, it is part of the verdict.
	writeFiles(t, filepath.Join(dbg.folder, "src/main.rs"), strings.Replace(source, v.Texts[0], v.Texts[1], 1))
	v.Texts[0], v.Texts[1] = v.Texts[1], v.Texts[0]
	if err := dbg.tryVersions(root, v, &app, nil); err != nil {
		t.Fatal(err)
	}
	// Stopping now keeps the times.
	for deadline := time.Now().Add(20 * time.Second); dbg.lastVersions().Verdict == "" && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	dbg.stop()
	if message, got := dbg.snapshot().Message, dbg.lastVersions(); !strings.Contains(message, "Version 2 is the fastest") || !strings.Contains(message, "Stopped before all allocations") || got.Results == nil || got.Verdict == "" {
		t.Errorf("%s: %+v", message, got)
	}
}

func TestMemoryDifference(t *testing.T) {
	with := func(count uint64) versionResult {
		return versionResult{Memory: &versionMemory{allocations: allocations{Count: count}}}
	}
	for _, c := range []struct {
		before, now uint64
		want        string
	}{
		{40000, 1200, ". It allocates 1,200 times instead of 40,000"},
		{1234567, 0, ". It allocates 0 times instead of 1,234,567"},
		{1000, 950, ""},
		{20, 10, ""},
	} {
		if got := memoryDifference([]versionResult{with(c.before), with(c.now)}, []int{1}); got != c.want {
			t.Errorf("%d and %d: %q", c.before, c.now, got)
		}
	}
	if got := memoryDifference([]versionResult{with(1000), with(5)}, []int{0, 1}); got != "" {
		t.Errorf("a tie: %q", got)
	}
}
