package main

import (
	"cmp"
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
	Line    int     `json:"line"`
	Name    string  `json:"name,omitempty"` // of a function
	Ms      float64 `json:"ms"`
	Percent float64 `json:"percent"` // of the program's time
	Samples int     `json:"samples"`
	Calls   uint64  `json:"calls,omitempty"` // of a function, in one run; 0 if unknown
}

// profile is where a program spent its time.
type profile struct {
	began     time.Time // files that changed later don't match it
	functions map[string][]timing
	lines     map[string][]timing
	hottest   spotInFile
	runs      int                // the times are the average of this many
	calls     callCounts         // nil until they are counted
	ended     syscall.WaitStatus // how the program did, for a single run
}

// profiledRun is a program that was profiled, to run it again.
type profiledRun struct {
	program string
	how     launchOptions
	began   time.Time
	input   string // what the user typed
	status  int    // its exit code
	calls   callCounts
}

type spotInFile struct {
	Path string `json:"path"`
	Line int    `json:"line"`
}

// fileProfile is what the page shows in one file.
type fileProfile struct {
	Functions []timing   `json:"functions"`
	Lines     []timing   `json:"lines"`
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
func (d *debugger) startProfile(program string, t *target, arguments []string) error {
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
	ctx, b, err := d.beginBuild(message, language)
	if err != nil {
		return err
	}
	go func() {
		began := time.Now()
		var err error
		message, short := "", false
		if t != nil {
			var home string
			if program, home, err = cargoBuild(ctx, d.folder, *t, d.print, cargoProfile...); err != nil {
				message = buildFailure(err)
			} else {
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
				d.mu.Lock()
				d.profile = p
				d.profiles++
				if d.again = nil; short {
					d.again = &profiledRun{program: program, how: how, began: began, input: b.typed}
				}
				d.mu.Unlock()
				if t != nil {
					message += d.addCalls(ctx, p, *t, program, how, b.typed)
				}
			}
		} else if ctx.Err() != nil {
			message = "Stopped"
		}
		d.endBuild(b)
		d.update(func(st *debugState) {
			*st = debugState{Status: "idle", Message: message, Output: st.Output, Language: st.Language, CanRepeat: short}
		})
		close(b.done)
	}()
	return nil
}

// addCalls counts the calls for the profile p that was just made, which is on
// display already. It returns what to add to the message about the profile.
func (d *debugger) addCalls(ctx context.Context, p *profile, t target, program string, how launchOptions, input string) string {
	const without = ". The calls were not counted"
	if ctx.Err() != nil { // a run to the end could take forever
		return without
	}
	d.update(func(st *debugState) { st.Message = "Counting the calls in a second run. Stop keeps the times" })
	calls, err := d.countCalls(ctx, t, program, how, input, p.ended)
	if ctx.Err() != nil {
		return without
	}
	if err != nil {
		return without + ": " + err.Error()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	counted := *p
	counted.calls = calls
	d.profile = &counted
	d.counted++
	if d.again != nil {
		d.again.calls = calls
	}
	return ""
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
	pid := cmd.Process.Pid
	go func() {
		cmd.Wait()
		close(ended)
	}()
	collect := func(one *sample) { stacks.add(u.stack(one, stacks.buffer[:0]), one.time) }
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
		s.read(collect)
	}
	stacks.lost += s.lost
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
	p.ended = usage.Sys().(syscall.WaitStatus)
	cpu := usage.UserTime() + usage.SystemTime()
	message = fmt.Sprintf("Ran %s, %s of it on the CPU", duration(max(wall, cpu)), duration(cpu))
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
	ctx, b, err := d.beginBuild(fmt.Sprintf("Repeating %s for %.0f s", filepath.Base(again.program), repeatTime.Seconds()), "")
	if err != nil {
		return err
	}
	go func() {
		p, message, err := d.measureRepeated(ctx, again)
		if err != nil {
			message = "Could not profile: " + err.Error()
		}
		d.mu.Lock()
		if p != nil {
			p.began, p.calls = again.began, again.calls
			d.profile = p
			d.profiles++
		}
		d.mu.Unlock()
		d.endBuild(b)
		d.update(func(st *debugState) {
			*st = debugState{Status: "idle", Message: message, Output: output, Language: st.Language, CanRepeat: true}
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
	err = runUntilExit(ctx, cmd, func(pid int) {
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
	var cpu time.Duration
	for start := time.Now(); ctx.Err() == nil && (runs == 0 || time.Since(start) < repeatTime); {
		cmd := command()
		s, err := startSampled(cmd, shortest)
		if err != nil {
			return nil, "", err
		}
		u.attach(cmd.Process.Pid)
		sampleRun(ctx, cmd, s, u, stacks, make(chan struct{}))
		s.close()
		if ctx.Err() != nil {
			break
		}
		if message := different(cmd, runs+3); message != "" {
			return nil, message, nil
		}
		runs++
		cpu += cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	}
	if ctx.Err() != nil {
		return nil, "Stopped", nil // the last run is cut off, which would distort the average
	}
	p := stacks.profile(u, d.folder, runs)
	average := cpu / time.Duration(runs)
	each := weight(time.Hour, shortest) / time.Duration(runs)
	if stacks.own.samples == 0 {
		// Three samples would have been expected from this much time, so there
		// is a chance of 95% that it was less.
		return p, fmt.Sprintf("In %d runs your code never took long enough to be seen: it takes less than about %s of the %s. The rest is starting the program. To measure it, loop over it in the program",
			runs, duration(max(3*each, 100*time.Nanosecond)), duration(average)), nil
	}
	own := stacks.own.time / time.Duration(runs)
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

// profile adds up the stacks for every function and line in the folder. The
// times are the average of the runs. With several, the percentages leave out
// the time outside of the folder's code: that is for starting the program.
func (c *stackCounter) profile(u *unwinder, folder string, runs int) *profile {
	// The addresses of each file
	files := map[string][]uint64{}
	type location struct {
		path    string
		address uint64
	}
	locations := map[uint64]location{}
	for key := range c.counts {
		for i := 0; i < len(key); i += 8 {
			address := binary.LittleEndian.Uint64([]byte(key[i : i+8]))
			if _, ok := locations[address]; ok {
				continue
			}
			l := location{}
			if m := u.find(address); m != nil {
				l = location{m.path, address - m.bias}
				files[m.path] = append(files[m.path], l.address)
			}
			locations[address] = l
		}
	}
	places := map[string]map[uint64][]sourcePlace{}
	for path, addresses := range files {
		if data := openDebugInfo(path); data != nil {
			places[path] = data.places(addresses)
			data.close()
		}
	}

	inFolder := map[string]string{} // path of a source file -> relative to the folder, or empty
	relative := func(path string) string {
		r, ok := inFolder[path]
		if !ok {
			var err error
			if r, err = filepath.Rel(folder, path); err != nil || path == "" || !filepath.IsLocal(r) {
				r = ""
			}
			inFolder[path] = r
		}
		return r
	}
	type functionKey struct {
		path string
		line int
	}
	functions, lines, own := map[functionKey]tally{}, map[functionKey]tally{}, map[functionKey]tally{}
	names := map[functionKey]string{}
	for key, count := range c.counts {
		// A recursive function is on the stack several times, but its time
		// counts once.
		seenFunctions, seenLines := map[functionKey]bool{}, map[functionKey]bool{}
		first := true
		for i := 0; i < len(key); i += 8 {
			l := locations[binary.LittleEndian.Uint64([]byte(key[i:i+8]))]
			for _, at := range places[l.path][l.address] {
				if path := relative(at.file); path != "" && at.line > 0 {
					k := functionKey{path, at.line}
					if !seenLines[k] {
						seenLines[k] = true
						lines[k] = lines[k].plus(count)
					}
					if first {
						first = false
						own[k] = own[k].plus(count)
						c.own = c.own.plus(count)
					}
				}
				if path := relative(at.function.file); path != "" && at.function.line > 0 && !at.function.isClosure() {
					k := functionKey{path, at.function.line}
					if !seenFunctions[k] {
						seenFunctions[k] = true
						functions[k] = functions[k].plus(count)
						names[k] = at.function.name
					}
				}
			}
		}
	}

	p := &profile{functions: map[string][]timing{}, lines: map[string][]timing{}, runs: runs}
	missing := 1 + float64(c.lost)/float64(max(1, c.total.samples))
	all := c.total.time
	if runs > 1 {
		all = c.own.time
	}
	share := func(t tally) float64 { return float64(t.time) / float64(max(1, all)) }
	entry := func(k functionKey, count tally) timing {
		ms := count.time.Seconds() * 1000 * missing / float64(runs)
		return timing{Line: k.line, Name: names[k], Ms: ms, Percent: 100 * share(count), Samples: count.samples}
	}
	for k, count := range functions {
		p.functions[k.path] = append(p.functions[k.path], entry(k, count))
	}
	for k, count := range lines {
		// One sample can be anywhere, so it doesn't make a line hot.
		if _, isFunction := functions[k]; !isFunction && count.samples > 1 && share(count) >= hotLine {
			p.lines[k.path] = append(p.lines[k.path], entry(k, count))
		}
	}
	for _, timings := range []map[string][]timing{p.functions, p.lines} {
		for _, list := range timings {
			slices.SortFunc(list, func(a, b timing) int { return cmp.Compare(a.Line, b.Line) })
		}
	}
	most := time.Duration(0)
	for k, count := range own {
		if count.time > most || count.time == most && (k.path < p.hottest.Path || k.path == p.hottest.Path && k.line < p.hottest.Line) {
			most, p.hottest = count.time, spotInFile{k.path, k.line}
		}
	}
	return p
}

// profileOf returns the last profile's times in a file of the folder.
func (d *debugger) profileOf(root *os.Root, path string) fileProfile {
	d.mu.Lock()
	p := d.profile
	d.mu.Unlock()
	result := fileProfile{Functions: []timing{}, Lines: []timing{}}
	if p == nil {
		return result
	}
	result.Hottest, result.Average = p.hottest, p.runs > 1
	info, err := root.Stat(path)
	if err != nil || len(p.functions[path])+len(p.lines[path]) == 0 {
		return result
	}
	if result.Changed = info.ModTime().After(p.began); !result.Changed {
		result.Functions = append(result.Functions, p.functions[path]...)
		for i := range result.Functions {
			f := &result.Functions[i]
			f.Calls = p.calls[path][f.Line]
		}
		result.Lines = append(result.Lines, p.lines[path]...)
	}
	return result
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
