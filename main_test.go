package main

import (
	"os"
	"testing"
)

// Tests must not touch what agd remembers for the user.
func TestMain(m *testing.M) {
	state, err := os.MkdirTemp("", "agd-state-")
	if err != nil {
		panic(err)
	}
	os.Setenv("XDG_STATE_HOME", state)
	code := m.Run()
	os.RemoveAll(state)
	os.Exit(code)
}
