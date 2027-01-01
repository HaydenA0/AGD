package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
)

// graphScript walks the program's memory inside LLDB. Following every pointer
// with DAP requests would take several requests per object.
//
//go:embed graph.py
var graphScript []byte

// graph returns what the "Structures and links" view draws, as JSON. opened and
// closed are the keys of boxes whose links the user showed or hid.
func (d *debugger) graph(opened, closed []string) (json.RawMessage, error) {
	s, _, err := d.stoppedSession()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	thread := s.thread
	d.mu.Unlock()

	s.graphMu.Lock()
	defer s.graphMu.Unlock()
	if !s.graphLoaded {
		if err := s.script(fmt.Sprintf("exec(bytes.fromhex('%x').decode(), globals())", graphScript)); err != nil {
			return nil, err
		}
		s.graphLoaded = true
	}

	// The adapter doesn't return what a script prints.
	file, err := os.CreateTemp("", "agd-graph-*.json")
	if err != nil {
		return nil, err
	}
	file.Close()
	defer os.Remove(file.Name())
	arguments, err := json.Marshal(map[string]any{
		"thread": thread, "folder": d.folder, "result": file.Name(),
		"opened": append([]string{}, opened...), "closed": append([]string{}, closed...),
	})
	if err != nil {
		return nil, err
	}
	if err := s.script(fmt.Sprintf("agd_graph('%x')", arguments)); err != nil {
		return nil, err
	}
	result, err := os.ReadFile(file.Name())
	if err != nil {
		return nil, err
	}
	var failure struct{ Error string }
	if err := json.Unmarshal(result, &failure); err != nil {
		return nil, errors.New("LLDB could not run the graph script")
	}
	if failure.Error != "" {
		return nil, errors.New(failure.Error)
	}
	return result, nil
}

// script runs a line of Python in LLDB.
func (s *session) script(line string) error {
	return s.adapter.request("evaluate", map[string]any{"context": "repl", "expression": "script " + line}, nil)
}
