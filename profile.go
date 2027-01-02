package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	repeatTime = 2 * time.Second
	// With fewer samples the times are too rough to go by.
	enoughSamples = 100
)

// hotLine is the part of the runtime from which a line shows its time.
const hotLine = 0.01

// timing is the time that a function or a line took, with all that it called.
type timing struct {
	Line         int           `json:"line"`
	Name         string        `json:"name,omitempty"` // of a function
	Ms           float64       `json:"ms"`
	Percent      float64       `json:"percent"` // of the program's time
	Samples      int           `json:"samples"`
	AllocatingMs float64       `json:"allocatingMs,omitempty"` // the part of Ms that went into allocating and freeing memory
	Calls        uint64        `json:"calls,omitempty"`        // of a function, in one run; 0 if unknown
	Allocations  *allocations  `json:"allocations,omitempty"`  // in one run; nil if there are none, or unknown
	Runs         *lineRuns     `json:"runs,omitempty"`         // of a line; nil if unknown
	Misses       *misses       `json:"misses,omitempty"`       // the same
	Returned     *returned     `json:"returned,omitempty"`     // by a function; nil if unknown
	Conditions   []condition   `json:"conditions,omitempty"`   // the ifs that begin on a line
	Threads      []threadShare `json:"threads,omitempty"`      // who ran it, if there are several
	Waits        *waits        `json:"waits,omitempty"`        // nil if there are none, or unknown
	IsFunction   bool          `json:"function,omitempty"`
	Ran          bool          `json:"ran,omitempty"`     // whether the line of a function has code that ran, as when it is a single line
	Before       *comparison   `json:"before,omitempty"`  // nil if there is nothing to compare with
	Earlier      []float64     `json:"earlier,omitempty"` // the times of a function in the runs before, the latest first
}

// profile is where a program spent its time.
type profile struct {
	began     time.Time // files that changed later don't match it
	functions map[string][]timing
	lines     map[string][]timing // the hot ones
	all       map[string][]timing // every line with samples
	hottest   spotInFile
	hot       []hotFunction // the one with the most work of its own first
	runs      int           // the times are the average of this many
	counts    runCounts
	ms        float64       // of the whole program; of the folder's code if it is an average
	cpu       time.Duration // the whole run, if it is a single one
	wall      time.Duration // from the start to the end of the program, on average
	samples   int
	threads   bool                         // whether there were several
	shares    map[sourceLine][]threadShare // only for a part of a threadRecord
	message   string                       // about the run, without the comparison

	// For the comparison with other runs. info is nil if that makes no sense.
	info         *runInfo
	id           string
	history      []*savedRun // of the same benchmark, the latest first
	baseline     string      // the id of the one that the user chose
	base         *savedRun   // what this is compared with, or nil
	historyError error
	ended        syscall.WaitStatus // how the program did, for a single run
}

// runCounts are from runs that only count, because that would distort the times.
type runCounts struct {
	allocations *allocationCounts // nil until they are counted
	code        *codeCounts       // the same
	misses      *missCounts       // the same, or if the program is too short
	threads     *threadRecord     // the same
	waits       *waitTimes        // the same, or if the program has only one thread

	// How much slower the program was while counting, or 0
	allocationSlowdown, callSlowdown float64
}

// profiledRun is a program that was profiled, to run it again.
type profiledRun struct {
	program string
	how     launchOptions
	began   time.Time
	input   string // what the user typed
	status  int    // its exit code
	counts  runCounts
	info    *runInfo
}

type spotInFile struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}

// fileProfile is what the page shows in one file.
type fileProfile struct {
	Functions []timing   `json:"functions"`
	Lines     []timing   `json:"lines"`
	Details   []timing   `json:"details"` // of every line that is known about, and the functions in full
	Changed   bool       `json:"changed"` // since the profile, so there are no times
	Hottest   spotInFile `json:"hottest"` // in all files
	Average   bool       `json:"average"` // of many runs
}

