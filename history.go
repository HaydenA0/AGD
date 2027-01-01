package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Every profile that ran to its end is kept as a file, outside of the folder,
// to compare later ones with. Only runs of the same benchmark are compared.

const keptRuns = 50 // of each benchmark

// runInfo is what was run. A benchmark is a program with its arguments and its
// input, or what the user gave the same name.
type runInfo struct {
	Name      string    `json:"name"` // from the user, or empty
	Target    string    `json:"target"`
	Arguments []string  `json:"arguments"`
	Input     string    `json:"input"` // a short hash of what was typed: to see if it is the same, not what it was
	Commit    string    `json:"commit"`
	Edited    bool      `json:"edited"` // there were changes since the commit
	Build     string    `json:"build"`  // the compiler and its options
	CPU       string    `json:"cpu"`
	Began     time.Time `json:"began"`
}

// savedRun is a profile on disk.
type savedRun struct {
	ID string `json:"id"` // sorts by time
	runInfo
	Repeated    bool         `json:"repeated"` // the times are an average of many runs
	Exit        int          `json:"exit"`
	Ms          float64      `json:"ms"`     // in the folder's code if repeated, otherwise all
	WallMs      float64      `json:"wallMs"` // of the whole program; 0 in runs saved before this was there
	Samples     int          `json:"samples"`
	Allocations *allocations `json:"allocations"` // nil if unknown
	HasCalls    bool         `json:"hasCalls"`

	// See runCounts.
	AllocationSlowdown float64 `json:"allocationSlowdown"`
	CallSlowdown       float64 `json:"callSlowdown"`

	Files map[string]savedFile `json:"files"`
}

type savedFile struct {
	Functions []savedCode `json:"functions"`
	Lines     []savedCode `json:"lines"`
}

// savedCode is a function or a line, with its source text.
type savedCode struct {
	Name string `json:"name,omitempty"`
	Text string `json:"text"`
	timing
}

// comparison is what a function or line was like in an earlier run.
type comparison struct {
	Ms               float64      `json:"ms"`
	Samples          int          `json:"samples"`
	Change           int          `json:"change"` // of the time: 1 is slower, -1 faster, 0 not clearly different
	TimeKnown        bool         `json:"timeKnown"`
	Calls            uint64       `json:"calls"`
	CallsKnown       bool         `json:"callsKnown"`
	Runs             *lineRuns    `json:"runs,omitempty"`
	Allocations      *allocations `json:"allocations,omitempty"`
	AllocationsKnown bool         `json:"allocationsKnown"`
	Edited           bool         `json:"edited"` // the function's text is different
}

// clearChange compares two times, which are only estimates: from few samples,
// and a computer isn't always equally fast. For unchanged programs, profiles
// differed by more than this in less than 1 of 100 cases.
func clearChange(ms float64, samples int, oldMs float64, oldSamples int, repeated bool) int {
	if samples+oldSamples == 0 {
		return 0
	}
	each := max(ms/float64(max(1, samples)), oldMs/float64(max(1, oldSamples)))
	speed := 0.08
	if repeated {
		speed = 0.05
	}
	speed *= max(ms, oldMs)
	limit := 3 * math.Sqrt(each*each*float64(max(1, samples)+max(1, oldSamples))+2*speed*speed)
	switch {
	case ms-oldMs > limit:
		return 1
	case oldMs-ms > limit:
		return -1
	}
	return 0
}

// clearWallChange compares how long two runs took from start to end. That is
// measured exactly, so only the computer makes it different. It returns 0 if the
// user typed something, as that has the time for typing.
func clearWallChange(now, before *savedRun) int {
	const exact = 1 << 30
	switch {
	case now.WallMs == 0 || before.WallMs == 0 || now.Repeated != before.Repeated || now.Input != "" || before.Input != "":
		return 0
	case !now.Repeated && math.Abs(now.WallMs-before.WallMs) < 2: // starting a program takes that long
		return 0
	}
	return clearChange(now.WallMs, exact, before.WallMs, exact, now.Repeated)
}

