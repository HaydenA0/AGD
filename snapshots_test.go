package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeFiles(t *testing.T, files ...string) {
	t.Helper()
	for i := 0; i < len(files); i += 2 {
		if err := os.WriteFile(files[i], []byte(files[i+1]), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Error(err)
	}
	return string(data)
}

func viewOf(t *testing.T, d *debugger) *versionsView {
	t.Helper()
	view, err := d.viewVersions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return view
}

// TestProjectVersions writes the versions like an editor does: into the files.
func TestProjectVersions(t *testing.T) {
	dbg, root, app := versionsProject(t)
	source, added := filepath.Join(dbg.folder, "src/main.rs"), filepath.Join(dbg.folder, "src/fast.rs")
	helper := filepath.Join(filepath.Dir(dbg.folder), "helper/src/lib.rs")
	oldHelper := read(t, helper)
	if err := dbg.addVersion(t.Context(), snapshotKept); err != nil {
		t.Fatal(err)
	}
	v := *dbg.lastVersions()
	v.Runs = 8
	if view := viewOf(t, dbg); len(view.Shown) != 1 || view.SameAs != 0 || len(view.Disk.Files) != 0 {
		t.Errorf("after keeping: %+v", view)
	}
	if err := dbg.tryVersions(root, v, &app, nil); err == nil || !strings.Contains(err.Error(), "same as version 1") {
		t.Errorf("it compared one version: %v", err)
	}

	// In three files, and one of them is outside of the folder.
	newSource := strings.Replace(versionsProgram, "fn main() {\n    let ms = 30;", "mod fast;\n\nfn main() {\n    let ms = fast::MS;", 1)
	newHelper := oldHelper + "pub const LESS: u64 = 10;\n"
	writeFiles(t, source, newSource, added, "pub const MS: u64 = 30 - helper::LESS;\n", helper, newHelper)
	view := viewOf(t, dbg)
	if want := []fileChange{{"../helper/src/lib.rs", 1, 0}, {"src/fast.rs", 1, 0}, {"src/main.rs", 3, 1}}; !slices.Equal(view.Disk.Files, want) || view.SameAs != -1 {
		t.Errorf("the changes are %+v", view.Disk)
	}
	if before, after, err := dbg.diffVersions(t.Context(), "", "src/main.rs"); before != versionsProgram || after != newSource || err != nil {
		t.Errorf("%s %s %v", before, after, err)
	}
	try := func() (string, *versions) {
		t.Helper()
		if err := dbg.tryVersions(root, *dbg.lastVersions(), &app, nil); err != nil {
			t.Fatal(err)
		}
		return waitFor(t, dbg, "idle").Message, dbg.lastVersions()
	}
	if err := dbg.editVersions(v); err != nil {
		t.Fatal(err)
	}
	message, got := try()
	if !slices.Equal(got.Fastest, []int{1}) || len(got.Results) != 2 || got.Results[0].WallMs < 30 || got.Results[1].WallMs < 20 || got.Results[1].WallMs > 29 {
		t.Fatalf("%s: %+v", message, got)
	}
	if read(t, source) != newSource || read(t, helper) != newHelper {
		t.Error("the files were changed")
	}
	if text := read(t, got.Backup); !strings.Contains(text, versionsProgram) || !strings.Contains(text, newSource) || !strings.Contains(text, newHelper) {
		t.Errorf("the backup is %s", text)
	}

	// Going on from there. The results stay when the files are kept.
	if err := dbg.addVersion(t.Context(), snapshotKept); err != nil {
		t.Fatal(err)
	}
	if got := dbg.lastVersions(); len(got.Trees) != 2 || got.Tried != "" || got.Verdict == "" {
		t.Errorf("after keeping the second: %+v", got)
	}
	writeFiles(t, added, "pub const MS: u64 = ;\n")
	if message, got = try(); !strings.HasPrefix(message, "1 version doesn't compile") || !strings.Contains(got.Results[2].Errors, "src/fast.rs:1") {
		t.Errorf("%s: %+v", message, got)
	}

	// Back to the first. What was there is not lost.
	if err := dbg.useVersion(root, 0); err != nil {
		t.Fatal(err)
	}
	if read(t, source) != versionsProgram || read(t, helper) != oldHelper || read(t, added) != "pub const MS: u64 = ;\n" {
		t.Error("the first version is not in the files")
	}
	if message := dbg.snapshot().Message; !strings.Contains(message, "left as they are: src/fast.rs") {
		t.Error(message)
	}
	writeFiles(t, source, versionsProgram+"// never kept\n")
	if err := dbg.useVersion(root, 1); err != nil {
		t.Fatal(err)
	}
	if read(t, source) != newSource || read(t, helper) != newHelper || read(t, added) != "pub const MS: u64 = 30 - helper::LESS;\n" {
		t.Error("the second version is not in the files")
	}
	choices := viewOf(t, dbg).Choices
	i := slices.IndexFunc(choices, func(c treeView) bool { return c.Kind == snapshotBefore })
	if i < 0 {
		t.Fatalf("the code from before is not there: %+v", choices)
	}
	if err := dbg.addVersion(t.Context(), choices[i].ID); err != nil {
		t.Fatal(err)
	}
	got = dbg.lastVersions()
	if err := dbg.useVersion(root, len(got.all())-1); err != nil || read(t, source) != versionsProgram+"// never kept\n" {
		t.Errorf("%v: %s", err, read(t, source))
	}
	if left, _ := filepath.Glob(filepath.Join(dbg.folder, "src/.*")); len(left) > 0 {
		t.Errorf("files were left behind: %v", left)
	}

	// All of it is still there for another agd.
	again, err := newDebugger(dbg.folder, "codelldb")
	if err != nil {
		t.Fatal(err)
	}
	if view := viewOf(t, again); !slices.Equal(view.Trees, got.Trees) || !view.Shown[len(view.Shown)-1].OnDisk {
		t.Errorf("%+v", view)
	}
}

// TestForgottenVersions is about code that the user didn't keep before editing.
func TestForgottenVersions(t *testing.T) {
	dbg, _, app := versionsProject(t)
	source := filepath.Join(dbg.folder, "src/main.rs")
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dbg.folder, "-c", "user.name=a", "-c", "user.email=a@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v", out, err)
		}
	}
	git("init", "-q")
	ignored := filepath.Join(dbg.folder, "src/ignored.rs")
	writeFiles(t, filepath.Join(dbg.folder, ".gitignore"), "ignored.rs\n", ignored, "pub const A: u64 = 1;\n")
	git("add", ".")
	git("commit", "-q", "-m", "Spin for 30 ms")

	edited := strings.Replace(versionsProgram, "30", "25", 1)
	writeFiles(t, source, edited)
	if err := dbg.openProject(t.Context()); err != nil {
		t.Fatal(err)
	}
	view := viewOf(t, dbg)
	if len(view.Shown) != 1 || view.Shown[0].Kind != snapshotCommit || !strings.HasSuffix(view.Shown[0].Commit, " Spin for 30 ms") || !slices.Equal(view.Disk.Files, []fileChange{{"src/main.rs", 1, 1}}) {
		t.Fatalf("%+v", view)
	}
	if s := dbg.snapshotOf(view.Shown[0].ID); s.Files[ignored] == "" {
		t.Error("a file that git ignores is missing")
	}

	// What was profiled is remembered by itself, unless it doesn't compile.
	if err := dbg.startProfile("", &app, nil, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "idle")
	writeFiles(t, source, "fn main() {")
	if err := dbg.startProfile("", &app, nil, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, dbg, "idle")
	choices := viewOf(t, dbg).Choices
	if len(choices) != 1 || choices[0].Kind != snapshotProfile {
		t.Fatalf("%+v", choices)
	}
	if err := dbg.addVersion(t.Context(), choices[0].ID); err != nil {
		t.Fatal(err)
	}
	if before, after, err := dbg.diffVersions(t.Context(), choices[0].ID, "src/main.rs"); before != versionsProgram || after != edited || err != nil {
		t.Errorf("%s %s %v", before, after, err)
	}
}

