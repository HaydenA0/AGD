package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// The sampler interrupts a program after every period of CPU time, 1,000 times
// per second or more, and records where it is, with the kernel's perf events. It needs no root:
// a user may sample their own programs, except for the time in the kernel.

const (
	// Not exactly 1 ms, so that it doesn't keep step with the program.
	samplePeriod = 1003 * time.Microsecond
	stackSize    = 32 << 10  // copied with every sample
	ringSize     = 512 << 10 // for each processor, the most that is allowed by default
)

// sample is where a thread was. The slices are only valid during the callback.
type sample struct {
	time      time.Duration // what it stands for
	registers [17]uint64    // by their DWARF numbers, 16 is the instruction pointer
	stack     []byte        // what lies above the stack pointer
}

// The order of perf's registers, as DWARF numbers. -1 is for the flags and
// segment registers.
var perfRegisters = [24]int{0, 3, 2, 1, 4, 5, 6, 7, 16, -1, -1, -1, -1, -1, -1, -1, 8, 9, 10, 11, 12, 13, 14, 15}

const perfRegisterMask = 0xff01ff // all but the flags and segment registers

type ring struct {
	fd     int
	memory []byte
}

type sampler struct {
	rings  []ring
	record [1 << 16]byte // to read one
	lost   uint64
	// Whether the program has started a thread
	threads bool

	// For many runs of a short program. With a fixed period, every run would be
	// sampled at the same moments. So each run gets a random period between
	// shortest and three times that, which reaches some moments more often than
	// others. The time of a sample makes up for that, see weight.
	shortest time.Duration // 0 to use samplePeriod

	// Whether to tell when each thread runs, and where. Only threadRecorder can
	// read that.
	timeline bool
}

// weight returns the time that a sample stands for, if it came after the
// thread had run for the time at. That is one divided by how many samples per
// second are to be expected at that moment, for all periods that are possible.
func weight(at, shortest time.Duration) time.Duration {
	longest := 3 * shortest
	spread := float64(longest - shortest)
	if at > 50*longest { // the sum below has converged
		return time.Duration(spread / math.Log(3))
	}
	// The sample can be the first, the second and so on of its run.
	expected := 0.0
	for n := max(1, (at+longest-1)/longest); n <= at/shortest; n++ {
		expected += 1 / (float64(n) * spread)
	}
	if expected == 0 { // the clock is a little behind
		return time.Duration(spread)
	}
	return time.Duration(1 / expected)
}

// startStopped starts the command and stops it before its first instruction.
// The calling goroutine must be locked to its thread, because only that thread
// can let the program go on.
func startStopped(cmd *exec.Cmd) error {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Ptrace = true
	if err := cmd.Start(); err != nil {
		return err
	}
	var status syscall.WaitStatus
	_, err := syscall.Wait4(cmd.Process.Pid, &status, 0, nil)
	if err == nil && !status.Stopped() {
		err = errors.New("the program ended before it began")
	}
	if err != nil {
		killStopped(cmd)
	}
	return err
}

func killStopped(cmd *exec.Cmd) {
	syscall.Kill(cmd.Process.Pid, syscall.SIGKILL)
	cmd.Wait()
}

// startMeasured starts the command, and lets open begin to measure it before its
// first instruction.
func startMeasured(cmd *exec.Cmd, open func(pid int) error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := startStopped(cmd); err != nil {
		return err
	}
	err := open(cmd.Process.Pid)
	if err == nil {
		err = syscall.PtraceDetach(cmd.Process.Pid)
	}
	if err != nil {
		killStopped(cmd)
	}
	return err
}

