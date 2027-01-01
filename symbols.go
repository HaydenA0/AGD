package main

import (
	"cmp"
	"debug/dwarf"
	"path/filepath"
	"slices"
	"strings"
)

// sourcePlace is a line of the source that an address belongs to. An address has
// several if functions were inlined into each other.
type sourcePlace struct {
	file     string
	line     int
	function function
}

// function is where a function begins. All versions that the compiler made of a
// generic function share one.
type function struct {
	name string
	file string
	line int
}

// unitFiles is a compile unit, with the names of its source files.
type unitFiles struct {
	entry *dwarf.Entry
	files []*dwarf.LineFile
	read  bool
}

type symbolizer struct {
	data  *debugInfo
	units []*unitFiles
}

// places looks up addresses in the program's file. Each one gets its places,
// with the innermost function first.
func (d *debugInfo) places(addresses []uint64) map[uint64][]sourcePlace {
	found := map[uint64][]sourcePlace{}
	z := &symbolizer{data: d}
	units := d.Reader()
	for {
		entry, err := units.Next()
		if err != nil || entry == nil {
			break
		}
		if entry.Tag == dwarf.TagCompileUnit || entry.Tag == dwarf.TagPartialUnit {
			z.units = append(z.units, &unitFiles{entry: entry})
		}
		units.SkipChildren()
	}
	addresses = slices.Clone(addresses)
	slices.Sort(addresses)
	addresses = slices.Compact(addresses)
	for _, unit := range z.units {
		ranges, err := d.Ranges(unit.entry)
		if err != nil {
			continue
		}
		if inside := within(addresses, ranges); len(inside) > 0 {
			z.unit(unit, inside, found)
		}
	}
	return found
}

// within returns those of the sorted addresses that are in one of the ranges.
func within(addresses []uint64, ranges [][2]uint64) []uint64 {
	var inside []uint64
	for _, r := range ranges {
		from, _ := slices.BinarySearch(addresses, r[0])
		to, _ := slices.BinarySearch(addresses, r[1])
		if from < to {
			inside = append(inside, addresses[from:to]...)
		}
	}
	slices.Sort(inside)
	return slices.Compact(inside)
}

// calls is a function that contains some of the addresses.
type calls struct {
	function  function
	file      string // where it was inlined, or empty
	line      int
	addresses []uint64
}

func (z *symbolizer) unit(unit *unitFiles, addresses []uint64, found map[uint64][]sourcePlace) {
	type position struct {
		file string
		line int
	}
	lines := map[uint64]position{}
	if reader, err := z.data.LineReader(unit.entry); err == nil && reader != nil {
		var entry, last dwarf.LineEntry
		open := false
		for reader.Next(&entry) == nil {
			if open && entry.Address > last.Address {
				from, _ := slices.BinarySearch(addresses, last.Address)
				for ; from < len(addresses) && addresses[from] < entry.Address; from++ {
					if last.File != nil {
						lines[addresses[from]] = position{last.File.Name, last.Line}
					}
				}
			}
			// Line 0 is for code that belongs to no line. The one before is
			// a better answer.
			if entry.Line != 0 || !open {
				last = entry
			} else {
				last.Address = entry.Address
			}
			open = !entry.EndSequence
		}
	}

	// From the outermost function that contains an address to the innermost
	stacks := map[uint64][]calls{}
	reader := z.data.Reader()
	reader.Seek(unit.entry.Offset)
	reader.Next()
	for depth := 0; ; {
		entry, err := reader.Next()
		if err != nil || entry == nil || entry.Tag == dwarf.TagCompileUnit {
			break
		}
		if entry.Tag == 0 {
			if depth--; depth < 0 {
				break
			}
			continue
		}
		skip := false
		switch entry.Tag {
		case dwarf.TagSubprogram, dwarf.TagInlinedSubroutine, dwarf.TagLexDwarfBlock:
			ranges, _ := z.data.Ranges(entry)
			inside := within(addresses, ranges)
			if entry.Tag == dwarf.TagLexDwarfBlock {
				skip = len(ranges) > 0 && len(inside) == 0
				break
			}
			if len(inside) == 0 {
				skip = len(ranges) > 0
				break
			}
			c := calls{function: z.function(entry)}
			if entry.Tag == dwarf.TagInlinedSubroutine {
				c.file, c.line = z.position(unit, entry, dwarf.AttrCallFile, dwarf.AttrCallLine)
			}
			for _, a := range inside {
				stacks[a] = append(stacks[a], c)
			}
		}
		if entry.Children {
			if skip {
				reader.SkipChildren()
			} else {
				depth++
			}
		}
	}
	for address, stack := range stacks {
		at := lines[address]
		for _, c := range slices.Backward(stack) {
			found[address] = append(found[address], sourcePlace{at.file, at.line, c.function})
			at = position{c.file, c.line}
		}
	}
}

