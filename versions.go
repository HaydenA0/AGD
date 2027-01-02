package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Trying several versions of some lines: each one is compiled, and then they
// run in turns to find out which is the fastest. That happens in a copy of the
// project (see sandbox.go), so the user's files are never changed for it, and
// nothing has to be undone if agd is stopped in the middle. Only useVersion
// writes to the user's file, when asked to.

const (
	mostVersions = 8
	defaultRuns  = 20
	leastRuns    = 5 // with fewer nothing can be told apart
	mostRuns     = 1000
	keptBackups  = 50
	tiedBelow    = 0.01 // smaller differences can come from where the code happens to be in memory
)

// versions is what the user tries, with the results. It is saved after every
// change, so it is still there after a crash. That is either some lines of a
// file, or the whole project, see snapshots.go.
type versions struct {
	Path    string   `json:"path"`
	Line    int      `json:"line"`    // the first one of the lines
	Texts   []string `json:"texts"`   // the first is what was in the file
	Applied int      `json:"applied"` // the one that is in the file now

	Project bool     `json:"project"`
	Trees   []string `json:"trees"` // the ids of snapshots
	Tried   string   `json:"tried"` // what was in the files for the results, if that is another one

	Runs int  `json:"runs"` // of each
	Open bool `json:"open"` // whether the page shows it

	Results []versionResult `json:"results"` // as many as Texts or all(), or none
	Verdict string          `json:"verdict"`
	Fastest []int           `json:"fastest"` // several if they are too close
	Backup  string          `json:"backup"`  // the text file with all versions
}

type versionResult struct {
	State  string       `json:"state"`  // building, ready or failed
	Errors string       `json:"errors"` // of the compiler
	Note   string       `json:"note"`   // what is suspicious about it
	Runs   []versionRun `json:"runs"`
	WallMs float64      `json:"wallMs"` // the median
	CPUMs  float64      `json:"cpuMs"`

	Memory *versionMemory `json:"memory"` // nil until it is measured
}

type versionRun struct {
	WallMs float64 `json:"wallMs"`
	CPUMs  float64 `json:"cpuMs"`
}

func (v *versions) clone() *versions {
	c := *v
	c.Texts, c.Fastest, c.Results = slices.Clone(v.Texts), slices.Clone(v.Fastest), slices.Clone(v.Results)
	c.Trees = slices.Clone(v.Trees)
	return &c
}

// all returns the ids of the snapshots that are compared.
func (v *versions) all() []string {
	if v.Tried == "" {
		return slices.Clone(v.Trees)
	}
	return append(slices.Clone(v.Trees), v.Tried)
}

// same reports whether both compare the same code.
func (v *versions) same(o *versions) bool {
	return v.Project == o.Project && slices.Equal(v.Trees, o.Trees) && v.Path == o.Path && v.Line == o.Line && slices.Equal(v.Texts, o.Texts)
}

// versionsFolder returns where the versions and their backups are kept.
func versionsFolder(project string) (string, error) {
	file, err := projectFile(project)
	return filepath.Join(filepath.Dir(file), "versions", strings.TrimSuffix(filepath.Base(file), ".json")), err
}

func (d *debugger) saveVersions(v *versions) error {
	folder, err := versionsFolder(d.folder)
	if err != nil {
		return err
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(folder, "last.json"), data)
}

// lastVersions returns a copy of what was tried last, also before agd was
// started again, or nil.
func (d *debugger) lastVersions() *versions {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.versions == nil {
		folder, err := versionsFolder(d.folder)
		if err != nil {
			return nil
		}
		data, err := os.ReadFile(filepath.Join(folder, "last.json"))
		v := &versions{}
		if err != nil || json.Unmarshal(data, v) != nil || !v.Project && len(v.Texts) == 0 {
			return nil
		}
		// It was interrupted. Without all runs there is no result.
		count := map[string]int{}
		for _, r := range v.Results {
			count[r.State]++
		}
		if v.Verdict == "" && (count["failed"] == 0 || count["failed"]+count["ready"] < len(v.Results)) {
			v.Results, v.Tried = nil, ""
		}
		d.versions = v
	}
	return d.versions.clone()
}

// setVersions shows v to the page, and remembers it.
func (d *debugger) setVersions(v *versions) error {
	d.mu.Lock()
	d.versions = v.clone()
	d.tried++
	d.mu.Unlock()
	d.update(func(*debugState) {})
	return d.saveVersions(v)
}

