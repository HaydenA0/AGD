package main

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/binary"
	"slices"
	"strings"
	"syscall"
	"time"
)

//go:embed tracker/waits.c
var waitsSource []byte

// waits is how long threads waited in a function or on a line, with all that it
// called. Every thread counts, so it can be more than the program took.
type waits struct {
	Ms        float64      `json:"ms"`
	Count     int          `json:"count"`
	Threads   int          `json:"threads"`
	For       string       `json:"for"`                 // what it mostly waited for, see waitReasons
	Shown     bool         `json:"shown"`               // if it was long enough to matter
	Holders   []lockHolder `json:"holders,omitempty"`   // who had the lock meanwhile, the longest first
	Wakers    []lockHolder `json:"wakers,omitempty"`    // who ended the waits that were not for a lock
	BlockedMs float64      `json:"blockedMs,omitempty"` // how long others waited for locks that this function had
}

// lockHolder is where a thread was when it let others go on.
type lockHolder struct {
	codeCaller
	Ms      float64 `json:"ms"`
	Percent float64 `json:"percent"` // of the time that was waited for a lock, or not for one
}

// waitingPlace is a line where threads waited.
type waitingPlace struct {
	codeCaller
	waits
}

type waitTimes struct {
	functions, lines map[sourceLine]waits
	until            time.Duration  // since the start, if there were too many to write all down, or 0
	places           []waitingPlace // the innermost lines: first those with locks, and the longest first
}

// waitEvent is an entry in the table of waits.c.
type waitEvent struct {
	start, end, address uint64
	stack, thread       uint32
	kind                byte
}

// The kinds of waits.c
const (
	waitNone = iota
	waitWake
	waitFutex
	waitMutex
	waitCondition
	waitJoin
	waitSleep
	waitRWLock
	waitOther
)

const forLock = "a lock"

// waitReasons tells by a function of the standard library, or of parking_lot,
// what a thread waits for that uses a futex. The functions are looked for from
// the innermost one, up to the user's code.
var waitReasons = map[string]string{
	"lock_contended": forLock, "read_contended": forLock, "write_contended": forLock,
	"lock_slow": forLock, "lock_shared_slow": forLock, "lock_exclusive_slow": forLock, "lock_upgradable_slow": forLock, "wait_for_readers": forLock,
	"recv": "a message", "recv_timeout": "a message", "recv_deadline": "a message",
	"send":                  "space in a channel",
	"wait_optional_timeout": "a signal", "wait_until_internal": "a signal",
	"scope": "a thread", "join": "a thread",
	"park": "being unparked", "park_timeout": "being unparked",
}

// measureWaits runs the program once more, with a library that writes down when
// threads wait for each other. It is the program that was timed.
func (d *debugger) measureWaits(ctx context.Context, program string, how launchOptions, input string, ended syscall.WaitStatus, progress *progress) (*waitTimes, *threadRecord, error) {
	library, err := buildLibrary("waits", slices.Concat(stacksSource, waitsSource), "-lgcc_s", "-ldl")
	if err != nil {
		return nil, nil, err
	}
	cmd := how.preloaded(program, library)
	cmd.Stdin = strings.NewReader(input)
	u := newUnwinder()
	defer u.close()
	var stacks map[uint32]recordedStack
	var events []waitEvent
	var wall, until time.Duration
	recorder := newThreadRecorder()
	defer recorder.close()
	stop, stopped := make(chan struct{}), make(chan struct{})
	pid, ending := 0, uint64(0)
	var recordErr error
	started := func(id int) {
		pid, recordErr = id, recorder.start(id)
		go func() {
			defer close(stopped)
			if recordErr != nil {
				return
			}
			tick := time.NewTicker(time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-tick.C:
					recorder.read()
				case <-stop:
					recorder.read()
					return
				}
			}
		}()
	}
	err = countingRun(ctx, cmd, ended, progress, u, started, func() (err error) {
		ending = monotonic()
		if events, wall, until, err = readWaits(u, library); err == nil {
			stacks, err = readStacks(u, library)
		}
		return err
	})
	close(stop)
	if pid != 0 {
		<-stopped
	}
	if err != nil {
		return nil, nil, err
	}
	var addresses []uint64
	for _, s := range stacks {
		addresses = append(addresses, s.callers...)
	}
	u.complete = true // the program is gone
	if until > 0 {
		wall = until
	}
	places := findPlaces(u, d.folder, addresses)
	var threads *threadRecord
	if recordErr == nil {
		recorder.u.complete = true
		if threads, recordErr = newThreadRecord(recorder, d.folder, pid, ending, events, stacks, places); recordErr == nil {
			threads.wall = wall
		}
	}
	result := addWaits(places, stacks, events, wall, nil)
	result.until = until
	return result, threads, nil
}