// folder returns where the runs of the benchmark are.
func (i *runInfo) folder(project string) (string, error) {
	file, err := projectFile(project)
	if err != nil {
		return "", err
	}
	key := []any{i.Target, i.Name}
	if i.Name == "" {
		key = append(key, i.Arguments, i.Input)
	}
	data, err := json.Marshal(key)
	return filepath.Join(strings.TrimSuffix(file, ".json"), fmt.Sprintf("%.10x", sha256.Sum256(data))), err
}

const baselineFile = "baseline" // has the id of the run that the user compares with

// loadRuns returns the saved runs of the benchmark, the latest first, and the
// id of the baseline if the user chose one.
func loadRuns(project string, info *runInfo) ([]*savedRun, string, error) {
	folder, err := info.folder(project)
	if err != nil {
		return nil, "", err
	}
	return loadRunsIn(folder)
}

func loadRunsIn(folder string) ([]*savedRun, string, error) {
	entries, err := os.ReadDir(folder)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", nil
	} else if err != nil {
		return nil, "", err
	}
	var runs []*savedRun
	for _, entry := range slices.Backward(entries) {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok {
			continue
		}
		data, err := os.ReadFile(filepath.Join(folder, entry.Name()))
		if err != nil {
			return nil, "", err
		}
		run := &savedRun{}
		// A damaged file only costs that one run.
		if json.Unmarshal(data, run) == nil && run.ID == id {
			runs = append(runs, run)
		}
	}
	baseline, _ := os.ReadFile(filepath.Join(folder, baselineFile))
	if !slices.ContainsFunc(runs, func(r *savedRun) bool { return r.ID == string(baseline) }) {
		baseline = nil
	}
	return runs, string(baseline), nil
}

// writePrivate replaces a file as a whole. Others can't read it, because it
// has source code.
func writePrivate(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), "new-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(data)
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

func saveRun(project string, run *savedRun) error {
	folder, err := run.folder(project)
	if err != nil {
		return err
	}
	data, err := json.Marshal(run)
	if err != nil {
		return err
	}
	if err := writePrivate(filepath.Join(folder, run.ID+".json"), data); err != nil {
		return err
	}
	entries, err := os.ReadDir(folder)
	if err != nil {
		return err
	}
	baseline, _ := os.ReadFile(filepath.Join(folder, baselineFile))
	kept := 0
	for _, entry := range slices.Backward(entries) {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || id == string(baseline) {
			continue
		}
		if kept++; kept > keptRuns {
			os.Remove(filepath.Join(folder, entry.Name()))
		}
	}
	return nil
}

// gitState returns the commit of the folder, or an empty string.
func gitState(ctx context.Context, folder string) (commit string, edited bool) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	git := func(args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", folder}, args...)...).Output()
		return strings.TrimSpace(string(out)), err
	}
	commit, err := git("rev-parse", "--short", "HEAD")
	if err != nil {
		return "", false
	}
	changes, _ := git("status", "--porcelain", "--untracked-files=no", "--", ".")
	return commit, changes != ""
}

// buildOptions returns what the program was compiled with, as far as it can
// make a difference for its speed.
func buildOptions(program, folder, home string, t *target) string {
	var options []string
	if data := openDebugInfo(program); data != nil {
		options = data.producers(folder)
		data.close()
	}
	if t == nil {
		return strings.Join(options, "\n")
	}
	options = append(options, "features "+strings.Join(t.Features, ","), "RUSTFLAGS "+os.Getenv("RUSTFLAGS"))
	for at := home; ; at = filepath.Dir(at) {
		for _, name := range []string{"Cargo.toml", ".cargo/config.toml"} {
			if text, err := os.ReadFile(filepath.Join(at, name)); err == nil {
				options = append(options, buildSections(string(text))...)
			}
		}
		if at == filepath.Dir(at) {
			return strings.Join(options, "\n")
		}
	}
}