// The cargo profile to measure with: as fast as a release build, but with the
// debug info that tells which code belongs to which line. Having its own name
// keeps it from replacing the user's release build.
var cargoProfile = []string{
	"--profile=agd",
	`--config=profile.agd.inherits="release"`,
	`--config=profile.agd.debug=1`,
	`--config=profile.agd.strip="none"`,
	`--config=profile.agd.split-debuginfo="off"`,
}

// startProfile builds the target, or takes the program as it is, and runs it
// to the end while measuring where its time goes. It returns once that is under
// way.
func (d *debugger) startProfile(program string, t *target, arguments []string, benchmark string) error {
	how := launchOptions{arguments: arguments, folder: d.folder}
	language, message := "", "Profiling "+filepath.Base(program)
	if t != nil {
		language, message = languageRust, "Building "+t.Label+" with optimizations"
	} else {
		var err error
		if program, err = d.findProgram(program); err != nil {
			return err
		}
	}
	ctx, b, err := d.beginBuild(modeProfile, message, language)
	if err != nil {
		return err
	}
	go func() {
		began := time.Now()
		info := runInfo{Name: benchmark, Arguments: arguments, CPU: cpuModel(), Began: began}
		info.Commit, info.Edited = gitState(ctx, d.folder)
		home := ""
		var err error
		message, short := "", false
		if t != nil {
			code := d.beforeBuild(ctx)
			if program, home, err = cargoBuild(ctx, d.folder, *t, d.print, cargoProfile...); err != nil {
				message = buildFailure(err)
			} else {
				d.remember(code, snapshotProfile)
				how = t.launch(d.folder, home, arguments)
				d.update(func(st *debugState) { st.Message = "Profiling " + t.Label })
			}
		}
		if err == nil && ctx.Err() == nil {
			var p *profile
			if p, message, short, err = d.measure(ctx, b, program, how); err != nil {
				message = "Could not profile: " + err.Error()
			} else {
				p.began = began
				if ctx.Err() == nil {
					if info.Target = program; t != nil {
						info.Target = strings.Join([]string{t.Kind, t.Name, t.Test, t.Label}, " ")
					}
					info.Input, info.Build = inputHash(b.typed), buildOptions(program, d.folder, home, t)
					p.comparable(d.folder, info)
				}
				d.mu.Lock()
				d.profile = p
				d.profiles++
				if t != nil {
					d.typed, d.typedFor = b.typed, typedKey(t, arguments)
				}
				if d.again = nil; short {
					d.again = &profiledRun{program: program, how: how, began: began, input: b.typed, info: p.info}
				}
				d.mu.Unlock()
				message = d.keep(message + d.addCounts(ctx, p, t, program, how, b.typed))
			}
		} else if ctx.Err() != nil {
			message = "Stopped"
		}
		d.endBuild(b)
		d.update(func(st *debugState) {
			*st = debugState{Status: "idle", Mode: modeProfile, Message: message, Output: st.Output, Language: st.Language, CanRepeat: short}
		})
		close(b.done)
	}()
	return nil
}

