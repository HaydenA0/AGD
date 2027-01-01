package main

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/md5"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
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

// callCounts are by path in the folder, then by the line of the function.
type callCounts map[string]map[int]uint64

// countCalls builds the target with counters and runs it once, with the same
// input as the profiled run and without its output. That run has to end like
// the profiled one.
func (d *debugger) countCalls(ctx context.Context, t target, program string, how launchOptions, input string, ended syscall.WaitStatus) (callCounts, error) {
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
	table, err := readCounterTable(counted)
	if err != nil {
		return nil, err
	}

	cmd := how.command(counted)
	cmd.Stdin = strings.NewReader(input)
	cmd.Env = append(cmd.Env, "LLVM_PROFILE_FILE=/dev/null") // or it writes a file into the folder
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var counters []byte
	readErr := errors.New("the program ended too suddenly")
	err = runUntilExit(ctx, cmd, func(pid int) {
		u := newUnwinder()
		defer u.close()
		if readErr = u.attach(pid); readErr != nil {
			return
		}
		u.load()
		readErr = errors.New("its counters were not found in memory")
		for _, m := range u.modules {
			if m.path == counted {
				counters = make([]byte, table.size)
				_, readErr = u.memory.ReadAt(counters, int64(table.address+m.bias))
				return
			}
		}
	})
	if err = errors.Join(err, readErr); err != nil {
		return nil, err
	}
	// What its child processes left behind must not keep running.
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	status := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if status.ExitStatus() != ended.ExitStatus() || status.Signaled() != ended.Signaled() {
		return nil, errors.New("the second run ended differently: " + cmd.ProcessState.String())
	}
	return table.calls(counters, d.folder), nil
}

// counterTable says which counters belong to which function, see "LLVM Code
// Coverage Mapping Format" in LLVM's documentation.
type counterTable struct {
	address, size uint64 // of all counters
	functions     []countedFunction
}

type countedFunction struct {
	file         string
	line, column uint64
	first        []uint64 // the offsets of its counters; several if it was compiled several times
	entry        *counterSum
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
			n.next() // number of lines
			end := n.next()
			isGap := end&(1<<31) != 0
			if n.err != nil {
				return f, n.err
			}
			if i == 0 && isCode && !isGap && (f.line == 0 || line < f.line || line == f.line && column < f.column) {
				if id >= uint64(len(names)) {
					return f, errCounterFormat
				}
				f.file, f.line, f.column, f.entry = names[id], line, column, counter(code)
			}
		}
	}
	return f, n.err
}

// calls returns the counts of the functions in the folder.
func (t *counterTable) calls(counters []byte, folder string) callCounts {
	columns := map[string]map[int]uint64{}
	result := callCounts{}
	for _, f := range t.functions {
		path, err := filepath.Rel(folder, f.file)
		if err != nil || !filepath.IsLocal(path) || f.entry == nil {
			continue
		}
		count := uint64(0)
		for _, first := range f.first {
			count += f.entry.value(func(i uint64) uint64 {
				if at := first + 8*i; at+8 <= uint64(len(counters)) {
					return binary.LittleEndian.Uint64(counters[at:])
				}
				return 0
			}, map[*counterSum]uint64{})
		}
		if result[path] == nil {
			result[path], columns[path] = map[int]uint64{}, map[int]uint64{}
		}
		// A generic function is there once for every type. A closure on the
		// line of its function begins further right, and doesn't count.
		line := int(f.line)
		switch column, ok := columns[path][line]; {
		case !ok || f.column < column:
			columns[path][line], result[path][line] = f.column, count
		case f.column == column:
			result[path][line] += count
		}
	}
	return result
}
