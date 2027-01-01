package main

import (
	"debug/dwarf"
	_ "embed"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
)

//go:embed owners.py
var ownersScript []byte

// Limits that keep a stop quick when the variables hold a lot.
const (
	maxOwnerCalls    = 20
	maxOwnerElements = 100 // of each Vec, array or map
	maxOwnerReads    = 50  // for each variable
	maxOwnerDepth    = 16
)

// ownership is what the variables table shows about who owns a value.
type ownership struct {
	Key string `json:"key"` // of the row in the variables table
	// owner, shared (Rc and Arc), weak, borrow, borrowMut, or moved for a value
	// whose memory belongs to another variable now
	Role  string `json:"role"`
	Group string `json:"group"` // the same for an owner and all that borrows from it
	Owner string `json:"owner"` // whom it is borrowed from or moved to, if that is known
	// How many Rc or Arc, and Weak, share the value
	Strong uint64 `json:"strong,omitempty"`
	Weak   uint64 `json:"weak,omitempty"`
}

// holder is a variable in one of the calls.
type holder struct {
	id    string // the same at every stop
	name  string
	call  call
	shown bool   // it is in the call on screen
	key   string // of its row
	start uint64
	size  uint64
}

// claim is memory that a variable owns.
type claim struct {
	by         *holder
	path       string // from the variable to what owns it
	start, end uint64
	shared     bool // an Rc or Arc that is not the only one
	heap       bool
}

// lostValue is a value that was moved out of a variable.
type lostValue struct {
	id, path string
	start    uint64
}

// link is a reference, an Rc, an Arc or a Weak in a variable.
type link struct {
	from         *holder
	path, role   string
	to           uint64
	strong, weak uint64
}

// ownerWalk follows the variables to the memory that they own.
type ownerWalk struct {
	types  *rustTypes
	read   func(address uint64, count int) ([]byte, error)
	reads  int
	claims []claim
	links  []link
}

