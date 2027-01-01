package main

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// The processor itself counts mispredicted branches and loads that its caches
// didn't have. It interrupts the program after every so many of them, and tells
// which instruction it was.

// misses are those of a function or a line itself, with the library functions
// that it called. They are estimated from samples.
type misses struct {
	// For a line, the branches and loads are only rough: the processor prefers
	// some instructions when it picks one.
	Branches     float64 `json:"branches"`
	Mispredicted float64 `json:"mispredicted"`
	LostMs       float64 `json:"lostMs"` // roughly, for the mispredicted branches
	Loads        float64 `json:"loads"`  // 0 if the processor can't tell, as with L1
	L1           float64 `json:"l1"`     // loads that the fastest cache didn't have
	Memory       float64 `json:"memory"` // loads that no cache had

	// Whether there are enough to make the program slower
	BranchesMatter bool `json:"branchesMatter,omitempty"`
	MemoryMatters  bool `json:"memoryMatters,omitempty"`

	samples [missEvents]int
}

type missCounts struct {
	functions, lines map[sourceLine]*misses
}

const (
	eventBranches = iota
	eventMispredicted
	eventMemory
	eventLoads
	eventL1
	missEvents
)

const (
	// What a processor loses for a mispredicted branch, in cycles. It is 15 to
	// 20 for most of them.
	mispredictedCycles = 17
	// About how long a load from memory takes. Several can happen at once.
	memoryTime = 80 * time.Nanosecond

	missRate      = 400     // samples per second, for each thread and event
	missStackSize = 8 << 10 // that is enough to get out of library functions
	// With fewer samples a rate is only a guess.
	enoughMisses = 20
	// The part of the program's time that misses must cost to be shown in the code
	missesMatter = 0.03
)

// counterEvent is a type and config of perf_event_attr.
type counterEvent struct {
	kind   uint32
	config uint64
}

// missEventsOfCPU returns the events by their index. What is missing has the
// type -1.
func missEventsOfCPU() [missEvents]counterEvent {
	const hardware, raw, missing = 0, 4, ^uint32(0)
	events := [missEvents]counterEvent{
		eventBranches:     {hardware, 4},
		eventMispredicted: {hardware, 5},
		eventMemory:       {hardware, 3}, // cache-misses, which are of the last cache
		eventLoads:        {missing, 0},
		eventL1:           {missing, 0},
	}
	// The ones of Intel are only for loads, and name the exact instruction.
	name, _ := os.ReadFile("/sys/bus/event_source/devices/cpu/caps/pmu_name")
	if slices.Contains([]string{"haswell", "broadwell", "skylake", "icelake", "sapphire_rapids"}, strings.TrimSpace(string(name))) {
		events[eventMemory] = counterEvent{raw, 0x20d1} // MEM_LOAD_RETIRED.L3_MISS
		events[eventLoads] = counterEvent{raw, 0x81d0}  // MEM_INST_RETIRED.ALL_LOADS
		events[eventL1] = counterEvent{raw, 0x08d1}     // MEM_LOAD_RETIRED.L1_MISS
	}
	return events
}

// missSampler samples several events. Those of one processor share a ring.
type missSampler struct {
	rings  []ring
	record [1 << 16]byte
	opened []openedEvent
	byID   map[uint64]int // the event for the id in a sample
}

type openedEvent struct {
	fd, event int // missEvents is for the cycles, which are only counted
}

var errNoCounters = errors.New("the processor doesn't count them, or this is a virtual machine")

