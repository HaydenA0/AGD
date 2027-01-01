package main

import (
	"cmp"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
)

// hotFunction is a function in the folder that was at work itself, and not
// only waiting for another function of the folder that it called. What it calls
// in libraries counts as its own work.
type hotFunction struct {
	codeCaller
	Ms            float64      `json:"ms"`
	Percent       float64      `json:"percent"`
	Samples       int          `json:"samples"`
	Calls         uint64       `json:"calls,omitempty"`
	Allocations   *allocations `json:"allocations,omitempty"`
	Misses        *misses      `json:"misses,omitempty"`
	Returned      *returned    `json:"returned,omitempty"`
	Inside        string       `json:"inside,omitempty"` // the library function that took most of it
	InsidePercent float64      `json:"insidePercent,omitempty"`
	Callers       []codeCaller `json:"callers"` // the way from main that took the most time, without the function
}

// codeCaller is a function, and the line where it calls the next one.
type codeCaller struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Line int    `json:"line"` // where the function begins
	At   int    `json:"at"`   // for a hotFunction, its line that took the most time
}

// hotCounter adds up where the stacks end.
type hotCounter struct {
	functions map[sourceLine]*hotTally
}

type hotTally struct {
	name    string
	own     tally
	inside  map[string]tally
	ways    map[string]tally
	callers map[string][]codeCaller // by the key of ways
	lines   map[string]tally        // in the function
}

// add takes a stack from the innermost address to the outermost.
func (h *hotCounter) add(p *codePlaces, stack []uint64, count tally) {
	library, begun := "", false
	var way []codeCaller
	seen := map[sourceLine]bool{}
	at := 0 // the line in a closure, which belongs to the function around it
	for _, address := range stack {
		l := p.locations[address]
		for _, place := range p.places[l.path][l.address] {
			file := p.relative(place.file)
			if file == "" || place.line == 0 {
				if !begun {
					library, _, _ = strings.Cut(place.function.name, "<")
				}
				continue
			}
			begun = true
			if at == 0 {
				at = place.line
			}
			path := p.relative(place.function.file)
			if path == "" || place.function.line == 0 || place.function.isClosure() {
				continue
			}
			k := sourceLine{path, place.function.line}
			if !seen[k] { // once is enough in a recursion
				seen[k] = true
				name, _, _ := strings.Cut(place.function.name, "<")
				way = append(way, codeCaller{path, name, k.line, at})
			}
			at = 0
		}
	}
	if len(way) == 0 {
		return
	}
	k := sourceLine{way[0].Path, way[0].Line}
	t := h.functions[k]
	if t == nil {
		t = &hotTally{name: way[0].Name, inside: map[string]tally{}, ways: map[string]tally{}, callers: map[string][]codeCaller{}, lines: map[string]tally{}}
		h.functions[k] = t
	}
	t.own = t.own.plus(count)
	line := strconv.Itoa(way[0].At)
	t.lines[line] = t.lines[line].plus(count)
	if library != "" && !strings.HasPrefix(library, "{") {
		t.inside[library] = t.inside[library].plus(count)
	}
	callers := way[1:]
	slices.Reverse(callers)
	var key strings.Builder
	for _, c := range callers {
		fmt.Fprintf(&key, "%s\x00%d\x00%d\x00", c.Path, c.Line, c.At)
	}
	t.ways[key.String()] = t.ways[key.String()].plus(count)
	t.callers[key.String()] = callers
}

func longest(tallies map[string]tally) (string, tally) {
	best := ""
	for key, t := range tallies {
		if old := tallies[best]; t.time > old.time || t.time == old.time && key < best {
			best = key
		}
	}
	return best, tallies[best]
}

// result returns the functions, the one with the most work first.
func (h *hotCounter) result(milliseconds, share func(tally) float64) []hotFunction {
	result := []hotFunction{}
	for k, t := range h.functions {
		f := hotFunction{codeCaller: codeCaller{Path: k.path, Name: t.name, Line: k.line}, Ms: milliseconds(t.own), Percent: 100 * share(t.own), Samples: t.own.samples}
		way, _ := longest(t.ways)
		line, _ := longest(t.lines)
		f.At, _ = strconv.Atoi(line)
		f.Callers = append([]codeCaller{}, t.callers[way]...)
		if name, inside := longest(t.inside); float64(inside.time) > 0.2*float64(t.own.time) {
			f.Inside, f.InsidePercent = name, 100*float64(inside.time)/float64(t.own.time)
		}
		result = append(result, f)
	}
	slices.SortFunc(result, func(a, b hotFunction) int {
		return cmp.Or(cmp.Compare(b.Ms, a.Ms), cmp.Compare(a.Path, b.Path), cmp.Compare(a.Line, b.Line))
	})
	const most = 100
	return result[:min(most, len(result))]
}

type hotspots struct {
	Average   bool           `json:"average"`
	Functions []hotFunction  `json:"functions"`
	Waits     []waitingPlace `json:"waits"`
	Threads   bool           `json:"threads"` // whether the waits were measured
}

// hotspots returns the functions of the last profile with the most work, or of a
// part of the run.
func (d *debugger) hotspots(root *os.Root, part ...selection) hotspots {
	p := d.selectedProfile(part)
	if p == nil {
		return hotspots{Functions: []hotFunction{}, Waits: []waitingPlace{}}
	}
	moved := movedFunctions{root: root, profile: p, files: map[string][]string{}}
	result := hotspots{Average: p.runs > 1, Functions: slices.Clone(p.hot), Waits: []waitingPlace{}}
	for i := range result.Functions {
		f := &result.Functions[i]
		if c := p.counts.code; c != nil {
			f.Calls, f.Returned = c.calls[f.Path][f.Line], c.returned[f.Path][f.Line]
		}
		if m := p.counts.misses; m != nil {
			f.Misses = m.functions[sourceLine{f.Path, f.Line}]
		}
		if a := p.counts.allocations; a != nil {
			if count, ok := a.functions[sourceLine{f.Path, f.Line}]; ok {
				f.Allocations = &count
			}
		}
		f.codeCaller = moved.now(f.codeCaller)
		f.Callers = slices.Clone(f.Callers)
		for j := range f.Callers {
			f.Callers[j] = moved.now(f.Callers[j])
		}
	}
	if w := p.counts.waits; w != nil {
		result.Threads = true
		const most = 30
		for _, place := range w.places[:min(most, len(w.places))] {
			place.codeCaller = moved.now(place.codeCaller)
			for _, list := range []*[]lockHolder{&place.Holders, &place.Wakers} {
				*list = slices.Clone(*list)
				for i := range *list {
					(*list)[i].codeCaller = moved.now((*list)[i].codeCaller)
				}
			}
			result.Waits = append(result.Waits, place)
		}
	}
	return result
}

// movedFunctions finds functions again in files that were edited since.
type movedFunctions struct {
	root    *os.Root
	profile *profile
	files   map[string][]string // nil for those that were not
}

func (m *movedFunctions) now(c codeCaller) codeCaller {
	lines, ok := m.files[c.Path]
	if !ok {
		if info, err := m.root.Stat(c.Path); err == nil && info.ModTime().After(m.profile.began) {
			lines, _ = readLines(m.root, c.Path)
		}
		m.files[c.Path] = lines
	}
	best := 0
	for i, line := range lines {
		found := rustFunction.FindStringSubmatch(line)
		if found != nil && found[1] == c.Name && (best == 0 || abs(i+1-c.Line) < abs(best-c.Line)) {
			best = i + 1
		}
	}
	if best > 0 {
		if c.At > 0 {
			c.At += best - c.Line
		}
		c.Line = best
	}
	return c
}