// addCounts counts for the profile p that was just made, which is on display
// already. Each kind of count takes a run of its own. t is nil for a program
// that agd can't build. It returns what to add to the message about the profile.
func (d *debugger) addCounts(ctx context.Context, p *profile, t *target, program string, how launchOptions, input string) string {
	if ctx.Err() != nil { // a run to the end could take forever
		return ". Stopped programs get no counts"
	}
	show := func(counts runCounts) {
		d.mu.Lock()
		counted := *p
		counted.counts = counts
		d.profile = &counted
		d.counted++
		if d.again != nil {
			d.again.counts = counts
		}
		d.mu.Unlock()
		d.update(func(*debugState) {})
	}
	counts, message := runCounts{}, ""
	// The slowdown of another run only helps if there was enough time to tell.
	const enough = 0.1
	last := func(slowdown func(*savedRun) float64) float64 {
		for _, run := range p.history {
			if s := slowdown(run); s > 0 {
				return s
			}
		}
		return 0
	}
	slowdown := func(run *progress) float64 {
		if run.timed < enough {
			return 0
		}
		return run.took / run.timed
	}
	if p.threads {
		// Threads that don't wait are about as fast as before.
		run := &progress{d: d, what: "Recording what the threads do", timed: p.cpu.Seconds(), slowdown: 1.05}
		d.update(func(st *debugState) { st.Message = run.text(0) })
		waits, threads, err := d.measureWaits(ctx, program, how, input, p.ended, run)
		if err == nil {
			if threads != nil {
				threads.began = p.began
			} else {
				message = ". The times of the threads are not known"
			}
			counts.waits, counts.threads = waits, threads
			if waits.until > 0 {
				message += ". The threads waited so often that only the first " + duration(waits.until) + " of it are shown"
			}
			show(counts)
		} else if ctx.Err() == nil {
			message = ". The waiting time was not measured: " + err.Error()
		}
		if ctx.Err() != nil {
			return message + ". Stopped counting"
		}
	}
	// A short program has too few to tell.
	if p.samples >= enoughSamples {
		run := &progress{d: d, what: "Measuring branch and cache misses", timed: p.cpu.Seconds(), slowdown: 1.05}
		d.update(func(st *debugState) { st.Message = run.text(0) })
		misses, err := d.measureMisses(ctx, program, how, input, p.ended, run)
		if err == nil {
			counts.misses = misses
			show(counts)
		} else if ctx.Err() == nil {
			message += ". The branch and cache misses were not measured: " + err.Error()
		}
		if ctx.Err() != nil {
			return message + ". Stopped counting"
		}
	}
	run := &progress{d: d, what: "Counting allocations", timed: p.cpu.Seconds(), slowdown: last(func(r *savedRun) float64 { return r.AllocationSlowdown })}
	d.update(func(st *debugState) { st.Message = run.text(0) })
	allocations, err := countAllocations(ctx, d.folder, program, how, input, p.ended, run)
	if err == nil {
		counts.allocations, counts.allocationSlowdown = allocations, slowdown(run)
		show(counts)
	} else if ctx.Err() == nil {
		message += ". The allocations were not counted: " + err.Error()
	}
	if t != nil && ctx.Err() == nil {
		run := &progress{d: d, what: "Counting calls", timed: p.cpu.Seconds(), slowdown: last(func(r *savedRun) float64 { return r.CallSlowdown })}
		d.update(func(st *debugState) { st.Message = "Building the program with counters. Stop keeps the times" })
		code, err := d.countCalls(ctx, *t, program, how, input, p.ended, run)
		if err == nil {
			counts.code, counts.callSlowdown = code, slowdown(run)
			show(counts)
		} else if ctx.Err() == nil {
			message += ". The calls were not counted: " + err.Error()
		}
	}
	if ctx.Err() != nil {
		message += ". Stopped counting"
	}
	return message
}

// countingRun runs the program to its end, and calls read just before that
// with everything still in memory. The run has to end like the profiled one.
func countingRun(ctx context.Context, cmd *exec.Cmd, ended syscall.WaitStatus, progress *progress, u *unwinder, started func(pid int), read func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	readErr := errors.New("the program ended too suddenly")
	done := make(chan struct{})
	defer close(done)
	err := runUntilExit(ctx, cmd, func(pid int) {
		if started != nil {
			started(pid) // before its first instruction
		}
		go progress.watch(pid, done)
	}, func(pid int) {
		if readErr = u.attach(pid); readErr == nil {
			u.load()
			readErr = read()
		}
	})
	if err = errors.Join(err, readErr); err != nil {
		return err
	}
	// What its child processes left behind must not keep running.
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	status := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if status.ExitStatus() != ended.ExitStatus() || status.Signaled() != ended.Signaled() {
		return errors.New("that run ended differently: " + cmd.ProcessState.String())
	}
	progress.took = (cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()).Seconds()
	return nil
}

