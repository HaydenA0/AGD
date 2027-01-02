package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxOutput   = 64 << 10
	maxElements = 1000
	maxCalls    = 1000 // reading 100,000 calls of a runaway recursion takes seconds
)

var (
	errBusy       = errors.New("a program is already being debugged")
	errNotStopped = errors.New("the program is not stopped")
)

// The modes of the page, each with its own buttons and panels.
const modeDebug, modeProfile, modeTCP = "debug", "profile", "tcp"

// debugState is everything the frontend shows about the debug session.
type debugState struct {
	Status       string `json:"status"` // idle, running or stopped
	Mode         string `json:"mode"`   // what runs, or ran last: debug, profile, tcp, or empty
	Message      string `json:"message"`
	Output       string `json:"output"`
	WaitingInput bool   `json:"waitingInput"` // the program is reading stdin
	Language     string `json:"language"`     // of the last program, or a guess from the folder

	Counted   int  `json:"counted"`   // goes up when the counts of the profile arrive, or what it is compared with changes
	CanRepeat bool `json:"canRepeat"` // the last profile was too short, but repeating can help
	Profiles  int  `json:"profiles"`  // how many there were, so a higher number means a new one

	Tried          int  `json:"tried"`          // goes up when the versions or their results change
	TryingVersions bool `json:"tryingVersions"` // that is what runs

	Listening []listeningAt `json:"listening"` // the addresses of a server in the TCP mode
	Failed    *errorPath    `json:"failed"`    // the error that ends or has ended the program
	Hold      bool          `json:"hold"`      // requests to it wait for the user
	Commanded int           `json:"commanded"` // goes up when the client command changes
	Requested int           `json:"requested"` // goes up when the requests to it change

	// Set while stopped. Path, Line, Function, Depth and Scopes belong to the
	// call on screen, which is one of Calls.
	Stop     int     `json:"stop"` // counts the stops, to tell them apart
	Calls    []call  `json:"calls"`
	Path     string  `json:"path"` // empty if it is outside the folder
	Line     int     `json:"line"`
	Function string  `json:"function"`
	Depth    int     `json:"depth"`
	Scopes   []scope `json:"scopes"`
}

// call is an entry of the call stack.
type call struct {
	Function string `json:"function"`
	Path     string `json:"path"` // empty if it is outside the folder
	Line     int    `json:"line"`
	Depth    int    `json:"depth"` // counted from the outermost call
	frame    int    // the adapter's id
	address  uint64 // of its code
}

type scope struct {
	Name string `json:"name"`
	Ref  int    `json:"variablesReference"`
}

type variable struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	Type  string `json:"type"`
	Ref   int    `json:"variablesReference"` // not 0 if it has children
	Expr  string `json:"evaluateName"`       // evaluates to this variable

	// Of Rust variables, whose Type is LLDB's translation to C
	RustType string `json:"rustType,omitempty"`
	FullType string `json:"fullType,omitempty"` // with all paths
}

// debugger runs at most one debug session at a time.
type debugger struct {
	folder  string // absolute, without symlinks, to match paths in debug info
	command string // the debug adapter

	navigator *navigator

	mu          sync.Mutex
	state       debugState
	session     *session
	build       *building // before the session of a cargo target
	profile     *profile  // the last one, or nil
	counted     int
	again       *profiledRun // the last profile, if it was too short
	profiles    int          // how many there were
	versions    *versions    // what was tried last, see lastVersions
	tried       int          // goes up when versions changes
	writing     sync.Mutex   // held while the user's files are changed
	storeMu     sync.Mutex   // never taken while mu is held
	store       codeStore
	typed       string     // what the user typed while the last program was profiled
	typedFor    string     // which program that was, see typedKey
	requests    []*request // that were sent to a server, the latest last
	requested   int        // goes up when they change
	lastRequest int        // the id
	hold        bool
	ports       map[netip.Addr]uint16 // the last one of a server that leaves it to the system
	client      *command              // the last one
	commanded   int
	watchers    map[chan struct{}]bool
}

