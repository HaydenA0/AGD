package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// What the History view shows: all saved runs, and two of them side by side.

type savedBenchmark struct {
	Key   string     `json:"key"` // the name of its folder
	Label string     `json:"label"`
	Runs  []runShort `json:"runs"` // the latest first
}

type runShort struct {
	ID          string       `json:"id"`
	When        time.Time    `json:"when"`
	Version     string       `json:"version"`
	Repeated    bool         `json:"repeated"`
	Ms          float64      `json:"ms"`     // on the CPU, in all threads together
	WallMs      float64      `json:"wallMs"` // 0 if unknown
	Samples     int          `json:"samples"`
	Allocations *allocations `json:"allocations"`
	Baseline    bool         `json:"baseline"`
	Change      int          `json:"change"` // of the CPU time, since the run before that was measured in the same way
	WallChange  int          `json:"wallChange"`
}

func (r *savedRun) short() runShort {
	return runShort{ID: r.ID, When: r.Began, Version: r.version(), Repeated: r.Repeated, Ms: r.Ms, WallMs: r.WallMs, Samples: r.Samples, Allocations: r.Allocations}
}

func benchmarksFolder(project string) (string, error) {
	file, err := projectFile(project)
	return strings.TrimSuffix(file, ".json"), err
}

// label describes what was run, for people.
func (i *runInfo) label(project string) string {
	target := i.Target
	if filepath.IsAbs(target) {
		if relative, err := filepath.Rel(project, target); err == nil && filepath.IsLocal(relative) {
			target = relative
		}
	} else if fields := strings.Fields(target); len(fields) > 2 { // kind, name, test, label
		target = strings.Join(fields[1:len(fields)-1], " ")
	}
	if i.Name != "" {
		return i.Name + " (" + target + ")"
	}
	label := strings.Join(append([]string{target}, i.Arguments...), " ")
	if i.Input != "" {
		label += " (input " + i.Input + ")"
	}
	return label
}

// savedBenchmarks returns all benchmarks of the project, the one that ran last
// first.
func savedBenchmarks(project string) ([]savedBenchmark, error) {
	result := []savedBenchmark{}
	folder, err := benchmarksFolder(project)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(folder)
	if errors.Is(err, fs.ErrNotExist) {
		return result, nil
	} else if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		runs, baseline, err := loadRunsIn(filepath.Join(folder, entry.Name()))
		if err != nil {
			return nil, err
		}
		if len(runs) == 0 {
			continue
		}
		b := savedBenchmark{Key: entry.Name(), Label: runs[0].label(project)}
		for i, run := range runs {
			short := run.short()
			short.Baseline = run.ID == baseline
			for _, before := range runs[i+1:] {
				if before.Repeated == run.Repeated {
					short.Change = clearChange(run.Ms, run.Samples, before.Ms, before.Samples, run.Repeated)
					short.WallChange = clearWallChange(run, before)
					break
				}
			}
			b.Runs = append(b.Runs, short)
		}
		result = append(result, b)
	}
	slices.SortFunc(result, func(a, b savedBenchmark) int { return cmp.Compare(b.Runs[0].ID, a.Runs[0].ID) })
	return result, nil
}

type runComparison struct {
	Before     runShort         `json:"before"`
	After      runShort         `json:"after"`
	Change     int              `json:"change"`
	WallChange int              `json:"wallChange"`
	Different  []string         `json:"different"` // what else was not the same
	Functions  []functionInBoth `json:"functions"` // the biggest differences first
}

type functionInBoth struct {
	Path   string        `json:"path"`
	Name   string        `json:"name"`
	Before *functionThen `json:"before"` // nil if it was not there
	After  *functionThen `json:"after"`
	Change int           `json:"change"`
	Edited bool          `json:"edited"`
}

type functionThen struct {
	Line        int          `json:"line"`
	Text        string       `json:"text"`
	Ms          float64      `json:"ms"`
	Samples     int          `json:"samples"`
	Calls       uint64       `json:"calls"`
	CallsKnown  bool         `json:"callsKnown"`
	Allocations *allocations `json:"allocations"` // nil if unknown
}

func (r *savedRun) then(f *savedCode) *functionThen {
	if f == nil {
		return nil
	}
	t := &functionThen{Line: f.Line, Text: f.Text, Ms: f.Ms, Samples: f.Samples, Calls: f.Calls, CallsKnown: r.HasCalls, Allocations: f.Allocations}
	if t.Allocations == nil && r.Allocations != nil {
		t.Allocations = &allocations{}
	}
	return t
}

// compareRuns compares two saved runs of a benchmark.
func compareRuns(project, key, before, after string) (*runComparison, error) {
	folder, err := benchmarksFolder(project)
	if err != nil {
		return nil, err
	}
	load := func(id string) (*savedRun, error) {
		// The names come from the page and must not lead elsewhere.
		if key != filepath.Base(key) || id != filepath.Base(id) || strings.HasPrefix(key, ".") || strings.HasPrefix(id, ".") {
			return nil, fs.ErrNotExist
		}
		data, err := os.ReadFile(filepath.Join(folder, key, id+".json"))
		if err != nil {
			return nil, err
		}
		run := &savedRun{}
		return run, json.Unmarshal(data, run)
	}
	old, err := load(before)
	if err != nil {
		return nil, err
	}
	run, err := load(after)
	if err != nil {
		return nil, err
	}
	same := old.Repeated == run.Repeated
	c := &runComparison{Before: old.short(), After: run.short(), Different: differences(run, old), Functions: []functionInBoth{}}
	if !same {
		c.Different = append(c.Different, "way of measuring, so the times can't be compared")
	} else {
		c.Change = clearChange(run.Ms, run.Samples, old.Ms, old.Samples, run.Repeated)
		c.WallChange = clearWallChange(run, old)
	}
	paths := map[string]bool{}
	for path := range old.Files {
		paths[path] = true
	}
	for path := range run.Files {
		paths[path] = true
	}
	for path := range paths {
		a, b := old.Files[path].Functions, run.Files[path].Functions
		matches := matchFunctions(b, a)
		matched := map[*savedCode]bool{}
		for i := range b {
			f := functionInBoth{Path: path, Name: b[i].Name, After: run.then(&b[i])}
			if was := matches[b[i].Line]; was != nil {
				matched[was] = true
				f.Before, f.Edited = old.then(was), was.Text != b[i].Text
				if same {
					f.Change = clearChange(b[i].Ms, b[i].Samples, was.Ms, was.Samples, run.Repeated)
				}
			}
			c.Functions = append(c.Functions, f)
		}
		for i := range a {
			if !matched[&a[i]] {
				c.Functions = append(c.Functions, functionInBoth{Path: path, Name: a[i].Name, Before: old.then(&a[i])})
			}
		}
	}
	difference := func(f functionInBoth) float64 {
		before, after := 0.0, 0.0
		if f.Before != nil {
			before = f.Before.Ms
		}
		if f.After != nil {
			after = f.After.Ms
		}
		return math.Abs(after - before)
	}
	slices.SortFunc(c.Functions, func(a, b functionInBoth) int {
		return cmp.Or(-cmp.Compare(abs(a.Change), abs(b.Change)), -cmp.Compare(difference(a), difference(b)), cmp.Compare(a.Path, b.Path), cmp.Compare(a.Name, b.Name))
	})
	return c, nil
}
