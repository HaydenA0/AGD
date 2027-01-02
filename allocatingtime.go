package main

import (
	"context"
	"errors"
	"math"
	"runtime"
	"strings"
	"time"
)

// versionMemory is what a version does with memory in one run.
type versionMemory struct {
	allocations
	Ms      float64 `json:"ms"`      // the CPU time for allocating and freeing, or the most that it can be
	Part    float64 `json:"part"`    // of the program's CPU time
	AtMost  bool    `json:"atMost"`  // too little to tell how much
	Unknown string  `json:"unknown"` // why there is no time, or empty
}

const (
	allocatingTime = 1500 * time.Millisecond // to sample one version
	// With fewer samples in the allocator, chance makes more than a third of it.
	enoughAllocating = 10
)

// measureMemory counts the allocations of a program, and how long they take.
// These are runs of their own, as both would distort the other times. folder
// has the source code.
func measureMemory(ctx context.Context, folder, program string, how launchOptions, input string, cpuMs float64, ended versionOutput, run *progress) (*versionMemory, error) {
	counts, err := countAllocations(ctx, folder, program, how, input, ended.status, run)
	if err != nil {
		return nil, err
	}
	m := &versionMemory{allocations: counts.total}
	run.d.update(func(st *debugState) { st.Message = "Measuring how long allocating takes. Stop keeps the times" })
	if err := m.sample(ctx, program, how, input, time.Duration(cpuMs*float64(time.Millisecond))); ctx.Err() != nil {
		return nil, ctx.Err()
	} else if err != nil {
		m.Unknown = err.Error()
	}
	return m, nil
}

// sample runs the program until there are enough samples, and looks how many of
// them are in the allocator.
func (m *versionMemory) sample(ctx context.Context, program string, how launchOptions, input string, length time.Duration) error {
	// The runs need the same addresses, see measureRepeated.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	restore, err := fixAddresses()
	if err != nil {
		return err
	}
	defer restore()
	u := newUnwinder()
	defer u.close()
	cmd := how.command(program)
	cmd.Stdin = strings.NewReader(input)
	err = runUntilExit(ctx, cmd, func(int) {}, func(pid int) {
		if u.attach(pid) == nil {
			u.load()
		}
	})
	if err != nil {
		return err
	}
	u.complete = true

	// A long program gets enough samples with the usual period.
	shortest := time.Duration(0)
	if length < 50*time.Millisecond {
		shortest = min(max(length/8, 30*time.Microsecond), 100*time.Microsecond)
	}
	stacks, runs := newStackCounter(), 0
	for start := time.Now(); runs == 0 || time.Since(start) < allocatingTime && stacks.total.samples < 20000; runs++ {
		cmd := how.command(program)
		cmd.Stdin = strings.NewReader(input)
		s, err := startSampled(cmd, shortest)
		if err != nil {
			return err
		}
		u.attach(cmd.Process.Pid)
		sampleRun(ctx, cmd, s, u, stacks, make(chan struct{}))
		s.close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	if stacks.total.samples < enoughSamples {
		return errors.New("the program is too short to measure it")
	}

	var addresses []uint64
	for key := range stacks.counts {
		addresses = append(addresses, stackOfKey(key)...)
	}
	allocating := findPlaces(u, how.folder, addresses).allocating()
	inside := tally{}
	for key, count := range stacks.counts {
		for i, address := range stackOfKey(key) {
			if allocating(address, i == 0) {
				inside = inside.plus(count)
				break
			}
		}
	}
	each := stacks.total.time / time.Duration(stacks.total.samples)
	spent := inside.time
	if inside.samples < enoughAllocating {
		// It is less than this with a chance of about 95%.
		m.AtMost = true
		spent = time.Duration((float64(inside.samples) + 3 + 2*math.Sqrt(float64(inside.samples))) * float64(each))
	}
	m.Part = min(1, float64(spent)/float64(stacks.total.time))
	// The samples don't see the time in the kernel, so the part is surer than
	// the time.
	m.Ms = spent.Seconds() * 1000 / float64(runs)
	return nil
}