type session struct {
	adapter     *adapter
	breakpoints map[string][]int
	resolved    map[string][]int // the lines where the adapter really put them
	initialized chan struct{}    // the adapter is ready for breakpoints
	events      chan dapMessage
	stop        chan struct{} // closed to ask the session to end
	stopOnce    sync.Once
	done        chan struct{} // closed when the session has ended

	graphMu     sync.Mutex
	graphLoaded bool // graph.py is loaded into LLDB, guarded by graphMu

	program string
	how     launchOptions

	typesMu   sync.Mutex
	rustTypes *rustTypes // nil if it isn't a Rust program
	typesRead bool       // rustTypes was loaded, or can't be
	rust      bool
	separated bool          // separateUsize was applied
	refTypes  map[int]typed // variablesReference -> the variable, at this stop
	refStop   int           // the stop that refTypes belongs to
	// Which variables led to a heap block, by its address, see newerOwner
	heldBefore, heldNow map[uint64][]string
	ownersStop          int // the stop that heldNow belongs to
	lost                map[lostValue]ownership

	tracker  string // the library that tracks memory, or empty
	reported bool   // the leaks were printed; only used by run
	mode     string
	errors   string  // the file that errors.py writes, or empty
	doors    []*door // guarded by debugger.mu
	printed  string  // the last output, for the message of a panic; guarded by debugger.mu

	// Guarded by debugger.mu.
	frame    int    // the stack frame on screen
	thread   int    // the thread that stopped
	pid      int    // the program, 0 until it runs
	action   string // what the user asked for last: next, stepIn, stepOut or continue
	request  string // the last request sent to resume, which agd may have added
	last     spot   // where the program stopped last
	stepStop string // address of the last stop, if a step ended on a breakpoint
	skipTo   string // file of the skip target, while it replaces the breakpoints
}

// spot is a place in the code, in a certain call.
type spot struct {
	address, file string
	line, depth   int
}

// samePiece reports whether both are pieces of one line that is running once.
// Coming back to the same address instead means that the line runs again.
func (a spot) samePiece(b spot) bool {
	return a.file != "" && a.file == b.file && a.line == b.line && a.depth == b.depth && a.address != b.address
}

func newDebugger(folder, command string) (*debugger, error) {
	folder, err := filepath.EvalSymlinks(folder)
	if err != nil {
		return nil, err
	}
	return &debugger{
		folder:    folder,
		command:   command,
		navigator: newNavigator(folder),
		state:     debugState{Status: "idle", Language: folderLanguage(folder)},
		watchers:  map[chan struct{}]bool{},
	}, nil
}

// watch returns a channel that receives a value after the state has changed.
func (d *debugger) watch() (changed chan struct{}, cancel func()) {
	changed = make(chan struct{}, 1)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.watchers[changed] = true
	return changed, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(d.watchers, changed)
	}
}

func (d *debugger) snapshot() debugState {
	d.mu.Lock()
	defer d.mu.Unlock()
	state := d.state
	state.Profiles, state.Counted, state.Tried, state.Requested = d.profiles, d.counted, d.tried, d.requested
	state.Hold, state.Commanded = d.hold, d.commanded
	return state
}

func (d *debugger) update(change func(*debugState)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	change(&d.state)
	for changed := range d.watchers {
		select {
		case changed <- struct{}{}:
		default:
		}
	}
}

func (d *debugger) print(text string) {
	d.update(func(s *debugState) {
		s.Output += text
		if extra := len(s.Output) - maxOutput; extra > 0 {
			s.Output = s.Output[extra:]
		}
	})
}

// start launches program with breakpoints given as path -> line numbers.
// Relative paths are relative to the folder. trackMemory records the program's
// allocations.
func (d *debugger) start(program string, breakpoints map[string][]int, trackMemory bool, arguments ...string) error {
	d.mu.Lock()
	busy := d.build != nil
	d.mu.Unlock()
	if busy {
		return errBusy
	}
	return d.startProgram(program, breakpoints, trackMemory, launchOptions{arguments: arguments, folder: d.folder})
}

// launchOptions is how to run a program.
type launchOptions struct {
	language    string // looked up in the debug info if it is empty
	arguments   []string
	folder      string            // to run in
	environment map[string]string // added to agd's own
	mode        string            // modeDebug if it is empty
}

