package main

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
)

// mapScript uses graph.py, and is loaded together with it.
//
//go:embed map.py
var mapScript []byte

// maxRead is the most that readMemory returns at once.
const maxRead = 4 << 20

// memoryMap returns what the "Memory Map" view draws, as JSON.
func (d *debugger) memoryMap() (json.RawMessage, error) {
	s, _, err := d.stoppedSession()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	stop := d.state.Stop
	d.mu.Unlock()
	var result json.RawMessage
	err = d.query(s, "agd_map", map[string]any{"stop": stop}, &result)
	return result, err
}

// readMemory returns bytes of the stopped program. It returns fewer than count
// if the rest can't be read.
func (d *debugger) readMemory(address uint64, count int) ([]byte, error) {
	if count <= 0 || count > maxRead {
		return nil, errors.New("invalid number of bytes")
	}
	s, _, err := d.stoppedSession()
	if err != nil {
		return nil, err
	}
	var result struct {
		Data string `json:"data"`
	}
	err = s.adapter.request("readMemory", map[string]any{
		"memoryReference": fmt.Sprintf("0x%x", address), "count": count,
	}, &result)
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(result.Data)
}