// command returns the program, ready to start in a process group of its own.
func (how launchOptions) command(program string) *exec.Cmd {
	cmd := exec.Command(program, how.arguments...)
	cmd.Dir = how.folder
	cmd.Env = os.Environ()
	for name, value := range how.environment {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	return cmd
}

// sampleRun waits for the program that s samples to end, and adds its samples
// to stacks. Cancelling ctx kills the program.
func sampleRun(ctx context.Context, cmd *exec.Cmd, s *sampler, u *unwinder, stacks *stackCounter, ended chan struct{}) {
	collect := func(one *sample) { stacks.add(u.stack(one, stacks.buffer[:0]), one.time) }
	readRun(ctx, cmd, func() { s.read(collect) }, ended)
	stacks.lost += s.lost
}

// readRun waits for the program to end, and calls read every millisecond, and
// once after the end. Cancelling ctx kills the program.
func readRun(ctx context.Context, cmd *exec.Cmd, read func(), ended chan struct{}) {
	pid := cmd.Process.Pid
	go func() {
		cmd.Wait()
		close(ended)
	}()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	stopped := ctx.Done()
	for running := true; running; {
		select {
		case <-tick.C:
		case <-stopped:
			syscall.Kill(-pid, syscall.SIGKILL)
			stopped = nil
		case <-ended:
			running = false
		}
		read()
	}
	// What its child processes left behind must not keep running.
	syscall.Kill(-pid, syscall.SIGKILL)
}

// measure runs the program and returns its profile, and a sentence about the
// run. Cancelling ctx ends the program, and the profile is of the time until
// then. short is for a program that ended by itself, too soon for good times.
func (d *debugger) measure(ctx context.Context, b *building, program string, how launchOptions) (p *profile, message string, short bool, err error) {
	cmd := how.command(program)
	cmd.Stdout, cmd.Stderr = printer(d.print), printer(d.print)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, "", false, err
	}
	s, err := startSampled(cmd, 0)
	if err != nil {
		return nil, "", false, err
	}
	defer s.close()
	start := time.Now()
	u := newUnwinder()
	defer u.close()
	// This fails if the program has ended already.
	if u.attach(cmd.Process.Pid) == nil {
		u.load()
	}
	d.mu.Lock()
	b.stdin = stdin
	d.mu.Unlock()
	ended := make(chan struct{})
	go d.watchProfiledInput(b, cmd.Process.Pid, ended)
	stacks := newStackCounter()
	sampleRun(ctx, cmd, s, u, stacks, ended)
	wall := time.Since(start)
	usage := cmd.ProcessState
	d.mu.Lock()
	b.stdin = nil
	d.mu.Unlock()

	d.update(func(st *debugState) { st.Message, st.WaitingInput = "Looking up the source lines", false }) // takes seconds for a huge program
	p = stacks.profile(u, d.folder, 1)
	p.ms, p.samples = stacks.total.time.Seconds()*1000, stacks.total.samples
	p.ended, p.threads = usage.Sys().(syscall.WaitStatus), s.threads
	cpu := usage.UserTime() + usage.SystemTime()
	p.cpu, p.wall = cpu, wall
	if p.threads && cpu > wall {
		message = fmt.Sprintf("Ran %s, and used the CPU for %s in all threads together", duration(wall), duration(cpu))
	} else {
		message = fmt.Sprintf("Ran %s, %s of it on the CPU", duration(max(wall, cpu)), duration(cpu))
	}
	// The kernel only estimates this part, which takes some time to get right.
	if kernel := usage.SystemTime(); kernel > max(wall/20, 10*time.Millisecond) {
		message += fmt.Sprintf(" (%s in the kernel, not shown)", duration(kernel))
	}
	switch status := usage.Sys().(syscall.WaitStatus); {
	case ctx.Err() != nil:
		message = "Stopped. " + message
	case status.Signaled():
		message = fmt.Sprintf("Ended by %s. %s", status.Signal(), message)
	case status.ExitStatus() != 0:
		message = fmt.Sprintf("Exited with code %d. %s", status.ExitStatus(), message)
	default:
		short = stacks.total.samples < enoughSamples
	}
	switch {
	case stacks.total.samples == 0:
		message += ". That is too short to measure"
	case len(p.functions) == 0 && !short:
		message += ". None of it is in this folder's code. Was the program built with -g?"
	case stacks.total.samples < enoughSamples:
		message += fmt.Sprintf(". Only %d samples, so the times are rough", stacks.total.samples)
	}
	return p, message, short, nil
}

