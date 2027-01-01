package main

import (
	"bytes"
	"cmp"
	"compress/zlib"
	"context"
	"crypto/md5"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// Sampling can't tell how often a function was called. For that, a second
// build of the program has counters that the compiler puts into the source
// code (rustc -C instrument-coverage), so they are exact for inlined functions
// too. They slow the program down, so it runs once more only to count. The
// counters are read from its memory when it exits.

// countingCompiler is what cargo runs in place of rustc, for the packages of
// the user's workspace only. Dependencies stay as they are. Build scripts and
// macros run while building, so they are not counted.
const countingCompiler = `#!/bin/sh
# Written by agd, to count function calls while profiling.
case "$*" in
  *"--crate-name ___ "* | *"--crate-name build_script_"* | *"--crate-type proc-macro"*) exec "$@" ;;
  *"--crate-name "*) exec "$@" -Cinstrument-coverage -Cllvm-args=-instrprof-atomic-counter-update-all ;;
  *) exec "$@" ;;
esac
`

// codeCounts are by path in the folder, then by line.
type codeCounts struct {
	calls map[string]map[int]uint64 // by the line where the function or closure begins
	lines map[string]map[int]lineRuns

	returned   map[string]map[int]*returned // the same as calls
	conditions map[string]map[int][]condition
}

// lineRuns is how often the code at the beginning of a line ran, and the most
// that any other part of the line did, such as a closure.
type lineRuns struct {
	Count uint64 `json:"count"`
	Most  uint64 `json:"most"`

	isFunction bool // a function begins here
}

// countCalls builds the target with counters and runs it once, with the same
// input as the profiled run and without its output. That run has to end like
// the profiled one.
func (d *debugger) countCalls(ctx context.Context, t target, program string, how launchOptions, input string, ended syscall.WaitStatus, progress *progress) (*codeCounts, error) {
	state, err := stateFolder()
	if err != nil {
		return nil, err
	}
	compiler := filepath.Join(state, "counting-rustc")
	if old, err := os.ReadFile(compiler); err != nil || string(old) != countingCompiler {
		if err := os.MkdirAll(state, 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(compiler, []byte(countingCompiler), 0o700); err != nil {
			return nil, err
		}
	}

	// Cargo keeps both builds, but puts the last one at the program's path.
	// Repeat needs the one without counters there.
	plain := program + ".agd-plain"
	os.Remove(plain)
	if err := os.Link(program, plain); err != nil {
		return nil, err
	}
	defer os.Rename(plain, program)
	options := append([]string{"--config=build.rustc-workspace-wrapper=" + strconv.Quote(compiler)}, cargoProfile...)
	var errorsFound strings.Builder
	counted, _, err := cargoBuild(ctx, d.folder, t, func(s string) { errorsFound.WriteString(s) }, options...)
	if err != nil {
		if ctx.Err() == nil {
			d.print(errorsFound.String())
		}
		return nil, fmt.Errorf("the build with counters failed: %w", err)
	}
	d.update(func(st *debugState) { st.Message = progress.text(0) })
	table, err := readCounterTable(counted)
	if err != nil {
		return nil, err
	}

	cmd := how.command(counted)
	cmd.Stdin = strings.NewReader(input)
	cmd.Env = append(cmd.Env, "LLVM_PROFILE_FILE=/dev/null") // or it writes a file into the folder
	u := newUnwinder()
	defer u.close()
	counters := make([]byte, table.size)
	err = countingRun(ctx, cmd, ended, progress, u, nil, func() error {
		for _, m := range u.modules {
			if m.path == counted {
				_, err := u.memory.ReadAt(counters, int64(table.address+m.bias))
				return err
			}
		}
		return errors.New("its counters were not found in memory")
	})
	if err != nil {
		return nil, err
	}
	return table.counts(counters, d.folder), nil
}

// counterTable says which counters belong to which function, see "LLVM Code
// Coverage Mapping Format" in LLVM's documentation.
type counterTable struct {
	address, size uint64 // of all counters
	functions     []countedFunction
}

type countedFunction struct {
	file    string
	first   []uint64 // the offsets of its counters; several if it was compiled several times
	regions []countedRegion
}

// countedRegion is a part of the source that runs as a whole.
type countedRegion struct {
	span
	sum *counterSum
}

type span struct{ line, column, endLine, endColumn uint64 }

func (s span) contains(line, column uint64) bool {
	return (s.line < line || s.line == line && s.column <= column) && (line < s.endLine || line == s.endLine && column < s.endColumn)
}

// counterSum is a counter, or a sum or difference of two others. The compiler
// leaves out counters that follow from others.
type counterSum struct {
	kind        uint64 // 0 always zero, 1 counter, 2 left - right, 3 left + right
	counter     uint64
	left, right *counterSum
}

// value works the sum out. Sums share parts, which known keeps.
func (c *counterSum) value(counter func(uint64) uint64, known map[*counterSum]uint64) uint64 {
	if c.kind == 0 {
		return 0
	}
	if c.kind == 1 {
		return counter(c.counter)
	}
	value, ok := known[c]
	if !ok {
		known[c] = 0 // ends the loop if a damaged table has one
		left, right := c.left.value(counter, known), c.right.value(counter, known)
		if value = left + right; c.kind == 2 {
			value = left - right
		}
		known[c] = value
	}
	return value
}

var errCounterFormat = errors.New("this version of Rust has an unknown format for its counters")

func readCounterTable(path string) (*counterTable, error) {
	file, err := elf.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	sections := map[string][]byte{}
	for _, name := range []string{"__llvm_prf_data", "__llvm_covmap", "__llvm_covfun"} {
		s := file.Section(name)
		if s == nil {
			return nil, errors.New("the program has no counters")
		}
		if sections[name], err = s.Data(); err != nil {
			return nil, err
		}
	}
	counters := file.Section("__llvm_prf_cnts")
	if counters == nil {
		return nil, errors.New("the program has no counters")
	}
	table := &counterTable{address: counters.Addr, size: counters.Size}
	little := binary.LittleEndian

	// Where the counters of each function begin
	type functionID struct{ name, hash uint64 }
	offsets := map[functionID][]uint64{}
	const recordSize = 64 // since LLVM 18
	data, address := sections["__llvm_prf_data"], file.Section("__llvm_prf_data").Addr
	if len(data)%recordSize != 0 {
		return nil, errCounterFormat
	}
	for at := 0; at < len(data); at += recordSize {
		record := data[at:]
		offset := address + uint64(at) + little.Uint64(record[16:]) - counters.Addr
		if count := uint64(little.Uint32(record[48:])); offset%8 != 0 || offset > counters.Size || count > (counters.Size-offset)/8 {
			return nil, errCounterFormat
		}
		id := functionID{little.Uint64(record), little.Uint64(record[8:])}
		offsets[id] = append(offsets[id], offset)
	}

	files := map[uint64][]string{} // by the hash of the list
	for data := sections["__llvm_covmap"]; len(data) >= 16; {
		size := uint64(little.Uint32(data[4:]))
		if size > uint64(len(data)-16) {
			return nil, errCounterFormat
		}
		list := data[16 : 16+size]
		hash := md5.Sum(list)
		if files[little.Uint64(hash[:])], err = readFileNames(list); err != nil {
			return nil, err
		}
		data = data[min(uint64(len(data)), (16+size+7)&^7):]
	}

	const headerSize = 28
	seen := map[functionID]bool{}
	for data := sections["__llvm_covfun"]; len(data) >= headerSize; {
		id := functionID{little.Uint64(data), little.Uint64(data[12:])}
		size := uint64(little.Uint32(data[8:]))
		names := files[little.Uint64(data[20:])]
		if size > uint64(len(data)-headerSize) {
			return nil, errCounterFormat
		}
		if first := offsets[id]; first != nil && !seen[id] {
			seen[id] = true
			f, err := readCountedFunction(data[headerSize:headerSize+size], names)
			if err != nil {
				return nil, err
			}
			f.first = first
			table.functions = append(table.functions, f)
		}
		data = data[min(uint64(len(data)), (headerSize+size+7)&^7):]
	}
	return table, nil
}

// numbers reads LEB128 numbers. After an error it returns zeros.
type numbers struct {
	data []byte
	err  error
}

func (n *numbers) next() uint64 {
	value, size := binary.Uvarint(n.data)
	if size <= 0 {
		n.data, n.err = nil, errCounterFormat
		return 0
	}
	n.data = n.data[size:]
	return value
}

// count is next for the length of a list, whose entries have at least a byte.
func (n *numbers) count() uint64 {
	value := n.next()
	if value > uint64(len(n.data)) {
		n.data, n.err = nil, errCounterFormat
		return 0
	}
	return value
}

func readFileNames(list []byte) ([]string, error) {
	n := &numbers{data: list}
	count, size, compressed := n.next(), n.next(), n.next()
	if compressed > 0 && n.err == nil {
		r, err := zlib.NewReader(bytes.NewReader(n.data))
		if err != nil {
			return nil, err
		}
		if n.data, err = io.ReadAll(io.LimitReader(r, int64(size))); err != nil {
			return nil, err
		}
	}
	var names []string
	for range count {
		length := n.count()
		if n.err != nil {
			return nil, n.err
		}
		name := string(n.data[:length])
		n.data = n.data[length:]
		// The first one is the folder that the others are relative to.
		if len(names) > 0 && !filepath.IsAbs(name) {
			name = filepath.Join(names[0], name)
		}
		names = append(names, name)
	}
	return names, nil
}

// readCountedFunction finds where the function begins, and the counter there.
func readCountedFunction(data []byte, names []string) (countedFunction, error) {
	n := &numbers{data: data}
	var ids []uint64
	for range n.count() {
		ids = append(ids, n.next())
	}
	expressions := make([]counterSum, n.count())
	counter := func(code uint64) *counterSum {
		kind, id := code&3, code>>2
		if kind < 2 {
			return &counterSum{kind: kind, counter: id}
		}
		if id >= uint64(len(expressions)) {
			n.err = errCounterFormat
			return &counterSum{}
		}
		expressions[id].kind = kind
		return &expressions[id]
	}
	for i := range expressions {
		expressions[i].left, expressions[i].right = counter(n.next()), counter(n.next())
	}
	f := countedFunction{}
	for i, id := range ids {
		line := uint64(0)
		for range n.count() {
			code := n.next()
			isCode := code&3 != 0 || code>>2 == 0
			if code&7 == 0 {
				switch code >> 3 {
				case 4: // a branch, with the counters of both ways
					n.next()
					n.next()
				case 0, 2: // code that never runs, and skipped code
				default: // rustc writes no others
					n.err = errCounterFormat
				}
			}
			line += n.next()
			column := n.next()
			lines := n.next()
			end := n.next()
			isGap := end&(1<<31) != 0
			if n.err != nil {
				return f, n.err
			}
			// Other files are of macros, which the line that uses them covers.
			if i == 0 && isCode && !isGap {
				if id >= uint64(len(names)) {
					return f, errCounterFormat
				}
				f.file = names[id]
				f.regions = append(f.regions, countedRegion{span{line, column, line + lines, end}, counter(code)})
			}
		}
	}
	return f, n.err
}

// counts adds the counters up for the source files in the folder.
func (t *counterTable) counts(counters []byte, folder string) *codeCounts {
	// A generic function is there once for every type, with the same regions.
	regions := map[string]map[span]uint64{}
	result := &codeCounts{map[string]map[int]uint64{}, map[string]map[int]lineRuns{}, map[string]map[int]*returned{}, map[string]map[int][]condition{}}
	entries := map[string]map[int]span{}
	for _, f := range t.functions {
		path, err := filepath.Rel(folder, f.file)
		if err != nil || !filepath.IsLocal(path) || len(f.regions) == 0 {
			continue
		}
		if regions[path] == nil {
			regions[path], entries[path] = map[span]uint64{}, map[int]span{}
		}
		for _, first := range f.first {
			known := map[*counterSum]uint64{}
			for _, r := range f.regions {
				regions[path][r.span] += r.sum.value(func(i uint64) uint64 {
					if at := first + 8*i; at+8 <= uint64(len(counters)) {
						return binary.LittleEndian.Uint64(counters[at:])
					}
					return 0
				}, known)
			}
		}
		entry := slices.MinFunc(f.regions, func(a, b countedRegion) int { return a.compare(b.span) }).span
		// A closure on the line of its function begins further right.
		line := int(entry.line)
		if old, ok := entries[path][line]; !ok || entry.compare(old) < 0 {
			entries[path][line] = entry
		}
	}
	for path, counts := range regions {
		result.calls[path] = map[int]uint64{}
		for line, entry := range entries[path] {
			result.calls[path][line] = counts[entry]
		}
		if source, err := os.ReadFile(filepath.Join(folder, path)); err == nil {
			result.lines[path] = runsOfLines(source, counts)
			result.returned[path], result.conditions[path] = decisions(source, counts, result.calls[path])
		}
	}
	return result
}

// compare sorts by where the spans begin.
func (s span) compare(o span) int {
	return cmp.Or(cmp.Compare(s.line, o.line), cmp.Compare(s.column, o.column), cmp.Compare(s.endLine, o.endLine), cmp.Compare(s.endColumn, o.endColumn))
}

var functionStart = regexp.MustCompile(`^(pub(\([^)]*\))?\s+)?((default|const|async|unsafe|safe|extern(\s+"[^"]*")?)\s+)*fn\s`)

func runsOfLines(source []byte, regions map[span]uint64) map[int]lineRuns {
	spans := slices.SortedFunc(maps.Keys(regions), span.compare)
	result := map[int]lineRuns{}
	next := 0         // the first span that begins after the line
	var around []span // those that began before and go on
	line := uint64(0)
	for text := range bytes.Lines(source) {
		line++
		around = slices.DeleteFunc(around, func(s span) bool { return s.endLine < line })
		from := next
		for next < len(spans) && spans[next].line <= line {
			next++
		}
		here := spans[from:next]
		code := bytes.TrimLeft(text, " \t")
		column := uint64(len(text)-len(code)) + 1
		if len(bytes.Trim(code, "{}()[];, \t\r\n")) > 0 && !bytes.HasPrefix(code, []byte("//")) {
			// The one that began last is the innermost.
			var at *span
			for _, list := range [][]span{around, here} {
				for i := range list {
					if list[i].contains(line, column) {
						at = &list[i]
					}
				}
			}
			if at == nil && len(here) > 0 { // for and while have no counter themselves
				at = &here[0]
			}
			if at != nil {
				runs := lineRuns{regions[*at], regions[*at], functionStart.Match(code)}
				for _, s := range here {
					runs.Most = max(runs.Most, regions[s])
				}
				result[int(line)] = runs
			}
		}
		around = append(around, here...)
	}
	return result
}