// TestUseVersionKilled kills agd while it puts versions into the files. After
// the next start, all files must be of the same version.
func TestUseVersionKilled(t *testing.T) {
	dbg, _, _ := versionsProject(t)
	var files []string
	for i := range 30 {
		files = append(files, filepath.Join(dbg.folder, "src", string(rune('a'+i%26))+strings.Repeat("x", i/26)+".rs"))
	}
	fill := func(text string) {
		for _, file := range files {
			writeFiles(t, file, "// "+text+"\n")
		}
	}
	for _, text := range []string{"one", "two"} {
		fill(text)
		if err := dbg.addVersion(t.Context(), snapshotKept); err != nil {
			t.Fatal(err)
		}
	}
	serve := func() (*exec.Cmd, string) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestServe$", "-test.v")
		cmd.Env = append(os.Environ(), "AGD_TEST_SERVE="+dbg.folder)
		out, _ := cmd.StdoutPipe()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		lines, url := bufio.NewScanner(out), ""
		for url == "" && lines.Scan() {
			url = regexp.MustCompile(`http://\S+/`).FindString(lines.Text())
		}
		go io.Copy(io.Discard, out)
		return cmd, url
	}
	mixed := 0
	for round := range 6 {
		cmd, url := serve()
		contents := map[string]int{}
		for _, file := range files {
			contents[read(t, file)]++
		}
		if len(contents) != 1 {
			t.Fatalf("round %d: the files are mixed: %v", round, contents)
		}
		if left, _ := filepath.Glob(filepath.Join(dbg.folder, "src/.*")); len(left) > 0 {
			t.Fatalf("files were left behind: %v", left)
		}
		go func() {
			for n := 0; ; n++ {
				body, _ := json.Marshal(map[string]int{"version": n % 2})
				answer, err := http.Post(url+"api/versions/use", "application/json", bytes.NewReader(body))
				if err != nil {
					return
				}
				answer.Body.Close()
			}
		}()
		time.Sleep(300*time.Millisecond + rand.N(300*time.Millisecond))
		cmd.Process.Kill()
		cmd.Wait()
		contents = map[string]int{}
		for _, file := range files {
			contents[read(t, file)]++
		}
		if len(contents) > 1 {
			mixed++
		}
	}
	t.Logf("%d of 6 kills were between two files", mixed)

	// For sure between two files, and then with a change by the user.
	one, two := dbg.snapshotOf(dbg.lastVersions().Trees[0]), dbg.snapshotOf(dbg.lastVersions().Trees[1])
	plan := plannedUse{}
	for i, file := range files {
		plan.Files = append(plan.Files, plannedFile{dbg.folder, "src/" + filepath.Base(file), one.Files[file], two.Files[file]})
		writeFiles(t, file, map[bool]string{true: "// two\n", false: "// one\n"}[i < 7])
	}
	path, _ := dbg.plannedPath()
	data, _ := json.Marshal(plan)
	writeFiles(t, path, string(data))
	if message := dbg.finishUse(); !strings.Contains(message, "The rest of them is there now") || read(t, files[29]) != "// two\n" {
		t.Errorf("%s: %s", message, read(t, files[29]))
	}
	writeFiles(t, path, string(data), files[3], "// mine\n", files[29], "// one\n")
	if message := dbg.finishUse(); !strings.Contains(message, "was changed since") || read(t, files[3]) != "// mine\n" || read(t, files[29]) != "// one\n" {
		t.Errorf("it replaced a file that the user has changed: %s", message)
	}
}

func TestCountChanges(t *testing.T) {
	for _, c := range []struct {
		before, after  string
		added, removed int
	}{
		{"a\nb\nc\n", "a\nb\nc\n", 0, 0},
		{"", "a\nb\n", 2, 0},
		{"a\nb\nc\nd\n", "a\nx\nc\ny\nd\n", 2, 1},
		{"a\nb\n", "b\na\n", 1, 1},
	} {
		if added, removed := countChanges(c.before, c.after); added != c.added || removed != c.removed {
			t.Errorf("%q to %q: +%d -%d", c.before, c.after, added, removed)
		}
	}
}