// startProgram is start without the check for a build.
func (d *debugger) startProgram(program string, breakpoints map[string][]int, trackMemory bool, how launchOptions) error {
	program, err := d.findProgram(program)
	if err != nil {
		return err
	}

	language := how.language
	if language == "" {
		language = programLanguage(program)
	}

	tracker := ""
	if trackMemory {
		if tracker, err = buildTracker(); err != nil {
			return err
		}
	}

	s := &session{
		program:     program,
		how:         how,
		mode:        cmp.Or(how.mode, modeDebug),
		rust:        language == languageRust,
		tracker:     tracker,
		breakpoints: breakpoints,
		resolved:    map[string][]int{},
		initialized: make(chan struct{}, 1),
		events:      make(chan dapMessage, 64),
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
	}
	d.mu.Lock()
	if d.session != nil {
		d.mu.Unlock()
		return errBusy
	}
	adapter, err := startAdapter(d.command, func(msg dapMessage) { d.handleEvent(s, msg) })
	if err != nil {
		d.mu.Unlock()
		return fmt.Errorf("could not start the debug adapter: %w", err)
	}
	s.adapter = adapter
	d.session = s
	d.mu.Unlock()

	d.update(func(st *debugState) {
		*st = debugState{Status: "running", Mode: s.mode, Message: "Running", Language: cmp.Or(language, st.Language)}
	})
	go d.watchInput(s)
	if s.mode == modeTCP {
		go d.watchListening(s)
	}
	go func() {
		message := d.run(s, program)
		adapter.kill()
		s.closeRustTypes()
		d.leaveRequests("ended")
		d.mu.Lock()
		d.session = nil
		d.mu.Unlock()
		d.update(func(st *debugState) {
			*st = debugState{Status: "idle", Mode: s.mode, Message: message, Output: st.Output, Language: st.Language, Failed: st.Failed}
		})
		close(s.done)
	}()
	return nil
}

// stop ends the session, killing the program, and waits until it is gone.
func (d *debugger) stop() {
	d.mu.Lock()
	b := d.build
	d.mu.Unlock()
	if b != nil {
		b.cancel()
		<-b.done
	}
	d.mu.Lock()
	s := d.session
	d.mu.Unlock()
	if s == nil {
		return
	}
	d.leaveRequests("ended") // before the program closes them
	s.stopOnce.Do(func() { close(s.stop) })
	<-s.done
}

var launchedProcess = regexp.MustCompile(`^Launched process (\d+) `)

// handleEvent runs on the adapter's reading goroutine.
func (d *debugger) handleEvent(s *session, msg dapMessage) {
	switch msg.Event {
	case "output":
		var body struct{ Category, Output string }
		// The other categories are the adapter's own messages.
		if json.Unmarshal(msg.Body, &body) == nil && (body.Category == "stdout" || body.Category == "stderr") {
			// The program writes to a terminal, which turns \n into \r\n.
			text := strings.ReplaceAll(body.Output, "\r\n", "\n")
			if s.mode == modeTCP {
				d.mu.Lock()
				s.printed += text
				s.printed = s.printed[max(0, len(s.printed)-16<<10):]
				d.mu.Unlock()
			}
			d.print(text)
		}
		// The adapter has no other way of telling the process id.
		if match := launchedProcess.FindStringSubmatch(body.Output); match != nil && body.Category == "console" {
			d.mu.Lock()
			s.pid, _ = strconv.Atoi(match[1])
			d.mu.Unlock()
		}
	case "initialized":
		select {
		case s.initialized <- struct{}{}:
		default:
		}
	case "stopped", "exited", "terminated":
		select {
		case s.events <- msg:
		default: // never fills up: each stop is handled before resuming
		}
	}
}

// run drives a session to its end and returns the message to show for it.
func (d *debugger) run(s *session, program string) string {
	failed := make(chan error, 1)
	go func() {
		if err := d.launch(s, program); err != nil {
			failed <- err
		}
	}()

	message := "Program ended"
	for {
		select {
		case <-s.stop:
			d.disconnect(s)
			return "Stopped"
		case err := <-failed:
			return "Could not run the program: " + err.Error()
		case <-s.adapter.closed:
			os.Stderr.Write(s.adapter.log.bytes())
			return errAdapterClosed.Error()
		case msg := <-s.events:
			switch msg.Event {
			case "stopped":
				if err := d.showStop(s, msg.Body); err != nil {
					d.disconnect(s)
					return "Could not read the program's state: " + err.Error()
				}
			case "exited":
				var body struct{ ExitCode int }
				json.Unmarshal(msg.Body, &body)
				message = fmt.Sprintf("Program exited with code %d", body.ExitCode)
				if s.errors != "" && body.ExitCode == 1 {
					failed := s.lastError()
					d.update(func(st *debugState) {
						if failed != nil {
							st.Failed = failed
						}
					})
				}
			case "terminated":
				if s.tracker != "" && !s.reported {
					d.print("agd: no report about freed memory, because the program didn't end normally or is statically linked\n")
				}
				d.disconnect(s)
				return message
			}
		}
	}
}