// readWaits returns the events, and how long the program has run. until is set
// if the table was full before that.
func readWaits(u *unwinder, library string) (events []waitEvent, wall, until time.Duration, err error) {
	address, err := u.exported(library, "agd_waits")
	if err != nil {
		return nil, 0, 0, err
	}
	const most, size = 1 << 22, 32
	little := binary.LittleEndian
	header := make([]byte, 24)
	if _, err := u.memory.ReadAt(header, int64(address)); err != nil {
		return nil, 0, 0, err
	}
	used, began := little.Uint64(header[8:]), little.Uint64(header[16:])
	full := used > most
	used = min(used, most)
	data := make([]byte, used*size)
	if used > 0 {
		if _, err := u.memory.ReadAt(data, int64(little.Uint64(header))); err != nil {
			return nil, 0, 0, err
		}
	}
	now := monotonic()
	events = make([]waitEvent, 0, used)
	last := uint64(0)
	for ; len(data) > 0; data = data[size:] {
		kind := little.Uint32(data[28:])
		e := waitEvent{little.Uint64(data), little.Uint64(data[8:]), little.Uint64(data[16:]), little.Uint32(data[24:]), kind >> 8, byte(kind)}
		if e.kind == waitNone {
			continue
		}
		last = max(last, e.start)
		if e.end == 0 {
			e.end = max(now, e.start)
		}
		events = append(events, e)
	}
	if full {
		until = time.Duration(last - began)
	}
	return events, time.Duration(now - began), until, nil
}

// addWaits adds up the events for every function and line in the folder. within
// returns how much of the time of a thread counts, or is nil for all of it.
func addWaits(places *codePlaces, stacks map[uint32]recordedStack, events []waitEvent, wall time.Duration, within func(thread uint32, from, to uint64) time.Duration) *waitTimes {
	if within == nil {
		within = func(_ uint32, from, to uint64) time.Duration { return time.Duration(to - from) }
	}
	type origin struct {
		reason string
		in     codeCaller // the innermost place in the folder
		ok     bool
	}
	origins := map[uint32]origin{}
	originOf := func(e waitEvent) origin {
		o, ok := origins[e.stack]
		if !ok {
			o.in, o.ok = places.innermost(stacks[e.stack].callers)
			o.reason = places.waitReason(stacks[e.stack].callers, e.kind)
			origins[e.stack] = o
		}
		return o
	}

	wakes := map[uint64][]waitEvent{} // by the address that is waited for
	for _, e := range events {
		if e.kind == waitWake {
			wakes[e.address] = append(wakes[e.address], e)
		}
	}
	byStart := func(a, b waitEvent) int { return cmp.Compare(a.start, b.start) }
	for _, list := range wakes {
		slices.SortStableFunc(list, byStart)
	}

	// The waits with the same stack are added up first.
	stackWaits := map[uint32]*waitTally{}
	blocked := map[sourceLine]time.Duration{}
	for _, e := range events {
		if e.kind == waitWake {
			continue
		}
		total := within(e.thread, e.start, e.end)
		if total == 0 && e.end > e.start {
			continue
		}
		t := stackWaits[e.stack]
		if t == nil {
			t = newWaitTally()
			stackWaits[e.stack] = t
		}
		o := originOf(e)
		t.time += total
		t.count++
		t.threads[e.thread] = true
		t.reasons[o.reason] += total
		if e.kind == waitJoin || e.kind == waitSleep {
			continue
		}
		list := wakes[e.address]
		first, _ := slices.BinarySearchFunc(list, e, byStart)
		if o.reason != forLock { // only the last one matters, the others were for other threads
			after, _ := slices.BinarySearchFunc(list, waitEvent{start: e.end}, byStart)
			if after > first {
				if by := originOf(list[after-1]); by.ok {
					t.wakers[by.in] += total
				}
			}
			continue
		}
		// Every release is the end of one holder's time. Another thread can get
		// the lock then, so there may be several until this one has it.
		from := e.start
		for i := first; i < len(list) && list[i].start < e.end; i++ {
			to := list[i].start
			if i+1 == len(list) || list[i+1].start >= e.end {
				to = e.end // and the time to wake up
			}
			if by := originOf(list[i]); by.ok {
				held := within(e.thread, from, to)
				t.holders[by.in] += held
				if by.in.Name != "" {
					blocked[sourceLine{by.in.Path, by.in.Line}] += held
				}
			}
			from = to
		}
	}

	functions, lines, own := map[sourceLine]*waitTally{}, map[sourceLine]*waitTally{}, map[codeCaller]*waitTally{}
	for stack, t := range stackWaits {
		places.visit(stacks[stack].callers, func(_ int, k sourceLine, _ string) {
			addTally(functions, k, t)
		}, func(_ int, k sourceLine, _ bool) {
			addTally(lines, k, t)
		})
		if o := origins[stack]; o.ok {
			addTally(own, o.in, t)
		}
	}
	matters := max(wall/100, time.Millisecond)
	result := &waitTimes{functions: map[sourceLine]waits{}, lines: map[sourceLine]waits{}}
	for k, t := range functions {
		result.functions[k] = t.result(matters)
	}
	for k, time := range blocked {
		w := result.functions[k]
		w.BlockedMs = time.Seconds() * 1000
		w.Shown = w.Shown || time >= matters
		result.functions[k] = w
	}
	for k, t := range lines {
		result.lines[k] = t.result(matters)
	}
	for k, t := range own {
		if w := t.result(matters); w.Shown {
			result.places = append(result.places, waitingPlace{k, w})
		}
	}
	slices.SortFunc(result.places, func(a, b waitingPlace) int {
		rank := func(w waitingPlace) int {
			if w.For == forLock {
				return 0
			}
			return 1
		}
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(b.Ms, a.Ms), cmp.Compare(a.Path, b.Path), cmp.Compare(a.At, b.At))
	})
	return result
}

