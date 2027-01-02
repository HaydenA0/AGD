package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
)

// A Rust program whose main returns an error ends normally, without a panic.
// errors.py stops it at the question mark where such an error begins its way.

//go:embed errors.py
var errorsScript []byte

// mostErrors is how many errors errors.py looks at. Each one takes about a millisecond.
const mostErrors = 5000

// errorPath is how an error got to the end of main.
type errorPath struct {
	Text   string       `json:"text"`
	Places []errorPlace `json:"places"` // where it began first
}

type errorPlace struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}

// seenError is a line that errors.py writes, for one question mark.
type seenError struct {
	Text   string
	Places []errorCall // the calls in the folder, the innermost first
	Stops  bool
}

type errorCall struct {
	Function, Path string
	Line           int
}

func (c *errorCall) UnmarshalJSON(data []byte) error {
	return json.Unmarshal(data, &[]any{&c.Function, &c.Path, &c.Line})
}

// watchErrors returns the command that prepares LLDB for it.
func (d *debugger) watchErrors(s *session) (string, error) {
	file, err := os.CreateTemp("", "agd-errors-*")
	if err != nil {
		return "", err
	}
	file.Close()
	s.errors = file.Name()
	go func() {
		<-s.done
		os.Remove(file.Name())
	}()
	code := fmt.Sprintf("%s\nagd_watch_errors(%s, %s, %d)\n", errorsScript, quotePython(d.folder), quotePython(file.Name()), mostErrors)
	return fmt.Sprintf("script exec(bytes.fromhex('%x').decode(), globals())", code), nil
}

// quotePython writes text as a Python string.
func quotePython(text string) string { return fmt.Sprintf("bytes.fromhex('%x').decode()", text) }

func (s *session) seenErrors() []seenError {
	data, _ := os.ReadFile(s.errors)
	var list []seenError
	for line := range bytes.Lines(data) {
		var one seenError
		if json.Unmarshal(line, &one) == nil && len(one.Places) > 0 {
			list = append(list, one)
		}
	}
	return list
}

func pathOf(text string, calls []errorCall) *errorPath {
	p := &errorPath{Text: text}
	for _, c := range calls {
		p.Places = append(p.Places, errorPlace{c.Path, c.Line})
	}
	return p
}

func (p *errorPath) String() string {
	places := []string{}
	for _, at := range p.Places {
		places = append(places, fmt.Sprintf("%s:%d", at.Path, at.Line))
	}
	return fmt.Sprintf("%s: %s", p.Text, strings.Join(places, " → "))
}

// endingError returns the error that the program is stopped for, or nil.
func (s *session) endingError() *errorPath {
	for _, e := range s.seenErrors() {
		if e.Stops {
			return pathOf(e.Text, e.Places)
		}
	}
	return nil
}

var mainBody = regexp.MustCompile(`(^|::)main(::\{\{closure\}\}|::\{async_[a-z_]+#0\})*$`)

// lastError returns the error that main returned, for a program that has ended
// with code 1 without a stop. That happens in async code, where nobody can tell
// from the call stack what becomes of an error.
func (s *session) lastError() *errorPath {
	seen := s.seenErrors()
	if len(seen) == 0 {
		return nil
	}
	last := seen[len(seen)-1]
	if last.Stops || !mainBody.MatchString(last.Places[0].Function) {
		return nil // main handled it, and returned another one
	}
	path := last.Places[:1]
	text := last.Text
	// An error before belongs to it if it was on its way to the same line.
	for _, e := range slices.Backward(seen[:len(seen)-1]) {
		if !slices.Contains(e.Places[1:], path[0]) {
			break
		}
		path = append([]errorCall{e.Places[0]}, path...)
		text = e.Text
	}
	return pathOf(text, path)
}
