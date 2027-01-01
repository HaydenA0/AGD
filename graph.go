package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
)

// defaultObjects is how many objects are drawn until the user asks for more.
// About this many can be read without zooming: five levels of a binary tree.
const defaultObjects = 32

// graphScript walks the program's memory inside LLDB. Following every pointer
// with DAP requests would take several requests per object.
//
//go:embed graph.py
var graphScript []byte

// graphOptions is what the user chose to see in the "Structures and links" view.
type graphOptions struct {
	Opened []string `json:"opened"` // keys of boxes whose links are shown
	Closed []string `json:"closed"` // and hidden
	Focus  string   `json:"focus"`  // key of the object to start from, or empty
	// Parts of long lists and arrays to show besides their ends, as pairs of
	// the first index and the one after the last.
	Windows map[string][][2]int `json:"windows"`
	Limit   int                 `json:"limit"` // how many objects to draw
}

// graph returns what the "Structures and links" view draws, as JSON.
func (d *debugger) graph(o graphOptions) (json.RawMessage, error) {
	s, _, err := d.stoppedSession()
	if err != nil {
		return nil, err
	}
	if o.Windows == nil {
		o.Windows = map[string][][2]int{}
	}
	if o.Limit == 0 {
		o.Limit = defaultObjects
	}
	var result json.RawMessage
	err = d.query(s, "agd_graph", map[string]any{
		"opened": append([]string{}, o.Opened...), "closed": append([]string{}, o.Closed...),
		"focus": o.Focus, "windows": o.Windows, "limit": o.Limit,
	}, &result)
	return result, err
}

// query calls a function of graph.py, map.py or owners.py and decodes what it returns into result.
func (d *debugger) query(s *session, function string, options map[string]any, result any) error {
	d.mu.Lock()
	thread := s.thread
	d.mu.Unlock()

	s.graphMu.Lock()
	defer s.graphMu.Unlock()
	if !s.graphLoaded {
		if err := s.script(fmt.Sprintf("exec(bytes.fromhex('%x%x%x').decode(), globals())", graphScript, mapScript, ownersScript)); err != nil {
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
