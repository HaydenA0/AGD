package main

import (
	"bytes"
	"fmt"
	"os"
	"strconv"
	"time"
)

// progress shows how far a counting run is. Counting makes a program slower by
// a factor that nobody knows before, but it is about the same the next time.
// All times are of the processor, in seconds, so waiting for something doesn't
// count.
type progress struct {
	d        *debugger
	what     string
	timed    float64 // the run that was timed
	slowdown float64 // of the last run of this kind that was saved, or 0
	took     float64 // this run, when it is over
}

// text describes the progress after the run took so much time.
func (p *progress) text(seconds float64) string {
	text := p.what + " in another run"
	switch expected := p.timed * p.slowdown; {
	case expected > 0 && seconds >= expected:
		text += ": almost done"
	case expected > 0:
		text += fmt.Sprintf(": about %d%% done", min(99, int(100*seconds/expected)))
	case seconds >= 0.5:
		text += fmt.Sprintf(": %.1f s so far, the timed run took %.1f s", seconds, p.timed)
	}
	return text + ". Stop keeps the times"
}

// watch updates the status line until done is closed.
func (p *progress) watch(pid int, done chan struct{}) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	last := ""
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
		}
		seconds, ok := processorTime(pid)
		if text := p.text(seconds); ok && text != last {
			last = text
			p.d.update(func(st *debugState) { st.Message = text })
		}
	}
}

// processorTime returns how long a program has run, in all of its threads.
func processorTime(pid int) (float64, bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	// The name comes before, in parentheses, and can contain anything.
	fields := bytes.Fields(data[bytes.LastIndexByte(data, ')')+1:])
	if len(fields) < 13 {
		return 0, false
	}
	user, _ := strconv.ParseFloat(string(fields[11]), 64)
	system, _ := strconv.ParseFloat(string(fields[12]), 64)
	return (user + system) / 100, true // USER_HZ is always 100 on x86-64
}