// launch starts the program. The response to the launch request only comes
// after configurationDone, which in turn needs the breakpoints to be set.
func (d *debugger) launch(s *session, program string) error {
	a := s.adapter
	err := a.request("initialize", map[string]any{
		"adapterID": "lldb", "pathFormat": "path",
		"linesStartAt1": true, "columnsStartAt1": true,
		"supportsVariableType": true,
	}, nil)
	if err != nil {
		return err
	}
	environment := map[string]string{}
	maps.Copy(environment, s.how.environment)
	if s.tracker != "" {
		environment["LD_PRELOAD"] = strings.TrimSuffix(s.tracker+":"+os.Getenv("LD_PRELOAD"), ":")
	}
	if s.mode == modeTCP {
		added, err := d.openDoors(s)
		if err != nil {
			d.print("agd: can't take the server's port: " + err.Error() + "\n")
		}
		maps.Copy(environment, added)
	}
	arguments := map[string]any{
		"env":      environment,
		"program":  program,
		"args":     append([]string{}, s.how.arguments...),
		"cwd":      s.how.folder,
		"terminal": "console", // the program's output arrives as output events
		// Loads the formatters for Rust types. C needs none.
		"sourceLanguages": []string{"rust"},
		// Show a pointer's address, not the first value it points to.
		"_adapterSettings": map[string]any{"dereferencePointers": false},
	}
	if s.rust && s.mode == modeTCP {
		if command, err := d.watchErrors(s); err == nil {
			arguments["preRunCommands"] = []string{command}
		}
	}
	if s.rust {
		commands, cleanUp, err := patchCommands(program)
		if err != nil {
			return err
		}
		defer cleanUp()
		if commands != nil {
			// LLDB must not read the debug info before it is changed.
			arguments["initCommands"] = []string{"settings set target.preload-symbols false"}
			arguments["targetCreateCommands"] = commands
			s.typesMu.Lock()
			s.separated = true
			s.typesMu.Unlock()
		}
	}
	launched, err := a.send("launch", arguments)
	if err != nil {
		return err
	}
	select {
	case <-s.initialized:
	case msg := <-launched: // only a failure arrives this early
		return errors.New(msg.Message)
	case <-a.closed:
		return errAdapterClosed
	}

	for path, lines := range s.breakpoints {
		resolved, err := d.setBreakpoints(a, path, lines)
		if err != nil {
			return err
		}
		s.resolved[path] = resolved
		for i, line := range resolved {
			if line == 0 {
				d.print(fmt.Sprintf("agd: no code found for the breakpoint at %s:%d (was the program built with -g?)\n", path, lines[i]))
			}
		}
	}
	if s.tracker != "" {
		err := a.request("setFunctionBreakpoints", map[string]any{
			"breakpoints": []map[string]string{{"name": badFree}, {"name": programEnds}},
		}, nil)
		if err != nil {
			return err
		}
	}
	if s.mode == modeTCP && s.rust {
		err := a.request("setFunctionBreakpoints", map[string]any{"breakpoints": []map[string]string{{"name": panicFunction}}}, nil)
		if err != nil {
			return err
		}
	}
	if err := a.request("configurationDone", map[string]any{}, nil); err != nil {
		return err
	}
	return a.wait(launched, nil)
}

// setBreakpoints replaces the breakpoints of one file. It returns the line each
// one ended up on, which is the next line with code, or 0 if there is none.
func (d *debugger) setBreakpoints(a *adapter, path string, lines []int) ([]int, error) {
	wanted := []map[string]int{}
	for _, line := range lines {
		wanted = append(wanted, map[string]int{"line": line})
	}
	var result struct {
		Breakpoints []struct {
			Verified bool
			Line     int
		}
	}
	err := a.request("setBreakpoints", map[string]any{
		"source":      map[string]string{"path": filepath.Join(d.folder, path)},
		"breakpoints": wanted,
	}, &result)
	if err != nil {
		return nil, err
	}
	resolved := make([]int, len(lines))
	for i := range min(len(lines), len(result.Breakpoints)) {
		if bp := result.Breakpoints[i]; bp.Verified {
			resolved[i] = max(bp.Line, 1)
		}
	}
	return resolved, nil
}