// repeatProfile runs the last profiled program again and again, and shows the
// average. It is for programs that are too short to measure in one run.
func (d *debugger) repeatProfile() error {
	d.mu.Lock()
	again := d.again
	d.mu.Unlock()
	if again == nil {
		return errors.New("there is no short program to repeat")
	}
	output := d.snapshot().Output
	ctx, b, err := d.beginBuild(modeProfile, fmt.Sprintf("Repeating %s for %.0f s", filepath.Base(again.program), repeatTime.Seconds()), "")
	if err != nil {
		return err
	}
	go func() {
		p, message, err := d.measureRepeated(ctx, again)
		if err != nil {
			message = "Could not profile: " + err.Error()
		}
		if p != nil {
			p.began, p.counts = again.began, again.counts
			if again.info != nil && p.samples > 0 {
				info := *again.info
				info.Began = time.Now()
				p.comparable(d.folder, info)
			}
			d.mu.Lock()
			d.profile = p
			d.profiles++
			d.mu.Unlock()
			message = d.keep(message)
		}
		d.endBuild(b)
		d.update(func(st *debugState) {
			*st = debugState{Status: "idle", Mode: modeProfile, Message: message, Output: output, Language: st.Language, CanRepeat: true}
		})
		close(b.done)
	}()
	return nil
}

// measureRepeated returns the average profile of as many runs as fit into
// repeatTime, without their output. It gives up if a run ends differently than
// the first one did.
func (d *debugger) measureRepeated(ctx context.Context, again *profiledRun) (*profile, string, error) {
	command := func() *exec.Cmd {
		cmd := again.how.command(again.program)
		cmd.Stdin = strings.NewReader(again.input)
		return cmd
	}
	// All runs have the same addresses, so that their samples can be added up.
	// This belongs to the thread that starts them.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	restore, err := fixAddresses()
	if err != nil {
		return nil, "", err
	}
	defer restore()

	different := func(cmd *exec.Cmd, run int) string {
		switch status := cmd.ProcessState.Sys().(syscall.WaitStatus); {
		case status.Signaled():
			return fmt.Sprintf("Stopped repeating, because run %d was ended by %s", run, status.Signal())
		case status.ExitStatus() != again.status:
			return fmt.Sprintf("Stopped repeating, because run %d exited with code %d", run, status.ExitStatus())
		}
		return ""
	}
	// A run can be over before agd has looked where its libraries are. So the
	// first one only serves to find that out.
	u := newUnwinder()
	defer u.close()
	cmd := command()
	err = runUntilExit(ctx, cmd, func(int) {}, func(pid int) {
		if u.attach(pid) == nil {
			u.load()
		}
	})
	if ctx.Err() != nil {
		return nil, "Stopped", nil
	}
	if err != nil {
		return nil, "", err
	}
	if message := different(cmd, 2); message != "" {
		return nil, message, nil
	}
	u.complete = true

	// A few samples in each run. Until the first one the program is only
	// starting. More often would slow it down too much.
	length := cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	shortest := min(max(length/8, 30*time.Microsecond), 100*time.Microsecond)
	stacks := newStackCounter()
	runs := 0
	var cpu, wall time.Duration
	for start := time.Now(); ctx.Err() == nil && (runs == 0 || time.Since(start) < repeatTime); {
		cmd := command()
		s, err := startSampled(cmd, shortest)
		if err != nil {
			return nil, "", err
		}
		began := time.Now()
		u.attach(cmd.Process.Pid)
		sampleRun(ctx, cmd, s, u, stacks, make(chan struct{}))
		took := time.Since(began)
		s.close()
		if ctx.Err() != nil {
			break
		}
		if message := different(cmd, runs+3); message != "" {
			return nil, message, nil
		}
		runs++
		wall += took
		cpu += cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	}
	if ctx.Err() != nil {
		return nil, "Stopped", nil // the last run is cut off, which would distort the average
	}
	p := stacks.profile(u, d.folder, runs)
	p.wall = wall / time.Duration(runs)
	average := cpu / time.Duration(runs)
	each := weight(time.Hour, shortest) / time.Duration(runs)
	if stacks.own.samples == 0 {
		// Three samples would have been expected from this much time, so there
		// is a chance of 95% that it was less.
		return p, fmt.Sprintf("In %d runs your code never took long enough to be seen: it takes less than about %s of the %s. The rest is starting the program. To measure it, loop over it in the program",
			runs, duration(max(3*each, 100*time.Nanosecond)), duration(average)), nil
	}
	own := stacks.own.time / time.Duration(runs)
	p.ms, p.samples = own.Seconds()*1000, stacks.own.samples
	message := fmt.Sprintf("Average of %d runs: %s in your code. The other %s are mostly for starting the program", runs, duration(own), duration(max(0, average-own)))
	if stacks.own.samples < enoughSamples {
		message += fmt.Sprintf(". Only %d samples, so the times are rough", stacks.own.samples)
	}
	return p, message, nil
}

