package main

import (
	"debug/dwarf"
	"debug/elf"
	"encoding/binary"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// LLDB shows the types of a Rust program as C ones, and u64 and usize, or Box
// and &mut, become the same. rustTypes reads the real ones from the debug info.
type rustTypes struct {
	data  *debugInfo
	bias  uint64 // added to the addresses in the file when it was loaded
	types map[dwarf.Offset]*rustType
}

type rustType struct {
	tag     dwarf.Tag
	name    string
	target  dwarf.Offset // of a pointer, or the element of an array
	count   int64        // of an array
	members []rustMember
	params  []dwarf.Offset // generic ones
	size    int64          // 0 if it isn't known

	// Of an enum. The number at discriminant says which variant a value is.
	discriminant     *rustMember
	discriminantSize int64
	variants         []rustVariant
	leads            *bool // see rustTypes.leads
}

type rustVariant struct {
	rustMember
	number *int64 // nil for the one with all other numbers
}

type rustMember struct {
	name    string
	variant string // of an enum, if the member belongs to one
	kind    dwarf.Offset
	offset  int64
}

// typed is a value whose type is known.
type typed struct {
	kind  dwarf.Offset
	value string // as text, to know the variant of an enum
}

// loadRustTypes returns nil if the program has no usable debug info.
func loadRustTypes(program string, pid int) *rustTypes {
	data := openDebugInfo(program)
	if data == nil {
		return nil
	}
	programs := data.file.Progs
	first := slices.IndexFunc(programs, func(p *elf.Prog) bool { return p.Type == elf.PT_LOAD })
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", pid))
	if err != nil || first < 0 {
		data.close()
		return nil
	}
	start, _, _ := strings.Cut(string(maps), "-") // the program itself comes first
	address, err := strconv.ParseUint(start, 16, 64)
	if err != nil {
		data.close()
		return nil
	}
	return &rustTypes{data: data, bias: address - programs[first].Vaddr&^4095, types: map[dwarf.Offset]*rustType{}}
}

func (r *rustTypes) load(offset dwarf.Offset) *rustType {
	if t, ok := r.types[offset]; ok {
		return t
	}
	t := &rustType{}
	r.types[offset] = t
	reader := r.data.Reader()
	reader.Seek(offset)
	entry, err := reader.Next()
	if err != nil || entry == nil {
		return t
	}
	t.tag = entry.Tag
	t.name, _ = entry.Val(dwarf.AttrName).(string)
	t.target, _ = entry.Val(dwarf.AttrType).(dwarf.Offset)
	t.size, _ = entry.Val(dwarf.AttrByteSize).(int64)
	if t.tag == dwarf.TagPointerType {
		t.size = 8
	}
	if entry.Children {
		r.loadMembers(reader, t, "")
	}
	return t
}

// loadMembers reads the children of the entry that reader just returned.
func (r *rustTypes) loadMembers(reader *dwarf.Reader, t *rustType, variant string) {
	for {
		entry, err := reader.Next()
		if err != nil || entry == nil || entry.Tag == 0 {
			return
		}
		name, _ := entry.Val(dwarf.AttrName).(string)
		kind, _ := entry.Val(dwarf.AttrType).(dwarf.Offset)
		switch entry.Tag {
		case dwarf.TagMember:
			offset, _ := entry.Val(dwarf.AttrDataMemberLoc).(int64)
			if variant == "" {
				t.members = append(t.members, rustMember{name: name, kind: kind, offset: offset})
				break
			}
			if n := len(t.variants); n > 0 && name != "" {
				t.variants[n-1].rustMember = rustMember{name, name, kind, offset}
			} else if name == "" {
				t.discriminant = &rustMember{kind: kind, offset: offset}
				t.discriminantSize = r.load(kind).size
			}
			// A variant has one member, a struct with its fields.
			if entry.Val(dwarf.AttrName) != nil {
				for _, m := range r.load(kind).members {
					t.members = append(t.members, rustMember{m.name, name, m.kind, offset + m.offset})
				}
			}
		case dwarf.TagTemplateTypeParameter:
			t.params = append(t.params, kind)
		case dwarf.TagSubrangeType:
			t.count, _ = entry.Val(dwarf.AttrCount).(int64)
		case dwarf.TagVariantPart, dwarf.TagVariant:
			if entry.Tag == dwarf.TagVariant {
				v := rustVariant{}
				if number, ok := entry.Val(dwarf.AttrDiscrValue).(int64); ok {
					v.number = &number
				}
				t.variants = append(t.variants, v)
			}
			if entry.Children {
				r.loadMembers(reader, t, "variant")
				continue
			}
		}
		if entry.Children {
			reader.SkipChildren()
		}
	}
}

// fullName returns the type as Rust writes it, with all paths.
func (r *rustTypes) fullName(offset dwarf.Offset) string {
	t := r.load(offset)
	if t.tag == dwarf.TagArrayType {
		return fmt.Sprintf("[%s; %d]", r.fullName(t.target), t.count)
	}
	return t.name
}

// size returns how many bytes a value takes, or 0 if that isn't known.
func (r *rustTypes) size(offset dwarf.Offset) int64 {
	t := r.load(offset)
	if t.tag == dwarf.TagArrayType {
		return t.count * r.size(t.target)
	}
	return t.size
}

// leads reports whether a value can have a pointer in it.
func (r *rustTypes) leads(offset dwarf.Offset) bool {
	t := r.load(offset)
	if t.leads == nil {
		leads := t.tag == dwarf.TagPointerType
		t.leads = &leads // ends recursive types
		if t.tag == dwarf.TagArrayType {
			leads = r.leads(t.target)
		}
		for _, m := range t.members {
			leads = leads || r.leads(m.kind)
		}
	}
	return *t.leads
}

// active returns the variant that a value of an enum is, or nil.
func (t *rustType) active(data []byte) *rustVariant {
	var other *rustVariant
	for i, v := range t.variants {
		if v.number == nil {
			other = &t.variants[i]
		}
	}
	if t.discriminant == nil {
		return other
	}
	at := t.discriminant.offset
	size := t.discriminantSize
	if at < 0 || size > 8 || at+size > int64(len(data)) {
		return nil
	}
	var bytes [8]byte
	copy(bytes[:], data[at:at+size])
	number := int64(binary.LittleEndian.Uint64(bytes[:]))
	shift := 64 - 8*size
	for i, v := range t.variants {
		// Small numbers can be written with or without a sign.
		if v.number != nil && *v.number<<shift == number<<shift {
			return &t.variants[i]
		}
	}
	return other
}

// inProgram reports whether the address is in the program's file, like that of
// a string literal or a static.
func (r *rustTypes) inProgram(address uint64) bool {
	return slices.ContainsFunc(r.data.file.Progs, func(p *elf.Prog) bool {
		return p.Type == elf.PT_LOAD && address-r.bias >= p.Vaddr && address-r.bias < p.Vaddr+p.Memsz
	})
}

type rustLocal struct {
	name string
	kind dwarf.Offset
	line int64 // of the declaration
}

// locals returns the types of the variables that exist at an address, with the
// innermost block first.
func (r *rustTypes) locals(address uint64, function string) map[string][]dwarf.Offset {
	found := map[string][]dwarf.Offset{}
	for _, l := range r.localsInOrder(address, function) {
		found[l.name] = append(found[l.name], l.kind)
	}
	return found
}

// localsInOrder returns the variables that exist at an address, with the
// innermost block first. function is the name of the call, to tell it apart
// from the functions that were inlined into it.
func (r *rustTypes) localsInOrder(address uint64, function string) []rustLocal {
	pc := address - r.bias
	reader := r.data.Reader()
	if _, err := reader.SeekPC(pc); err != nil {
		return nil
	}
	function = function[strings.LastIndex(function, ":")+1:]
	type scope struct {
		function string
		depth    int
		locals   []rustLocal
	}
	var scopes []scope // that contain the address, from the outermost one on
	depth := 0
	for {
		entry, err := reader.Next()
		if err != nil || entry == nil || entry.Tag == dwarf.TagCompileUnit {
			break
		}
		if entry.Tag == 0 {
			if depth == 0 {
				break
			}
			depth--
			continue
		}
		switch entry.Tag {
		case dwarf.TagSubprogram, dwarf.TagInlinedSubroutine, dwarf.TagLexDwarfBlock:
			ranges, _ := r.data.Ranges(entry)
			if !slices.ContainsFunc(ranges, func(x [2]uint64) bool { return x[0] <= pc && pc < x[1] }) {
				if entry.Children {
					reader.SkipChildren()
				}
				continue
			}
			name := ""
			if entry.Tag != dwarf.TagLexDwarfBlock {
				name, _ = r.inherited(entry, dwarf.AttrName).(string)
			} else if len(scopes) > 0 {
				name = scopes[len(scopes)-1].function
			}
			scopes = append(scopes, scope{function: name, depth: depth + 1})
		case dwarf.TagVariable, dwarf.TagFormalParameter:
			name, _ := r.inherited(entry, dwarf.AttrName).(string)
			kind, _ := r.inherited(entry, dwarf.AttrType).(dwarf.Offset)
			line, _ := r.inherited(entry, dwarf.AttrDeclLine).(int64)
			for i := len(scopes) - 1; i >= 0 && name != ""; i-- {
				if scopes[i].depth == depth {
					scopes[i].locals = append(scopes[i].locals, rustLocal{name, kind, line})
				}
			}
		}
		if entry.Children {
			depth++
		}
	}
	var found []rustLocal
	for _, exact := range []bool{true, false} {
		for _, s := range slices.Backward(scopes) {
			base, _, _ := strings.Cut(s.function, "<")
			wanted, _, _ := strings.Cut(function, "<")
			if (base == wanted) != exact {
				continue
			}
			found = append(found, s.locals...)
		}
	}
	return found
}

// inherited returns an attribute of the entry, or of the one it is a copy of.
func (r *rustTypes) inherited(entry *dwarf.Entry, attribute dwarf.Attr) any {
	for range 4 {
		if value := entry.Val(attribute); value != nil {
			return value
		}
		origin, ok := entry.Val(dwarf.AttrAbstractOrigin).(dwarf.Offset)
		if !ok {
			if origin, ok = entry.Val(dwarf.AttrSpecification).(dwarf.Offset); !ok {
				return nil
			}
		}
		reader := r.data.Reader()
		reader.Seek(origin)
		next, err := reader.Next()
		if err != nil || next == nil {
			return nil
		}
		entry = next
	}
	return nil
}

// children returns what the child with this name can be. The names are the
// adapter's: fields, [0], *name for what a pointer leads to, and for smart
// pointers value or data.
func (r *rustTypes) children(parent typed, name string) []dwarf.Offset {
	t := r.load(parent.kind)
	if name == "[raw]" {
		return []dwarf.Offset{parent.kind}
	}
	if strings.HasPrefix(name, "*") && t.tag == dwarf.TagPointerType {
		return []dwarf.Offset{t.target}
	}
	if strings.HasPrefix(name, "[") {
		if t.tag == dwarf.TagArrayType {
			return []dwarf.Offset{t.target}
		}
		if t.tag == dwarf.TagPointerType {
			// Either the value it leads to, or an element of that
			if inner := r.load(t.target); inner.tag != dwarf.TagPointerType {
				return append(r.children(typed{kind: t.target}, name), t.target)
			}
			return []dwarf.Offset{t.target}
		}
		for _, m := range t.members { // slices and str
			if m.name == "data_ptr" {
				return []dwarf.Offset{r.load(m.kind).target}
			}
		}
		if strings.HasPrefix(t.name, "String") && len(t.params) == 0 && len(t.members) == 1 {
			return r.children(typed{kind: t.members[0].kind}, name)
		}
		if len(t.params) > 0 && !strings.Contains(t.name, "Map<") {
			return t.params[:1]
		}
		return nil
	}
	if t.tag == dwarf.TagPointerType {
		t = r.load(t.target)
	}
	field := name
	if _, err := strconv.Atoi(name); err == nil {
		field = "__" + name
	}
	variant := variantName.FindString(parent.value)
	var found, others []dwarf.Offset
	for _, m := range t.members {
		if m.name != field {
			continue
		}
		if m.variant == "" || m.variant == variant {
			found = append(found, m.kind)
		} else {
			others = append(others, m.kind)
		}
	}
	if (name == "value" || name == "data") && len(t.params) > 0 {
		found = append(found, t.params[0]) // Rc and Arc
	}
	return append(found, others...)
}

var variantName = regexp.MustCompile(`^\w+`)

// What LLDB makes of Rust's plain types
var plainTypes = map[string][]string{
	"char": {"i8"}, "signed char": {"i8"}, "unsigned char": {"u8"}, "short": {"i16"}, "unsigned short": {"u16"},
	"int": {"i32"}, "unsigned int": {"u32"}, "long": {"i64", "isize"}, "unsigned long": {"u64", "usize"},
	"long long": {"isize"}, "unsigned long long": {"usize"}, // see separateUsize
	"__int128": {"i128"}, "unsigned __int128": {"u128"}, "float": {"f32"}, "double": {"f64"},
	"char32_t": {"char"}, "bool": {"bool"}, "void": {"()"},
}

// choose returns the first of the types that LLDB can have shown as shown.
func (r *rustTypes) choose(kinds []dwarf.Offset, shown string) (dwarf.Offset, bool) {
	for _, kind := range kinds {
		t := r.load(kind)
		if t.tag == 0 {
			continue
		}
		plain, ok := plainTypes[shown]
		if ok != (t.tag == dwarf.TagBaseType) || (ok && !slices.Contains(plain, t.name)) {
			continue
		}
		if strings.HasSuffix(shown, "*") != (t.tag == dwarf.TagPointerType) && !strings.Contains(shown, "(*)") {
			continue
		}
		return kind, true
	}
	return 0, false
}

var (
	defaultParam = regexp.MustCompile(`, ?(alloc::alloc::Global|std::hash::random::RandomState)\b`)
	rustPath     = regexp.MustCompile(`(\w+|\{[^{}]*\}|<[^<>]*>)::`)
	closureName  = regexp.MustCompile(`\{closure_env#\d+\}(<[^<>]*>)?`)
	closureTrait = regexp.MustCompile(`\b(Fn|FnMut|FnOnce)<\(([^()]*)\)(?:, ?Output=([^<>]*))?>`)
	plainCType   = regexp.MustCompile(`\b(unsigned __int128|unsigned long long|long long|unsigned long|unsigned int|unsigned short|unsigned char|signed char|__int128|char32_t|double|float|short|long|int)\b`)
)

// shortRustType leaves out what rarely matters: paths, and the parameters that
// nobody writes.
func shortRustType(name string) string {
	name = defaultParam.ReplaceAllString(name, "")
	name = rustPath.ReplaceAllString(name, "")
	name = closureName.ReplaceAllString(name, "closure")
	name = closureTrait.ReplaceAllStringFunc(name, func(s string) string {
		m := closureTrait.FindStringSubmatch(s)
		if m[3] == "" || m[3] == "()" {
			return fmt.Sprintf("%s(%s)", m[1], m[2])
		}
		return fmt.Sprintf("%s(%s) -> %s", m[1], m[2], m[3])
	})
	return strings.ReplaceAll(name, " >", ">")
}

// guessRustType translates a type of LLDB's that isn't in the debug info.
// With separated, LLDB has other names for usize and isize than for u64 and i64.
func guessRustType(shown string, separated bool) string {
	if plain, ok := plainTypes[shown]; ok {
		if separated {
			return plain[0]
		}
		return strings.Join(plain, " or ")
	}
	return plainCType.ReplaceAllStringFunc(shown, func(s string) string { return guessRustType(s, separated) })
}

// readRustTypes returns the types of the session's program, or nil if it isn't
// written in Rust. The caller holds s.typesMu.
func (d *debugger) readRustTypes(s *session) *rustTypes {
	d.mu.Lock()
	pid, stop := s.pid, d.state.Stop
	d.mu.Unlock()
	if s.rust && !s.typesRead {
		s.typesRead = true
		s.rustTypes = loadRustTypes(s.program, pid)
	}
	if s.refStop != stop || s.refTypes == nil {
		s.refStop, s.refTypes = stop, map[int]typed{}
	}
	return s.rustTypes
}

// localTypes returns the types of the variables of the call on screen.
func (d *debugger) localTypes(s *session) map[string][]dwarf.Offset {
	d.mu.Lock()
	i := slices.IndexFunc(d.state.Calls, func(c call) bool { return c.Depth == d.state.Depth })
	var c call
	if i >= 0 {
		c = d.state.Calls[i]
	}
	d.mu.Unlock()
	return s.rustTypes.locals(c.address, c.Function)
}

// closeRustTypes lets go of the debug info when the session has ended.
func (s *session) closeRustTypes() {
	s.typesMu.Lock()
	defer s.typesMu.Unlock()
	if s.rustTypes != nil {
		s.rustTypes.data.close()
	}
	s.rust, s.rustTypes = false, nil
}

// describe sets the Rust type of v, which is one of kinds if the debug info
// has it, and remembers that for the children of v.
func (s *session) describe(v *variable, kinds []dwarf.Offset) {
	kind, ok := s.rustTypes.choose(kinds, v.Type)
	if ok {
		v.FullType = s.rustTypes.fullName(kind)
		if v.Ref != 0 {
			s.refTypes[v.Ref] = typed{kind, v.Value}
		}
	}
	if v.FullType == "" {
		v.FullType = guessRustType(v.Type, s.separated)
	}
	v.RustType = shortRustType(v.FullType)
}

// addRustTypes sets the Rust types of variables, the children of ref.
func (d *debugger) addRustTypes(s *session, ref int, variables []variable) {
	s.typesMu.Lock()
	defer s.typesMu.Unlock()
	r := d.readRustTypes(s)
	if r == nil {
		return
	}
	d.mu.Lock()
	local := slices.ContainsFunc(d.state.Scopes, func(sc scope) bool { return sc.Ref == ref && sc.Name == "Local" })
	d.mu.Unlock()
	var locals map[string][]dwarf.Offset
	if local {
		locals = d.localTypes(s)
	}
	parent, known := s.refTypes[ref]
	for i := range variables {
		v := &variables[i]
		kinds := locals[v.Name]
		if known {
			kinds = r.children(parent, v.Name)
		}
		s.describe(v, kinds)
	}
}

var pathStep = regexp.MustCompile(`^(?:\.(\w+)|->(\w+)|(\[\d+\]))`)

// addRustTypeOfPath sets the Rust type of a variable path such as a.b[0].
func (d *debugger) addRustTypeOfPath(s *session, v *variable) {
	s.typesMu.Lock()
	defer s.typesMu.Unlock()
	r := d.readRustTypes(s)
	if r == nil {
		return
	}
	rest := strings.TrimLeft(v.Expr, "*")
	pointers := len(v.Expr) - len(rest)
	name := variantName.FindString(rest)
	rest = rest[len(name):]
	kinds := d.localTypes(s)[name]
	for rest != "" && len(kinds) > 0 {
		step := pathStep.FindStringSubmatch(rest)
		if step == nil {
			kinds = nil
			break
		}
		rest = rest[len(step[0]):]
		kinds = r.children(typed{kind: kinds[0]}, step[1]+step[2]+step[3])
	}
	for ; pointers > 0 && len(kinds) > 0; pointers-- {
		kinds = r.children(typed{kind: kinds[0]}, "*")
	}
	s.describe(v, kinds)
}

// setRefType tells that ref has the elements behind the pointer.
func (d *debugger) setRefType(s *session, ref int, pointer variable) {
	s.typesMu.Lock()
	defer s.typesMu.Unlock()
	if d.readRustTypes(s) != nil {
		if t, ok := s.refTypes[pointer.Ref]; ok {
			s.refTypes[ref] = t
		}
	}
}
