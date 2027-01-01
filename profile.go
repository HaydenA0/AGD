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
	"slices"
	"strings"
	"syscall"
	"time"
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
}

// profile is where a program spent its time.
type profile struct {
	began     time.Time // files that changed later don't match it
	functions map[string][]timing
	lines     map[string][]timing
	hottest   spotInFile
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
		message := ""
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
			if p, message, err = d.measure(ctx, b, program, how); err != nil {
				message = "Could not profile: " + err.Error()
			} else {
				p.began = began
				d.mu.Lock()
				d.profile = p
				d.profiles++
				d.mu.Unlock()
			}
		} else if ctx.Err() != nil {
			message = "Stopped"
		}
		d.endBuild(b)
		d.update(func(st *debugState) {
			*st = debugState{Status: "idle", Message: message, Output: st.Output, Language: st.Language}
		})
		close(b.done)
	}()
	return nil
}

// measure runs the program and returns its profile, and a sentence about the
// run. Cancelling ctx ends the program, and the profile is of the time until then.
func (d *debugger) measure(ctx context.Context, b *building, program string, how launchOptions) (*profile, string, error) {
	cmd := exec.Command(program, how.arguments...)
	cmd.Dir = how.folder
	cmd.Env = os.Environ()
	for name, value := range how.environment {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	cmd.Stdout, cmd.Stderr = printer(d.print), printer(d.print)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, "", err
	}
	s, err := startSampled(cmd)
	if err != nil {
		return nil, "", err
	}
	defer s.close()
	start := time.Now()
	pid := cmd.Process.Pid
	u, err := newUnwinder(pid)
	if err != nil {
		syscall.Kill(-pid, syscall.SIGKILL)
		cmd.Wait()
		return nil, "", err
	}
	defer u.close()
	u.load()
	ended := make(chan struct{})
	go func() {
		cmd.Wait()
		close(ended)
	}()
	d.mu.Lock()
	b.stdin = stdin
	d.mu.Unlock()
	go d.watchProfiledInput(b, pid, ended)

	stacks := newStackCounter()
	collect := func(one *sample) { stacks.add(u.stack(one, stacks.buffer[:0])) }
	tick := time.NewTicker(3 * time.Millisecond)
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
	wall := time.Since(start)
	usage := cmd.ProcessState
	// What its child processes left behind must not keep running.
	syscall.Kill(-pid, syscall.SIGKILL)

	d.update(func(st *debugState) { st.Message, st.WaitingInput = "Looking up the source lines", false }) // takes seconds for a huge program
	p := stacks.profile(u, d.folder, float64(s.lost))
	message := fmt.Sprintf("Ran %s, %s of it on the CPU", duration(wall), duration(usage.UserTime()+usage.SystemTime()))
	if kernel := usage.SystemTime(); kernel > wall/20 {
		message += fmt.Sprintf(" (%s in the kernel, not shown)", duration(kernel))
	}
	switch status := usage.Sys().(syscall.WaitStatus); {
	case ctx.Err() != nil:
		message = "Stopped. " + message
	case status.Signaled():
		message = fmt.Sprintf("Ended by %s. %s", status.Signal(), message)
	case status.ExitStatus() != 0:
		message = fmt.Sprintf("Exited with code %d. %s", status.ExitStatus(), message)
	}
	switch {
	case stacks.total == 0:
		message += ". That is too short to measure"
	case len(p.functions) == 0:
		message += ". None of it is in this folder's code. Was the program built with -g?"
	case stacks.total < 100:
		message += fmt.Sprintf(". Only %d samples, so the times are rough", stacks.total)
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
	default:
		return fmt.Sprintf("%.0f ms", ms)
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

// stackCounter counts how often each call stack was seen.
type stackCounter struct {
	counts map[string]int // the addresses as bytes -> samples
	total  int
	key    []byte
	buffer []uint64
}

func newStackCounter() *stackCounter {
	return &stackCounter{counts: map[string]int{}, buffer: make([]uint64, 0, maxFrames)}
}

func (c *stackCounter) add(addresses []uint64) {
	c.key = c.key[:0]
	for _, a := range addresses {
		c.key = binary.LittleEndian.AppendUint64(c.key, a)
	}
	c.counts[string(c.key)]++
	c.total++
}

// profile adds up the stacks for every function and line in the folder. lost
// is how many samples are missing.
func (c *stackCounter) profile(u *unwinder, folder string, lost float64) *profile {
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
	functions, lines, own := map[functionKey]int{}, map[functionKey]int{}, map[functionKey]int{}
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
						lines[k] += count
					}
					if first {
						first = false
						own[k] += count
					}
				}
				if path := relative(at.function.file); path != "" && at.function.line > 0 && !at.function.isClosure() {
					k := functionKey{path, at.function.line}
					if !seenFunctions[k] {
						seenFunctions[k] = true
						functions[k] += count
						names[k] = at.function.name
					}
				}
			}
		}
	}

	p := &profile{functions: map[string][]timing{}, lines: map[string][]timing{}}
	each := samplePeriod.Seconds() * 1000 * (1 + lost/float64(max(1, c.total)))
	entry := func(k functionKey, count int) timing {
		return timing{Line: k.line, Name: names[k], Ms: float64(count) * each, Percent: 100 * float64(count) / float64(c.total), Samples: count}
	}
	for k, count := range functions {
		p.functions[k.path] = append(p.functions[k.path], entry(k, count))
	}
	for k, count := range lines {
		// One sample can be anywhere, so it doesn't make a line hot.
		if _, isFunction := functions[k]; !isFunction && count > 1 && float64(count) >= hotLine*float64(c.total) {
			p.lines[k.path] = append(p.lines[k.path], entry(k, count))
		}
	}
	for _, timings := range []map[string][]timing{p.functions, p.lines} {
		for _, list := range timings {
			slices.SortFunc(list, func(a, b timing) int { return cmp.Compare(a.Line, b.Line) })
		}
	}
	most := 0
	for k, count := range own {
		if count > most || count == most && (k.path < p.hottest.Path || k.path == p.hottest.Path && k.line < p.hottest.Line) {
			most, p.hottest = count, spotInFile{k.path, k.line}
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
	result.Hottest = p.hottest
	info, err := root.Stat(path)
	if err != nil || len(p.functions[path])+len(p.lines[path]) == 0 {
		return result
	}
	if result.Changed = info.ModTime().After(p.began); !result.Changed {
		result.Functions = append(result.Functions, p.functions[path]...)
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