// duration formats like the page does.
func duration(t time.Duration) string {
	switch ms := float64(t) / float64(time.Millisecond); {
	case ms >= 10000:
		return fmt.Sprintf("%.1f s", ms/1000)
	case ms >= 1000:
		return fmt.Sprintf("%.2f s", ms/1000)
	case ms >= 10:
		return fmt.Sprintf("%.0f ms", ms)
	case ms >= 1:
		return fmt.Sprintf("%.1f ms", ms)
	case ms >= 0.01:
		return fmt.Sprintf("%.0f µs", ms*1000)
	default:
		return fmt.Sprintf("%.1f µs", ms*1000)
	}
}

type printer func(string)

func (p printer) Write(data []byte) (int, error) {
	p(string(data))
	return len(data), nil
}

func (d *debugger) watchProfiledInput(b *building, pid int, ended chan struct{}) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ended:
			return
		case <-ticker.C:
		}
		if waiting := readsStdin(pid); waiting != d.snapshot().WaitingInput {
			d.update(func(st *debugState) {
				if d.build == b {
					st.WaitingInput = waiting
				}
			})
		}
	}
}

// inputToProfiled is input for a program that is being profiled.
func inputToProfiled(stdin io.WriteCloser, line string, end bool) error {
	if end {
		return stdin.Close()
	}
	// A program that doesn't read must not block agd.
	if file, ok := stdin.(interface{ SetWriteDeadline(time.Time) error }); ok {
		file.SetWriteDeadline(time.Now().Add(time.Second))
	}
	_, err := io.WriteString(stdin, line+"\n")
	return err
}

// tally is how often something was seen, and for how much time that stands.
type tally struct {
	samples int
	time    time.Duration
}

func (t tally) plus(o tally) tally { return tally{t.samples + o.samples, t.time + o.time} }

// stackCounter counts how often each call stack was seen.
type stackCounter struct {
	counts map[string]tally // by the addresses as bytes
	total  tally
	own    tally // of it in the folder's code, set by profile
	lost   uint64
	key    []byte
	buffer []uint64
}

func newStackCounter() *stackCounter {
	return &stackCounter{counts: map[string]tally{}, buffer: make([]uint64, 0, maxFrames)}
}

func (c *stackCounter) add(addresses []uint64, time time.Duration) {
	c.key = c.key[:0]
	for _, a := range addresses {
		c.key = binary.LittleEndian.AppendUint64(c.key, a)
	}
	one := tally{1, time}
	c.counts[string(c.key)] = c.counts[string(c.key)].plus(one)
	c.total = c.total.plus(one)
}

func stackOfKey(key string) []uint64 {
	stack := make([]uint64, len(key)/8)
	for i := range stack {
		stack[i] = binary.LittleEndian.Uint64([]byte(key[8*i:]))
	}
	return stack
}