// editVersions takes what the user typed. Results of other texts are dropped.
func (d *debugger) editVersions(v versions) error {
	if v.Project {
		v.Path, v.Line, v.Texts, v.Applied = "", 0, nil, 0
		d.storeMu.Lock()
		err := d.loadSnapshots()
		for _, id := range v.Trees {
			if err == nil && d.snapshotOf(id) == nil {
				err = errors.New("there is no such version")
			}
		}
		d.storeMu.Unlock()
		if err != nil {
			return err
		}
	} else if v.Trees = nil; len(v.Texts) == 0 || len(v.Texts) > mostVersions || v.Line < 1 {
		return fmt.Errorf("there must be 2 to %d versions", mostVersions)
	}
	old := d.lastVersions()
	d.mu.Lock()
	busy := d.build != nil
	d.mu.Unlock()
	if old != nil && old.same(&v) {
		old.Open, old.Runs = v.Open, v.Runs
		if busy { // the run saves it with the results
			d.mu.Lock()
			d.versions.Open = v.Open
			d.mu.Unlock()
			return nil
		}
		return d.setVersions(old)
	}
	if busy {
		return errBusy
	}
	if old != nil && !old.Project && !v.Project && old.Path == v.Path && old.Line == v.Line && len(v.Texts) > old.Applied && old.Texts[0] == v.Texts[0] && old.Texts[old.Applied] == v.Texts[old.Applied] {
		v.Applied = old.Applied
	} else {
		v.Applied = 0
	}
	v.Results, v.Verdict, v.Fastest, v.Backup, v.Tried = nil, "", nil, "", ""
	// What was typed but never tried would be lost with other lines.
	if old != nil && !old.Project && old.Backup == "" && (v.Project || old.Path != v.Path || old.Texts[0] != v.Texts[0]) &&
		slices.ContainsFunc(old.Texts, func(text string) bool { return text != old.Texts[0] }) {
		if _, err := d.backup(old); err != nil {
			return err
		}
	}
	return d.setVersions(&v)
}

// locate finds which of the versions is in the file, and at which line.
func (v *versions) locate(file string) (line, which int, err error) {
	lines := strings.SplitAfter(strings.ReplaceAll(file, "\r\n", "\n"), "\n")
	isAt := func(text []string, at int) bool {
		if at < 0 || at+len(text) > len(lines) {
			return false
		}
		for i, want := range text {
			if strings.TrimSuffix(lines[at+i], "\n") != want {
				return false
			}
		}
		return true
	}
	// The one that should be there goes first. Of the others the longest, as
	// one version can begin like another.
	order := make([]int, len(v.Texts))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int {
		if (a == v.Applied) != (b == v.Applied) {
			if a == v.Applied {
				return -1
			}
			return 1
		}
		return cmp.Compare(len(v.Texts[b]), len(v.Texts[a]))
	})
	for _, i := range order {
		if isAt(strings.Split(v.Texts[i], "\n"), v.Line-1) {
			return v.Line, i, nil
		}
	}
	// Lines above can have been added or removed. But it has to be clear which
	// place is meant.
	text := strings.Split(v.Texts[v.Applied], "\n")
	found := 0
	for at := range lines {
		if isAt(text, at) {
			if found > 0 {
				return 0, 0, errors.New("the lines were moved, and are in the file more than once. Select them again")
			}
			found = at + 1
		}
	}
	if found == 0 || strings.TrimSpace(v.Texts[v.Applied]) == "" {
		return 0, 0, errors.New("the selected lines were changed in the file. Select them again. To write versions in your own editor, use \"Keep as version\"")
	}
	return found, v.Applied, nil
}

// with returns the file with the lines of one version in place of another.
func (v *versions) with(file string, line, old, now int) string {
	newline := "\n"
	if strings.Contains(file, "\r\n") {
		newline = "\r\n"
	}
	lines := strings.SplitAfter(file, "\n")
	end := line - 1 + strings.Count(v.Texts[old], "\n") + 1
	text := strings.ReplaceAll(v.Texts[now], "\n", newline)
	if strings.HasSuffix(lines[end-1], "\n") {
		text += newline
	}
	return strings.Join(lines[:line-1], "") + text + strings.Join(lines[end:], "")
}

