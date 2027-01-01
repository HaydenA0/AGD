package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// project is what agd remembers about a folder between runs.
type project struct {
	Folder      string                  `json:"folder"`
	Breakpoints map[string][]breakpoint `json:"breakpoints"`
	Choices     json.RawMessage         `json:"choices,omitempty"` // only the page knows what is in here
}

type breakpoint struct {
	Line int    `json:"line"`
	Text string `json:"text"` // of the line, to find it again if it has moved
}

// projectFile returns where the project of the folder is kept. That is outside
// of the folder, so it doesn't show up in version control.
func projectFile(folder string) (string, error) {
	state, err := stateFolder()
	return filepath.Join(state, fmt.Sprintf("%s-%x.json", filepath.Base(folder), sha256.Sum256([]byte(folder)))), err
}

// stateFolder returns where agd keeps its own files.
func stateFolder() (string, error) {
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "agd"), nil
}

// readProject returns an empty project if nothing is remembered.
func readProject(folder string) (project, string, error) {
	p := project{Folder: folder, Breakpoints: map[string][]breakpoint{}}
	path, err := projectFile(folder)
	if err != nil {
		return p, "", err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return p, path, nil
	} else if err != nil {
		return p, "", err
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return p, "", fmt.Errorf("%s: %w", path, err)
	}
	return p, path, nil
}

func (p *project) write(path string) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(path, data)
}

// loadProject returns the remembered breakpoints and choices. Breakpoints move
// along with their lines if a file was edited, and that is remembered too.
func (d *debugger) loadProject(root *os.Root) (map[string][]int, json.RawMessage, error) {
	lines := map[string][]int{}
	p, path, err := readProject(d.folder)
	if err != nil {
		return nil, nil, err
	}
	changed := false
	for file, breakpoints := range p.Breakpoints {
		text, err := readLines(root, file)
		if err != nil || len(text) == 1 && text[0] == "" {
			continue // deleted or renamed, or an editor is just writing it
		}
		var moved []breakpoint
		for _, b := range breakpoints {
			if line := findLine(text, b); line > 0 && !slices.Contains(lines[file], line) {
				lines[file] = append(lines[file], line)
				moved = append(moved, breakpoint{line, strings.TrimSpace(text[line-1])})
			}
		}
		if !slices.Equal(moved, breakpoints) {
			p.Breakpoints[file] = moved
			changed = true
		}
	}
	if changed {
		err = p.write(path)
	}
	return lines, p.Choices, err
}

// findLine returns the line with the breakpoint's text that is closest to
// where it was. If that is gone it returns the old line, or 0 past the end.
func findLine(text []string, b breakpoint) int {
	best := 0
	for i, line := range text {
		if strings.TrimSpace(line) == b.Text && (best == 0 || abs(i+1-b.Line) < abs(best-b.Line)) {
			best = i + 1
		}
	}
	if best == 0 && b.Line <= len(text) {
		best = b.Line
	}
	return best
}

func abs(n int) int { return max(n, -n) }

func readLines(root *os.Root, path string) ([]string, error) {
	data, err := readFile(root, path)
	return strings.Split(string(data), "\n"), err
}

// saveProject remembers the breakpoints and choices. shown has the text of
// lines the way the page shows them, because the files can be newer.
func (d *debugger) saveProject(root *os.Root, lines map[string][]int, shown map[string]map[int]string, choices json.RawMessage) error {
	old, path, err := readProject(d.folder)
	if path == "" {
		return err
	}
	p := project{d.folder, map[string][]breakpoint{}, choices}
	for file, breakpoints := range old.Breakpoints {
		if _, err := root.Stat(file); err != nil { // it may come back
			p.Breakpoints[file] = breakpoints
		}
	}
	for file, numbers := range lines {
		text, err := readLines(root, file)
		if err != nil {
			continue
		}
		for _, n := range numbers {
			b := breakpoint{Line: n}
			known := slices.IndexFunc(old.Breakpoints[file], func(b breakpoint) bool { return b.Line == n })
			if line, ok := shown[file][n]; ok {
				b.Text = strings.TrimSpace(line)
			} else if known >= 0 {
				b = old.Breakpoints[file][known]
			} else if n >= 1 && n <= len(text) {
				b.Text = strings.TrimSpace(text[n-1])
			} else {
				continue
			}
			p.Breakpoints[file] = append(p.Breakpoints[file], b)
		}
	}
	return p.write(path)
}

// splitArguments splits a line into arguments like a shell does. Only spaces,
// quotes and backslashes are special.
func splitArguments(line string) ([]string, error) {
	arguments := []string{}
	var current strings.Builder
	started := false
	quote := rune(0)
	escaped := false
	for _, r := range line {
		switch {
		case escaped:
			if quote == '"' && r != '"' && r != '\\' {
				current.WriteRune('\\')
			}
			current.WriteRune(r)
			escaped = false
		case r == '\\' && quote != '\'':
			escaped, started = true, true
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				current.WriteRune(r)
			}
		case r == '"' || r == '\'':
			quote, started = r, true
		case r == ' ' || r == '\t' || r == '\n':
			if started {
				arguments = append(arguments, current.String())
				current.Reset()
				started = false
			}
		default:
			current.WriteRune(r)
			started = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("the arguments have a %c without a second one", quote)
	}
	if escaped {
		current.WriteRune('\\')
	}
	if started {
		arguments = append(arguments, current.String())
	}
	return arguments, nil
}
