package main

import (
	"math"
	"testing"
	"time"
)

func TestGains(t *testing.T) {
	const ms = time.Millisecond
	part := func(from, to int) interval {
		return interval{from: time.Duration(from) * ms, to: time.Duration(to) * ms}
	}
	thread := func(from, to, finished int, runs, locks, waiting []interval) *recordedThread {
		return &recordedThread{began: time.Duration(from) * ms, ended: time.Duration(to) * ms, finished: time.Duration(finished) * ms, runs: runs, locks: locks, waiting: waiting}
	}
	list := func(parts ...interval) []interval { return parts }
	// On 4 cores: main alone for 100 ms, then 4 threads, of which one waits for
	// a lock, one is done early, and one shares its core.
	record := &threadRecord{length: 500 * ms, threads: []*recordedThread{
		thread(0, 500, 500, list(part(0, 100)), nil, nil),
		thread(100, 500, 500, list(part(100, 500)), nil, nil),
		thread(100, 500, 500, list(part(200, 500)), list(part(100, 200)), nil),
		thread(100, 200, 200, list(part(100, 200)), nil, nil),
		thread(100, 500, 500, list(part(100, 400)), nil, list(part(400, 500))),
	}}
	g := record.gains(4)
	want := map[string]loss{
		lostToOne:     {lostToOne, 75, 0, 100},
		lostToUneven:  {lostToUneven, 75, 200, 500},
		lostToLocks:   {lostToLocks, 25, 100, 200},
		lostToSharing: {lostToSharing, 25, 400, 500},
	}
	if g.BestMs != 300 || math.Abs(g.Busy-2.4) > 1e-9 || len(g.Lost) != len(want) {
		t.Errorf("%+v", g)
	}
	sum := g.BestMs
	for _, l := range g.Lost {
		sum += l.Ms
		if l != want[l.Reason] {
			t.Errorf("%+v, want %+v", l, want[l.Reason])
		}
	}
	if math.Abs(sum-500) > 1e-6 {
		t.Errorf("the parts are %v ms together", sum)
	}
	// Two threads can't use 8 cores, and a sleeping program uses none.
	record = &threadRecord{length: 100 * ms, threads: []*recordedThread{
		thread(0, 100, 100, list(part(0, 50)), nil, nil), thread(0, 100, 100, list(part(0, 50)), nil, nil),
	}}
	g = record.gains(8)
	if len(g.Lost) != 2 || g.Lost[0] != (loss{lostToIdle, 50, 50, 100}) || g.Lost[1] != (loss{lostToFew, 37.5, 0, 50}) {
		t.Errorf("%+v", g)
	}
}
