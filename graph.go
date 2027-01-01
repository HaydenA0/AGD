package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	var result json.RawMessage
	err = d.query(s, "agd_graph", map[string]any{
		"opened": append([]string{}, opened...), "closed": append([]string{}, closed...),
	}, &result)
	return result, err
}

// query calls a function of graph.py and decodes what it returns into result.
func (d *debugger) query(s *session, function string, options map[string]any, result any) error {
	d.mu.Lock()
	thread := s.thread
	d.mu.Unlock()

	s.graphMu.Lock()
	defer s.graphMu.Unlock()
	if !s.graphLoaded {
		if err := s.script(fmt.Sprintf("exec(bytes.fromhex('%x').decode(), globals())", graphScript)); err != nil {
			return err
		}
		s.graphLoaded = true
	}

	// The adapter doesn't return what a script prints.
	file, err := os.CreateTemp("", "agd-graph-*.json")
	if err != nil {
		return err
	}
	file.Close()
	defer os.Remove(file.Name())
	arguments := map[string]any{"thread": thread, "folder": d.folder, "result": file.Name()}
	maps.Copy(arguments, options)
	encoded, err := json.Marshal(arguments)
	if err != nil {
		return err
	}
	if err := s.script(fmt.Sprintf("agd_call(%s, '%x')", function, encoded)); err != nil {
		return err
	}
	data, err := os.ReadFile(file.Name())
	if err != nil {
		return err
	}
	var failure struct{ Error string }
	if err := json.Unmarshal(data, &failure); err != nil {
		return errors.New("LLDB could not run agd's script")
	}
	if failure.Error != "" {
		return errors.New(failure.Error)
	}
	return json.Unmarshal(data, result)
}

// script runs a line of Python in LLDB.
func (s *session) script(line string) error {
	return s.adapter.request("evaluate", map[string]any{"context": "repl", "expression": "script " + line}, nil)
}
