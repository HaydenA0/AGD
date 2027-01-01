package main

import (
	"encoding/binary"
	"errors"
	"fmt"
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

// The sampler interrupts a program about 1,000 times per second of CPU time
// and records where it is, with the kernel's perf events. It needs no root:
// a user may sample their own programs, except for the time in the kernel.

const (
	// Not exactly 1 ms, so that it doesn't keep step with the program.
	samplePeriod = 1003 * time.Microsecond
	stackSize    = 32 << 10  // copied with every sample
	ringSize     = 512 << 10 // for each processor, the most that is allowed by default
)

// sample is where a thread was. The slices are only valid during the callback.
type sample struct {
	registers [17]uint64 // by their DWARF numbers, 16 is the instruction pointer
	stack     []byte     // what lies above the stack pointer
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
	rings []ring
	lost  uint64
}

// startSampled starts the command and samples it from its first instruction.
func startSampled(cmd *exec.Cmd) (*sampler, error) {
	// Only the thread that started a traced program can let it go on.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Ptrace = true // stops it before it runs
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	pid := cmd.Process.Pid
	var status syscall.WaitStatus
	_, err := syscall.Wait4(pid, &status, 0, nil)
	if err == nil && !status.Stopped() {
		err = errors.New("the program ended before it began")
	}
	s := &sampler{}
	if err == nil {
		err = s.open(pid)
	}
	if err == nil {
		err = syscall.PtraceDetach(pid)
	}
	if err != nil {
		s.close()
		syscall.Kill(pid, syscall.SIGKILL)
		cmd.Wait()
		return nil, err
	}
	return s, nil
}

func (s *sampler) open(pid int) error {
	// struct perf_event_attr of linux/perf_event.h
	attributes := make([]byte, 112)
	little := binary.LittleEndian
	little.PutUint32(attributes[0:], 1) // PERF_TYPE_SOFTWARE
	little.PutUint32(attributes[4:], uint32(len(attributes)))
	little.PutUint64(attributes[8:], 1) // PERF_COUNT_SW_TASK_CLOCK
	little.PutUint64(attributes[16:], uint64(samplePeriod))
	little.PutUint64(attributes[24:], 1<<12|1<<13)     // PERF_SAMPLE_REGS_USER and STACK_USER
	little.PutUint64(attributes[40:], 1<<1|1<<5|1<<35) // inherit, exclude_kernel, inherit_thread: all threads, no child processes
	little.PutUint64(attributes[80:], perfRegisterMask)
	little.PutUint32(attributes[88:], stackSize)
	online, err := os.ReadFile("/sys/devices/system/cpu/online")
	if err != nil {
		return err
	}
	for part := range strings.SplitSeq(strings.TrimSpace(string(online)), ",") { // such as 0-3,6
		from, to, isRange := strings.Cut(part, "-")
		if !isRange {
			to = from
		}
		first, err := strconv.Atoi(from)
		last, err2 := strconv.Atoi(to)
		if err := errors.Join(err, err2); err != nil {
			return err
		}
		for cpu := first; cpu <= last; cpu++ {
			fd, _, errno := syscall.Syscall6(syscall.SYS_PERF_EVENT_OPEN, uintptr(unsafe.Pointer(&attributes[0])),
				uintptr(pid), uintptr(cpu), ^uintptr(0), 8 /* close on exec */, 0)
			if errno == syscall.EACCES || errno == syscall.EPERM {
				return errors.New("the kernel doesn't allow profiling. It needs /proc/sys/kernel/perf_event_paranoid to be 2 or lower")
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
	}
	return nil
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
	record := make([]byte, 1<<16)
	for _, r := range s.rings {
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
			body := record[8:size]
			switch binary.LittleEndian.Uint32(record) {
			case 2: // PERF_RECORD_LOST: id, count
				s.lost += binary.LittleEndian.Uint64(body[8:])
			case 9: // PERF_RECORD_SAMPLE
				if one.parse(body) {
					each(&one)
				}
			}
		}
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