// owners returns who owns what among the variables of the call on screen.
func (d *debugger) owners() ([]ownership, error) {
	result := []ownership{}
	s, _, err := d.stoppedSession()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	calls, depth, stop := d.state.Calls, d.state.Depth, d.state.Stop
	d.mu.Unlock()
	s.typesMu.Lock()
	defer s.typesMu.Unlock()
	r := d.readRustTypes(s)
	if r == nil {
		return result, nil
	}

	frames := []int{}
	for i, c := range calls {
		// Callers can own what is on screen, and the calls that they made can
		// have taken their values.
		if c.Path != "" {
			frames = append(frames, i)
		}
	}
	if n := len(frames); n > maxOwnerCalls {
		// Of a deep recursion, the innermost calls and the ones that began it
		all := slices.Clone(frames)
		frames = slices.DeleteFunc(frames, func(i int) bool {
			at := slices.Index(all, i)
			return calls[i].Depth != depth && at >= maxOwnerCalls-5 && at < n-5
		})
	}
	var found struct{ Calls [][][3]any }
	if err := d.query(s, "agd_locals", map[string]any{"frames": frames}, &found); err != nil {
		return nil, err
	}
	w := &ownerWalk{types: r, read: d.readMemory}
	var holders []*holder
	for i, variables := range found.Calls {
		c := calls[frames[i]]
		kinds := r.localsInOrder(c.address, c.Function)
		used := map[string]int{}
		for _, v := range variables {
			name, _ := v[0].(string)
			line, _ := v[1].(float64)
			address, _ := v[2].(float64) // exact, because addresses have 47 bits
			start := uint64(address)
			key := "Local/" + name
			if used[name]++; used[name] > 1 {
				key += fmt.Sprintf("#%d", used[name])
			}
			at := slices.IndexFunc(kinds, func(l rustLocal) bool { return l.name == name && l.line == int64(line) })
			if at < 0 || start == 0 {
				continue
			}
			kind := kinds[at].kind
			h := &holder{fmt.Sprintf("%d %s %d", c.Depth, name, int(line)), name, c, c.Depth == depth, key, start, uint64(r.size(kind))}
			holders = append(holders, h)
			if h.size == 0 || h.size > 1<<20 {
				continue
			}
			w.claims = append(w.claims, claim{by: h, start: start, end: start + h.size})
			w.reads = 0
			if data := w.memory(start, h.size); data != nil {
				w.walk(h, kind, data, "", 0)
			}
		}
	}

	// A heap block has one owner. If several variables lead to it, the value
	// was moved from one to the other, which leaves the old bytes behind.
	if s.ownersStop != stop {
		s.ownersStop, s.heldBefore, s.heldNow = stop, s.heldNow, nil
	}
	owners := map[uint64]*claim{}
	for _, c := range w.claims {
		if !c.heap || c.shared {
			continue
		}
		if old := owners[c.start]; old == nil || s.newerOwner(c, *old) {
			owners[c.start] = &c
		}
	}
	holding := map[uint64][]string{}
	for _, c := range w.claims {
		if c.heap {
			holding[c.start] = append(holding[c.start], c.by.id)
		}
	}
	s.heldNow = holding

	entries := map[string]*ownership{}
	add := func(h *holder, path string, o ownership) {
		if o.Key = h.key + path; h.shown && entries[o.Key] == nil {
			entries[o.Key] = &o
		}
	}
	label := func(h, from *holder) string {
		if h.call.Depth == from.call.Depth {
			return h.name
		}
		return h.name + " in " + h.call.Function[strings.LastIndex(h.call.Function, ":")+1:]
	}
	block := func(address uint64) string { return fmt.Sprintf("heap %x", address) }
	lost := map[lostValue]ownership{}
	for _, c := range w.claims {
		if !c.heap || c.shared {
			continue
		}
		value := lostValue{c.by.id, c.path, c.start}
		if owner := owners[c.start]; owner.by != c.by {
			lost[value] = ownership{Role: "moved", Group: owner.by.id, Owner: label(owner.by, c.by)}
		} else if before, ok := s.lost[value]; ok {
			lost[value] = before // the new owner is gone, with the memory
		} else {
			continue
		}
		add(c.by, c.path, lost[value])
	}
	s.lost = lost
	isLost := func(c claim) bool {
		_, ok := lost[lostValue{c.by.id, c.path, c.start}]
		return ok
	}
	borrowed := map[*holder]bool{}
	for _, l := range w.links {
		o := ownership{Role: l.role, Strong: l.strong, Weak: l.weak}
		if l.role == "shared" || l.role == "weak" {
			o.Group = block(l.to)
			add(l.from, l.path, o)
			continue
		}
		if c := w.ownerOf(l, owners); c == nil {
			if r.inProgram(l.to) {
				o.Owner = "static data"
			}
		} else if c.shared {
			o.Group, o.Owner = block(c.start), label(c.by, l.from)
		} else {
			o.Group, o.Owner = c.by.id, label(c.by, l.from)
			borrowed[c.by] = true
		}
		add(l.from, l.path, o)
	}
	for _, h := range holders {
		owns := slices.ContainsFunc(w.claims, func(c claim) bool { return c.by == h && c.heap && !c.shared && !isLost(c) })
		if owns || borrowed[h] {
			add(h, "", ownership{Role: "owner", Group: h.id})
		}
	}
	for _, o := range entries {
		result = append(result, *o)
	}
	slices.SortFunc(result, func(a, b ownership) int { return strings.Compare(a.Key, b.Key) })
	return result, nil
}

// newerOwner reports whether the value was moved from old to c. A variable
// that leads to the block only since this stop is the new owner. If that
// doesn't tell, the value went into a call, or to a later variable.
func (s *session) newerOwner(c, old claim) bool {
	before := s.heldBefore[c.start]
	if len(before) > 0 {
		had, oldHad := slices.Contains(before, c.by.id), slices.Contains(before, old.by.id)
		if had != oldHad {
			return oldHad
		}
	}
	if c.by.call.Depth != old.by.call.Depth {
		return c.by.call.Depth > old.by.call.Depth
	}
	return c.by != old.by
}

// ownerOf returns the claim that the link leads into, or nil.
func (w *ownerWalk) ownerOf(l link, owners map[uint64]*claim) *claim {
	var best *claim
	for i := range w.claims {
		c := &w.claims[i]
		if l.to < c.start || l.to >= c.end || !c.heap && c.by == l.from {
			continue
		}
		if c.heap && !c.shared && owners[c.start].by != c.by {
			continue
		}
		if best == nil || c.end-c.start < best.end-best.start {
			best = c
		}
	}
	return best
}

func (w *ownerWalk) memory(address, size uint64) []byte {
	if w.reads++; w.reads > maxOwnerReads || size == 0 || size > 1<<20 || address < 4096 {
		return nil
	}
	data, err := w.read(address, int(size))
	if err != nil || uint64(len(data)) < size {
		return nil
	}
	return data
}

// number returns the integer at the offset of a value, or 0.
func number(data []byte, offset int64) uint64 {
	if offset < 0 || offset+8 > int64(len(data)) {
		return 0
	}
	return binary.LittleEndian.Uint64(data[offset:])
}

