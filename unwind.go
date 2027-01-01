package main

import (
	"bytes"
	"cmp"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

// maxFrames ends the stack of a runaway recursion.
const maxFrames = 4096

// unwinder finds the callers of a sample, with the tables that compilers write
// for exceptions and panics (.eh_frame). Optimized programs have these too.
type unwinder struct {
	pid      int
	memory   *os.File // of the program
	modules  []module // the program and its libraries, by address
	known    map[string]*unwindTable
	attached time.Time
	readMaps time.Time
	complete bool   // modules has all there are
	page     []byte // the last one read from memory
	pageAt   uint64
}

// module is a mapped part of a file.
type module struct {
	start, end uint64
	bias       uint64 // what was added to the addresses in the file
	path       string
	table      *unwindTable
}

type unwindTable struct {
	functions []unwindFunction // by address
}

type unwindFunction struct {
	start, end   uint64
	common       *unwindCommon
	instructions []byte
}

// unwindCommon is what several functions share.
type unwindCommon struct {
	code         uint64
	data         int64
	encoding     byte
	signal       bool
	augmented    bool
	instructions []byte
}

func newUnwinder() *unwinder { return &unwinder{known: map[string]*unwindTable{}} }

// attach makes the unwinder read from the program with this id.
func (u *unwinder) attach(pid int) error {
	u.close()
	memory, err := os.Open(fmt.Sprintf("/proc/%d/mem", pid))
	if err == nil {
		u.pid, u.memory, u.attached = pid, memory, time.Now()
	}
	return err
}

func (u *unwinder) close() {
	if u.memory != nil {
		u.memory.Close()
		u.memory = nil
	}
}

// find returns the module at an address, or nil.
func (u *unwinder) find(address uint64) *module {
	search := func() *module {
		i, _ := slices.BinarySearchFunc(u.modules, address, func(m module, a uint64) int {
			if m.end <= a {
				return -1
			}
			return 1
		})
		if i < len(u.modules) && u.modules[i].start <= address {
			return &u.modules[i]
		}
		return nil
	}
	m := search()
	// A library may have been loaded since. Most are in the first moments, when
	// a short program can't wait. Later, garbage must not cause this often.
	pause := 20 * time.Millisecond
	if time.Since(u.attached) < 200*time.Millisecond {
		pause = time.Millisecond / 2
	}
	if m == nil && !u.complete && time.Since(u.readMaps) > pause {
		u.load()
		m = search()
	}
	return m
}

func (u *unwinder) load() {
	u.readMaps = time.Now()
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", u.pid))
	if err != nil || len(maps) == 0 {
		return
	}
	u.modules = nil
	for line := range strings.Lines(string(maps)) {
		fields := strings.Fields(line)
		if len(fields) < 6 || !strings.Contains(fields[1], "x") {
			continue
		}
		path := strings.TrimSpace(line[strings.Index(line, fields[5]):])
		from, to, _ := strings.Cut(fields[0], "-")
		start, _ := strconv.ParseUint(from, 16, 64)
		end, _ := strconv.ParseUint(to, 16, 64)
		offset, _ := strconv.ParseUint(fields[2], 16, 64)
		var file *elf.File
		if path == "[vdso]" {
			image := make([]byte, end-start)
			if _, err := u.memory.ReadAt(image, int64(start)); err != nil {
				continue
			}
			file, err = elf.NewFile(bytes.NewReader(image))
		} else {
			file, err = elf.Open(path)
		}
		if err != nil {
			continue
		}
		m := module{start: start, end: end, path: path}
		for _, p := range file.Progs {
			if p.Type == elf.PT_LOAD && p.Flags&elf.PF_X != 0 && p.Off&^4095 <= offset && offset < p.Off+p.Filesz {
				m.bias = start - offset + p.Off - p.Vaddr
			}
		}
		if m.table = u.known[path]; m.table == nil {
			m.table = &unwindTable{}
			if s := file.Section(".eh_frame"); s != nil {
				if data, err := s.Data(); err == nil {
					m.table = readUnwindTable(data, s.Addr)
				}
			}
			u.known[path] = m.table
		}
		file.Close()
		u.modules = append(u.modules, m)
	}
	slices.SortFunc(u.modules, func(a, b module) int { return cmp.Compare(a.start, b.start) })
}

// word reads the stack: from the sample, or else from the program, which may
// have changed it since. Far from the top that is unlikely.
func (u *unwinder) word(s *sample, address uint64) (uint64, bool) {
	offset := address - s.registers[7]
	if address >= s.registers[7] && offset+8 <= uint64(len(s.stack)) {
		return binary.LittleEndian.Uint64(s.stack[offset:]), true
	}
	page := address &^ 4095
	if address-page > 4096-8 || page == 0 || page >= 1<<47 {
		return 0, false
	}
	if u.pageAt != page {
		u.pageAt = 0
		if u.page == nil {
			u.page = make([]byte, 4096)
		}
		if u.memory == nil {
			return 0, false
		}
		if _, err := u.memory.ReadAt(u.page, int64(page)); err != nil {
			return 0, false
		}
		u.pageAt = page
	}
	return binary.LittleEndian.Uint64(u.page[address-page:]), true
}

// stack appends the addresses of the sample and its callers to addresses,
// innermost first. Those of callers are of the call, not of the return.
func (u *unwinder) stack(s *sample, addresses []uint64) []uint64 {
	u.pageAt = 0
	registers := s.registers
	exact := true // not a return address
	for range maxFrames {
		pc := registers[16]
		if !exact {
			pc--
		}
		m := u.find(pc)
		if m == nil {
			break
		}
		addresses = append(addresses, pc)
		f := m.table.find(pc - m.bias)
		if f == nil {
			break
		}
		read := func(address uint64) (uint64, bool) { return u.word(s, address) }
		next, ok := f.caller(pc-m.bias, m.bias, registers, read)
		if !ok || next[16] == 0 || next[7] <= registers[7] && !f.common.signal {
			break
		}
		registers, exact = next, f.common.signal
	}
	return addresses
}

func (t *unwindTable) find(address uint64) *unwindFunction {
	i, found := slices.BinarySearchFunc(t.functions, address, func(f unwindFunction, a uint64) int { return cmp.Compare(f.start, a) })
	if !found {
		i--
	}
	if i < 0 || address >= t.functions[i].end {
		return nil
	}
	return &t.functions[i]
}

// reader reads numbers from a table. After an error it returns zeros.
type reader struct {
	data []byte
	at   int
	bad  bool
}

func (r *reader) bytes(n int) []byte {
	if n < 0 || n > len(r.data)-r.at {
		r.bad = true
		return make([]byte, 8)
	}
	b := r.data[r.at : r.at+n]
	r.at += n
	return b
}
func (r *reader) u8() uint64  { return uint64(r.bytes(1)[0]) }
func (r *reader) u16() uint64 { return uint64(binary.LittleEndian.Uint16(r.bytes(2))) }
func (r *reader) u32() uint64 { return uint64(binary.LittleEndian.Uint32(r.bytes(4))) }
func (r *reader) u64() uint64 { return binary.LittleEndian.Uint64(r.bytes(8)) }

func (r *reader) uleb() uint64 {
	n, size := binary.Uvarint(r.data[min(r.at, len(r.data)):])
	if size <= 0 {
		r.bad = true
		return 0
	}
	r.at += size
	return n
}

func (r *reader) sleb() int64 {
	var n int64
	for shift := 0; ; shift += 7 {
		b := r.u8()
		n |= int64(b&127) << shift
		if b < 128 || shift > 56 || r.bad {
			if b&64 != 0 && shift < 57 {
				n |= -1 << (shift + 7)
			}
			return n
		}
	}
}

// pointer reads an address that is written in one of the encodings of
// .eh_frame. base is the address of the section.
func (r *reader) pointer(encoding byte, base uint64) uint64 {
	here := base + uint64(r.at)
	var n uint64
	switch encoding & 15 {
	case 0, 4, 12:
		n = r.u64()
	case 1:
		n = r.uleb()
	case 2:
		n = r.u16()
	case 3:
		n = r.u32()
	case 9:
		n = uint64(r.sleb())
	case 10:
		n = uint64(int16(r.u16()))
	case 11:
		n = uint64(int32(r.u32()))
	default:
		r.bad = true
	}
	switch encoding & 0x70 {
	case 0:
	case 0x10:
		n += here
	default:
		r.bad = true
	}
	return n
}

func readUnwindTable(data []byte, base uint64) *unwindTable {
	t := &unwindTable{}
	commons := map[int]*unwindCommon{}
	for at := 0; at+8 <= len(data); {
		start := at
		size := int(binary.LittleEndian.Uint32(data[at:]))
		at += 4
		if size == 0 || size >= 1<<31 || at+size > len(data) {
			if size == 0 {
				continue // crt files can end with one of these in the middle
			}
			break
		}
		end := at + size
		id := int(binary.LittleEndian.Uint32(data[at:]))
		r := &reader{data: data[:end], at: at + 4}
		if id == 0 {
			if c := readCommon(r, base); c != nil {
				commons[start] = c
			}
		} else if c := commons[at-id]; c != nil {
			f := unwindFunction{common: c}
			f.start = r.pointer(c.encoding, base)
			f.end = f.start + r.pointer(c.encoding&15, base)
			if c.augmented {
				r.bytes(int(r.uleb()))
			}
			f.instructions = r.data[r.at:]
			if !r.bad && f.end > f.start {
				t.functions = append(t.functions, f)
			}
		}
		at = end
	}
	slices.SortFunc(t.functions, func(a, b unwindFunction) int { return cmp.Compare(a.start, b.start) })
	return t
}

func readCommon(r *reader, base uint64) *unwindCommon {
	version := r.u8()
	end := bytes.IndexByte(r.data[r.at:], 0)
	if end < 0 || version != 1 && version != 3 {
		return nil
	}
	augmentation := string(r.bytes(end))
	r.u8()
	c := &unwindCommon{code: r.uleb(), data: r.sleb()}
	if r.uleb() != 16 { // the register with the return address
		return nil
	}
	if letters, ok := strings.CutPrefix(augmentation, "z"); ok {
		c.augmented = true
		size := int(r.uleb())
		after := r.at + size
		for _, letter := range letters {
			switch letter {
			case 'R':
				c.encoding = byte(r.u8())
			case 'P':
				encoding := byte(r.u8())
				r.pointer(encoding&15, base)
			case 'L':
				r.u8()
			case 'S':
				c.signal = true
			}
		}
		if after > len(r.data) {
			return nil
		}
		r.at = after
	} else if augmentation != "" {
		return nil
	}
	if r.bad {
		return nil
	}
	c.instructions = r.data[r.at:]
	return c
}

// rule is how to get a register of the caller.
type rule struct {
	kind       byte // 0 for unchanged, or one of the following
	register   uint64
	offset     int64
	expression []byte
}

const (
	ruleUndefined = iota + 1
	ruleAt        // in memory, at the offset from the frame
	ruleIs        // the offset from the frame
	ruleRegister
	ruleAtExpression
	ruleIsExpression
)

type unwindRow struct {
	frame     rule // the address that the offsets count from
	registers [17]rule
}

// caller returns the registers of the function that called f, for when f is at pc.
func (f *unwindFunction) caller(pc, bias uint64, registers [17]uint64, read func(uint64) (uint64, bool)) ([17]uint64, bool) {
	var row, initial unwindRow
	if f.common.run(f.common.instructions, f.start, pc, &row, &initial) != nil {
		return registers, false
	}
	initial = row
	if f.common.run(f.instructions, f.start, pc, &row, &initial) != nil {
		return registers, false
	}
	frame := registers[row.frame.register&15] + uint64(row.frame.offset)
	ok := true
	if row.frame.expression != nil {
		if frame, ok = evaluate(row.frame.expression, 0, bias, registers, read); !ok {
			return registers, false
		}
	}
	next := registers
	next[7] = frame
	for i, r := range row.registers {
		ok := true
		switch r.kind {
		case ruleUndefined:
			next[i] = 0
		case ruleAt:
			next[i], ok = read(frame + uint64(r.offset))
		case ruleIs:
			next[i] = frame + uint64(r.offset)
		case ruleRegister:
			next[i] = registers[r.register&15]
		case ruleAtExpression, ruleIsExpression:
			next[i], ok = evaluate(r.expression, frame, bias, registers, read)
			if ok && r.kind == ruleAtExpression {
				next[i], ok = read(next[i])
			}
		}
		if !ok && (i == 16 || i == 7) {
			return registers, false
		}
	}
	return next, row.registers[16].kind != 0
}

var errUnwind = errors.New("unknown unwind instruction")

// run applies the instructions up to the address pc.
func (c *unwindCommon) run(instructions []byte, location, pc uint64, row, initial *unwindRow) error {
	r := &reader{data: instructions}
	var saved []unwindRow
	var ignored rule
	register := func(n uint64) *rule {
		if n < 17 {
			return &row.registers[n]
		}
		return &ignored // vector registers
	}
	block := func() []byte { return r.bytes(int(min(r.uleb(), 1<<20))) }
	for r.at < len(r.data) && !r.bad {
		op := r.u8()
		advance := uint64(0)
		low := op & 63
		switch op >> 6 {
		case 1:
			advance = low
		case 2:
			*register(low) = rule{kind: ruleAt, offset: int64(r.uleb()) * c.data}
		case 3:
			if low < 17 {
				row.registers[low] = initial.registers[low]
			}
		default:
			switch op {
			case 0x00:
			case 0x01:
				location = r.pointer(0, 0)
			case 0x02:
				advance = r.u8()
			case 0x03:
				advance = r.u16()
			case 0x04:
				advance = r.u32()
			case 0x05:
				n := r.uleb()
				*register(n) = rule{kind: ruleAt, offset: int64(r.uleb()) * c.data}
			case 0x06:
				if n := r.uleb(); n < 17 {
					row.registers[n] = initial.registers[n]
				}
			case 0x07:
				*register(r.uleb()) = rule{kind: ruleUndefined}
			case 0x08:
				*register(r.uleb()) = rule{}
			case 0x09:
				n := r.uleb()
				*register(n) = rule{kind: ruleRegister, register: r.uleb()}
			case 0x0a:
				saved = append(saved, *row)
			case 0x0b:
				if len(saved) == 0 {
					return errUnwind
				}
				*row = saved[len(saved)-1]
				saved = saved[:len(saved)-1]
			case 0x0c:
				n := r.uleb()
				row.frame = rule{register: n, offset: int64(r.uleb())}
			case 0x0d:
				row.frame.register = r.uleb()
			case 0x0e:
				row.frame.offset = int64(r.uleb())
			case 0x0f:
				row.frame = rule{expression: block()}
			case 0x10:
				n := r.uleb()
				*register(n) = rule{kind: ruleAtExpression, expression: block()}
			case 0x11:
				n := r.uleb()
				*register(n) = rule{kind: ruleAt, offset: r.sleb() * c.data}
			case 0x12:
				n := r.uleb()
				row.frame = rule{register: n, offset: r.sleb() * c.data}
			case 0x13:
				row.frame.offset = r.sleb() * c.data
			case 0x14:
				n := r.uleb()
				*register(n) = rule{kind: ruleIs, offset: int64(r.uleb()) * c.data}
			case 0x15:
				n := r.uleb()
				*register(n) = rule{kind: ruleIs, offset: r.sleb() * c.data}
			case 0x16:
				n := r.uleb()
				*register(n) = rule{kind: ruleIsExpression, expression: block()}
			case 0x2e: // GNU_args_size
				r.uleb()
			default:
				return errUnwind
			}
		}
		if location += advance * c.code; location > pc {
			return nil
		}
	}
	if r.bad {
		return errUnwind
	}
	return nil
}

// evaluate computes a DWARF expression. It knows the operations that occur in
// unwind tables: those of the PLT, of realigned stacks and of signal handlers.
func evaluate(expression []byte, frame, bias uint64, registers [17]uint64, read func(uint64) (uint64, bool)) (uint64, bool) {
	r := &reader{data: expression}
	stack := []uint64{frame}
	pop := func() uint64 {
		if len(stack) == 0 {
			r.bad = true
			return 0
		}
		n := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		return n
	}
	push := func(n uint64) { stack = append(stack, n) }
	for r.at < len(r.data) && !r.bad {
		op := r.u8()
		switch {
		case op == 0x03:
			push(r.u64() + bias)
		case op == 0x06:
			n, ok := read(pop())
			if !ok {
				return 0, false
			}
			push(n)
		case op == 0x08:
			push(r.u8())
		case op == 0x09:
			push(uint64(int8(r.u8())))
		case op == 0x0a:
			push(r.u16())
		case op == 0x0b:
			push(uint64(int16(r.u16())))
		case op == 0x0c:
			push(r.u32())
		case op == 0x0d:
			push(uint64(int32(r.u32())))
		case op == 0x10:
			push(r.uleb())
		case op == 0x11:
			push(uint64(r.sleb()))
		case op == 0x12:
			n := pop()
			push(n)
			push(n)
		case op == 0x23:
			push(pop() + r.uleb())
		case op >= 0x30 && op <= 0x4f:
			push(op - 0x30)
		case op >= 0x70 && op <= 0x80:
			push(registers[op-0x70] + uint64(r.sleb()))
		case op == 0x1a || op == 0x1c || op == 0x21 || op == 0x22 || op == 0x24 || op >= 0x29 && op <= 0x2e:
			b, a := pop(), pop()
			truth := func(yes bool) uint64 {
				if yes {
					return 1
				}
				return 0
			}
			push(map[uint64]func() uint64{
				0x1a: func() uint64 { return a & b },
				0x1c: func() uint64 { return a - b },
				0x21: func() uint64 { return a | b },
				0x22: func() uint64 { return a + b },
				0x24: func() uint64 { return a << b },
				0x29: func() uint64 { return truth(a == b) },
				0x2a: func() uint64 { return truth(int64(a) >= int64(b)) },
				0x2b: func() uint64 { return truth(int64(a) > int64(b)) },
				0x2c: func() uint64 { return truth(int64(a) <= int64(b)) },
				0x2d: func() uint64 { return truth(int64(a) < int64(b)) },
				0x2e: func() uint64 { return truth(a != b) },
			}[op]())
		default:
			return 0, false
		}
	}
	n := pop()
	return n, !r.bad
}
