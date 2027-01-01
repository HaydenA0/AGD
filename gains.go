package main

import (
	"cmp"
	"math"
	"slices"
	"time"
)

// How much faster the threads could be. At every moment, each core that the
// program doesn't use is lost for one reason. All of that together is the
// difference between the time that the program took, and the time for the same
// work if all cores were always busy.

const (
	lostToLocks   = "waiting for locks"
	lostToOne     = "only main ran"
	lostToUneven  = "uneven work"
	lostToSharing = "threads shared a core"
	lostToIdle    = "threads were idle"
	lostToFew     = "fewer threads than cores"
)

var lostReasons = []string{lostToLocks, lostToOne, lostToUneven, lostToSharing, lostToIdle, lostToFew}

type gains struct {
	Cores  int     `json:"cores"`
	Busy   float64 `json:"busy"`   // cores on average
	BestMs float64 `json:"bestMs"` // with all of them busy
	Lost   []loss  `json:"lost"`   // the most first
}

// loss is by how much the run would be shorter without the reason.
type loss struct {
	Reason string  `json:"reason"`
	Ms     float64 `json:"ms"`
	FromMs float64 `json:"fromMs"` // the stretch of time with the most of it
	ToMs   float64 `json:"toMs"`
}

// stretch is a part of the run where cores were lost for one reason.
type stretch struct {
	from, to time.Duration
	lost     float64 // in ns of one core
}

// gains finds the reasons. Only some of the cores can be used by the program.
func (t *threadRecord) gains(cores int) gains {
	const running, locked, ready, finished, alive = 0, 1, 2, 3, 4
	type edge struct {
		at     time.Duration
		thread int
		what   int
		change int
	}
	var edges []edge
	for i, one := range t.threads {
		add := func(what int, from, to time.Duration) {
			if to > from {
				edges = append(edges, edge{from, i, what, 1}, edge{to, i, what, -1})
			}
		}
		add(alive, one.began, one.ended)
		add(finished, one.finished, t.length)
		for what, list := range [][]interval{one.runs, one.locks, one.waiting} {
			for _, part := range list {
				add(what, part.from, part.to)
			}
		}
	}
	slices.SortFunc(edges, func(a, b edge) int { return cmp.Compare(a.at, b.at) })

	// What a thread does at a moment. These can overlap a little, as they come
	// from different sources, and then the first one counts.
	states := make([][5]int, len(t.threads))
	stateOf := func(thread int) int {
		for what, count := range states[thread][:4] {
			if count > 0 && (what == running || what == finished || states[thread][alive] > 0) {
				return what
			}
		}
		if states[thread][alive] > 0 {
			return alive // idle
		}
		return -1
	}
	var counts [5]int // of threads in each state, without main
	mainState := -1
	work := 0.0
	lost := map[string]float64{}
	best, current := map[string]stretch{}, map[string]stretch{}
	near := t.length / 100 // shorter gaps don't separate stretches
	lose := func(reason string, n int, from, to time.Duration) int {
		if n <= 0 {
			return 0
		}
		amount := float64(n) * float64(to-from)
		lost[reason] += amount
		c, ok := current[reason]
		if !ok || from-c.to > near {
			c = stretch{from: from}
		}
		c.to, c.lost = to, c.lost+amount
		current[reason] = c
		if c.lost > best[reason].lost {
			best[reason] = c
		}
		return n
	}
	last := time.Duration(0)
	for i := 0; i <= len(edges); i++ {
		at := t.length
		if i < len(edges) {
			at = min(edges[i].at, t.length)
		}
		if at > last {
			busy, blocked := counts[running], counts[locked]
			if mainState == running {
				busy++
			} else if mainState == locked {
				blocked++
			}
			work += float64(min(busy, cores)) * float64(at-last)
			left := cores - busy
			left -= lose(lostToLocks, min(left, blocked), last, at)
			if busy == 1 && mainState == running {
				left -= lose(lostToOne, left, last, at)
			}
			left -= lose(lostToUneven, min(left, counts[finished]), last, at)
			left -= lose(lostToSharing, min(left, counts[ready]), last, at)
			idle := counts[alive]
			if busy == 0 && blocked == 0 {
				idle = left // all of them wait for something
			}
			left -= lose(lostToIdle, min(left, idle), last, at)
			lose(lostToFew, left, last, at)
			last = at
		}
		if i == len(edges) {
			break
		}
		e := edges[i]
		was := stateOf(e.thread)
		states[e.thread][e.what] += e.change
		now := stateOf(e.thread)
		if e.thread == 0 { // the first thread is main
			mainState = now
			continue
		}
		if was >= 0 {
			counts[was]--
		}
		if now >= 0 {
			counts[now]++
		}
	}

	ms := func(ns float64) float64 { return ns / float64(time.Millisecond) }
	result := gains{Cores: cores, Busy: work / math.Max(1, float64(t.length)), BestMs: ms(work / float64(cores)), Lost: []loss{}}
	for _, reason := range lostReasons {
		// Less than that is not worth a look.
		if all := lost[reason] / float64(cores); all >= float64(t.length)/50 {
			s := best[reason]
			result.Lost = append(result.Lost, loss{reason, ms(all), ms(float64(s.from)), ms(float64(s.to))})
		}
	}
	slices.SortStableFunc(result.Lost, func(a, b loss) int { return cmp.Compare(b.Ms, a.Ms) })
	return result
}