// profile adds up the stacks for every function and line in the folder. The
// times are the average of the runs. With several, the percentages leave out
// the time outside of the folder's code: that is for starting the program.
func (c *stackCounter) profile(u *unwinder, folder string, runs int) *profile {
	var addresses []uint64
	for key := range c.counts {
		addresses = append(addresses, stackOfKey(key)...)
	}
	places := findPlaces(u, folder, addresses)
	return c.profileWith(places, places.allocating(), runs)
}

// profileWith is profile for places that are known already.
func (c *stackCounter) profileWith(places *codePlaces, allocating func(uint64, bool) bool, runs int) *profile {
	functions, lines, own := map[sourceLine]tally{}, map[sourceLine]tally{}, map[sourceLine]tally{}
	inFunctions, inLines := map[sourceLine]tally{}, map[sourceLine]tally{} // the part of it for allocating
	names := map[sourceLine]string{}
	hot := &hotCounter{map[sourceLine]*hotTally{}}
	for key, count := range c.counts {
		stack := stackOfKey(key)
		hot.add(places, stack, count)
		from := len(stack) // whoever is from here on called an allocating function
		for i, address := range stack {
			if allocating(address, i == 0) {
				from = i
				break
			}
		}
		places.visit(stack, func(at int, k sourceLine, name string) {
			functions[k] = functions[k].plus(count)
			names[k] = name
			if at >= from {
				inFunctions[k] = inFunctions[k].plus(count)
			}
		}, func(at int, k sourceLine, first bool) {
			lines[k] = lines[k].plus(count)
			if at >= from {
				inLines[k] = inLines[k].plus(count)
			}
			if first {
				own[k] = own[k].plus(count)
				c.own = c.own.plus(count)
			}
		})
	}

	p := &profile{functions: map[string][]timing{}, lines: map[string][]timing{}, all: map[string][]timing{}, runs: runs}
	missing := 1 + float64(c.lost)/float64(max(1, c.total.samples))
	all := c.total.time
	if runs > 1 {
		all = c.own.time
	}
	share := func(t tally) float64 { return float64(t.time) / float64(max(1, all)) }
	milliseconds := func(t tally) float64 { return t.time.Seconds() * 1000 * missing / float64(runs) }
	entry := func(k sourceLine, count, allocating tally) timing {
		return timing{Line: k.line, Name: names[k], Ms: milliseconds(count), Percent: 100 * share(count), Samples: count.samples, AllocatingMs: milliseconds(allocating)}
	}
	for k, count := range functions {
		e := entry(k, count, inFunctions[k])
		_, e.Ran = lines[k]
		p.functions[k.path] = append(p.functions[k.path], e)
	}
	for k, count := range lines {
		if _, isFunction := functions[k]; isFunction {
			continue
		}
		e := entry(k, count, inLines[k])
		p.all[k.path] = append(p.all[k.path], e)
		// One sample can be anywhere, so it doesn't make a line hot.
		if count.samples > 1 && share(count) >= hotLine {
			p.lines[k.path] = append(p.lines[k.path], e)
		}
	}
	for _, timings := range []map[string][]timing{p.functions, p.lines, p.all} {
		for _, list := range timings {
			sortTimings(list)
		}
	}
	p.hot = hot.result(milliseconds, share)
	most := time.Duration(0)
	for k, count := range own {
		if count.time > most || count.time == most && (k.path < p.hottest.Path || k.path == p.hottest.Path && k.line < p.hottest.Line) {
			most, p.hottest = count.time, spotInFile{k.path, k.line}
		}
	}
	return p
}

