package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Snapshots are the source code of a cargo project at some moment, so that it
// can still be compared after the user has gone on editing. They are kept
// outside of the project. Every file is stored once, under the hash of its
// content.

const (
	snapshotKept    = "kept"    // the user asked for it
	snapshotBefore  = "before"  // replaced by another version
	snapshotProfile = "profile" // what was profiled
	snapshotRun     = "run"     // what was run
	snapshotTried   = "tried"   // compared with others
	snapshotCommit  = "commit"  // the last commit
)

// How many there can be of each kind. Older ones are deleted.
var mostSnapshots = map[string]int{snapshotKept: 100, snapshotBefore: 50, snapshotProfile: 10, snapshotRun: 10, snapshotTried: 20, snapshotCommit: 5}

const mostCode = 256 << 20 // bytes

type snapshot struct {
	ID      string            `json:"id"`
	Kind    string            `json:"kind"`
	When    time.Time         `json:"when"`
	Commit  string            `json:"commit,omitempty"` // its short hash and subject
	Folders []string          `json:"folders"`          // of the packages
	Files   map[string]string `json:"files"`            // absolute path -> hash

	data map[string][]byte // by hash, until it is stored
}

func (s *snapshot) same(o *snapshot) bool { return maps.Equal(s.Files, o.Files) }

// codeStore has the snapshots of the project, guarded by debugger.storeMu.
type codeStore struct {
	loaded    bool
	snapshots []*snapshot // the oldest first
	folders   []string    // of the project, or nil
	skip      string      // cargo's target directory
	hashes    map[string]hashedFile
	changes   map[[2]string][2]int // by two hashes
}

type hashedFile struct {
	size     int64
	modified time.Time
	hash     string
}

// isCode reports whether a file is part of a version. Others, such as what the
// program reads and writes, are the same for all versions.
func isCode(path string) bool {
	switch filepath.Base(path) {
	case "Cargo.toml", "Cargo.lock", "rust-toolchain", "rust-toolchain.toml":
		return true
	case "config", "config.toml":
		return filepath.Base(filepath.Dir(path)) == ".cargo"
	}
	switch filepath.Ext(path) {
	case ".rs", ".c", ".h", ".cc", ".cpp", ".cxx", ".hpp", ".s", ".S", ".asm", ".glsl", ".wgsl", ".vert", ".frag", ".comp", ".proto":
		return true
	}
	return false
}

// scan returns the code that is on the disk now. quick is for asking often: it
// has no data, and may miss that the project got another package.
func (d *debugger) scan(ctx context.Context, quick bool) (*snapshot, error) {
	c := &d.store
	if !quick || c.folders == nil {
		folders, skip, err := projectFolders(ctx, d.folder)
		if err != nil {
			return nil, err
		}
		c.folders, c.skip = folders, skip
	}
	s := &snapshot{When: time.Now(), Folders: c.folders, Files: map[string]string{}, data: map[string][]byte{}}
	hashes, total := map[string]hashedFile{}, int64(0)
	for _, folder := range c.folders {
		err := filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) { // editors delete files while they save
				return nil
			} else if err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if entry.IsDir() {
				if path != folder && isSkipped(path, c.skip) {
					return fs.SkipDir
				}
				return nil
			}
			if !entry.Type().IsRegular() || !isCode(path) {
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return nil
			}
			if total += info.Size(); total > mostCode {
				return fmt.Errorf("the project has more than %d MB of code", mostCode>>20)
			}
			known := c.hashes[path]
			if !quick || known.size != info.Size() || !known.modified.Equal(info.ModTime()) {
				data, err := os.ReadFile(path)
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				} else if err != nil {
					return err
				}
				known = hashedFile{info.Size(), info.ModTime(), hashOf(data)}
				if !quick {
					s.data[known.hash] = data
				}
			}
			// A change right after this one could have the same time.
			if time.Since(info.ModTime()) > time.Second {
				hashes[path] = known
			}
			s.Files[path] = known.hash
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	c.hashes = hashes
	return s, nil
}