// field returns the type and the bytes of a field inside of fields.
func (w *ownerWalk) field(kind dwarf.Offset, data []byte, names ...string) (dwarf.Offset, []byte, bool) {
	for _, name := range names {
		t := w.types.load(kind)
		i := slices.IndexFunc(t.members, func(m rustMember) bool { return m.name == name && m.variant == "" })
		if i < 0 || t.members[i].offset > int64(len(data)) {
			return 0, nil, false
		}
		kind, data = t.members[i].kind, data[t.members[i].offset:]
	}
	return kind, data, true
}

func (w *ownerWalk) has(kind dwarf.Offset, name string) bool {
	_, _, ok := w.field(kind, make([]byte, 1<<12), name)
	return ok
}

// own records heap memory. If the values in it can lead further, it returns
// the contents.
func (w *ownerWalk) own(h *holder, path string, start, size uint64, inside dwarf.Offset) []byte {
	if start < 4096 || size == 0 || size > 1<<40 {
		return nil
	}
	w.claims = append(w.claims, claim{by: h, path: path, start: start, end: start + size, heap: true})
	if inside == 0 || !w.types.leads(inside) {
		return nil
	}
	return w.memory(start, min(size, 1<<20))
}

// elements walks values that lie next to each other.
func (w *ownerWalk) elements(h *holder, kind dwarf.Offset, data []byte, count uint64, path string, depth int) {
	size := uint64(w.types.size(kind))
	if size == 0 {
		return
	}
	for i := uint64(0); i < min(count, maxOwnerElements) && (i+1)*size <= uint64(len(data)); i++ {
		w.walk(h, kind, data[i*size:(i+1)*size], fmt.Sprintf("%s/[%d]", path, i), depth)
	}
}

// walk looks for owned memory and references in a value. path is the path of
// its row, below the row of the variable.
func (w *ownerWalk) walk(h *holder, kind dwarf.Offset, data []byte, path string, depth int) {
	if depth++; depth > maxOwnerDepth {
		return
	}
	r := w.types
	t := r.load(kind)
	if int64(len(data)) < t.size {
		return
	}
	borrow := func(name string, to uint64) {
		role := "borrow"
		if strings.HasPrefix(name, "&mut ") || strings.HasPrefix(name, "RefMut<") {
			role = "borrowMut"
		}
		w.links = append(w.links, link{from: h, path: path, role: role, to: to})
	}
	generic, _, _ := strings.Cut(t.name, "<")
	generic = generic[strings.LastIndex(generic, ":")+1:]
	switch {
	case t.tag == dwarf.TagArrayType:
		w.elements(h, t.target, data, uint64(t.count), path, depth)
		return
	case strings.HasPrefix(t.name, "&"): // also &str, &[T] and &dyn T
		borrow(t.name, number(data, 0))
		return
	case t.tag == dwarf.TagPointerType:
		if strings.Contains(t.name, "boxed::Box<") || strings.HasPrefix(t.name, "Box<") {
			if inside := w.own(h, path, number(data, 0), uint64(r.size(t.target)), t.target); inside != nil {
				w.walk(h, t.target, inside, path+"/[0]", depth)
			}
		}
		return
	case generic == "Box": // of a slice, a str or a dyn
		size := uint64(0)
		if target, _, ok := w.field(kind, data, "data_ptr"); ok {
			size = number(data, 8) * uint64(r.size(r.load(target).target))
		} else if table := w.memory(number(data, 8), 24); table != nil {
			size = number(table, 8) // drop, size, alignment
		}
		w.own(h, path, number(data, 0), size, 0)
		return
	case generic == "PhantomData" || generic == "NonNull" || generic == "Unique":
		return
	case generic == "RawVec" && len(t.params) > 0:
		w.rawVec(h, kind, data, path)
		return
	case generic == "Vec" && w.has(kind, "buf") && len(t.params) > 0:
		if buffer, value, ok := w.field(kind, data, "buf"); ok {
			inside := w.rawVec(h, buffer, value, path)
			if _, length, ok := w.field(kind, data, "len"); ok && inside != nil {
				w.elements(h, t.params[0], inside, number(length, 0), path, depth)
			}
		}
		return
	case generic == "RawTable" && len(t.params) > 0:
		w.rawTable(h, kind, data, path, depth)
		return
	case (generic == "Rc" || generic == "Arc" || generic == "Weak") && w.has(kind, "ptr"):
		w.shared(h, kind, data, path, generic == "Weak", depth)
		return
	case (generic == "Ref" || generic == "RefMut") && w.has(kind, "value") && w.has(kind, "borrow"):
		if _, value, ok := w.field(kind, data, "value", "pointer"); ok {
			borrow(t.name, number(value, 0))
			return
		}
	}

	if len(t.variants) > 0 {
		if v := t.active(data); v != nil {
			w.walk(h, v.kind, data[min(v.offset, int64(len(data))):], path, depth)
		}
		return
	}
	// Iterators have a plain pointer, and a marker that says what it borrows.
	for _, m := range t.members {
		marker := r.load(m.kind).name
		if name, ok := strings.CutPrefix(marker, "PhantomData<"); ok && strings.HasPrefix(name, "&") {
			if _, pointer, ok := w.field(kind, data, "ptr"); ok {
				borrow(name, number(pointer, 0))
				return
			}
		}
	}
	wrapper := generic == "String" || generic == "HashMap" || generic == "HashSet" || generic == "PathBuf" || generic == "OsString"
	for _, m := range t.members {
		if m.offset >= int64(len(data)) || !r.leads(m.kind) {
			continue
		}
		below := path
		if !wrapper { // these show their contents, not their fields
			below += "/" + strings.TrimPrefix(m.name, "__")
		}
		w.walk(h, m.kind, data[m.offset:], below, depth)
	}
}

