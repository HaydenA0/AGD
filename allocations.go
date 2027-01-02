package main

import (
	"context"
	"debug/elf"
	_ "embed"
	"encoding/binary"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"syscall"
)

//go:embed tracker/stacks.c
var stacksSource []byte

//go:embed tracker/allocations.c
var allocationsSource []byte

// allocations are those of a function or a line, with all that it called.
type allocations struct {
	Count uint64 `json:"count"`
	Bytes uint64 `json:"bytes"`
	Grown uint64 `json:"grown"` // how many of them were to change the size of existing memory
}

func (a allocations) plus(b allocations) allocations {
	return allocations{a.Count + b.Count, a.Bytes + b.Bytes, a.Grown + b.Grown}
}

type allocationCounts struct {
	functions, lines map[sourceLine]allocations
	total            allocations // also outside of the folder's code
}

// preloaded is like command, with a library of agd's that the program loads
// before all others.
func (how launchOptions) preloaded(program, library string) *exec.Cmd {
	cmd := how.command(program)
	if others := how.environment["LD_PRELOAD"]; others != "" {
		library += ":" + others
	}
	cmd.Env = append(cmd.Env, "LD_PRELOAD="+library)
	return cmd
}

// countAllocations runs the program once more, with a library that counts every
// allocation and its call stack. It is the same program that was timed, because
// the compiler can leave out other allocations in another build.
// folder has the source code.
func countAllocations(ctx context.Context, folder, program string, how launchOptions, input string, ended syscall.WaitStatus, progress *progress) (*allocationCounts, error) {
	library, err := buildLibrary("allocations", slices.Concat(stacksSource, allocationsSource), "-lgcc_s")
	if err != nil {
		return nil, err
	}
	cmd := how.preloaded(program, library)
	cmd.Stdin = strings.NewReader(input)
	u := newUnwinder()
	defer u.close()
	var stacks map[uint32]recordedStack
	err = countingRun(ctx, cmd, ended, progress, u, nil, func() (err error) {
		stacks, err = readStacks(u, library)
		return err
	})
	if err != nil {
		return nil, err
	}
	var addresses []uint64
	for _, s := range stacks {
		addresses = append(addresses, s.callers...)
	}
	u.complete = true // the program is gone
	places := findPlaces(u, folder, addresses)
	counts := &allocationCounts{functions: map[sourceLine]allocations{}, lines: map[sourceLine]allocations{}}
	for _, s := range stacks {
		counts.total = counts.total.plus(s.allocations)
		places.visit(s.callers, func(_ int, k sourceLine, _ string) {
			counts.functions[k] = counts.functions[k].plus(s.allocations)
		}, func(_ int, k sourceLine, _ bool) {
			counts.lines[k] = counts.lines[k].plus(s.allocations)
		})
	}
	if len(counts.lines) == 0 && ownAllocator(program) {
		return nil, errors.New("this program has its own allocator")
	}
	return counts, nil
}

// recordedStack is an entry in the table of stacks.c.
type recordedStack struct {
	callers []uint64
	allocations
}

// exported returns the address of a variable in a library of agd's, in the
// program that loaded it.
func (u *unwinder) exported(library, name string) (uint64, error) {
	for _, m := range u.modules {
		if m.path != library {
			continue
		}
		file, err := elf.Open(library)
		if err != nil {
			return 0, err
		}
		symbols, err := file.DynamicSymbols()
		file.Close()
		if err != nil {
			return 0, err
		}
		for _, s := range symbols {
			if s.Name == name {
				return s.Value + m.bias, nil
			}
		}
	}
	return 0, errors.New("this only works for programs that use the system's C library")
}

// readStacks reads the tables of stacks.c from the program. The stacks are by
// their index.
func readStacks(u *unwinder, library string) (map[uint32]recordedStack, error) {
	address, err := u.exported(library, "agd_stacks")
	if err != nil {
		return nil, err
	}
	read := func(address, size uint64) []byte {
		data := make([]byte, size)
		if err == nil {
			_, err = u.memory.ReadAt(data, int64(address))
		}
		return data
	}
	const callers, callerSize, stacks, stackSize, poolSize = 1 << 17, 16, 1 << 20, 48, 1 << 26
	little := binary.LittleEndian
	header := read(address, 48)
	if err != nil {
		return nil, err
	}
	if little.Uint64(header[40:]) != 2 { // there are none
		return nil, nil
	}
	if little.Uint64(header[32:]) > 0 {
		return nil, errors.New("there are too many different call stacks")
	}
	callerTable := read(little.Uint64(header), callers*callerSize)
	stackTable := read(little.Uint64(header[8:]), stacks*stackSize)
	pool := read(little.Uint64(header[16:]), 4*min(poolSize, little.Uint64(header[24:])))
	if err != nil {
		return nil, err
	}
	result := map[uint32]recordedStack{}
	for index := uint32(0); len(stackTable) > 0; index, stackTable = index+1, stackTable[stackSize:] {
		if little.Uint64(stackTable) == 0 {
			continue
		}
		first, depth := little.Uint64(stackTable[8:]), little.Uint64(stackTable[16:])
		if depth == 0 || first+depth > uint64(len(pool)/4) {
			return nil, errors.New("there are too many different call stacks")
		}
		s := recordedStack{allocations: allocations{
			Count: little.Uint64(stackTable[24:]), Grown: little.Uint64(stackTable[32:]), Bytes: little.Uint64(stackTable[40:]),
		}}
		for i := first; i < first+depth; i++ {
			// The address after the call can belong to the next line.
			s.callers = append(s.callers, little.Uint64(callerTable[callerSize*(little.Uint32(pool[4*i:])%callers):])-1)
		}
		result[index] = s
	}
	return result, nil
}

