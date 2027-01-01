package main

import (
	"cmp"
	"encoding/binary"
	"errors"
	"math"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"time"
)

// What every thread did over time. It comes from the run that measures the
// waits: samples say which line was running, and the kernel says when a thread
// was on which core.

const (
	timeBuckets = 1200    // in the picture, from the beginning to the end
	mostThreads = 64      // in the picture, those with the most work
	mostColors  = 8       // more are hard to tell apart
	mostChanges = 1 << 22 // of threads starting and stopping to run
)

// selection is a part of the run. Without a thread or core it is for all.
type selection struct {
	thread, core int // or -1
	from, to     time.Duration
}

var everything = selection{-1, -1, 0, math.MaxInt64}

// threadShare is the part of a line's time that one thread spent there.
type threadShare struct {
	Thread int     `json:"thread"`
	Part   float64 `json:"part"`
}

// threadEvent is something that the kernel tells about a thread.
type threadEvent struct {
	at   uint64 // in ns, by the clock of waits.c
	tid  uint32
	cpu  int32
	kind byte
}

const (
	threadBegan = iota // sorted like this if they are at the same time
	threadRuns
	threadStops
	threadPreempted // it stopped only because another one needed the core
	threadEnded
)

type threadSample struct {
	at     uint64
	tid    uint32
	cpu    int32
	thread int32 // set by newThreadRecord
	stack  int32
}

// threadRecorder collects the events and samples while the program runs.
type threadRecorder struct {
	sampler
	u        *unwinder
	events   []threadEvent
	samples  []threadSample
	names    map[uint32]string
	stackIDs map[string]int32
	stacks   [][]uint64
	full     uint64 // when there were too many events, or 0
	counter  *stackCounter
}

func newThreadRecorder() *threadRecorder {
	r := &threadRecorder{u: newUnwinder(), names: map[uint32]string{}, stackIDs: map[string]int32{}, counter: newStackCounter()}
	r.timeline = true
	return r
}

func (r *threadRecorder) start(pid int) error {
	if err := r.open(pid); err != nil {
		return err
	}
	if r.u.attach(pid) == nil {
		r.u.load()
	}
	return nil
}

func (r *threadRecorder) close() {
	r.sampler.close()
	r.u.close()
}

func (r *threadRecorder) read() {
	little := binary.LittleEndian
	var one sample
	event := func(kind byte, id []byte) { // id: pid, tid, time, processor
		if e := (threadEvent{little.Uint64(id[8:]), little.Uint32(id[4:]), int32(little.Uint32(id[16:])), kind}); len(r.events) < mostChanges {
			r.events = append(r.events, e)
		} else if r.full == 0 {
			r.full = e.at
		}
	}
	const idSize = 24
	for _, ring := range r.rings {
		ring.readMisc(&r.record, func(kind uint32, misc uint16, body []byte) {
			if len(body) < idSize {
				return
			}
			id := body[len(body)-idSize:]
			switch kind {
			case recordFork, recordExit: // pid, parent pid, tid, parent tid, time
				if little.Uint32(body) != little.Uint32(body[4:]) {
					if kind == recordFork {
						return // another program
					}
				}
				e := slices.Clone(id)
				copy(e[4:8], body[8:12])
				if kind == recordFork {
					event(threadBegan, e)
				} else {
					event(threadEnded, e)
				}
			case recordName: // pid, tid, name
				name := body[8 : len(body)-idSize]
				if i := slices.Index(name, 0); i >= 0 {
					name = name[:i]
				}
				r.names[little.Uint32(body[4:])] = string(name)
			case recordSwitch:
				const out, preempted = 1 << 13, 1 << 14
				switch {
				case misc&out == 0:
					event(threadRuns, id)
				case misc&preempted != 0:
					event(threadPreempted, id)
				default:
					event(threadStops, id)
				}
			case recordSample: // pid, tid, time, processor, registers and stack
				s := threadSample{at: little.Uint64(body[8:]), tid: little.Uint32(body[4:]), cpu: int32(little.Uint32(body[16:]))}
				if !one.parse(body[idSize:]) {
					return
				}
				c := r.counter
				clear(c.counts)
				c.add(r.u.stack(&one, c.buffer[:0]), 0)
				stack, ok := r.stackIDs[string(c.key)]
				if !ok {
					stack = int32(len(r.stacks))
					r.stackIDs[string(c.key)] = stack
					r.stacks = append(r.stacks, stackOfKey(string(c.key)))
				}
				s.stack = stack
				r.samples = append(r.samples, s)
			}
		})
	}
}