// backup writes all versions to a text file that people can read.
func (d *debugger) backup(v *versions) (string, error) {
	folder, err := versionsFolder(d.folder)
	if err != nil {
		return "", err
	}
	path := v.Backup
	if path == "" {
		path = filepath.Join(folder, time.Now().Format("2006-01-02 15.04.05.000")+".txt")
	}
	var text strings.Builder
	about, codes, err := d.codeOf(v)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&text, "Versions of %s\n", about)
	if v.Verdict != "" {
		fmt.Fprintf(&text, "%s\n", v.Verdict)
	}
	for i, code := range codes {
		name := ""
		if i == 0 && !v.Project {
			name = " (the code that was in the file)"
		}
		fmt.Fprintf(&text, "\n===== Version %d%s =====\n", i+1, name)
		if i < len(v.Results) && v.Results[i].WallMs > 0 {
			r := v.Results[i]
			fmt.Fprintf(&text, "----- %d runs, median wall time %.3f ms, CPU time %.3f ms -----\n", len(r.Runs), r.WallMs, r.CPUMs)
			if m := r.Memory; m != nil {
				fmt.Fprintf(&text, "----- %d allocations, %d bytes", m.Count, m.Bytes)
				if m.Unknown == "" {
					fmt.Fprintf(&text, ", allocating took %s%.3f ms", map[bool]string{true: "less than "}[m.AtMost], m.Ms)
				}
				text.WriteString(" -----\n")
			}
		}
		text.WriteString(code + "\n")
	}
	if err := writePrivate(path, []byte(text.String())); err != nil {
		return "", err
	}
	// The names begin with the time, so the oldest are the first.
	if old, err := filepath.Glob(filepath.Join(folder, "2*")); err == nil && len(old) > keptBackups {
		slices.Sort(old)
		for _, name := range old[:len(old)-keptBackups] {
			os.Remove(name)
		}
	}
	return path, nil
}

// codeOf returns the code of each version. Of the whole project that is only the
// files that are not the same in all versions.
func (d *debugger) codeOf(v *versions) (about string, codes []string, err error) {
	if !v.Project {
		return fmt.Sprintf("%s, from line %d", filepath.Join(d.folder, v.Path), v.Line), v.Texts, nil
	}
	d.storeMu.Lock()
	defer d.storeMu.Unlock()
	var all []*snapshot
	changed := map[string]bool{}
	for _, id := range v.all() {
		s := d.snapshotOf(id)
		if s == nil {
			return "", nil, errors.New("there is no such version")
		}
		all = append(all, s)
		for path := range union(all[0].Files, s.Files) {
			changed[path] = changed[path] || all[0].Files[path] != s.Files[path]
		}
	}
	for _, s := range all {
		var text strings.Builder
		fmt.Fprintf(&text, "(%s, %s)\n", strings.TrimSpace(s.Kind+" "+s.Commit), s.When.Format("2006-01-02 15:04:05"))
		for _, path := range slices.Sorted(maps.Keys(changed)) {
			if !changed[path] {
				continue
			}
			if _, ok := s.Files[path]; !ok {
				fmt.Fprintf(&text, "\n--- %s is not there ---\n", path)
				continue
			}
			data, err := d.contentOf(s, path)
			if err != nil {
				return "", nil, err
			}
			fmt.Fprintf(&text, "\n--- %s ---\n%s", path, data)
		}
		codes = append(codes, text.String())
	}
	return d.folder + ". Files that are the same in all of them are left out", codes, nil
}