// filesOf returns the source files of a unit.
func (z *symbolizer) filesOf(unit *unitFiles) []*dwarf.LineFile {
	if !unit.read {
		unit.read = true
		if reader, err := z.data.LineReader(unit.entry); err == nil && reader != nil {
			unit.files = reader.Files()
		}
	}
	return unit.files
}

func (z *symbolizer) position(unit *unitFiles, entry *dwarf.Entry, file, line dwarf.Attr) (string, int) {
	number, ok := entry.Val(file).(int64)
	at, _ := entry.Val(line).(int64)
	files := z.filesOf(unit)
	if !ok || number < 0 || int(number) >= len(files) || files[number] == nil {
		return "", int(at)
	}
	return files[number].Name, int(at)
}

// function follows the entry to where the function is declared.
func (z *symbolizer) function(entry *dwarf.Entry) function {
	var f function
	for range 4 {
		i, exact := slices.BinarySearchFunc(z.units, entry.Offset, func(u *unitFiles, o dwarf.Offset) int { return cmp.Compare(u.entry.Offset, o) })
		if !exact {
			i--
		}
		if f.name == "" {
			f.name, _ = entry.Val(dwarf.AttrName).(string)
		}
		if f.line == 0 && i >= 0 {
			f.file, f.line = z.position(z.units[i], entry, dwarf.AttrDeclFile, dwarf.AttrDeclLine)
		}
		origin, ok := entry.Val(dwarf.AttrAbstractOrigin).(dwarf.Offset)
		if !ok {
			if origin, ok = entry.Val(dwarf.AttrSpecification).(dwarf.Offset); !ok {
				break
			}
		}
		reader := z.data.Reader()
		reader.Seek(origin)
		next, err := reader.Next()
		if err != nil || next == nil {
			break
		}
		entry = next
	}
	return f
}

// isClosure reports whether the function is a closure. Its time shows on its
// lines. The body of an async function has such a name too, but is a function.
func (f function) isClosure() bool {
	return strings.HasPrefix(f.name, "{closure") || strings.HasPrefix(f.name, "{{closure")
}

// producers returns the compilers of the folder's code, with the options that
// they recorded.
func (d *debugInfo) producers(folder string) []string {
	var found []string
	for units := d.Reader(); ; units.SkipChildren() {
		entry, err := units.Next()
		if err != nil || entry == nil {
			break
		}
		from, _ := entry.Val(dwarf.AttrCompDir).(string)
		name, _ := entry.Val(dwarf.AttrName).(string)
		if !filepath.IsAbs(name) {
			name = filepath.Join(from, name)
		}
		if local, err := filepath.Rel(folder, name); err != nil || !filepath.IsLocal(local) {
			continue
		}
		if producer, _ := entry.Val(dwarf.AttrProducer).(string); producer != "" && !slices.Contains(found, producer) {
			found = append(found, producer)
		}
	}
	slices.Sort(found)
	return found
}