// recordedThread is one thread of the program. Times are since the start.
type recordedThread struct {
	tid           uint32
	name          string
	began, ended  time.Duration
	finished      time.Duration // the last time that it did something for the user's code
	busy, locked  time.Duration
	runs, waiting []interval // on a core, and ready while another thread had it
	locks         []interval
}

type interval struct {
	from, to time.Duration
	cpu      int32
}

// threadRecord is the whole run.
type threadRecord struct {
	began     time.Time // of the profile
	start     uint64
	length    time.Duration
	threads   []*recordedThread // as they started
	samples   []threadSample
	cpus      []int
	stacks    [][]uint64
	places    *codePlaces
	inside    func(uint64, bool) bool // whether an address allocates
	waitStack map[uint32]recordedStack
	waits     []waitEvent // their thread is the index in threads
	waitPlace *codePlaces
	wall      time.Duration

	mu    sync.Mutex // for what follows, and the places
	whole *profile
	last  *profile // for lastFor
	which selection
}

var errNoThreads = errors.New("the kernel told nothing about them")

// newThreadRecord puts the threads together from what was recorded. The waits
// are changed to have the indexes of the threads. ending is when the program was
// about to end: it stays like that until agd has read its memory.
func newThreadRecord(r *threadRecorder, folder string, pid int, ending uint64, waits []waitEvent, stacks map[uint32]recordedStack, waitPlaces *codePlaces) (*threadRecord, error) {
	slices.SortStableFunc(r.events, func(a, b threadEvent) int {
		return cmp.Or(cmp.Compare(a.at, b.at), cmp.Compare(a.kind, b.kind))
	})
	r.events = slices.DeleteFunc(r.events, func(e threadEvent) bool { return e.at > ending })
	if len(r.events) == 0 {
		return nil, errNoThreads
	}
	cpus, err := onlineCPUs()
	if err != nil {
		return nil, err
	}
	t := &threadRecord{start: r.events[0].at, cpus: cpus, stacks: r.stacks, waitStack: stacks, waitPlace: waitPlaces}
	since := func(at uint64) time.Duration { return time.Duration(max(at, t.start) - t.start) }
	t.length = since(r.events[len(r.events)-1].at)
	if r.full != 0 {
		t.length = since(r.full)
	}

	byTID := map[uint32][]int{} // the kernel can use a number again
	thread := func(tid uint32, at time.Duration, isNew bool) *recordedThread {
		if list := byTID[tid]; len(list) > 0 && !isNew {
			return t.threads[list[len(list)-1]]
		}
		one := &recordedThread{tid: tid, name: r.names[tid], began: at, ended: t.length}
		byTID[tid] = append(byTID[tid], len(t.threads))
		t.threads = append(t.threads, one)
		return one
	}
	type state struct {
		since   time.Duration
		cpu     int32
		running bool
		ready   bool
	}
	states := map[*recordedThread]*state{}
	stop := func(one *recordedThread, s *state, at time.Duration) {
		if s.running && at > s.since {
			one.runs = append(one.runs, interval{s.since, at, s.cpu})
			one.busy += at - s.since
		} else if s.ready && at > s.since {
			one.waiting = append(one.waiting, interval{s.since, at, s.cpu})
		}
		s.running, s.ready = false, false
	}
	for _, e := range r.events {
		at := since(e.at)
		one := thread(e.tid, at, e.kind == threadBegan)
		s := states[one]
		if s == nil {
			s = &state{}
			states[one] = s
		}
		if e.kind == threadEnded {
			one.ended = at
			continue // it still runs for a moment to clean up
		}
		if at > one.ended {
			at = one.ended
		}
		stop(one, s, at)
		s.since, s.cpu = at, e.cpu
		s.running, s.ready = e.kind == threadRuns, e.kind == threadPreempted
	}
	for one, s := range states {
		stop(one, s, max(s.since, one.ended))
	}

	indexAt := func(tid uint32, at time.Duration) int32 {
		list := byTID[tid]
		for _, i := range slices.Backward(list) {
			if t.threads[i].began <= at {
				return int32(i)
			}
		}
		if len(list) > 0 {
			return int32(list[0])
		}
		return -1
	}
	for _, s := range r.samples {
		if at := since(s.at); at <= t.length {
			if s.thread = indexAt(s.tid, at); s.thread >= 0 {
				t.samples = append(t.samples, s)
			}
		}
	}
	slices.SortStableFunc(t.samples, func(a, b threadSample) int { return cmp.Compare(a.at, b.at) })

	var addresses []uint64
	for _, stack := range r.stacks {
		addresses = append(addresses, stack...)
	}
	t.places = findPlaces(r.u, folder, addresses)
	t.inside = t.places.allocating()

	isLock := map[uint32]bool{}
	for i := range waits {
		e := &waits[i]
		index := indexAt(e.thread, since(e.start))
		if index < 0 {
			continue
		}
		e.thread = uint32(index)
		if e.kind == waitWake {
			continue
		}
		lock, ok := isLock[e.stack]
		if !ok {
			lock = waitPlaces.waitReason(stacks[e.stack].callers, e.kind) == forLock
			isLock[e.stack] = lock
		}
		one := t.threads[index]
		if from, to := since(e.start), min(since(e.end), one.ended); lock && to > from {
			one.locks = append(one.locks, interval{from: from, to: to})
			one.locked += to - from
		}
	}
	t.waits = waits

	// Threads of a pool stay there until the program ends. So what counts is
	// the last time that one ran code of the user.
	last := map[int32]time.Duration{}
	for _, s := range t.samples {
		if _, ok := t.places.innermost(t.stacks[s.stack]); ok {
			last[s.thread] = since(s.at)
		}
	}
	for i, one := range t.threads {
		if len(one.runs) == 0 {
			one.finished = one.ended
			continue
		}
		one.finished = one.runs[len(one.runs)-1].to
		if at, ok := last[int32(i)]; ok {
			// It went on until it stopped running, except for the last sample of
			// a thread that did other things after that.
			for _, run := range one.runs {
				if run.from <= at && at <= run.to {
					one.finished = run.to
				}
			}
		}
		if _, ok := last[int32(i)]; !ok && t.length-one.ended < 2*time.Millisecond && one.tid != uint32(pid) {
			// It never did, and only ended with the program. So not the moment
			// when it was woken up for that.
			longest := slices.MaxFunc(one.runs, func(a, b interval) int { return cmp.Compare(a.to-a.from, b.to-b.from) })
			one.finished = longest.to
		}
		switch {
		case one.tid == uint32(pid):
			one.name = "main"
		case one.name == "":
			one.name = "thread " + strconv.Itoa(i+1)
		}
	}
	return t, nil
}