func (s *missSampler) open(pid int) error {
	cpus, err := onlineCPUs()
	if err != nil {
		return err
	}
	s.byID = map[uint64]int{}
	known := missEventsOfCPU()
	events := append(known[:], counterEvent{0, 0}) // and the cycles
	little := binary.LittleEndian
	for _, cpu := range cpus {
		output := -1
		for event, e := range events {
			if e.kind == ^uint32(0) {
				continue
			}
			attributes := make([]byte, 112)
			little.PutUint32(attributes[0:], e.kind)
			little.PutUint32(attributes[4:], uint32(len(attributes)))
			little.PutUint64(attributes[8:], e.config)
			little.PutUint64(attributes[32:], 1|2)      // PERF_FORMAT_TOTAL_TIME_ENABLED and _RUNNING
			flags := uint64(1<<1 | 1<<5 | 1<<6 | 1<<35) // inherit, exclude_kernel, exclude_hv, inherit_thread
			precise := 0
			if event < missEvents {
				little.PutUint64(attributes[16:], missRate)
				// PERF_SAMPLE_PERIOD, _REGS_USER, _STACK_USER, _IDENTIFIER
				little.PutUint64(attributes[24:], 1<<8|1<<12|1<<13|1<<16)
				little.PutUint64(attributes[80:], perfRegisterMask)
				little.PutUint32(attributes[88:], missStackSize)
				flags |= 1 << 10 // freq
				precise = 2
			}
			// How exactly the instruction is known: as well as possible.
			var fd uintptr
			errno := syscall.Errno(1)
			for ; precise >= 0 && errno != 0; precise-- {
				little.PutUint64(attributes[40:], flags|uint64(precise)<<15)
				fd, _, errno = syscall.Syscall6(syscall.SYS_PERF_EVENT_OPEN, uintptr(unsafe.Pointer(&attributes[0])),
					uintptr(pid), uintptr(cpu), ^uintptr(0), 8 /* close on exec */, 0)
			}
			switch {
			case errno == syscall.ENOENT || errno == syscall.EOPNOTSUPP || errno == syscall.ENODEV || errno == syscall.EINVAL:
				return errNoCounters
			case errno != 0:
				return errno
			}
			s.opened = append(s.opened, openedEvent{int(fd), event})
			if event == missEvents {
				continue
			}
			const setOutput, getID = 0x2405, 0x80082407 // PERF_EVENT_IOC_SET_OUTPUT and _ID
			if output < 0 {
				memory, err := syscall.Mmap(int(fd), 0, os.Getpagesize()+ringSize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
				if err != nil {
					return err
				}
				output = int(fd)
				s.rings = append(s.rings, ring{int(fd), memory})
			} else if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, setOutput, uintptr(output)); errno != 0 {
				return errno
			}
			var id uint64
			if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, getID, uintptr(unsafe.Pointer(&id))); errno != 0 {
				return errno
			}
			s.byID[id] = event
		}
	}
	return nil
}

func (s *missSampler) close() {
	for _, r := range s.rings {
		syscall.Munmap(r.memory)
	}
	for _, e := range s.opened {
		syscall.Close(e.fd)
	}
	s.rings, s.opened = nil, nil
}

// read passes on the samples that have arrived, with how many events each one
// stands for.
func (s *missSampler) read(each func(event int, count uint64, one *sample)) {
	var one sample
	little := binary.LittleEndian
	for _, r := range s.rings {
		r.read(&s.record, func(kind uint32, body []byte) {
			if kind != recordSample || len(body) < 16 {
				return
			}
			if event, ok := s.byID[little.Uint64(body)]; ok && one.parse(body[16:]) {
				each(event, little.Uint64(body[8:]), &one)
			}
		})
	}
}

// totals returns how often each event happened, once the program has ended.
func (s *missSampler) totals() (totals [missEvents + 1]float64) {
	// If there are too few counters, events take turns. The time in which an
	// event could count is that of the threads on all processors, and the time in
	// which it did is only for its own one.
	var enabled, running [missEvents + 1]float64
	for _, e := range s.opened {
		data := make([]byte, 24) // the count and both times
		if n, err := syscall.Read(e.fd, data); err != nil || n != len(data) {
			continue
		}
		totals[e.event] += float64(binary.LittleEndian.Uint64(data))
		enabled[e.event] = max(enabled[e.event], float64(binary.LittleEndian.Uint64(data[8:])))
		running[e.event] += float64(binary.LittleEndian.Uint64(data[16:]))
	}
	for event := range totals {
		if running[event] > 0 {
			totals[event] *= max(1, enabled[event]/running[event])
		}
	}
	return totals
}

