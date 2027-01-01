package main

import (
	"debug/dwarf"
	"debug/elf"
	"os"
	"path/filepath"
)

// The languages that the page adapts to. C stands for everything but Rust.
const (
	languageC    = "c"
	languageRust = "rust"
)

const dwarfRust = 0x1c // DW_LANG_Rust

// folderLanguage guesses the language before there is a program to look at.
// Like cargo, it also looks for Cargo.toml in the folders above.
func folderLanguage(folder string) string {
	for {
		if _, err := os.Stat(filepath.Join(folder, "Cargo.toml")); err == nil {
			return languageRust
		}
		parent := filepath.Dir(folder)
		if parent == folder {
			return languageC
		}
		folder = parent
	}
}

// programLanguage returns the language that main is written in, according to
// the program's debug info. It returns "" if there is none.
func programLanguage(program string) string {
	file, err := elf.Open(program)
	if err != nil {
		return ""
	}
	defer file.Close()
	data, err := file.DWARF()
	if err != nil {
		return ""
	}
	language := ""
	units := data.Reader()
	for {
		unit, err := units.Next()
		if err != nil || unit == nil {
			return language
		}
		if unit.Tag == dwarf.TagCompileUnit {
			number, _ := unit.Val(dwarf.AttrLanguage).(int64)
			if number == dwarfRust {
				// Rust's main is inside a namespace. A C program that uses a
				// Rust library has units like this too, so go on looking.
				language = languageRust
			} else if definesMain(data, unit) {
				return languageC
			}
		}
		units.SkipChildren()
	}
}

// definesMain reports whether the unit has a main outside of any namespace.
func definesMain(data *dwarf.Data, unit *dwarf.Entry) bool {
	if !unit.Children {
		return false
	}
	entries := data.Reader()
	entries.Seek(unit.Offset)
	entries.Next() // the unit itself
	for {
		entry, err := entries.Next()
		if err != nil || entry == nil || entry.Tag == 0 {
			return false
		}
		if entry.Tag == dwarf.TagSubprogram && entry.Val(dwarf.AttrName) == "main" {
			return true
		}
		entries.SkipChildren()
	}
}