func hashOf(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

// scanCommit returns the code of the last commit. Files that are not in the
// commit are as they are on the disk: git may have been told to ignore some
// that the project needs.
func (d *debugger) scanCommit(ctx context.Context) (*snapshot, error) {
	s, err := d.scan(ctx, false)
	if err != nil {
		return nil, err
	}
	s.Kind = snapshotCommit
	git := func(folder, input string, args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", folder}, args...)...)
		cmd.Stdin = strings.NewReader(input)
		return cmd.Output()
	}
	out, err := git(d.folder, "", "log", "-1", "--format=%h %s")
	if err != nil {
		return nil, errors.New("there is no commit of this project")
	}
	s.Commit = strings.TrimSpace(string(out))
	for _, folder := range s.Folders {
		list, err := git(folder, "", "ls-tree", "-r", "-z", "HEAD")
		if err != nil {
			continue // it isn't in a repository
		}
		var paths []string
		var ask strings.Builder
		for entry := range strings.SplitSeq(string(list), "\x00") { // mode type hash \t path
			about, name, _ := strings.Cut(entry, "\t")
			if fields := strings.Fields(about); len(fields) == 3 && strings.HasPrefix(fields[0], "100") && isCode(name) {
				paths = append(paths, filepath.Join(folder, name))
				ask.WriteString(fields[2] + "\n")
			}
		}
		contents, err := git(folder, ask.String(), "cat-file", "--batch")
		if err != nil {
			return nil, fmt.Errorf("could not read the last commit: %w", err)
		}
		for _, path := range paths { // hash type size \n content \n
			header, rest, _ := bytes.Cut(contents, []byte("\n"))
			fields := strings.Fields(string(header))
			if len(fields) != 3 {
				return nil, errors.New("could not read the last commit")
			}
			size, err := strconv.Atoi(fields[2])
			if err != nil || size+1 > len(rest) {
				return nil, errors.New("could not read the last commit")
			}
			data := slices.Clone(rest[:size])
			contents = rest[size+1:]
			s.Files[path] = hashOf(data)
			s.data[s.Files[path]] = data
		}
	}
	return s, nil
}

// loadSnapshots reads what earlier runs of agd have stored.
func (d *debugger) loadSnapshots() error {
	if d.store.loaded {
		return nil
	}
	folder, err := versionsFolder(d.folder)
	if err != nil {
		return err
	}
	names, err := filepath.Glob(filepath.Join(folder, "snapshots", "*.json"))
	if err != nil {
		return err
	}
	slices.Sort(names) // they begin with the time
	for _, name := range names {
		data, err := os.ReadFile(name)
		s := &snapshot{}
		if err == nil && json.Unmarshal(data, s) == nil && s.ID+".json" == filepath.Base(name) {
			d.store.snapshots = append(d.store.snapshots, s)
		}
	}
	d.store.loaded, d.store.changes = true, map[[2]string][2]int{}
	return nil
}

func (d *debugger) snapshotOf(id string) *snapshot {
	for _, s := range d.store.snapshots {
		if s.ID == id {
			return s
		}
	}
	return nil
}

// storeSnapshot writes it to the disk. If there is one of its kind with the
// same code already, that one is returned, as the latest.
func (d *debugger) storeSnapshot(s *snapshot, kind string) (*snapshot, error) {
	if err := d.loadSnapshots(); err != nil {
		return nil, err
	}
	folder, err := versionsFolder(d.folder)
	if err != nil {
		return nil, err
	}
	path := func(s *snapshot) string { return filepath.Join(folder, "snapshots", s.ID+".json") }
	c := &d.store
	if i := slices.IndexFunc(c.snapshots, func(o *snapshot) bool { return o.Kind == kind && o.Commit == s.Commit && o.same(s) }); i >= 0 {
		old := *c.snapshots[i]
		old.When = s.When
		c.snapshots = append(slices.Delete(c.snapshots, i, i+1), &old)
		s = &old
	} else {
		stored := *s
		stored.Kind, stored.data = kind, nil
		for n := 0; stored.ID == "" || d.snapshotOf(stored.ID) != nil; n++ {
			stored.ID = s.When.Add(time.Duration(n) * time.Microsecond).Format("20060102-150405.000000")
		}
		for hash, data := range s.data {
			file := filepath.Join(folder, "files", hash)
			if info, err := os.Stat(file); err == nil && info.Size() == int64(len(data)) {
				continue
			}
			if err := writeDurable(file, data); err != nil {
				return nil, err
			}
		}
		c.snapshots = append(c.snapshots, &stored)
		s = &stored
	}
	data, err := json.Marshal(s)
	if err == nil {
		err = writeDurable(path(s), data)
	}
	if err != nil {
		c.snapshots = c.snapshots[:len(c.snapshots)-1]
		return nil, err
	}

	// Those that are being compared stay.
	used := []string{s.ID}
	if v := d.lastVersions(); v != nil {
		used = append(used, v.all()...)
	}
	count, removed := map[string]int{}, false
	for i, old := range slices.Backward(c.snapshots) {
		if count[old.Kind]++; count[old.Kind] > mostSnapshots[old.Kind] && !slices.Contains(used, old.ID) {
			os.Remove(path(old))
			c.snapshots = slices.Delete(c.snapshots, i, i+1)
			removed = true
		}
	}
	if removed {
		needed := map[string]bool{}
		for _, s := range c.snapshots {
			for _, hash := range s.Files {
				needed[hash] = true
			}
		}
		files, _ := os.ReadDir(filepath.Join(folder, "files"))
		for _, file := range files {
			if !needed[file.Name()] {
				os.Remove(filepath.Join(folder, "files", file.Name()))
			}
		}
	}
	return s, nil
}

// stored returns the content with the hash.
func (d *debugger) stored(hash string) ([]byte, error) {
	folder, err := versionsFolder(d.folder)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(folder, "files", hash))
	if err == nil && hashOf(data) != hash {
		err = errors.New("a stored version is damaged")
	}
	return data, err
}