// measureMisses runs the program that was timed once more.
func (d *debugger) measureMisses(ctx context.Context, program string, how launchOptions, input string, ended syscall.WaitStatus, progress *progress) (*missCounts, error) {
	cmd := how.command(program)
	cmd.Stdin = strings.NewReader(input)
	s := &missSampler{}
	defer s.close()
	if err := startMeasured(cmd, s.open); err != nil {
		return nil, err
	}
	u := newUnwinder()
	defer u.close()
	if u.attach(cmd.Process.Pid) == nil {
		u.load()
	}
	over, done := make(chan struct{}), make(chan struct{})
	defer close(done)
	go progress.watch(cmd.Process.Pid, done)
	stacks := [missEvents]*stackCounter{}
	for i := range stacks {
		stacks[i] = newStackCounter()
	}
	readRun(ctx, cmd, func() {
		s.read(func(event int, count uint64, one *sample) {
			c := stacks[event]
			c.add(u.stack(one, c.buffer[:0]), time.Duration(count)) // not a time, but it is added up in the same way
		})
	}, over)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	status := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if status.ExitStatus() != ended.ExitStatus() || status.Signaled() != ended.Signaled() {
		return nil, errors.New("that run ended differently: " + cmd.ProcessState.String())
	}
	cpu := cmd.ProcessState.UserTime()
	progress.took = (cpu + cmd.ProcessState.SystemTime()).Seconds()
	return addMisses(u, d.folder, stacks, s.totals(), cpu), nil
}

// addMisses adds up the samples for every function and line in the folder. The
// last one of the totals is the cycles.
func addMisses(u *unwinder, folder string, stacks [missEvents]*stackCounter, totals [missEvents + 1]float64, cpu time.Duration) *missCounts {
	var addresses []uint64
	decoded := [missEvents]map[string][]uint64{}
	for event, c := range stacks {
		decoded[event] = map[string][]uint64{}
		for key := range c.counts {
			stack := stackOfKey(key)
			decoded[event][key] = stack
			addresses = append(addresses, stack...)
		}
	}
	places := findPlaces(u, folder, addresses)
	result := &missCounts{map[sourceLine]*misses{}, map[sourceLine]*misses{}}
	add := func(to map[sourceLine]*misses, k sourceLine, event int, count float64, samples int) {
		m := to[k]
		if m == nil {
			m = &misses{}
			to[k] = m
		}
		*[]*float64{&m.Branches, &m.Mispredicted, &m.Memory, &m.Loads, &m.L1}[event] += count
		m.samples[event] += samples
	}
	for event, c := range stacks {
		// The samples only tell where the events were, the total is exact.
		scale := totals[event] / max(1, float64(c.total.time))
		for key, count := range c.counts {
			if at, ok := places.innermost(decoded[event][key]); ok {
				n := float64(count.time) * scale
				add(result.lines, sourceLine{at.Path, at.At}, event, n, count.samples)
				if at.Name != "" {
					add(result.functions, sourceLine{at.Path, at.Line}, event, n, count.samples)
				}
			}
		}
	}
	perMs := totals[missEvents] / max(0.001, cpu.Seconds()*1000) // cycles
	for _, list := range []map[sourceLine]*misses{result.functions, result.lines} {
		for _, m := range list {
			if perMs > 0 {
				m.LostMs = m.Mispredicted * mispredictedCycles / perMs
			}
			all := cpu.Seconds() * 1000
			m.BranchesMatter = m.samples[eventMispredicted] >= enoughMisses && m.LostMs >= missesMatter*all
			m.MemoryMatters = m.samples[eventMemory] >= enoughMisses && m.Memory*memoryTime.Seconds()*1000 >= missesMatter*all
		}
	}
	return result
}