// useVersion puts a version into the user's file. The file is replaced in one
// step, so that there is always a complete one.
func (d *debugger) useVersion(root *os.Root, which int) error {
	d.writing.Lock() // agd must not end in the middle
	defer d.writing.Unlock()
	d.mu.Lock()
	busy := d.build != nil || d.session != nil
	d.mu.Unlock()
	if busy {
		return errBusy
	}
	v := d.lastVersions()
	if v != nil && v.Project && which >= 0 && which < len(v.all()) {
		left, err := d.useSnapshot(context.Background(), v.all()[which])
		if err != nil {
			return err
		}
		message := fmt.Sprintf("Version %d is in your files now. Your code from before is kept", which+1)
		if len(left) > 0 {
			message += fmt.Sprintf(". Not in that version, and left as they are: %s", strings.Join(left, ", "))
		}
		d.update(func(st *debugState) { st.Message = message })
		return d.setVersions(v)
	}
	if v == nil || which < 0 || which >= len(v.Texts) {
		return errors.New("there is no such version")
	}
	if which > 0 && (which >= len(v.Results) || v.Results[which].State != "ready") {
		return errors.New("compile that version first")
	}
	data, err := readFile(root, v.Path)
	if err != nil {
		return err
	}
	line, old, err := v.locate(string(data))
	if err != nil {
		return err
	}
	if old != which {
		folder, err := versionsFolder(d.folder)
		if err != nil {
			return err
		}
		// The whole file as it was, in case the user wants it back.
		name := time.Now().Format("2006-01-02 15.04.05.000") + " before " + filepath.Base(v.Path)
		if err := writePrivate(filepath.Join(folder, name), data); err != nil {
			return fmt.Errorf("the file was not changed, because there is no backup of it: %w", err)
		}
		if err := replaceFile(root, v.Path, data, []byte(v.with(string(data), line, old, which))); err != nil {
			return fmt.Errorf("the file was not changed: %w", err)
		}
	}
	v.Line, v.Applied = line, which
	return d.setVersions(v)
}

// replaceFile writes a new file next to the old one, and then gives it the name
// of the old one, which the kernel does at once. old is what should be in it.
func replaceFile(root *os.Root, path string, old, now []byte) error {
	s, err := stageFile(root, path, old, true, now)
	if err != nil {
		return err
	}
	defer s.drop()
	if err := s.check(); err != nil {
		return err
	}
	return s.finish()
}

// stagedFile is a new file that is ready to take the place of another one.
type stagedFile struct {
	root        *os.Root
	path, fresh string
	existed     bool
	old, now    []byte
}

// freshName is always the same, so that a crash can't leave more than one
// behind.
func freshName(path string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".agd-new")
}

func stageFile(root *os.Root, path string, old []byte, exists bool, now []byte) (*stagedFile, error) {
	mode := os.FileMode(0o644)
	if exists {
		real, err := filepath.EvalSymlinks(filepath.Join(root.Name(), path))
		if err != nil {
			return nil, err
		}
		folder, err := filepath.EvalSymlinks(root.Name())
		if err != nil {
			return nil, err
		}
		if path, err = filepath.Rel(folder, real); err != nil || !filepath.IsLocal(path) {
			return nil, errors.New("it is outside of the folder")
		}
		info, err := root.Stat(path)
		if err != nil {
			return nil, err
		}
		mode = info.Mode().Perm()
	} else if err := root.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	s := &stagedFile{root, path, freshName(path), exists, old, now}
	if err := root.Remove(s.fresh); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	file, err := root.OpenFile(s.fresh, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return nil, err
	}
	_, err = file.Write(now)
	if exists {
		err = errors.Join(err, file.Chmod(mode))
	}
	err = errors.Join(err, file.Sync()) // on the disk before it gets the name
	if err = errors.Join(err, file.Close()); err != nil {
		s.drop()
		return nil, err
	}
	return s, nil
}

// check reports whether the old file is still what it was.
func (s *stagedFile) check() error {
	data, err := s.root.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) && !s.existed {
		return nil
	}
	if err != nil || !s.existed || !bytes.Equal(data, s.old) {
		return errors.Join(fmt.Errorf("another program has just changed %s", s.path), err)
	}
	return nil
}

func (s *stagedFile) finish() error {
	if err := s.root.Rename(s.fresh, s.path); err != nil {
		return err
	}
	if folder, err := s.root.Open(filepath.Dir(s.path)); err == nil {
		folder.Sync()
		folder.Close()
	}
	return nil
}

func (s *stagedFile) drop() { s.root.Remove(s.fresh) } // it is gone if everything went well

