package main

import (
	"crypto/sha256"
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

//go:embed tracker/tracker.c
var trackerSource []byte

// Functions of the tracker that agd stops at.
const (
	badFree     = "agd_bad_free"
	programEnds = "agd_program_ends"
)

func buildTracker() (string, error) { return buildLibrary("tracker", trackerSource) }

// buildLibrary returns the path of a compiled library to preload. It is
// compiled once and then kept in the user's cache folder.
func buildLibrary(name string, code []byte, options ...string) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	folder := filepath.Join(cache, "agd")
	library := filepath.Join(folder, fmt.Sprintf("%s-%.8x.so", name, sha256.Sum256(code)))
	if _, err := os.Stat(library); err == nil {
		return library, nil
	}
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return "", err
	}
	// Built under another name first, so that a half-written one is never used.
	work, err := os.MkdirTemp(folder, "build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	source, built := filepath.Join(work, name+".c"), filepath.Join(work, name+".so")
	if err := os.WriteFile(source, code, 0o644); err != nil {
		return "", err
	}
	out, err := exec.Command("cc", append([]string{"-shared", "-fPIC", "-O2", "-fno-builtin", "-fvisibility=hidden", "-pthread", source, "-o", built}, options...)...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("could not compile what counts the memory: %w\n%s", err, out)
	}
	return library, os.Rename(built, library)
}

// place is where the program allocated or freed something.
type place struct {
	Path     string `json:"path"` // empty if it is outside the folder
	Line     int    `json:"line"`
	Function string `json:"function"`
}

func (p place) String() string {
	if p.Path == "" {
		return p.Function + " (library)"
	}
	return fmt.Sprintf("%s:%d in %s", p.Path, p.Line, p.Function)
}

// explainBadFree returns the message for a stop at badFree.
func (d *debugger) explainBadFree(s *session) (string, error) {
	var found struct {
		Address          string
		Allocated, Freed *place
	}
	if err := d.query(s, "agd_bad_free_info", nil, &found); err != nil {
		return "", err
	}
	if found.Freed == nil {
		return fmt.Sprintf("Stopped: invalid free, %s is not the start of allocated memory", found.Address), nil
	}
	return fmt.Sprintf("Stopped: double free, this memory was already freed at %s", found.Freed), nil
}

// reportLeaks prints what the program didn't free.
func (d *debugger) reportLeaks(s *session) error {
	var found struct {
		Overflow bool
		Leaks    []struct {
			Where         place
			Blocks, Bytes int
		}
	}
	if err := d.query(s, "agd_leaks", nil, &found); err != nil {
		return err
	}
	s.reported = true
	var text strings.Builder
	if len(found.Leaks) == 0 {
		text.WriteString("agd: all memory that your code allocated was freed\n")
	} else {
		text.WriteString("agd: memory that was never freed:\n")
		for _, leak := range found.Leaks {
			fmt.Fprintf(&text, "  %s: %s, %s\n", leak.Where, plural(leak.Blocks, "block"), plural(leak.Bytes, "byte"))
		}
	}
	if found.Overflow {
		text.WriteString("agd: the program made too many allocations to track them all\n")
	}
	d.print(text.String())
	return nil
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}