// profile returns what a part of the run did.
func (t *threadRecord) profile(s selection) *profile {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s == everything && t.whole != nil {
		return t.whole
	}
	if t.last != nil && t.which == s {
		return t.last
	}
	c := newStackCounter()
	tallies := map[int32]tally{}
	threads := map[[2]int32]int{} // samples by stack and thread
	for _, one := range t.samples {
		if at := time.Duration(one.at - t.start); s.has(int(one.thread), int(one.cpu)) && s.from <= at && at <= s.to {
			tallies[one.stack] = tallies[one.stack].plus(tally{1, samplePeriod})
			threads[[2]int32{one.stack, one.thread}]++
		}
	}
	for stack, count := range tallies {
		key := make([]byte, 0, 8*len(t.stacks[stack]))
		for _, address := range t.stacks[stack] {
			key = binary.LittleEndian.AppendUint64(key, address)
		}
		c.counts[string(key)] = count
		c.total = c.total.plus(count)
	}
	p := c.profileWith(t.places, t.inside, 1)
	p.began, p.samples, p.ms, p.threads = t.began, c.total.samples, c.total.time.Seconds()*1000, true
	if s.core < 0 { // a thread that waits is on no core
		p.counts.waits = addWaits(t.waitPlace, t.waitStack, t.waits, min(t.wall, s.to-s.from), t.within(s))
	}

	byLine := map[sourceLine]map[int32]int{}
	add := func(k sourceLine, thread int32, n int) {
		if byLine[k] == nil {
			byLine[k] = map[int32]int{}
		}
		byLine[k][thread] += n
	}
	for k, n := range threads {
		seen := map[sourceLine]bool{} // a function can begin on a line that runs
		visit := func(line sourceLine) {
			if !seen[line] {
				seen[line] = true
				add(line, k[1], n)
			}
		}
		t.places.visit(t.stacks[k[0]], func(_ int, line sourceLine, _ string) { visit(line) }, func(_ int, line sourceLine, _ bool) { visit(line) })
	}
	p.shares = map[sourceLine][]threadShare{}
	for line, counts := range byLine {
		all := 0
		for _, n := range counts {
			all += n
		}
		for thread, n := range counts {
			p.shares[line] = append(p.shares[line], threadShare{int(thread), float64(n) / float64(all)})
		}
		slices.SortFunc(p.shares[line], func(a, b threadShare) int { return cmp.Compare(a.Thread, b.Thread) })
	}
	if s == everything {
		t.whole = p
	} else {
		t.last, t.which = p, s
	}
	return p
}