// tryVersions compiles all versions, and runs them if there are no errors. It
// returns once that is under way.
func (d *debugger) tryVersions(root *os.Root, v versions, t *target, arguments []string) error {
	if t == nil {
		return errors.New("trying versions needs a cargo project, as agd has to build them")
	}
	if !v.Project && (len(v.Texts) < 2 || len(v.Texts) > mostVersions) {
		return fmt.Errorf("there must be 2 to %d versions", mostVersions)
	}
	if v.Runs < leastRuns || v.Runs > mostRuns {
		return fmt.Errorf("the number of runs must be from %d to %d", leastRuns, mostRuns)
	}
	for i, text := range v.Texts {
		for j := range i {
			if strings.TrimSpace(text) == strings.TrimSpace(v.Texts[j]) {
				return fmt.Errorf("versions %d and %d are the same", j+1, i+1)
			}
		}
	}
	if err := d.editVersions(v); err != nil {
		return err
	}
	current := d.lastVersions()
	var put []func(*sandbox) error
	var err error
	if v.Project {
		put, err = d.prepareTrees(current)
	} else {
		put, err = d.prepareLines(root, current)
	}
	if err != nil {
		return err
	}
	current.Open = true
	current.Results, current.Verdict, current.Fastest, current.Backup = make([]versionResult, len(put)), "", nil, ""

	before := d.snapshot()
	ctx, b, err := d.beginBuild(modeProfile, "Copying the project", languageRust)
	if err != nil {
		return err
	}
	d.update(func(st *debugState) { st.TryingVersions = true })
	// Before anything else happens.
	if current.Backup, err = d.backup(current); err == nil {
		err = d.setVersions(current)
	}
	finish := func(message string) {
		d.endBuild(b)
		d.update(func(st *debugState) {
			*st = debugState{Status: "idle", Mode: modeProfile, Message: message, Output: before.Output, Language: st.Language, CanRepeat: before.CanRepeat}
		})
		close(b.done)
	}
	if err != nil {
		finish("")
		return fmt.Errorf("could not save the versions: %w", err)
	}
	d.mu.Lock()
	input := ""
	if d.typedFor == typedKey(t, arguments) {
		input = d.typed
	}
	d.mu.Unlock()
	go func() {
		message, err := d.measureVersions(ctx, current, put, *t, arguments, input)
		if ctx.Err() != nil && current.Verdict == "" {
			message = "Stopped. Your files were not changed"
			if slices.ContainsFunc(current.Results, func(r versionResult) bool { return r.State != "failed" }) {
				current.Results, current.Tried = nil, ""
			}
		} else if err != nil {
			message = "Could not try the versions: " + err.Error()
			current.Verdict, current.Fastest = "", nil
			current.Results, current.Tried = nil, ""
		}
		d.mu.Lock()
		current.Open = d.versions.Open
		d.mu.Unlock()
		if current.Verdict != "" {
			if _, err := d.backup(current); err != nil {
				message += ". The result could not be saved: " + err.Error()
			}
		}
		if err := d.setVersions(current); err != nil {
			message += ". The versions could not be saved: " + err.Error()
		}
		finish(message)
	}()
	return nil
}

// prepareLines returns for each version how to put it into the sandbox.
func (d *debugger) prepareLines(root *os.Root, v *versions) ([]func(*sandbox) error, error) {
	data, err := readFile(root, v.Path)
	if err != nil {
		return nil, err
	}
	line, old, err := v.locate(string(data))
	if err != nil {
		return nil, err
	}
	var put []func(*sandbox) error
	for i := range v.Texts {
		file := []byte(v.with(string(data), line, old, i))
		put = append(put, func(box *sandbox) error { return box.write(filepath.Join(d.folder, v.Path), file) })
	}
	v.Line, v.Applied = line, old
	return put, nil
}

// prepareTrees also takes a snapshot of the files, which are the last version
// if they are not the same as another one. So the user can go on editing.
func (d *debugger) prepareTrees(v *versions) ([]func(*sandbox) error, error) {
	d.storeMu.Lock()
	defer d.storeMu.Unlock()
	disk, err := d.scan(context.Background(), false)
	if err != nil {
		return nil, err
	}
	var all []*snapshot
	same := 0
	for i, id := range v.Trees {
		s := d.snapshotOf(id)
		if s == nil {
			return nil, errors.New("there is no such version")
		}
		for j, o := range all {
			if o.same(s) {
				return nil, fmt.Errorf("versions %d and %d are the same", j+1, i+1)
			}
		}
		if s.same(disk) {
			same = i + 1
		}
		all = append(all, s)
	}
	if v.Tried = ""; same == 0 {
		if disk, err = d.storeSnapshot(disk, snapshotTried); err != nil {
			return nil, fmt.Errorf("could not save the versions: %w", err)
		}
		v.Tried, all = disk.ID, append(all, disk)
	}
	switch {
	case len(all) > mostVersions:
		return nil, fmt.Errorf("there can be at most %d versions. Remove one first", mostVersions)
	case len(all) < 2 && same > 0:
		return nil, errors.New("your files are the same as version 1. Change them in your editor and save")
	case len(all) < 2:
		return nil, errors.New("there is nothing to compare your files with. Add another version")
	}
	var put []func(*sandbox) error
	for _, s := range all {
		put = append(put, func(box *sandbox) error { return box.apply(s, d.stored) })
	}
	return put, nil
}

