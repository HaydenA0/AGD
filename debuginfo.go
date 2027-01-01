package main

import (
	"bytes"
	"debug/dwarf"
	"debug/elf"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
)

// debugInfo is the debug info of a program. The file is mapped rather than
// read, because the debug info can be larger than a gigabyte.
type debugInfo struct {
	*dwarf.Data
	file    *elf.File
	mapping []byte
}

// openDebugInfo returns nil if the program has no usable debug info.
func openDebugInfo(program string) *debugInfo {
	f, err := os.Open(program)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil
	}
	mapping, err := syscall.Mmap(int(f.Fd()), 0, int(info.Size()), syscall.PROT_READ, syscall.MAP_PRIVATE)
	if err != nil {
		return nil
	}
	d := &debugInfo{mapping: mapping}
	if d.file, err = elf.NewFile(bytes.NewReader(mapping)); err == nil {
		d.Data, err = dwarf.New(d.section(".debug_abbrev"), nil, nil, d.section(".debug_info"),
			d.section(".debug_line"), nil, d.section(".debug_ranges"), d.section(".debug_str"))
	}
	for _, name := range []string{".debug_addr", ".debug_line_str", ".debug_str_offsets", ".debug_rnglists"} {
		if data := d.section(name); err == nil && data != nil {
			err = d.AddSection(name, data)
		}
	}
	if err != nil {
		d.close()
		return nil
	}
	return d
}

func (d *debugInfo) close() {
	syscall.Munmap(d.mapping)
}

// section returns the contents of a section, or nil if there is none.
func (d *debugInfo) section(name string) []byte {
	if d.file == nil {
		return nil
	}
	s := d.file.Section(name)
	if s == nil || s.Type == elf.SHT_NOBITS {
		return nil
	}
	if s.Flags&elf.SHF_COMPRESSED != 0 {
		data, _ := s.Data()
		return data
	}
	if s.Offset > uint64(len(d.mapping)) || s.FileSize > uint64(len(d.mapping))-s.Offset {
		return nil
	}
	return d.mapping[s.Offset : s.Offset+s.FileSize]
}

// patch is a change to the contents of a file.
type patch struct {
	Offset uint64 `json:"offset"`
	Bytes  []byte `json:"bytes"`
}

// What LLDB should call usize. isize gets the end of it.
const usizeName = "unsigned long long"

// separateUsize returns the changes that keep LLDB from mixing up types.
// To LLDB, u64 and usize are both "unsigned long". So Vec<u64> and Vec<usize>
// are the same type for it, and it drops the one it sees last, along with
// every field of that type. These changes rename usize and isize to other
// types of C with the same size. The new name takes the place of the
// compiler's, which LLDB doesn't need.
func (d *debugInfo) separateUsize() []patch {
	info, str := d.file.Section(".debug_info"), d.file.Section(".debug_str")
	if info == nil || str == nil || (info.Flags|str.Flags)&elf.SHF_COMPRESSED != 0 || d.file.ByteOrder != binary.LittleEndian {
		return nil
	}
	entries, names := d.section(".debug_info"), d.section(".debug_str")
	place := bytes.Index(names, []byte("clang LLVM (rustc"))
	if place < 0 {
		return nil
	}
	var patches []patch
	for _, t := range []struct {
		name     string
		encoding byte // DW_ATE_unsigned or DW_ATE_signed
		newName  int
	}{{"usize", 7, place}, {"isize", 5, place + len("unsigned ")}} {
		at := bytes.Index(names, []byte("\x00"+t.name+"\x00"))
		if at < 0 {
			continue
		}
		// The entry of a plain type has its name, its encoding and its size.
		entry := append(binary.LittleEndian.AppendUint32(nil, uint32(at+1)), t.encoding, 8)
		for from := 0; ; {
			i := bytes.Index(entries[from:], entry)
			if i < 0 {
				break
			}
			patches = append(patches, patch{info.Offset + uint64(from+i), binary.LittleEndian.AppendUint32(nil, uint32(t.newName))})
			from += i + len(entry)
		}
	}
	if patches == nil {
		return nil
	}
	return append(patches, patch{str.Offset + uint64(place), []byte(usizeName + "\x00")})
}

//go:embed patch.py
var patchScript []byte

// patchCommands returns the LLDB commands that open the program and apply
// separateUsize, or nil if there is nothing to change. cleanUp is for when
// they have run.
func patchCommands(program string) (commands []string, cleanUp func(), err error) {
	nothing := func() {}
	data := openDebugInfo(program)
	if data == nil {
		return nil, nothing, nil
	}
	patches := data.separateUsize()
	data.close()
	if patches == nil {
		return nil, nothing, nil
	}
	encoded, err := json.Marshal(patches)
	if err != nil {
		return nil, nothing, err
	}
	file, err := os.CreateTemp("", "agd-patch-*.json")
	if err != nil {
		return nil, nothing, err
	}
	_, err = file.Write(encoded)
	if err = errors.Join(err, file.Close()); err != nil {
		os.Remove(file.Name())
		return nil, nothing, err
	}
	quote := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return []string{
		`target create "` + quote.Replace(program) + `"`,
		fmt.Sprintf("script exec(bytes.fromhex('%x').decode(), globals()); agd_patch(bytes.fromhex('%x').decode(), bytes.fromhex('%x').decode())",
			patchScript, program, file.Name()),
	}, func() { os.Remove(file.Name()) }, nil
}
