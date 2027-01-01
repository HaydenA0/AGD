package main

import "path/filepath"

// sourceLine is a line in the folder. A function is where it is declared.
type sourceLine struct {
	path string
	line int
}

// codePlaces knows the source of some addresses of a program.
type codePlaces struct {
	folder    string
	locations map[uint64]codeLocation
	places    map[string]map[uint64][]sourcePlace // by file and address in it
	inFolder  map[string]string                   // path of a source file -> relative to the folder, or empty
}

// codeLocation is an address in a file of machine code.
type codeLocation struct {
	path    string
	address uint64
}

func findPlaces(u *unwinder, folder string, addresses []uint64) *codePlaces {
	p := &codePlaces{folder, map[uint64]codeLocation{}, map[string]map[uint64][]sourcePlace{}, map[string]string{}}
	files := map[string][]uint64{}
	for _, address := range addresses {
		if _, ok := p.locations[address]; ok {
			continue
		}
		l := codeLocation{}
		if m := u.find(address); m != nil {
			l = codeLocation{m.path, address - m.bias}
			files[m.path] = append(files[m.path], l.address)
		}
		p.locations[address] = l
	}
	for path, addresses := range files {
		if data := openDebugInfo(path); data != nil {
			p.places[path] = data.places(addresses)
			data.close()
		}
	}
	return p
}

func (p *codePlaces) relative(path string) string {
	r, ok := p.inFolder[path]
	if !ok {
		var err error
		if r, err = filepath.Rel(p.folder, path); err != nil || path == "" || !filepath.IsLocal(r) {
			r = ""
		}
		p.inFolder[path] = r
	}
	return r
}

// visit goes up a stack and calls the functions once for each function and line
// in the folder, also if it is there several times in a recursion. at is the
// index of the address, and first is for the innermost line.
func (p *codePlaces) visit(stack []uint64, function func(at int, k sourceLine, name string), line func(at int, k sourceLine, first bool)) {
	seenFunctions, seenLines := map[sourceLine]bool{}, map[sourceLine]bool{}
	for i, address := range stack {
		l := p.locations[address]
		for _, at := range p.places[l.path][l.address] {
			if path := p.relative(at.file); path != "" && at.line > 0 {
				if k := (sourceLine{path, at.line}); !seenLines[k] {
					seenLines[k] = true
					line(i, k, len(seenLines) == 1)
				}
			}
			if path := p.relative(at.function.file); path != "" && at.function.line > 0 && !at.function.isClosure() {
				if k := (sourceLine{path, at.function.line}); !seenFunctions[k] {
					seenFunctions[k] = true
					function(i, k, at.function.name)
				}
			}
		}
	}
}

// allocating returns a function that tells for an address on a stack whether
// that is a call to allocate or free memory. inner is for the innermost
// address, which is no call, but can be inside of the allocator.
func (p *codePlaces) allocating() func(address uint64, inner bool) bool {
	allocators := map[string]*allocator{}
	type question struct {
		address uint64
		inner   bool
	}
	known := map[question]bool{}
	return func(address uint64, inner bool) bool {
		q := question{address, inner}
		answer, ok := known[q]
		if l := p.locations[address]; !ok && l.path != "" {
			a, ok := allocators[l.path]
			if !ok {
				a = openAllocator(l.path)
				allocators[l.path] = a
			}
			answer = a != nil && (a.isInside(l.address) || !inner && a.isCall(l.address+1))
			known[q] = answer
		}
		return answer
	}
}