// typedKey tells for which program the user typed something.
func typedKey(t *target, arguments []string) string {
	return fmt.Sprintf("%s %s %s %s %q", t.Package, t.Kind, t.Name, t.Test, arguments)
}

// measureVersions builds the versions and runs the programs. put changes the copy
// of the project into one of them. Results go into v.
func (d *debugger) measureVersions(ctx context.Context, v *versions, put []func(*sandbox) error, t target, arguments []string, input string) (string, error) {
	box, err := newSandbox(d.folder)
	if err != nil {
		return "", err
	}
	defer box.close()
	if err := box.sync(ctx); err != nil {
		return "", err
	}
	inCopy, targetErr := box.target(t)
	show := func() error {
		d.mu.Lock()
		v.Open = d.versions.Open
		d.mu.Unlock()
		return d.setVersions(v)
	}
	programs := make([]string, len(put))
	home, failed := "", 0
	for i := range put {
		d.update(func(st *debugState) {
			st.Message = fmt.Sprintf("Compiling version %d of %d. Your files stay as they are", i+1, len(put))
		})
		v.Results[i].State = "building"
		if err := show(); err != nil {
			return "", err
		}
		if err := put[i](box); err != nil {
			return "", err
		}
		use, err := inCopy, targetErr
		if v.Project {
			// It can be another one, as Cargo.toml is part of the version. If
			// that is broken, cargo will say why.
			if own, ownErr := box.target(t); ownErr == nil {
				use, err = own, nil
			} else if err != nil {
				err = ownErr
			}
		}
		if err != nil {
			if !v.Project {
				return "", err
			}
			v.Results[i].State, v.Results[i].Errors = "failed", err.Error()
			failed++
			continue
		}
		var printed strings.Builder
		program, in, err := cargoBuild(ctx, box.folder, use, func(text string) { printed.WriteString(text) }, append([]string{"--target-dir=" + box.builds}, cargoProfile...)...)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil {
			if buildFailure(err) != "Build failed" {
				return "", err
			}
			v.Results[i].State, v.Results[i].Errors = "failed", compilerErrors(printed.String())
			failed++
			continue
		}
		// The next build gives its program the same name.
		if programs[i], err = box.keep(program, i); err != nil {
			return "", err
		}
		home = in
		v.Results[i].State = "ready"
	}
	if failed > 0 {
		for i := range v.Results {
			v.Results[i].Runs = nil
		}
		return fmt.Sprintf("%s compile, so nothing was run. Your files were not changed", many(failed, "version doesn't", "versions don't")), nil
	}

	how := t.launch(box.folder, home, arguments)
	outputs := make([]map[versionOutput]bool, len(put))
	run := func(i int) (versionRun, error) {
		one, hash, status, err := runVersion(ctx, how, programs[i], input)
		if err == nil {
			if outputs[i] == nil {
				outputs[i] = map[versionOutput]bool{}
			}
			outputs[i][versionOutput{hash, status}] = true
		}
		return one, err
	}
	// The first runs are slower, as the files are not in memory yet. They also
	// tell how long it will take.
	round := 0.0
	for i := range put {
		d.update(func(st *debugState) { st.Message = fmt.Sprintf("Warming up with version %d of %d", i+1, len(put)) })
		one, err := run(i)
		if err != nil {
			return "", err
		}
		round += one.WallMs
	}
	shown := time.Time{}
	for r := range v.Runs {
		for turn := range put {
			// In turns, as the computer doesn't stay equally fast, and not
			// always after the same one.
			i := (r + turn) % len(put)
			one, err := run(i)
			if err != nil {
				return "", err
			}
			v.Results[i].Runs = append(v.Results[i].Runs, one)
			if time.Since(shown) < 150*time.Millisecond {
				continue
			}
			shown = time.Now()
			d.mu.Lock()
			v.Open = d.versions.Open
			d.versions = v.clone() // not saved, as it is useless without the rest
			d.tried++
			d.mu.Unlock()
			left := time.Duration(round * float64(v.Runs-r) * float64(time.Millisecond))
			d.update(func(st *debugState) {
				st.Message = fmt.Sprintf("Round %d of %d, about %.0f s left", r+1, v.Runs, math.Ceil(left.Seconds()))
			})
		}
	}
	for i := range v.Results {
		r := &v.Results[i]
		r.WallMs = median(r.Runs, func(r versionRun) float64 { return r.WallMs })
		r.CPUMs = median(r.Runs, func(r versionRun) float64 { return r.CPUMs })
		for o := range outputs[i] {
			if o.status.Signaled() {
				r.Note = "It was ended by " + o.status.Signal().String()
			} else if o.status.ExitStatus() != 0 {
				r.Note = fmt.Sprintf("It exits with code %d", o.status.ExitStatus())
			}
		}
		// If the first one doesn't always print the same, that is normal.
		if r.Note == "" && i > 0 && len(outputs[0]) == 1 && len(outputs[i]) == 1 {
			for o := range outputs[i] {
				if !outputs[0][o] {
					r.Note = "It prints something else than version 1, so it may not do the same"
				}
			}
		}
	}
	v.Fastest, v.Verdict = judge(v.Results)
	if err := show(); err != nil {
		return "", err
	}

	// Now everything that can't change the verdict any more.
	message := ""
	for i := range v.Results {
		r := &v.Results[i]
		if len(outputs[i]) == 0 {
			continue
		}
		var ended versionOutput
		for ended = range outputs[i] {
		}
		run := &progress{d: d, what: fmt.Sprintf("Counting the allocations of version %d of %d", i+1, len(put)), timed: r.CPUMs / 1000}
		d.update(func(st *debugState) { st.Message = run.text(0) })
		memory, err := measureMemory(ctx, box.folder, programs[i], how, input, r.CPUMs, ended, run)
		if ctx.Err() != nil {
			return v.Verdict + ". Stopped before all allocations were counted", nil
		}
		if err != nil {
			message += fmt.Sprintf(". The allocations of version %d were not counted: %s", i+1, err)
			continue
		}
		r.Memory = memory
		if err := show(); err != nil {
			return "", err
		}
	}
	v.Verdict += memoryDifference(v.Results, v.Fastest)
	return v.Verdict + message, nil
}