func (s selection) has(thread, core int) bool {
	return (s.thread < 0 || s.thread == thread) && (s.core < 0 || s.core == core)
}

// within returns how much of a wait is in the selection.
func (t *threadRecord) within(s selection) func(thread uint32, from, to uint64) time.Duration {
	return func(thread uint32, from, to uint64) time.Duration {
		if s.thread >= 0 && s.thread != int(thread) {
			return 0
		}
		begin := time.Duration(max(from, t.start) - t.start)
		end := time.Duration(max(to, t.start) - t.start)
		return max(0, min(end, s.to)-max(begin, s.from))
	}
}

// at returns the line in the folder that a thread or core ran at a time, or the
// nearest one.
func (t *threadRecord) at(s selection, when time.Duration) (codeCaller, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var best codeCaller
	nearest := time.Duration(math.MaxInt64)
	for _, one := range t.samples {
		away := (time.Duration(one.at-t.start) - when).Abs()
		if !s.has(int(one.thread), int(one.cpu)) || away >= nearest {
			continue
		}
		if place, ok := t.places.innermost(t.stacks[one.stack]); ok {
			best, nearest = place, away
		}
	}
	return best, nearest < math.MaxInt64
}

// threadPicture is what the page draws. The parts of each bucket are 0 to 255.
type threadPicture struct {
	Ms      float64       `json:"ms"`
	Threads []drawnThread `json:"threads"`
	Hidden  int           `json:"hidden"` // threads with less work than those
	Cores   []drawnCore   `json:"cores"`
	Busy    []float64     `json:"busy"` // how many threads ran
	Gains   gains         `json:"gains"`
}

type drawnThread struct {
	Index      int     `json:"index"`
	Name       string  `json:"name"`
	Color      int     `json:"color"` // -1 if there are too many to have one each
	BeganMs    float64 `json:"beganMs"`
	EndedMs    float64 `json:"endedMs"`
	FinishedMs float64 `json:"finishedMs"`
	BusyMs     float64 `json:"busyMs"`
	LockedMs   float64 `json:"lockedMs"`
	Running    []byte  `json:"running"`
	Locked     []byte  `json:"locked"`
	Ready      []byte  `json:"ready"` // it could run, but another thread had the core
}

type drawnCore struct {
	Core       int     `json:"core"`
	BusyMs     float64 `json:"busyMs"`
	FinishedMs float64 `json:"finishedMs"`
	Running    []byte  `json:"running"`
	Colors     []int8  `json:"colors"` // of the thread that ran the most in the bucket
	Threads    []int   `json:"threads"`
}