// restoreBreakpoints undoes setSkipTarget.
func (d *debugger) restoreBreakpoints(s *session, target string) error {
	if _, ok := s.breakpoints[target]; !ok {
		if _, err := d.setBreakpoints(s.adapter, target, nil); err != nil {
			return err
		}
	}
	for path, lines := range s.breakpoints {
		if _, err := d.setBreakpoints(s.adapter, path, lines); err != nil {
			return err
		}
	}
	return nil
}

// setSkipTarget makes target the only breakpoint, so the program doesn't stop
// at the others on its way there.
func (d *debugger) setSkipTarget(s *session, target string, line int) error {
	for path := range s.breakpoints {
		if path == target {
			continue
		}
		if _, err := d.setBreakpoints(s.adapter, path, nil); err != nil {
			return err
		}
	}
	resolved, err := d.setBreakpoints(s.adapter, target, []int{line})
	if err == nil && resolved[0] == 0 {
		err = fmt.Errorf("there is no code to stop at on %s:%d", target, line)
	}
	return err
}

// resume continues a stopped program. action is "next" (step over), "stepIn",
// "stepOut" or "continue". For "continue", a target makes the program run to that line.
func (d *debugger) resume(action, target string, line int) error {
	if action != "next" && action != "stepIn" && action != "stepOut" && action != "continue" {
		return fmt.Errorf("unknown action %q", action)
	}
	// Marking the program as running first makes a second click fail here.
	d.mu.Lock()
	s, before := d.session, d.state
	if s == nil || before.Status != "stopped" {
		d.mu.Unlock()
		return errNotStopped
	}
	d.state.Status = "running"
	s.action, s.request, s.skipTo = action, action, target
	thread := s.thread
	d.mu.Unlock()
	d.update(func(st *debugState) { st.Message = "Running" })

	var err error
	if target != "" {
		if err = d.setSkipTarget(s, target, line); err != nil {
			d.restoreBreakpoints(s, target)
		}
	}
	if err == nil {
		err = s.adapter.request(action, map[string]any{"threadId": thread}, nil)
	}
	if err != nil {
		d.update(func(st *debugState) {
			if d.session == s {
				s.skipTo = ""
				*st = before
				st.Message = err.Error()
			}
		})
	}
	return err
}

func (d *debugger) hasBreakpoint(s *session, file string, line int) bool {
	path, err := filepath.Rel(d.folder, file)
	return err == nil && slices.Contains(s.resolved[path], line)
}