// versionOutput is how a run ended, and a hash of what it printed.
type versionOutput struct {
	hash   [sha256.Size]byte
	status syscall.WaitStatus
}

// memoryDifference adds to the verdict how the allocations of the fastest
// version are different from those of version 1. That doesn't have to be the
// reason, but it often is.
func memoryDifference(results []versionResult, fastest []int) string {
	if len(fastest) != 1 || fastest[0] == 0 {
		return ""
	}
	before, now := results[0].Memory, results[fastest[0]].Memory
	if before == nil || now == nil {
		return ""
	}
	a, b := float64(before.Count), float64(now.Count)
	if math.Abs(a-b) < 0.1*max(a, b) || max(a, b) < 100 {
		return ""
	}
	return fmt.Sprintf(". It allocates %s times instead of %s", thousands(now.Count), thousands(before.Count))
}

// thousands writes 12345 as 12,345.
func thousands(n uint64) string {
	text := fmt.Sprint(n)
	for i := len(text) - 3; i > 0; i -= 3 {
		text = text[:i] + "," + text[i:]
	}
	return text
}

// many is for "1 version doesn't" and "2 versions don't".
func many(n int, one, more string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, more)
}

// compilerErrors leaves out cargo's own messages and the warnings before the
// first error.
func compilerErrors(text string) string {
	if i := strings.Index("\n"+text, "\nerror"); i >= 0 {
		return strings.TrimSpace(text[i:])
	}
	return strings.TrimSpace(text)
}

// runVersion runs a program to its end, and returns also a hash of what it
// printed. The program doesn't outlive agd.
func runVersion(ctx context.Context, how launchOptions, program, input string) (one versionRun, printed [sha256.Size]byte, status syscall.WaitStatus, err error) {
	// Pdeathsig is for when the thread that started the program ends.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	cmd := how.command(program)
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	hash := sha256.New()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(input), hash, io.Discard
	began := time.Now()
	if err = cmd.Start(); err != nil {
		return one, printed, 0, err
	}
	pid := cmd.Process.Pid
	ended := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		select {
		case <-ctx.Done():
			syscall.Kill(-pid, syscall.SIGKILL)
		case <-ended:
		}
	}()
	err = cmd.Wait()
	wall := time.Since(began)
	close(ended)
	<-stopped
	syscall.Kill(-pid, syscall.SIGKILL) // its child processes
	if ctx.Err() != nil {
		return one, printed, 0, ctx.Err()
	}
	if cmd.ProcessState == nil {
		return one, printed, 0, err
	}
	cpu := cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	hash.Sum(printed[:0])
	return versionRun{wall.Seconds() * 1000, cpu.Seconds() * 1000}, printed, cmd.ProcessState.Sys().(syscall.WaitStatus), nil
}