func (t *threadRecord) picture() threadPicture {
	ms := func(d time.Duration) float64 { return d.Seconds() * 1000 }
	width := max(1, float64(t.length)/timeBuckets)
	each := func(i interval, add func(bucket int, part float64)) {
		for b := int(float64(i.from) / width); b < timeBuckets; b++ {
			from, to := max(float64(i.from), float64(b)*width), min(float64(i.to), float64(b+1)*width)
			if to <= from {
				if float64(b)*width > float64(i.to) {
					break
				}
				continue
			}
			add(b, (to-from)/width)
		}
	}
	sum := func(list []interval) []float64 {
		parts := make([]float64, timeBuckets)
		for _, i := range list {
			each(i, func(b int, part float64) { parts[b] += part })
		}
		return parts
	}
	bytes := func(parts []float64) []byte {
		result := make([]byte, len(parts))
		for i, part := range parts {
			result[i] = byte(math.Ceil(255 * min(1, part)))
		}
		return result
	}

	p := threadPicture{Ms: ms(t.length), Gains: t.gains(runtime.NumCPU()), Threads: []drawnThread{}, Cores: []drawnCore{}, Busy: make([]float64, timeBuckets)}
	order := make([]int, len(t.threads))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return cmp.Compare(t.threads[b].busy, t.threads[a].busy) })
	// main is always there, and the colors are for those with the most work.
	shown := slices.Clone(order[:min(mostThreads, len(order))])
	colored := slices.Clone(order[:min(mostColors, len(order))])
	slices.Sort(shown)
	slices.Sort(colored)
	p.Hidden = len(t.threads) - len(shown)
	cores := map[int][]map[int]float64{}
	finished := map[int]time.Duration{}
	for i, one := range t.threads {
		running := sum(one.runs)
		for b, part := range running {
			p.Busy[b] += part
		}
		for _, run := range one.runs {
			if run.from < one.finished { // after that it is only woken up to end
				finished[int(run.cpu)] = max(finished[int(run.cpu)], min(run.to, one.finished))
			}
			buckets := cores[int(run.cpu)]
			if buckets == nil {
				buckets = make([]map[int]float64, timeBuckets)
				cores[int(run.cpu)] = buckets
			}
			each(run, func(b int, part float64) {
				if buckets[b] == nil {
					buckets[b] = map[int]float64{}
				}
				buckets[b][i] += part
			})
		}
		if _, ok := slices.BinarySearch(shown, i); ok {
			p.Threads = append(p.Threads, drawnThread{
				Index: i, Name: one.name, Color: slices.Index(colored, i), BeganMs: ms(one.began), EndedMs: ms(one.ended),
				FinishedMs: ms(one.finished), BusyMs: ms(one.busy), LockedMs: ms(one.locked),
				Running: bytes(running), Locked: bytes(sum(one.locks)), Ready: bytes(sum(one.waiting)),
			})
		}
	}
	for _, cpu := range t.cpus {
		c := drawnCore{Core: cpu, Colors: make([]int8, timeBuckets), Threads: make([]int, timeBuckets)}
		parts := make([]float64, timeBuckets)
		for b, threads := range cores[cpu] {
			most := 0.0
			for i, part := range threads {
				parts[b] += part
				if part > most || part == most && i < c.Threads[b] {
					most, c.Threads[b], c.Colors[b] = part, i, int8(slices.Index(colored, i))
				}
			}
			c.BusyMs += parts[b] * width / 1e6
		}
		c.Running, c.FinishedMs = bytes(parts), ms(finished[cpu])
		p.Cores = append(p.Cores, c)
	}
	return p
}

// threadRecord returns the one of the last profile, or nil.
func (d *debugger) threadRecord() *threadRecord {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.profile == nil {
		return nil
	}
	return d.profile.counts.threads
}

func (d *debugger) threadPicture() threadPicture {
	if t := d.threadRecord(); t != nil {
		return t.picture()
	}
	return threadPicture{Threads: []drawnThread{}}
}

// selectedProfile returns the last profile, or that of a part of the run.
func (d *debugger) selectedProfile(part []selection) *profile {
	d.mu.Lock()
	p := d.profile
	d.mu.Unlock()
	if p == nil || len(part) == 0 || part[0] == everything || p.counts.threads == nil {
		return p
	}
	return p.counts.threads.profile(part[0])
}

// lineAt is for a click into the picture.
func (d *debugger) lineAt(root *os.Root, s selection, when time.Duration) (codeCaller, error) {
	if t := d.threadRecord(); t != nil {
		if place, ok := t.at(s, when); ok {
			moved := movedFunctions{root: root, profile: &profile{began: t.began}, files: map[string][]string{}}
			return moved.now(place), nil
		}
	}
	return codeCaller{}, os.ErrNotExist
}

// selectionOf reads thread, core, from and to, in ms. All are optional.
func selectionOf(query url.Values) selection {
	s := everything
	if n, err := strconv.Atoi(query.Get("thread")); err == nil && n >= 0 {
		s.thread = n
	}
	if n, err := strconv.Atoi(query.Get("core")); err == nil && n >= 0 {
		s.core = n
	}
	if from, err := strconv.ParseFloat(query.Get("from"), 64); err == nil && from > 0 && from < 1e12 {
		s.from = time.Duration(from * 1e6)
	}
	if to, err := strconv.ParseFloat(query.Get("to"), 64); err == nil && to >= 0 && to < 1e12 {
		s.to = time.Duration(to * 1e6)
	}
	return s
}