// showStop publishes where the program stopped and its variable scopes.
func (d *debugger) showStop(s *session, body json.RawMessage) error {
	var event struct {
		Reason, Description string
		ThreadID            int
	}
	if err := json.Unmarshal(body, &event); err != nil {
		return err
	}
	var trace struct {
		StackFrames []struct {
			ID, Line int
			Name     string
			Address  string `json:"instructionPointerReference"`
			Source   struct{ Path string }
		}
	}
	err := s.adapter.request("stackTrace", map[string]any{"threadId": event.ThreadID, "levels": maxCalls}, &trace)
	if err != nil {
		return err
	}
	if len(trace.StackFrames) == 0 {
		return errors.New("empty call stack")
	}

	top := trace.StackFrames[0]
	resume := func(request string) error {
		return s.adapter.request(request, map[string]any{"threadId": event.ThreadID}, nil)
	}

	message := "Stopped: " + event.Reason
	if event.Description != "" {
		message = "Stopped: " + strings.TrimSpace(event.Description)
	}
	d.mu.Lock()
	s.thread = event.ThreadID
	d.mu.Unlock()
	if s.tracker != "" && event.Reason != "step" {
		switch top.Name {
		case programEnds:
			if err := d.reportLeaks(s); err != nil {
				return err
			}
			return resume("continue")
		case badFree:
			if message, err = d.explainBadFree(s); err != nil {
				return err
			}
			// It is often too long for the status line.
			d.print("agd: " + strings.TrimPrefix(message, "Stopped: ") + "\n")
		}
	}

	isError := event.Reason == "exception" || event.Reason == "signal"
	if s.mode == modeTCP && event.Reason != "step" && strings.Contains(top.Name, panicFunction) {
		message, isError = d.takePanic(s), true
	}
	var failed *errorPath
	if s.errors != "" && event.Reason == "breakpoint" && strings.Contains(top.Name, "from_residual") {
		if failed = s.endingError(); failed != nil {
			message, isError = "Stopped: this error ends the program", true
		}
	}
	var clients map[uint16]bool
	if isError && s.mode == modeTCP {
		d.mu.Lock()
		pid := s.pid
		d.mu.Unlock()
		_, clients = socketsOf(pid)
	}

	d.mu.Lock()
	action, request, skipTo := s.action, s.request, s.skipTo
	// When a step ends on a breakpoint, LLDB reports that breakpoint on the
	// next resume, before running anything.
	repeated := event.Reason == "breakpoint" && top.Address != "" && top.Address == s.stepStop
	// A step that was interrupted by a breakpoint stays pending in LLDB and can
	// end during a later "continue".
	leftover := event.Reason == "step" && action == "continue"
	here := spot{top.Address, top.Source.Path, top.Line, len(trace.StackFrames)}
	// The breakpoint of a line stops at each piece that the compiler made of it.
	piece := event.Reason == "breakpoint" && !repeated && skipTo == "" && here.samePiece(s.last)
	if piece {
		d.mu.Unlock()
		return resume(request)
	}
	s.last = here
	s.stepStop = ""
	if event.Reason == "step" && d.hasBreakpoint(s, top.Source.Path, top.Line) {
		s.stepStop = top.Address
	}
	if !repeated && !leftover {
		s.skipTo = ""
	}
	d.mu.Unlock()
	if repeated || leftover {
		// This also finishes the step, if it was one that got interrupted.
		return resume("continue")
	}
	if skipTo != "" {
		if err := d.restoreBreakpoints(s, skipTo); err != nil {
			return err
		}
	}

	calls := []call{}
	for i, f := range trace.StackFrames {
		path, err := filepath.Rel(d.folder, f.Source.Path)
		if f.Source.Path == "" || err != nil || !filepath.IsLocal(path) {
			path = ""
		}
		address, _ := strconv.ParseUint(strings.TrimPrefix(f.Address, "0x"), 16, 64)
		if i > 0 {
			address-- // it returns to after the call
		}
		calls = append(calls, call{f.Name, path, f.Line, len(trace.StackFrames) - i, f.ID, address})
	}
	// After a crash or a panic the innermost calls are often library code, so
	// show the innermost one that belongs to the folder.
	depth := max(0, slices.IndexFunc(calls, func(c call) bool { return c.Path != "" }))
	shown := calls[depth]

	// Steps only stop in the folder's own code.
	if event.Reason == "step" {
		next := ""
		switch {
		case shown.Path == "": // main has returned
			next = "continue"
		case depth > 0: // inside a library function
			next = "stepOut"
		case request == "stepOut" && action != "stepOut": // back in the middle of the line, so finish the step
			next = action
		}
		if next != "" {
			d.mu.Lock()
			s.request = next
			d.mu.Unlock()
			return resume(next)
		}
	}

	scopes, err := s.scopes(shown.frame)
	if err != nil {
		return err
	}
	d.update(func(st *debugState) {
		st.Stop++
		st.Status, st.Message, st.WaitingInput = "stopped", message, false
		st.Calls = calls
		if failed != nil {
			st.Failed = failed
		}
		st.show(s, shown, scopes)
		if isError && s.mode == modeTCP {
			reason := strings.TrimPrefix(message, "Stopped: ")
			if failed != nil {
				reason = failed.Text
			}
			d.broke(reason, shown, clients)
		}
	})
	return nil
}

func (s *session) scopes(frame int) ([]scope, error) {
	var result struct{ Scopes []scope }
	err := s.adapter.request("scopes", map[string]any{"frameId": frame}, &result)
	return result.Scopes, err
}

// show puts a call on screen. The caller holds debugger.mu.
func (st *debugState) show(s *session, c call, scopes []scope) {
	s.frame = c.frame
	st.Path, st.Line, st.Function, st.Depth, st.Scopes = c.Path, c.Line, c.Function, c.Depth, scopes
}

// selectCall puts another call of the current stop on screen.
func (d *debugger) selectCall(depth int) error {
	s, _, err := d.stoppedSession()
	if err != nil {
		return err
	}
	before := d.snapshot()
	i := slices.IndexFunc(before.Calls, func(c call) bool { return c.Depth == depth })
	if i < 0 {
		return errors.New("there is no such call")
	}
	scopes, err := s.scopes(before.Calls[i].frame)
	if err != nil {
		return err
	}
	err = errNotStopped
	d.update(func(st *debugState) {
		if d.session == s && st.Status == "stopped" && st.Stop == before.Stop {
			st.show(s, before.Calls[i], scopes)
			err = nil
		}
	})
	return err
}