func median(runs []versionRun, of func(versionRun) float64) float64 {
	values := make([]float64, len(runs))
	for i, r := range runs {
		values[i] = of(r)
	}
	slices.Sort(values)
	if n := len(values); n == 0 {
		return 0
	} else if n%2 == 0 {
		return (values[n/2-1] + values[n/2]) / 2
	} else {
		return values[n/2]
	}
}

// judge returns the fastest versions by wall time. These are several if the
// runs don't show clearly which of them is faster.
func judge(results []versionResult) (fastest []int, verdict string) {
	best := 0
	for i, r := range results {
		if r.WallMs < results[best].WallMs {
			best = i
		}
	}
	for i, r := range results {
		// With more versions, it gets more likely that one is only lucky.
		clear := chanceOfSame(r.Runs, results[best].Runs)*float64(len(results)-1) < 0.05
		if i == best || !clear || r.WallMs < results[best].WallMs*(1+tiedBelow) {
			fastest = append(fastest, i)
		}
	}
	ms := func(i int) string { return duration(time.Duration(results[i].WallMs * float64(time.Millisecond))) }
	if len(fastest) == len(results) {
		all := fmt.Sprintf("all %d", len(results))
		if len(results) == 2 {
			all = "both"
		}
		return fastest, fmt.Sprintf("No clear difference: %s versions take about %s", all, ms(best))
	}
	compared := ""
	if !slices.Contains(fastest, 0) {
		compared = fmt.Sprintf(", %s less than version 1 (%s)", percent(1-results[best].WallMs/results[0].WallMs), ms(0))
	}
	if len(fastest) == 1 {
		if best == 0 {
			second := math.Inf(1)
			for _, r := range results[1:] {
				second = min(second, r.WallMs)
			}
			return fastest, fmt.Sprintf("Version 1 is still the fastest: %s. The next one takes %s more", ms(0), percent(second/results[0].WallMs-1))
		}
		return fastest, fmt.Sprintf("Version %d is the fastest: %s%s", best+1, ms(best), compared)
	}
	var names []string
	for _, i := range fastest {
		names = append(names, fmt.Sprint(i+1))
	}
	last := len(names) - 1
	return fastest, fmt.Sprintf("Versions %s and %s are the fastest, with no clear difference between them: about %s%s", strings.Join(names[:last], ", "), names[last], ms(best), compared)
}

func percent(part float64) string {
	if part < 0.1 {
		return fmt.Sprintf("%.1f%%", 100*part)
	}
	return fmt.Sprintf("%.0f%%", 100*part)
}

// chanceOfSame returns how likely the wall times would differ at least this
// much if both programs were equally fast. This is the Mann-Whitney U test,
// which doesn't mind a few runs that were slowed down by something else.
func chanceOfSame(a, b []versionRun) float64 {
	type value struct {
		ms    float64
		first bool
	}
	var all []value
	for _, r := range a {
		all = append(all, value{r.WallMs, true})
	}
	for _, r := range b {
		all = append(all, value{r.WallMs, false})
	}
	slices.SortFunc(all, func(x, y value) int { return cmp.Compare(x.ms, y.ms) })
	ranks, ties := 0.0, 0.0
	for i := 0; i < len(all); {
		end := i
		for end < len(all) && all[end].ms == all[i].ms {
			end++
		}
		same := float64(end - i)
		ties += same*same*same - same
		for _, v := range all[i:end] {
			if v.first {
				ranks += float64(i+end+1) / 2
			}
		}
		i = end
	}
	n, m := float64(len(a)), float64(len(b))
	total := n + m
	spread := math.Sqrt(n * m / 12 * (total + 1 - ties/(total*(total-1))))
	if spread == 0 || math.IsNaN(spread) {
		return 1
	}
	distance := math.Abs(ranks-n*(n+1)/2-n*m/2) - 0.5
	return min(1, math.Erfc(max(0, distance)/spread/math.Sqrt2))
}