// profileOf returns the last profile's times in a file of the folder, or those
// of a part of the run.
func (d *debugger) profileOf(root *os.Root, path string, part ...selection) fileProfile {
	p := d.selectedProfile(part)
	result := fileProfile{Functions: []timing{}, Lines: []timing{}, Details: []timing{}}
	if p == nil {
		return result
	}
	result.Hottest, result.Average = p.hottest, p.runs > 1
	functions, details := p.details(path)
	info, err := root.Stat(path)
	if err != nil || len(details) == 0 {
		return result
	}
	if result.Changed = info.ModTime().After(p.began); result.Changed {
		return result
	}
	p.compare(root, path, details)
	shares := p.shares
	if t := p.counts.threads; t != nil {
		shares = t.profile(everything).shares
	}
	for i := range details {
		details[i].Threads = shares[sourceLine{path, details[i].Line}]
	}
	result.Details = details
	for _, t := range details {
		if !t.IsFunction && (t.Waits != nil && t.Waits.Shown || t.Misses != nil && (t.Misses.BranchesMatter || t.Misses.MemoryMatters) || slices.ContainsFunc(p.lines[path], func(l timing) bool { return l.Line == t.Line })) {
			result.Lines = append(result.Lines, t)
		}
	}
	for _, t := range details {
		// A function that is now too fast to be seen still gets its old time.
		if slices.ContainsFunc(functions, func(f timing) bool { return f.Line == t.Line }) || t.IsFunction && t.Before != nil && t.Before.Change != 0 {
			result.Functions = append(result.Functions, t)
		}
	}
	return result
}

// details returns the functions of a file, and all its lines including those of
// the functions, with everything that is known about them. Functions that
// allocate are there even if they were too fast for the samples.
func (p *profile) details(path string) (functions, all []timing) {
	isFunction, lines := map[int]timing{}, map[int]timing{}
	for _, f := range p.functions[path] {
		isFunction[f.Line] = f
	}
	for _, l := range p.all[path] {
		lines[l.Line] = l
	}
	if a := p.counts.allocations; a != nil {
		for k, count := range a.functions {
			if k.path == path {
				f := isFunction[k.line]
				f.Line, f.Allocations = k.line, &count
				isFunction[k.line] = f
			}
		}
		for k, count := range a.lines {
			if _, ok := isFunction[k.line]; k.path == path && !ok {
				l := lines[k.line]
				l.Line, l.Allocations = k.line, &count
				lines[k.line] = l
			}
		}
	}
	if w := p.counts.waits; w != nil {
		for k, waited := range w.functions {
			if k.path == path {
				f := isFunction[k.line]
				f.Line, f.Waits = k.line, &waited
				isFunction[k.line] = f
			}
		}
		for k, waited := range w.lines {
			if _, ok := isFunction[k.line]; k.path == path && !ok {
				l := lines[k.line]
				l.Line, l.Waits = k.line, &waited
				lines[k.line] = l
			}
		}
	}
	if m := p.counts.misses; m != nil {
		for k, count := range m.functions {
			if f, ok := isFunction[k.line]; k.path == path && ok {
				f.Misses = count
				isFunction[k.line] = f
			}
		}
		for k, count := range m.lines {
			if _, ok := isFunction[k.line]; k.path == path && !ok {
				l := lines[k.line]
				l.Line, l.Misses = k.line, count
				lines[k.line] = l
			}
		}
	}
	if c := p.counts.code; c != nil {
		for line, f := range isFunction {
			f.Calls, f.Returned = c.calls[path][line], c.returned[path][line]
			isFunction[line] = f
		}
		for line, runs := range c.lines[path] {
			if _, ok := isFunction[line]; !ok {
				l := lines[line]
				l.Line, l.Runs, l.Conditions = line, &runs, c.conditions[path][line]
				if runs.isFunction { // without samples
					l.Calls, l.Returned, l.Runs, l.IsFunction = c.calls[path][line], c.returned[path][line], nil, true
				}
				lines[line] = l
			}
		}
	}
	for _, f := range isFunction {
		f.IsFunction = true
		functions = append(functions, f)
		all = append(all, f)
	}
	for _, l := range lines {
		all = append(all, l)
	}
	sortTimings(functions)
	sortTimings(all)
	return functions, all
}

// findProgram returns the absolute path of a program that the user entered.
func (d *debugger) findProgram(program string) (string, error) {
	if strings.TrimSpace(program) == "" {
		return "", errors.New("enter the path of a compiled program first")
	}
	if !filepath.IsAbs(program) {
		program = filepath.Join(d.folder, program)
	}
	_, err := exec.LookPath(program)
	return program, err
}