// remember stores the code that was just built, so that it can be compared
// later even if the user didn't think of it before editing. s can be nil.
func (d *debugger) remember(s *snapshot, kind string) {
	if s == nil {
		return
	}
	d.storeMu.Lock()
	defer d.storeMu.Unlock()
	d.storeSnapshot(s, kind) // nothing depends on it
}

// beforeBuild returns the code for remember, or nil.
func (d *debugger) beforeBuild(ctx context.Context) *snapshot {
	d.storeMu.Lock()
	defer d.storeMu.Unlock()
	s, _ := d.scan(ctx, false)
	return s
}

// writeDurable is writePrivate for what must not get lost if the computer
// loses power.
func writeDurable(path string, data []byte) error {
	if err := writePrivate(path, data); err != nil {
		return err
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	return file.Sync()
}

// treeView is a version of the project for the page.
type treeView struct {
	ID     string       `json:"id"`
	Kind   string       `json:"kind"`
	When   time.Time    `json:"when"`
	Commit string       `json:"commit"`
	Files  []fileChange `json:"files"`  // since version 1
	OnDisk bool         `json:"onDisk"` // it is what the files have now
}

type fileChange struct {
	Path    string `json:"path"` // relative to the folder
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
}

// changedFiles compares two snapshots.
func (d *debugger) changedFiles(before, after *snapshot) []fileChange {
	changes := []fileChange{}
	for path := range union(before.Files, after.Files) {
		a, b := before.Files[path], after.Files[path]
		if a == b {
			continue
		}
		name, err := filepath.Rel(d.folder, path)
		if err != nil {
			name = path
		}
		count, known := d.store.changes[[2]string{a, b}]
		if !known {
			old, err := d.contentOf(before, path)
			now, err2 := d.contentOf(after, path)
			if err != nil || err2 != nil { // saved again just now
				continue
			}
			count[0], count[1] = countChanges(string(old), string(now))
			d.store.changes[[2]string{a, b}] = count
		}
		changes = append(changes, fileChange{name, count[0], count[1]})
	}
	slices.SortFunc(changes, func(a, b fileChange) int { return strings.Compare(a.Path, b.Path) })
	return changes
}

func union(a, b map[string]string) map[string]bool {
	all := map[string]bool{}
	for path := range a {
		all[path] = true
	}
	for path := range b {
		all[path] = true
	}
	return all
}

// contentOf returns nil if the file is not in the snapshot.
func (d *debugger) contentOf(s *snapshot, path string) ([]byte, error) {
	hash, ok := s.Files[path]
	if !ok {
		return nil, nil
	}
	if s.ID != "" {
		return d.stored(hash)
	}
	data, err := os.ReadFile(path) // it is from scan
	if err == nil && hashOf(data) != hash {
		err = errors.New("the file is being changed")
	}
	return data, err
}

// countChanges returns how many lines were added and removed.
func countChanges(before, after string) (added, removed int) {
	split := func(text string) []string {
		if text == "" {
			return nil
		}
		return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	}
	a, b := split(before), split(after)
	for len(a) > 0 && len(b) > 0 && a[0] == b[0] {
		a, b = a[1:], b[1:]
	}
	for len(a) > 0 && len(b) > 0 && a[len(a)-1] == b[len(b)-1] {
		a, b = a[:len(a)-1], b[:len(b)-1]
	}
	if len(a)*len(b) > 25e6 { // that would take long, and who would read it
		return len(b), len(a)
	}
	// The length of the longest common part
	row := make([]int, len(b)+1)
	for _, line := range a {
		corner := 0
		for j, other := range b {
			above := row[j+1]
			if line == other {
				row[j+1] = corner + 1
			} else {
				row[j+1] = max(above, row[j])
			}
			corner = above
		}
	}
	return len(b) - row[len(b)], len(a) - row[len(b)]
}

// versionsView is what the page shows.
type versionsView struct {
	*versions
	Shown   []treeView `json:"shown"`   // all that are compared
	Disk    *treeView  `json:"disk"`    // the files as they are now; nil if unknown
	SameAs  int        `json:"sameAs"`  // the version that the files are the same as, or -1
	Choices []treeView `json:"choices"` // others that could be compared
}

func (d *debugger) viewVersions(ctx context.Context) (*versionsView, error) {
	v := d.lastVersions()
	if v == nil {
		return nil, nil
	}
	view := &versionsView{versions: v, Shown: []treeView{}, SameAs: -1, Choices: []treeView{}}
	if !v.Project {
		return view, nil
	}
	d.storeMu.Lock()
	defer d.storeMu.Unlock()
	if err := d.loadSnapshots(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	busy := d.build != nil
	d.mu.Unlock()
	var disk *snapshot
	if !busy { // reading files could disturb what is measured
		var err error
		if disk, err = d.scan(ctx, true); err != nil {
			return nil, err
		}
	}
	var first *snapshot
	for i, id := range v.all() {
		s := d.snapshotOf(id)
		if s == nil {
			return nil, errors.New("a version was deleted")
		}
		if first == nil {
			first = s
		}
		t := treeView{ID: id, Kind: s.Kind, When: s.When, Commit: s.Commit, Files: d.changedFiles(first, s), OnDisk: disk != nil && s.same(disk)}
		if t.OnDisk && view.SameAs < 0 {
			view.SameAs = i
		}
		view.Shown = append(view.Shown, t)
	}
	if disk != nil {
		view.Disk = &treeView{Kind: "disk", Files: []fileChange{}}
		if first != nil {
			view.Disk.Files = d.changedFiles(first, disk)
		}
	}
	var offered []*snapshot // or shown already
	for _, id := range v.all() {
		offered = append(offered, d.snapshotOf(id))
	}
	for _, s := range slices.Backward(d.store.snapshots) {
		if s.Kind == snapshotCommit { // that one is asked for by name
			continue
		}
		if !slices.ContainsFunc(offered, s.same) {
			offered = append(offered, s)
			view.Choices = append(view.Choices, treeView{ID: s.ID, Kind: s.Kind, When: s.When, Files: []fileChange{}})
		}
	}
	return view, nil
}

// diffVersions returns a file of version 1 and of another one, which is empty
// for what is on the disk.
func (d *debugger) diffVersions(ctx context.Context, id, name string) (before, after string, err error) {
	d.storeMu.Lock()
	defer d.storeMu.Unlock()
	v := d.lastVersions()
	if v == nil || !v.Project || len(v.all()) == 0 {
		return "", "", errors.New("there is nothing to compare")
	}
	if err := d.loadSnapshots(); err != nil {
		return "", "", err
	}
	first, other := d.snapshotOf(v.all()[0]), d.snapshotOf(id)
	if id == "" {
		if other, err = d.scan(ctx, true); err != nil {
			return "", "", err
		}
	}
	if first == nil || other == nil {
		return "", "", errors.New("there is no such version")
	}
	path := filepath.Join(d.folder, name)
	a, err := d.contentOf(first, path)
	b, err2 := d.contentOf(other, path)
	return string(a), string(b), errors.Join(err, err2)
}

// openProject begins to compare versions of the whole project, or goes on with
// it. The first version is the latest one that agd knows and that is different
// from the files.
func (d *debugger) openProject(ctx context.Context) error {
	if v := d.lastVersions(); v != nil && v.Project {
		v.Open = true
		return d.editVersions(*v)
	}
	d.storeMu.Lock()
	err := d.loadSnapshots()
	var disk, first *snapshot
	if err == nil {
		disk, err = d.scan(ctx, true)
	}
	if err == nil {
		for _, s := range slices.Backward(d.store.snapshots) {
			if slices.Contains([]string{snapshotKept, snapshotProfile, snapshotRun}, s.Kind) && !s.same(disk) {
				first = s
				break
			}
		}
		if first == nil {
			if commit, err := d.scanCommit(ctx); err == nil && !commit.same(disk) {
				first, _ = d.storeSnapshot(commit, snapshotCommit)
			}
		}
	}
	d.storeMu.Unlock()
	if err != nil {
		return err
	}
	v := versions{Project: true, Open: true, Runs: defaultRuns}
	if first != nil {
		v.Trees = []string{first.ID}
	}
	return d.editVersions(v)
}

// addVersion adds the code as it is now to what is compared, the last commit,
// or the snapshot with that id.
func (d *debugger) addVersion(ctx context.Context, which string) error {
	d.mu.Lock()
	busy := d.build != nil
	d.mu.Unlock()
	if busy {
		return errBusy
	}
	d.storeMu.Lock()
	var s *snapshot
	err := d.loadSnapshots()
	if err == nil {
		switch which {
		case snapshotKept:
			if s, err = d.scan(ctx, false); err == nil {
				s, err = d.storeSnapshot(s, snapshotKept)
			}
		case snapshotCommit:
			if s, err = d.scanCommit(ctx); err == nil {
				s, err = d.storeSnapshot(s, snapshotCommit)
			}
		default:
			if s = d.snapshotOf(which); s == nil {
				err = errors.New("there is no such version")
			}
		}
	}
	v := d.lastVersions()
	if v == nil || !v.Project {
		v = &versions{Project: true, Runs: defaultRuns}
	}
	same := -1
	if err == nil {
		for i, id := range v.all() {
			if o := d.snapshotOf(id); o != nil && o.same(s) {
				same = i
			}
		}
	}
	d.storeMu.Unlock()
	if err != nil {
		return err
	}
	v.Open = true
	switch {
	case same >= 0 && same < len(v.Trees):
		if which != snapshotKept {
			return fmt.Errorf("that is the same code as version %d", same+1)
		}
	case same >= 0: // the files that were tried last. Their results stay
		v.Trees, v.Tried = append(v.Trees, s.ID), ""
		return d.setVersions(v)
	case len(v.Trees) >= mostVersions:
		return fmt.Errorf("there can be at most %d versions. Remove one first", mostVersions)
	default:
		v.Trees = append(v.Trees, s.ID)
	}
	return d.editVersions(*v)
}

// plannedUse is saved before the files of a version replace those of the user.
// If agd is killed between two files, the next start does the rest.
type plannedUse struct {
	Files []plannedFile `json:"files"`
}

type plannedFile struct {
	Folder string `json:"folder"` // that it has to stay in
	Path   string `json:"path"`   // relative to that
	Old    string `json:"old"`    // the hash, or empty if there is no file
	New    string `json:"new"`
}

func (d *debugger) plannedPath() (string, error) {
	folder, err := versionsFolder(d.folder)
	return filepath.Join(folder, "using.json"), err
}

// useSnapshot puts a version into the user's files, after storing what is in
// them now. Files that the version doesn't have are left alone, and returned.
func (d *debugger) useSnapshot(ctx context.Context, id string) (left []string, err error) {
	d.storeMu.Lock()
	defer d.storeMu.Unlock()
	if err := d.loadSnapshots(); err != nil {
		return nil, err
	}
	s := d.snapshotOf(id)
	if s == nil {
		return nil, errors.New("there is no such version")
	}
	disk, err := d.scan(ctx, false)
	if err != nil {
		return nil, err
	}
	if !slices.ContainsFunc(d.store.snapshots, func(o *snapshot) bool { return o.same(disk) }) {
		if _, err := d.storeSnapshot(disk, snapshotBefore); err != nil {
			return nil, fmt.Errorf("your files were not changed, because they could not be saved first: %w", err)
		}
	}
	var plan plannedUse
	for path, hash := range s.Files {
		if disk.Files[path] == hash {
			continue
		}
		at := slices.IndexFunc(s.Folders, func(folder string) bool { return isInside(folder, path) })
		if at < 0 {
			return nil, fmt.Errorf("%s is outside of the project", path)
		}
		name, err := filepath.Rel(s.Folders[at], path)
		if err != nil {
			return nil, err
		}
		plan.Files = append(plan.Files, plannedFile{s.Folders[at], name, disk.Files[path], hash})
	}
	for path := range disk.Files {
		if _, ok := s.Files[path]; !ok && filepath.Base(path) != "Cargo.lock" {
			name, _ := filepath.Rel(d.folder, path)
			left = append(left, name)
		}
	}
	slices.Sort(left)
	if len(plan.Files) == 0 {
		return left, nil
	}
	path, err := d.plannedPath()
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(plan)
	if err != nil {
		return nil, err
	}
	if err := writeDurable(path, data); err != nil {
		return nil, err
	}
	err = d.replaceAll(plan)
	os.Remove(path)
	if err != nil {
		return nil, fmt.Errorf("your files were not changed: %w", err)
	}
	return left, nil
}

// replaceAll changes all files of the plan, or none. First it writes the new
// ones next to the old ones, so that only the renaming is left.
func (d *debugger) replaceAll(plan plannedUse) (err error) {
	var all []*stagedFile
	defer func() {
		for _, s := range all {
			s.drop()
			s.root.Close()
		}
	}()
	for _, f := range plan.Files {
		now, err := d.stored(f.New)
		if err != nil {
			return err
		}
		var old []byte
		if f.Old != "" {
			if old, err = os.ReadFile(filepath.Join(f.Folder, f.Path)); err != nil {
				return err
			}
			if hashOf(old) != f.Old {
				return fmt.Errorf("another program has just changed %s", f.Path)
			}
		}
		root, err := os.OpenRoot(f.Folder)
		if err != nil {
			return err
		}
		s, err := stageFile(root, f.Path, old, f.Old != "", now)
		if err != nil {
			root.Close()
			return fmt.Errorf("%s: %w", f.Path, err)
		}
		all = append(all, s)
	}
	for _, s := range all {
		if err := s.check(); err != nil {
			return err
		}
	}
	for i, s := range all {
		if err := s.finish(); err != nil {
			for _, done := range all[:i] { // back to what it was
				if done.existed {
					err = errors.Join(err, replaceFile(done.root, done.path, done.now, done.old))
				} else {
					err = errors.Join(err, done.root.Remove(done.path))
				}
			}
			return err
		}
	}
	return nil
}

// finishUse completes what an agd that was killed had begun. It returns what it
// did, for the user, or an empty string.
func (d *debugger) finishUse() string {
	path, err := d.plannedPath()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	defer os.Remove(path)
	var plan, rest plannedUse
	if json.Unmarshal(data, &plan) != nil {
		return ""
	}
	for _, f := range plan.Files {
		os.Remove(freshName(filepath.Join(f.Folder, f.Path)))
	}
	replaced := 0
	for _, f := range plan.Files {
		file := filepath.Join(f.Folder, f.Path)
		now := ""
		if data, err := os.ReadFile(file); err == nil {
			now = hashOf(data)
		}
		switch now {
		case f.New:
			replaced++
		case f.Old:
			rest.Files = append(rest.Files, f)
		default:
			return fmt.Sprintf("agd was stopped while it put a version into your files, and %s was changed since. Use the version again", f.Path)
		}
	}
	if replaced == 0 || len(rest.Files) == 0 {
		return ""
	}
	if err := d.replaceAll(rest); err != nil {
		return "agd was stopped while it put a version into your files, and could not finish that now: " + err.Error()
	}
	return "agd was stopped while it put a version into your files. The rest of them is there now"
}