// startSampled starts the command and samples it from its first instruction.
// shortest is for repeated runs, see sampler, or 0.
func startSampled(cmd *exec.Cmd, shortest time.Duration) (*sampler, error) {
	s := &sampler{shortest: shortest}
	if err := startMeasured(cmd, s.open); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

// fixAddresses makes the programs that this thread starts have the same
// addresses in every run, until restore is called.
func fixAddresses() (restore func(), err error) {
	const noRandomize = 0x0040000
	old, _, errno := syscall.Syscall(syscall.SYS_PERSONALITY, 0xffffffff, 0, 0) // only asks
	if errno == 0 {
		_, _, errno = syscall.Syscall(syscall.SYS_PERSONALITY, old|noRandomize, 0, 0)
	}
	if errno != 0 {
		return nil, fmt.Errorf("the kernel can't give every run the same addresses: %w", errno)
	}
	return func() { syscall.Syscall(syscall.SYS_PERSONALITY, old, 0, 0) }, nil
}

// runUntilExit runs the command and calls atExit when it is about to end, with
// all its libraries still loaded. The calling goroutine must be locked to its
// thread. Cancelling ctx kills the program.
func runUntilExit(ctx context.Context, cmd *exec.Cmd, started, atExit func(pid int)) error {
	if err := startStopped(cmd); err != nil {
		return err
	}
	pid := cmd.Process.Pid
	started(pid)
	stop := context.AfterFunc(ctx, func() { syscall.Kill(-pid, syscall.SIGKILL) })
	defer stop()
	const traceExec, traceExit = 4, 6 // PTRACE_EVENT_EXEC and PTRACE_EVENT_EXIT
	err := syscall.PtraceSetOptions(pid, 1<<traceExec|1<<traceExit)
	for signal := 0; err == nil; {
		if err = syscall.PtraceCont(pid, signal); err != nil {
			break
		}
		var status syscall.WaitStatus
		if _, err = syscall.Wait4(pid, &status, 0, nil); err != nil {
			break
		}
		if !status.Stopped() {
			return errors.New("the program was killed")
		}
		if signal = int(status.StopSignal()); status>>16 != 0 {
			signal = 0 // not a signal for the program, but news about it
		}
		if int(status)>>16 == traceExit {
			atExit(pid)
			err = syscall.PtraceDetach(pid)
			break
		}
	}
	if err != nil {
		syscall.Kill(pid, syscall.SIGKILL)
	}
	cmd.Wait()
	return err
}

func (s *sampler) open(pid int) error {
	// struct perf_event_attr of linux/perf_event.h
	attributes := make([]byte, 112)
	little := binary.LittleEndian
	little.PutUint32(attributes[0:], 1) // PERF_TYPE_SOFTWARE
	little.PutUint32(attributes[4:], uint32(len(attributes)))
	little.PutUint64(attributes[8:], 1)                      // PERF_COUNT_SW_TASK_CLOCK
	little.PutUint64(attributes[24:], 1<<12|1<<13)           // PERF_SAMPLE_REGS_USER and STACK_USER
	little.PutUint64(attributes[40:], 1<<1|1<<5|1<<13|1<<35) // inherit, exclude_kernel, task, inherit_thread: all threads, no child processes
	little.PutUint64(attributes[80:], perfRegisterMask)
	little.PutUint32(attributes[88:], stackSize)
	little.PutUint64(attributes[16:], uint64(samplePeriod))
	if s.shortest > 0 {
		// Also PERF_SAMPLE_READ, for the clock, which needs PERF_SAMPLE_TID
		little.PutUint64(attributes[24:], 1<<1|1<<4|1<<12|1<<13)
		little.PutUint32(attributes[88:], stackSize/2) // as there are more samples
	}
	if s.timeline {
		// PERF_SAMPLE_TID, _TIME and _CPU. The others also get these, by
		// sample_id_all. Further comm, use_clockid and context_switch.
		little.PutUint64(attributes[24:], 1<<1|1<<2|1<<7|1<<12|1<<13)
		little.PutUint64(attributes[40:], little.Uint64(attributes[40:])|1<<9|1<<18|1<<25|1<<26)
		little.PutUint32(attributes[92:], 1) // CLOCK_MONOTONIC
	}
	cpus, err := onlineCPUs()
	if err != nil {
		return err
	}
	for _, cpu := range cpus {
		if s.shortest > 0 {
			little.PutUint64(attributes[16:], uint64(s.shortest)+rand.Uint64N(2*uint64(s.shortest)))
		}
		fd, _, errno := syscall.Syscall6(syscall.SYS_PERF_EVENT_OPEN, uintptr(unsafe.Pointer(&attributes[0])),
			uintptr(pid), uintptr(cpu), ^uintptr(0), 8 /* close on exec */, 0)
		if errno == syscall.EACCES || errno == syscall.EPERM {
			return errors.New("the kernel doesn't allow profiling. It needs /proc/sys/kernel/perf_event_paranoid to be 2 or lower")
		} else if errno == syscall.EINVAL && s.shortest > 0 {
			return errors.New("repeating needs Linux 6.12 or later")
		} else if errno != 0 {
			return fmt.Errorf("the kernel can't profile: %w", errno)
		}
		memory, err := syscall.Mmap(int(fd), 0, os.Getpagesize()+ringSize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
		if err != nil {
			syscall.Close(int(fd))
			return fmt.Errorf("no memory for the samples: %w", err)
		}
		s.rings = append(s.rings, ring{int(fd), memory})
	}
	return nil
}

func onlineCPUs() ([]int, error) {
	online, err := os.ReadFile("/sys/devices/system/cpu/online")
	if err != nil {
		return nil, err
	}
	var cpus []int
	for part := range strings.SplitSeq(strings.TrimSpace(string(online)), ",") { // such as 0-3,6
		from, to, isRange := strings.Cut(part, "-")
		if !isRange {
			to = from
		}
		first, err := strconv.Atoi(from)
		last, err2 := strconv.Atoi(to)
		if err := errors.Join(err, err2); err != nil {
			return nil, err
		}
		for cpu := first; cpu <= last; cpu++ {
			cpus = append(cpus, cpu)
		}
	}
	return cpus, nil
}

func (s *sampler) close() {
	for _, r := range s.rings {
		syscall.Munmap(r.memory)
		syscall.Close(r.fd)
	}
	s.rings = nil
}

// read passes on the samples that have arrived.
func (s *sampler) read(each func(*sample)) {
	var one sample
	for _, r := range s.rings {
		r.read(&s.record, func(kind uint32, body []byte) {
			switch kind {
			case recordLost: // id, count
				s.lost += binary.LittleEndian.Uint64(body[8:])
			case recordFork: // pid, parent pid; also for threads
				s.threads = s.threads || binary.LittleEndian.Uint32(body) == binary.LittleEndian.Uint32(body[4:])
			case recordSample:
				one.time = samplePeriod
				if s.shortest > 0 {
					one.time = weight(time.Duration(binary.LittleEndian.Uint64(body[8:])), s.shortest)
					body = body[16:]
				}
				if one.parse(body) {
					each(&one)
				}
			}
		})
	}
}

// PERF_RECORD_LOST, _COMM, _EXIT, _FORK, _SAMPLE and _SWITCH
const recordLost, recordName, recordExit, recordFork, recordSample, recordSwitch = 2, 3, 4, 7, 9, 14

// read passes on the records that have arrived. They are only valid during the
// callback, and are kept in record.
func (r ring) read(record *[1 << 16]byte, each func(kind uint32, body []byte)) {
	r.readMisc(record, func(kind uint32, _ uint16, body []byte) { each(kind, body) })
}

// readMisc also passes on the flags of each record.
func (r ring) readMisc(record *[1 << 16]byte, each func(kind uint32, misc uint16, body []byte)) {
	head := (*uint64)(unsafe.Pointer(&r.memory[1024]))
	tail := (*uint64)(unsafe.Pointer(&r.memory[1032]))
	data := r.memory[os.Getpagesize():]
	end := atomic.LoadUint64(head)
	for at := *tail; at < end; {
		start := at % ringSize
		size := uint64(binary.LittleEndian.Uint16(data[start+6:]))
		if size < 8 {
			break
		}
		// A record can continue at the beginning of the buffer.
		n := copy(record[:size], data[start:])
		copy(record[n:size], data)
		at += size
		atomic.StoreUint64(tail, at)
		each(binary.LittleEndian.Uint32(record[:]), binary.LittleEndian.Uint16(record[4:]), record[8:size])
	}
}

func (s *sample) parse(body []byte) bool {
	next := func() uint64 {
		if len(body) < 8 {
			return 0
		}
		n := binary.LittleEndian.Uint64(body)
		body = body[8:]
		return n
	}
	if next() != 2 { // PERF_SAMPLE_REGS_ABI_64
		return false
	}
	for _, register := range perfRegisters {
		if register >= 0 {
			s.registers[register] = next()
		}
	}
	size := next()
	if size+8 > uint64(len(body)) {
		s.stack = nil
		return true
	}
	used := binary.LittleEndian.Uint64(body[size:])
	s.stack = body[:min(used, size)]
	return true
}

// monotonic returns the time of the clock that waits.c uses, in nanoseconds.
func monotonic() uint64 {
	var t syscall.Timespec
	syscall.Syscall(syscall.SYS_CLOCK_GETTIME, 1 /* CLOCK_MONOTONIC */, uintptr(unsafe.Pointer(&t)), 0)
	return uint64(t.Nano())
}