// rawVec records the buffer of a Vec and returns its contents.
func (w *ownerWalk) rawVec(h *holder, kind dwarf.Offset, data []byte, path string) []byte {
	_, capacity, ok := w.field(kind, data, "inner", "cap", "__0")
	_, pointer, ok2 := w.field(kind, data, "inner", "ptr", "pointer", "pointer")
	count := number(capacity, 0)
	if !ok || !ok2 || count > 1<<40 {
		return nil
	}
	element := w.types.load(kind).params[0]
	return w.own(h, path, number(pointer, 0), count*uint64(w.types.size(element)), element)
}

// rawTable records the buffer of a HashMap or HashSet. The entries lie before
// the control bytes, in reverse order.
func (w *ownerWalk) rawTable(h *holder, kind dwarf.Offset, data []byte, path string, depth int) {
	_, mask, ok := w.field(kind, data, "table", "bucket_mask")
	_, control, ok2 := w.field(kind, data, "table", "ctrl", "pointer")
	entry := w.types.load(kind).params[0]
	size, buckets := uint64(w.types.size(entry)), number(mask, 0)+1
	if !ok || !ok2 || buckets == 1 || buckets > 1<<32 || size == 0 {
		return
	}
	before := buckets * size
	end := number(control, 0)
	if end < before {
		return
	}
	w.own(h, path, end-before, before+buckets+16, 0)
	if !w.types.leads(entry) {
		return
	}
	near := min(buckets, 1<<12) // the buckets to look at
	if near*size > 1<<20 {
		return
	}
	flags, entries := w.memory(end, near), w.memory(end-near*size, near*size)
	if flags == nil || entries == nil {
		return
	}
	row := 0
	for i := uint64(0); i < near && row < maxOwnerElements; i++ {
		if flags[i]&128 == 0 {
			at := (near - 1 - i) * size
			w.walk(h, entry, entries[at:at+size], fmt.Sprintf("%s/[%d]", path, row), depth)
			row++
		}
	}
}

// shared records an Rc, an Arc or a Weak.
func (w *ownerWalk) shared(h *holder, kind dwarf.Offset, data []byte, path string, weak bool, depth int) {
	pointerKind, pointer, ok := w.field(kind, data, "ptr", "pointer")
	block := number(pointer, 0)
	if !ok || block+1 <= 4096 { // Weak::new() has the largest address
		return
	}
	counts := w.memory(block, 16)
	strong, weaks := number(counts, 0), number(counts, 8)
	// What is left of a dropped one has no sensible counts.
	if counts == nil || strong > 1<<32 || weaks > 1<<32 || weaks == 0 || strong == 0 && !weak {
		return
	}
	l := link{from: h, path: path, role: "shared", to: block, strong: strong, weak: weaks}
	if strong > 0 {
		l.weak-- // all strong ones together hold one weak count
	}
	if weak {
		l.role = "weak"
		w.links = append(w.links, l)
		return
	}
	w.links = append(w.links, l)
	known := slices.ContainsFunc(w.claims, func(c claim) bool { return c.shared && c.start == block })
	inner := w.types.load(pointerKind).target
	size := uint64(w.types.size(inner))
	if size == 0 {
		size = 16 + number(pointer, 8) // Rc<str> and Rc<[u8]>
	}
	w.claims = append(w.claims, claim{by: h, path: path, start: block, end: block + min(size, 1<<40), shared: true, heap: true})
	if known || !w.types.leads(inner) {
		return
	}
	if inside := w.memory(block, size); inside != nil {
		for _, m := range w.types.load(inner).members {
			if (m.name == "value" || m.name == "data") && m.offset < int64(len(inside)) {
				w.walk(h, m.kind, inside[m.offset:], path+"/"+m.name, depth)
			}
		}
	}
}