type waitTally struct {
	time            time.Duration
	count           int
	threads         map[uint32]bool
	reasons         map[string]time.Duration
	holders, wakers map[codeCaller]time.Duration
}

func newWaitTally() *waitTally {
	return &waitTally{threads: map[uint32]bool{}, reasons: map[string]time.Duration{}, holders: map[codeCaller]time.Duration{}, wakers: map[codeCaller]time.Duration{}}
}

func addTally[K comparable](to map[K]*waitTally, k K, t *waitTally) {
	sum := to[k]
	if sum == nil {
		sum = newWaitTally()
		to[k] = sum
	}
	sum.time += t.time
	sum.count += t.count
	for thread := range t.threads {
		sum.threads[thread] = true
	}
	for reason, time := range t.reasons {
		sum.reasons[reason] += time
	}
	for by, time := range t.holders {
		sum.holders[by] += time
	}
	for by, time := range t.wakers {
		sum.wakers[by] += time
	}
}

func (t *waitTally) result(matters time.Duration) waits {
	w := waits{Ms: t.time.Seconds() * 1000, Count: t.count, Threads: len(t.threads), Shown: t.time >= matters}
	longest := time.Duration(-1)
	for reason, time := range t.reasons {
		if time > longest || time == longest && reason < w.For {
			longest, w.For = time, reason
		}
	}
	list := func(by map[codeCaller]time.Duration, all time.Duration) []lockHolder {
		var result []lockHolder
		for who, time := range by {
			result = append(result, lockHolder{who, time.Seconds() * 1000, 100 * float64(time) / float64(max(1, all))})
		}
		slices.SortFunc(result, func(a, b lockHolder) int {
			return cmp.Or(cmp.Compare(b.Ms, a.Ms), cmp.Compare(a.Path, b.Path), cmp.Compare(a.At, b.At), cmp.Compare(a.Line, b.Line))
		})
		const most = 3
		return result[:min(most, len(result))]
	}
	w.Holders = list(t.holders, t.reasons[forLock])
	w.Wakers = list(t.wakers, t.time-t.reasons[forLock])
	return w
}

// innermost returns the place in the folder where the stack ends. A closure
// that a thread began with has no name.
func (p *codePlaces) innermost(stack []uint64) (codeCaller, bool) {
	var result codeCaller
	for _, address := range stack {
		l := p.locations[address]
		for _, at := range p.places[l.path][l.address] {
			if result.At == 0 {
				path := p.relative(at.file)
				if path == "" || at.line == 0 {
					continue
				}
				result.Path, result.At = path, at.line
			}
			path := p.relative(at.function.file)
			if path == "" || at.function.line == 0 {
				continue
			}
			if at.function.isClosure() {
				if result.Line == 0 && path == result.Path {
					result.Line = at.function.line
				}
				continue
			}
			if path == result.Path {
				name, _, _ := strings.Cut(at.function.name, "<")
				result.Name, result.Line = name, at.function.line
			}
			return result, true
		}
	}
	return result, result.At > 0
}

// waitReason returns what a thread waits for.
func (p *codePlaces) waitReason(stack []uint64, kind byte) string {
	switch kind {
	case waitMutex, waitRWLock:
		return forLock
	case waitCondition:
		return "a signal"
	case waitJoin:
		return "a thread"
	case waitSleep:
		return "a pause"
	case waitOther:
		return "other threads"
	}
	found := "other threads"
	for _, address := range stack {
		l := p.locations[address]
		for _, at := range p.places[l.path][l.address] {
			if p.relative(at.file) != "" {
				return found
			}
			name, _, _ := strings.Cut(at.function.name, "<")
			// Channels and scopes wait by parking.
			if reason := waitReasons[name]; reason != "" && (found == "other threads" || found == "being unparked") {
				found = reason
			}
		}
	}
	return found
}