// stoppedSession returns the session and the frame on screen.
func (d *debugger) stoppedSession() (*session, int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.session == nil || d.state.Status != "stopped" {
		return nil, 0, errNotStopped
	}
	return d.session, d.session.frame, nil
}

// lengthSuffix is the length in the expressions made by elements. The adapter
// names their children "head,[1][0].next", which it can't evaluate itself;
// "head[0].next" works.
var lengthSuffix = regexp.MustCompile(`,\[\d+\]`)

// variables returns the children of a scope or of a variable.
func (d *debugger) variables(ref int) ([]variable, error) {
	s, _, err := d.stoppedSession()
	if err != nil {
		return nil, err
	}
	result := struct{ Variables []variable }{}
	if err := s.adapter.request("variables", map[string]any{"variablesReference": ref}, &result); err != nil {
		return nil, err
	}
	// The adapter adds a nameless error entry to pointers to plain values.
	result.Variables = slices.DeleteFunc(result.Variables, func(v variable) bool { return v.Name == "" })
	for i, v := range result.Variables {
		result.Variables[i].Expr = lengthSuffix.ReplaceAllString(v.Expr, "")
	}
	d.addRustTypes(s, ref, result.Variables)
	return result.Variables, nil
}

// variablePath matches a variable and what can be reached from it: a, a[i],
// p.x, head->next, *head, &a. It leaves out calls and assignments, so looking
// one up can't change the program.
var variablePath = regexp.MustCompile(`^[*&]*[A-Za-z_]\w*(\.\w+|->\w+|\[[\w\s.+*-]+\])*$`)

// lookup returns the value of a variable path in the function on screen.
func (d *debugger) lookup(path string) (variable, error) {
	if !variablePath.MatchString(path) {
		return variable{}, fmt.Errorf("%q is not a variable", path)
	}
	s, frame, err := d.stoppedSession()
	if err != nil {
		return variable{}, err
	}
	evaluate := func(expr string) (variable, error) {
		var result struct {
			Result, Type       string
			VariablesReference int
		}
		err := s.adapter.request("evaluate", map[string]any{
			"expression": expr, "frameId": frame, "context": "watch",
		}, &result)
		return variable{Name: path, Value: result.Result, Type: result.Type, Ref: result.VariablesReference, Expr: path}, err
	}
	v, err := evaluate(path)
	if err != nil && strings.Contains(path, ".") && !strings.Contains(path, "[") {
		// The adapter's own evaluator can't read r.x if r is a Rust reference,
		// but LLDB's can. It isn't used for [], which can insert into a C++ map.
		v, err = evaluate("/nat " + path)
	}
	if err != nil {
		return variable{}, fmt.Errorf("no variable %s here", path)
	}
	d.addRustTypeOfPath(s, &v)
	return v, nil
}

// elements returns the first count values that the pointer expr points to.
// Debug info has no array length for a pointer, so the caller picks count.
func (d *debugger) elements(expr string, count int) ([]variable, error) {
	if count < 1 || count > maxElements {
		return nil, fmt.Errorf("the number of elements must be from 1 to %d", maxElements)
	}
	s, frame, err := d.stoppedSession()
	if err != nil {
		return nil, err
	}
	var array struct{ VariablesReference int }
	err = s.adapter.request("evaluate", map[string]any{
		"expression": fmt.Sprintf("%s,[%d]", expr, count), "frameId": frame, "context": "watch",
	}, &array)
	if err != nil {
		return nil, err
	}
	if s.rust {
		if pointer, err := d.lookup(expr); err == nil {
			d.setRefType(s, array.VariablesReference, pointer)
		}
	}
	children, err := d.variables(array.VariablesReference)
	return slices.DeleteFunc(children, func(v variable) bool { return v.Name == "[raw]" }), err
}

// disconnect has the adapter kill the program.
func (d *debugger) disconnect(s *session) {
	reply, err := s.adapter.send("disconnect", map[string]any{"terminateDebuggee": true})
	if err != nil {
		return
	}
	select {
	case <-reply:
	case <-s.adapter.closed:
	case <-time.After(3 * time.Second):
	}
}
