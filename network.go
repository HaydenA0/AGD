package main

import (
	"bytes"
	"context"
	"debug/elf"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// network is how a program uses TCP.
type network struct {
	Listens  bool           `json:"listens"`  // it is a server
	Connects bool           `json:"connects"` // it is a client of others
	Sure     bool           `json:"sure"`     // known from the program, and not only guessed from its source
	Places   []networkPlace `json:"places"`   // in the source
}

type networkPlace struct {
	Path    string `json:"path"` // relative to the folder
	Line    int    `json:"line"`
	Text    string `json:"text"`
	Listens bool   `json:"listens"`
}

// What servers and clients call, as tokens. A crate name alone stands for
// anything in it.
var (
	serverCalls = [][]string{{"TcpListener", "bind"}, {"axum", "serve"}, {"axum_server"}, {"HttpServer", "new"}, {"warp", "serve"}, {"rocket", "build"}, {"tiny_http"}, {"Server", "builder"}, {"Server", "bind"}}
	clientCalls = [][]string{{"TcpStream", "connect"}, {"TcpStream", "connect_timeout"}, {"reqwest"}, {"ureq"}, {"tokio_tungstenite", "connect_async"}}
)

// crateOf is a crate of the workspace, as cargo describes it.
type crateOf struct {
	ID           string
	ManifestPath string `json:"manifest_path"`
	Targets      []struct {
		Kind    []string
		Name    string
		SrcPath string `json:"src_path"`
	}
}

// network finds out whether the target uses TCP. The program says it for sure:
// it can only listen if it was linked with the C library's function for that.
// Without a program that is newer than the source, the source has to do.
func (d *debugger) network(ctx context.Context, t target) (network, error) {
	n := network{Places: []networkPlace{}}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := cargo(ctx, d.folder, "metadata", "--no-deps", "--format-version=1").Output()
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			err = errors.New(strings.TrimSpace(string(exit.Stderr)))
		}
		return n, err
	}
	var metadata struct {
		Packages        []crateOf
		TargetDirectory string `json:"target_directory"`
	}
	if err := json.Unmarshal(out, &metadata); err != nil {
		return n, err
	}
	source, libraries, newest := "", map[string]string{}, time.Time{}
	for _, p := range metadata.Packages {
		for _, c := range p.Targets {
			if testKind(c.Kind) == "lib" {
				libraries[strings.ReplaceAll(c.Name, "-", "_")] = c.SrcPath
			}
			if p.ID == t.Package && c.Name == t.Name && (slices.Contains(c.Kind, t.Kind) || t.Test != "" && testKind(c.Kind) == t.Kind) {
				source = c.SrcPath
				if info, err := os.Stat(p.ManifestPath); err == nil {
					newest = info.ModTime()
				}
			}
		}
	}
	if source == "" {
		return n, errors.New("there is no such program in the project")
	}

	// The program's own files, and those of the workspace's libraries that it
	// names.
	unix := false
	files := &testCollector{seen: map[string]bool{}}
	crates := []string{source}
	files.visit = func(path, text string) {
		if info, err := os.Stat(path); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		places, names := networkPlaces(text, t.Test != "")
		if name, err := filepath.Rel(d.folder, path); err == nil {
			path = name
		}
		for _, p := range places {
			p.Path = path
			n.Places = append(n.Places, p)
		}
		unix = unix || names["UnixListener"] || names["UnixStream"]
		for name, source := range libraries {
			if names[name] && !slices.Contains(crates, source) {
				crates = append(crates, source)
			}
		}
	}
	for i := 0; i < len(crates); i++ { // it grows meanwhile
		files.file(crates[i], filepath.Dir(crates[i]), "")
	}
	for _, p := range n.Places {
		n.Listens, n.Connects = n.Listens || p.Listens, n.Connects || !p.Listens
	}

	if t.Test != "" {
		return n, nil // nothing tells which file cargo built for it
	}
	program, built := "", time.Time{}
	for _, profile := range []string{"debug", "agd"} {
		path := filepath.Join(metadata.TargetDirectory, profile, t.Name)
		if t.Kind == "example" {
			path = filepath.Join(metadata.TargetDirectory, profile, "examples", t.Name)
		}
		if info, err := os.Stat(path); err == nil && info.ModTime().After(built) {
			program, built = path, info.ModTime()
		}
	}
	listens, connects, known := importsNetwork(program)
	isNew := !built.Before(newest)
	if !known || !isNew && len(n.Places) > 0 {
		return n, nil
	}
	n.Listens, n.Connects, n.Sure = listens, connects, isNew
	// Sockets of the Unix domain use the same functions.
	if unix && len(n.Places) == 0 {
		n.Listens, n.Connects = false, false
	}
	return n, nil
}

// importsNetwork looks at which functions of the C library the program has.
// known is false if that says nothing, as for a statically linked program.
func importsNetwork(program string) (listens, connects, known bool) {
	file, err := elf.Open(program)
	if err != nil {
		return false, false, false
	}
	defer file.Close()
	symbols, err := file.ImportedSymbols()
	if err != nil || len(symbols) == 0 {
		return false, false, false
	}
	for _, s := range symbols {
		listens = listens || s.Name == "listen"
		connects = connects || s.Name == "connect"
	}
	return listens, connects, true
}

// networkPlaces returns the calls for TCP in some source, one for each line,
// and all names in it. Code that is only for tests doesn't count, except in a
// test.
func networkPlaces(source string, test bool) (places []networkPlace, names map[string]bool) {
	tokens, offsets := rustTokens(source)
	names = map[string]bool{}
	is := func(i int, want ...string) bool {
		return i+len(want) <= len(tokens) && slices.Equal(tokens[i:i+len(want)], want)
	}
	matches := func(i int, calls [][]string) bool {
		return slices.ContainsFunc(calls, func(call []string) bool {
			if len(call) == 1 {
				return is(i, call[0], ":", ":")
			}
			return is(i, call[0], ":", ":", call[1])
		})
	}
	for i := 0; i < len(tokens); i++ {
		if !test && is(i, "#", "[", "cfg", "(", "test", ")", "]") {
			// To the end of what the attribute belongs to
			depth := 0
			for i += 7; i < len(tokens); i++ {
				if tokens[i] == "{" {
					depth++
				} else if tokens[i] == "}" {
					depth--
				}
				if depth <= 0 && (tokens[i] == "}" || tokens[i] == ";") {
					break
				}
			}
			continue
		}
		names[strings.TrimPrefix(tokens[i], "r#")] = true
		listens := matches(i, serverCalls)
		if !listens && !matches(i, clientCalls) {
			continue
		}
		line := 1 + strings.Count(source[:offsets[i]], "\n")
		if slices.ContainsFunc(places, func(p networkPlace) bool { return p.Line == line && p.Listens == listens }) {
			continue
		}
		text, _, _ := bytes.Cut([]byte(source[strings.LastIndexByte(source[:offsets[i]], '\n')+1:]), []byte("\n"))
		places = append(places, networkPlace{Line: line, Text: strings.TrimSpace(string(text)), Listens: listens})
	}
	return places, names
}