// ownAllocator reports whether a Rust program replaces the default allocator.
func ownAllocator(program string) bool {
	file, err := elf.Open(program)
	if err != nil {
		return false
	}
	defer file.Close()
	symbols, _ := file.Symbols()
	rust := false
	for _, s := range symbols {
		if strings.Contains(s.Name, "__rdl_alloc") {
			return false
		}
		rust = rust || strings.Contains(s.Name, "__rust_")
	}
	return rust
}

// allocator recognizes calls that allocate or free memory, in one file.
type allocator struct {
	functions map[uint64]uint64 // the address of each such function -> its end
	slots     map[uint64]bool   // where the addresses of such functions are kept, for calls into libraries
	file      *elf.File
}

func allocates(name string) bool {
	switch name, _, _ = strings.Cut(name, "@"); name {
	case "malloc", "calloc", "realloc", "reallocarray", "free", "memalign", "aligned_alloc", "posix_memalign", "valloc":
		return true
	}
	for _, prefix := range []string{"_Znw", "_Zna", "_Zdl", "_Zda"} { // new and delete of C++
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	for _, part := range []string{"__rust_alloc", "__rust_dealloc", "__rust_realloc", "__rdl_alloc", "__rdl_dealloc", "__rdl_realloc"} {
		if strings.Contains(name, part) && !strings.Contains(name, "error_handler") {
			return true
		}
	}
	return false
}

func openAllocator(path string) *allocator {
	file, err := elf.Open(path)
	if err != nil {
		return nil
	}
	a := &allocator{functions: map[uint64]uint64{}, slots: map[uint64]bool{}, file: file}
	dynamic, _ := file.DynamicSymbols()
	symbols, _ := file.Symbols()
	for _, list := range [][]elf.Symbol{symbols, dynamic} {
		for _, s := range list {
			if s.Value != 0 && elf.ST_TYPE(s.Info) == elf.STT_FUNC && allocates(s.Name) {
				a.functions[s.Value] = s.Value + s.Size
			}
		}
	}
	for _, name := range []string{".rela.dyn", ".rela.plt"} {
		section := file.Section(name)
		if section == nil {
			continue
		}
		data, err := section.Data()
		if err != nil {
			continue
		}
		for ; len(data) >= 24; data = data[24:] {
			slot, info, value := binary.LittleEndian.Uint64(data), binary.LittleEndian.Uint64(data[8:]), binary.LittleEndian.Uint64(data[16:])
			switch symbol := info >> 32; elf.R_X86_64(uint32(info)) {
			case elf.R_X86_64_JMP_SLOT, elf.R_X86_64_GLOB_DAT:
				if symbol > 0 && symbol <= uint64(len(dynamic)) && allocates(dynamic[symbol-1].Name) {
					a.slots[slot] = true
				}
			case elf.R_X86_64_RELATIVE:
				if a.functions[value] != 0 {
					a.slots[slot] = true
				}
			}
		}
	}
	return a
}

func (a *allocator) read(address uint64, n int) []byte {
	for _, p := range a.file.Progs {
		if p.Type == elf.PT_LOAD && address >= p.Vaddr && address+uint64(n) <= p.Vaddr+p.Filesz {
			data := make([]byte, n)
			if _, err := p.ReadAt(data, int64(address-p.Vaddr)); err == nil {
				return data
			}
		}
	}
	return nil
}

// isInside reports whether the address is in a function that allocates.
func (a *allocator) isInside(address uint64) bool {
	for from, to := range a.functions {
		if from <= address && address < to {
			return true
		}
	}
	return false
}

// isCall reports whether the instruction before the address is a call that
// allocates. That is surer than to look at the function that was called,
// because allocating functions often jump to others, and then they are not on
// the stack.
func (a *allocator) isCall(after uint64) bool {
	code := a.read(after-6, 6)
	if code == nil {
		return false
	}
	target := after + uint64(int64(int32(binary.LittleEndian.Uint32(code[2:]))))
	if code[0] == 0xff && code[1] == 0x15 && a.slots[target] { // call [rip + offset]
		return true
	}
	if code[1] != 0xe8 { // call offset
		return false
	}
	if _, ok := a.functions[target]; ok {
		return true
	}
	// A stub that jumps into a library: endbr64 (or not), jmp [rip + offset]
	stub := a.read(target, 11)
	if stub == nil {
		return false
	}
	if binary.LittleEndian.Uint32(stub) == 0xfa1e0ff3 {
		stub, target = stub[4:], target+4
	}
	if stub[0] == 0xf2 {
		stub, target = stub[1:], target+1
	}
	return stub[0] == 0xff && stub[1] == 0x25 && a.slots[target+6+uint64(int64(int32(binary.LittleEndian.Uint32(stub[2:]))))]
}