// buildSections returns the lines about profiles and compiler flags.
func buildSections(toml string) []string {
	var lines []string
	wanted := false
	for line := range strings.Lines(toml) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			wanted = strings.HasPrefix(line, "[profile") || strings.HasPrefix(line, "[build") || strings.HasPrefix(line, "[target")
		}
		if wanted && line != "" && line[0] != '#' {
			lines = append(lines, line)
		}
	}
	return lines
}

func cpuModel() string {
	data, _ := os.ReadFile("/proc/cpuinfo")
	for line := range strings.Lines(string(data)) {
		if name, value, _ := strings.Cut(line, ":"); strings.TrimSpace(name) == "model name" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func inputHash(input string) string {
	if input == "" {
		return ""
	}
	return fmt.Sprintf("%.4x", sha256.Sum256([]byte(input)))
}

// saved returns the profile the way it is saved.
func (p *profile) saved(root *os.Root) *savedRun {
	run := &savedRun{ID: p.id, runInfo: *p.info, Repeated: p.runs > 1, Exit: p.ended.ExitStatus(), Ms: p.ms, WallMs: p.wall.Seconds() * 1000, Samples: p.samples,
		AllocationSlowdown: p.counts.allocationSlowdown, CallSlowdown: p.counts.callSlowdown,
		HasCalls: p.counts.code != nil, Files: map[string]savedFile{}}
	paths := map[string]bool{}
	for _, timings := range []map[string][]timing{p.functions, p.all} {
		for path := range timings {
			paths[path] = true
		}
	}
	if a := p.counts.allocations; a != nil {
		run.Allocations = &a.total
		for k := range a.lines {
			paths[k.path] = true
		}
	}
	if c := p.counts.code; c != nil {
		for path := range c.lines {
			paths[path] = true
		}
	}
	for path := range paths {
		if file := p.savedFile(root, path); len(file.Functions)+len(file.Lines) > 0 {
			run.Files[path] = file
		}
	}
	return run
}

func (p *profile) savedFile(root *os.Root, path string) savedFile {
	file := savedFile{}
	info, err := root.Stat(path)
	if err != nil || info.ModTime().After(p.began) {
		return file
	}
	text, err := readLines(root, path)
	if err != nil {
		return file
	}
	_, details := p.details(path)
	for _, t := range details {
		// These are not compared, and waits differ too much between runs.
		t.Waits, t.Misses, t.Returned, t.Conditions, t.Ran = nil, nil, nil, nil, false
		if t.Line > len(text) {
			continue
		}
		code := savedCode{Text: strings.TrimSpace(text[t.Line-1]), timing: t}
		if !t.IsFunction {
			file.Lines = append(file.Lines, code)
			continue
		}
		// The compiler's name has the types of a generic function.
		code.Name, _, _ = strings.Cut(t.Name, "<")
		if found := rustFunction.FindStringSubmatch(code.Text); found != nil {
			code.Name = found[1]
		}
		code.timing.Name = ""
		code.Text = functionText(text, t.Line)
		file.Functions = append(file.Functions, code)
	}
	return file
}

// matchFunctions returns for the line of every function the one in the other
// file that has its name. Several can have the same one, for different types.
func matchFunctions(now, before []savedCode) map[int]*savedCode {
	matches := map[int]*savedCode{}
	used := map[*savedCode]bool{}
	pair := func(a, b *savedCode) { matches[a.Line] = b; used[b] = true }
	for i := range now {
		for j := range before {
			if a, b := &now[i], &before[j]; a.Name == b.Name && a.Text == b.Text && !used[b] {
				pair(a, b)
				break
			}
		}
	}
	for i := range now {
		a := &now[i]
		if matches[a.Line] != nil {
			continue
		}
		// What is left was edited. Their order only tells if none is missing.
		var mine, theirs []*savedCode
		for j := range now {
			if now[j].Name == a.Name && matches[now[j].Line] == nil {
				mine = append(mine, &now[j])
			}
		}
		for j := range before {
			if before[j].Name == a.Name && !used[&before[j]] {
				theirs = append(theirs, &before[j])
			}
		}
		if len(mine) == len(theirs) {
			for j := range mine {
				pair(mine[j], theirs[j])
			}
		}
	}
	return matches
}

// matchLines returns for every line the one in the other file with the same
// text. The lines stay in order, like in a diff.
func matchLines(now, before []savedCode) map[int]*savedCode {
	matches := map[int]*savedCode{}
	for len(now) > 0 && len(before) > 0 && now[0].Text == before[0].Text {
		matches[now[0].Line] = &before[0]
		now, before = now[1:], before[1:]
	}
	for len(now) > 0 && len(before) > 0 && now[len(now)-1].Text == before[len(before)-1].Text {
		matches[now[len(now)-1].Line] = &before[len(before)-1]
		now, before = now[:len(now)-1], before[:len(before)-1]
	}
	if len(now)*len(before) > 20_000_000 { // a huge file that changed from top to bottom
		return matches
	}
	// The length of the longest common part of what follows
	width := len(before) + 1
	common := make([]int32, (len(now)+1)*width)
	for i := len(now) - 1; i >= 0; i-- {
		for j := len(before) - 1; j >= 0; j-- {
			if now[i].Text == before[j].Text {
				common[i*width+j] = common[(i+1)*width+j+1] + 1
			} else {
				common[i*width+j] = max(common[(i+1)*width+j], common[i*width+j+1])
			}
		}
	}
	for i, j := 0, 0; i < len(now) && j < len(before); {
		switch {
		case now[i].Text == before[j].Text:
			matches[now[i].Line] = &before[j]
			i, j = i+1, j+1
		case common[(i+1)*width+j] >= common[i*width+j+1]:
			i++
		default:
			j++
		}
	}
	return matches
}

// compare adds to the timings of a file what they were in the run that the
// profile is compared with, and the times in the runs before.
func (p *profile) compare(root *os.Root, path string, timings []timing) {
	if p.base == nil {
		return
	}
	now := p.savedFile(root, path)
	functions, lines := matchFunctions(now.Functions, p.base.Files[path].Functions), matchLines(now.Lines, p.base.Files[path].Lines)
	edited := map[int]bool{}
	for _, f := range now.Functions {
		edited[f.Line] = functions[f.Line] != nil && functions[f.Line].Text != f.Text
	}
	var earlier []map[int]*savedCode
	for _, run := range p.history {
		if run.ID != p.id && run.Repeated == (p.runs > 1) && len(earlier) < 5 {
			earlier = append(earlier, matchFunctions(now.Functions, run.Files[path].Functions))
		}
	}
	for i := range timings {
		t := &timings[i]
		old := lines[t.Line]
		if t.IsFunction {
			old = functions[t.Line]
			for _, run := range earlier {
				if run[t.Line] != nil && run[t.Line].Samples > 0 {
					t.Earlier = append(t.Earlier, run[t.Line].Ms)
				}
			}
		}
		if old == nil {
			continue
		}
		c := &comparison{Ms: old.Ms, Samples: old.Samples, Calls: old.Calls, Runs: old.Runs, Allocations: old.Allocations, Edited: edited[t.Line]}
		if c.TimeKnown = p.base.Repeated == (p.runs > 1); c.TimeKnown {
			c.Change = clearChange(t.Ms, t.Samples, old.Ms, old.Samples, p.base.Repeated)
		}
		c.CallsKnown = p.base.HasCalls && p.counts.code != nil
		c.AllocationsKnown = p.base.Allocations != nil && p.counts.allocations != nil
		t.Before = c
	}
}

// chooseBase decides what the profile is compared with: the baseline if the
// user chose one, otherwise the last run that was measured in the same way.
func (p *profile) chooseBase(project string) {
	p.base, p.history, p.baseline = nil, nil, ""
	runs, baseline, err := loadRuns(project, p.info)
	if err != nil {
		p.historyError = err
		return
	}
	p.history, p.baseline = runs, baseline
	for _, run := range runs {
		if run.ID < p.id && baseline == "" && run.Repeated == (p.runs > 1) || run.ID == baseline && baseline != p.id {
			p.base = run
			return
		}
	}
}

func (r *savedRun) version() string {
	switch {
	case r.Commit == "":
		return ""
	case r.Edited:
		return r.Commit + " with changes"
	}
	return r.Commit
}

// when names the run by its time and version.
func (r *savedRun) when() string {
	began := r.Began.Local()
	text := began.Format("15:04")
	if now := time.Now(); began.YearDay() != now.YearDay() || began.Year() != now.Year() {
		text = began.Format("2 Jan 15:04")
	}
	if version := r.version(); version != "" {
		text += ", " + version
	}
	return text
}

// summary compares the whole program, for the status line.
func (p *profile) summary(root *os.Root) string {
	if p.historyError != nil {
		return "Could not use the earlier profiles: " + p.historyError.Error() + ". "
	}
	if p.id != "" && p.baseline == p.id {
		return "This run is the baseline. "
	}
	if p.base == nil || p.info == nil {
		return ""
	}
	now, before := p.saved(root), p.base
	var parts []string
	ms := func(ms float64) string { return duration(time.Duration(ms * float64(time.Millisecond))) }
	cpu := ""
	if change := clearWallChange(now, before); change != 0 {
		parts = append(parts, fmt.Sprintf("Wall time %s, was %s", ms(now.WallMs), ms(before.WallMs)))
		cpu = "CPU time "
	} else if p.threads && now.WallMs > 0 && before.WallMs > 0 && now.Repeated == before.Repeated {
		parts = append(parts, fmt.Sprintf("Wall time %s, no clear change from %s", ms(now.WallMs), ms(before.WallMs)))
		cpu = "CPU time "
	}
	if now.Repeated == before.Repeated && now.Samples+before.Samples > 0 {
		if clearChange(now.Ms, now.Samples, before.Ms, before.Samples, now.Repeated) != 0 {
			parts = append(parts, fmt.Sprintf("%s%s, was %s", cpu, ms(now.Ms), ms(before.Ms)))
		} else {
			parts = append(parts, fmt.Sprintf("%s%s, no clear change from %s", cpu, ms(now.Ms), ms(before.Ms)))
		}
	}
	if a, b := now.Allocations, before.Allocations; a != nil && b != nil && a.Count != b.Count {
		parts = append(parts, fmt.Sprintf("%d allocations, was %d", a.Count, b.Count))
	}
	text := ""
	if len(parts) > 0 {
		text = strings.Join(parts, "; ") + ". "
	}
	different := differences(now, before)
	if len(different) > 0 {
		text += "Careful, the run that it is compared with had a different " + strings.Join(different, ", ") + ". "
	}
	return text + p.otherWork(now)
}

// otherWork warns if functions that weren't edited are called much more or less
// often. Then the program probably did something else.
func (p *profile) otherWork(now *savedRun) string {
	if !now.HasCalls || !p.base.HasCalls {
		return ""
	}
	most, text := 1.99, ""
	for path, file := range now.Files {
		matches := matchFunctions(file.Functions, p.base.Files[path].Functions)
		for _, f := range file.Functions {
			old := matches[f.Line]
			if old == nil || old.Text != f.Text || max(f.Calls, old.Calls) < 10 {
				continue
			}
			a, b := float64(max(1, f.Calls)), float64(max(1, old.Calls))
			if factor := max(a/b, b/a); factor > most {
				most = factor
				text = fmt.Sprintf("%s was called %d times instead of %d, so this may be other work. ", f.Name, f.Calls, old.Calls)
			}
		}
	}
	if text != "" && p.info.Name == "" {
		text += "A benchmark name keeps it apart. "
	}
	return text
}

// benchmarkState is what the page shows about the benchmark of the profile.
type benchmarkState struct {
	Name     string       `json:"name"`
	Runs     []runSummary `json:"runs"` // the latest first
	Baseline string       `json:"baseline"`
	Base     string       `json:"base"` // the run that it is compared with, or empty
}

type runSummary struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Current bool   `json:"current"`
}

func (d *debugger) benchmark() benchmarkState {
	d.mu.Lock()
	p := d.profile
	d.mu.Unlock()
	state := benchmarkState{Runs: []runSummary{}}
	if p == nil || p.info == nil {
		return state
	}
	state.Name, state.Baseline = p.info.Name, p.baseline
	if p.base != nil {
		state.Base = p.base.when()
	}
	for _, run := range p.history {
		label := run.when() + " · "
		switch {
		case run.Samples == 0:
			label += "too short for times"
		case run.Repeated:
			label += duration(time.Duration(run.Ms*float64(time.Millisecond))) + " on average"
		default:
			label += duration(time.Duration(run.Ms * float64(time.Millisecond)))
		}
		state.Runs = append(state.Runs, runSummary{run.ID, label, run.ID == p.id})
	}
	return state
}

// changeBenchmark sets the baseline, or the name of a benchmark that has none.
// Then the run on display moves there.
func (d *debugger) changeBenchmark(root *os.Root, name, baseline *string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.build != nil {
		return errBusy
	}
	if d.profile == nil || d.profile.info == nil {
		return nil
	}
	p := *d.profile
	switch {
	case baseline != nil:
		folder, err := p.info.folder(d.folder)
		if err != nil {
			return err
		}
		if *baseline == "" {
			if err := os.Remove(filepath.Join(folder, baselineFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		} else if !slices.ContainsFunc(p.history, func(r *savedRun) bool { return r.ID == *baseline }) {
			return errors.New("that run is not there any more")
		} else if err := writePrivate(filepath.Join(folder, baselineFile), []byte(*baseline)); err != nil {
			return err
		}
	case name != nil && *name != "" && p.info.Name == "" && p.id != "":
		i := slices.IndexFunc(p.history, func(r *savedRun) bool { return r.ID == p.id })
		if i < 0 {
			return nil
		}
		old, err := p.info.folder(d.folder)
		if err != nil {
			return err
		}
		run, info := *p.history[i], *p.info
		run.Name, info.Name = *name, *name
		if err := saveRun(d.folder, &run); err != nil {
			return err
		}
		if p.baseline != p.id { // others are compared with it
			if err := os.Remove(filepath.Join(old, p.id+".json")); err != nil {
				return err
			}
		}
		p.info = &info
		if d.again != nil && d.again.info != nil {
			d.again.info = &info
		}
	default:
		return nil
	}
	p.chooseBase(d.folder)
	d.profile = &p
	d.counted++
	if d.session == nil && d.state.Status == "idle" {
		d.state.Message = p.summary(root) + p.message
	}
	return nil
}

// keep saves the profile on display, if it is complete enough to compare
// others with. It returns the message to show about it.
func (d *debugger) keep(message string) string {
	d.mu.Lock()
	p := *d.profile
	d.mu.Unlock()
	p.message = message
	root, err := os.OpenRoot(d.folder)
	if err != nil {
		return message
	}
	defer root.Close()
	if p.info != nil {
		if err := saveRun(d.folder, p.saved(root)); err != nil {
			message += ". This profile could not be saved: " + err.Error()
		}
		p.chooseBase(d.folder)
		message = p.summary(root) + message
	}
	d.mu.Lock()
	d.profile = &p
	d.counted++
	d.mu.Unlock()
	return message
}

// comparable prepares the profile to be compared with earlier ones.
func (p *profile) comparable(project string, info runInfo) {
	if p.ended.Signaled() {
		return
	}
	p.info = &info
	p.id = time.Now().UTC().Format("20060102-150405.000000")
	p.chooseBase(project)
}

func sortTimings(list []timing) {
	slices.SortFunc(list, func(a, b timing) int { return cmp.Compare(a.Line, b.Line) })
}

// differences returns what makes the times of two runs hard to compare.
func differences(now, before *savedRun) []string {
	different := []string{}
	for _, d := range []struct {
		what string
		is   bool
	}{
		{"arguments", !slices.Equal(now.Arguments, before.Arguments)}, {"input", now.Input != before.Input},
		{"compiler or build options", now.Build != before.Build}, {"processor", now.CPU != before.CPU}, {"exit code", now.Exit != before.Exit},
	} {
		if d.is {
			different = append(different, d.what)
		}
	}
	return different
}
