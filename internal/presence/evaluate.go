package presence

import "time"

// In reports whether t falls inside one of the shift's windows, read in its
// zone. next is the first instant strictly after t at which that answer
// changes; ok is false when no such instant exists within the next eight days,
// which in practice only a shift covering the entire week produces.
//
// Governing: SPEC-0022 REQ "Shift Schedule".
func (s Shift) In(t time.Time) (in bool, next time.Time, ok bool) {
	in = s.member(t)
	next, ok = s.NextChange(t)
	return in, next, ok
}

// NextChange returns the first shift boundary strictly after t: the first
// instant at which the shift's answer differs from its answer at t. It is the
// "boundary" that ends an override in Effective. ok is false when the shift
// never changes its answer (a shift covering the whole week).
func (s Shift) NextChange(t time.Time) (time.Time, bool) {
	return s.nextChange(t, s.member(t))
}

// member is In's instant-only half: is t, converted to the shift's zone,
// inside a window? Membership is decided on local wall-clock time, so a DST
// transition shortens or lengthens a window rather than skipping or repeating
// it: a window whose labeled time falls in a spring-forward gap simply has no
// instants there.
func (s Shift) member(t time.Time) bool {
	lt := t.In(s.location())
	wd := lt.Weekday()
	prevWd := weekOrder[(weekIndex(wd)+6)%7]
	secs := lt.Hour()*3600 + lt.Minute()*60 + lt.Second()
	for _, w := range s.windows {
		switch {
		case w.day == wd && w.overnight():
			if secs >= w.start {
				return true
			}
		case w.day == wd:
			if secs >= w.start && secs < w.end {
				return true
			}
		case w.day == prevWd && w.overnight():
			if secs < w.end {
				return true
			}
		}
	}
	return false
}

func (s Shift) location() *time.Location {
	if s.loc != nil {
		return s.loc
	}
	return time.UTC
}

// scanStep bounds nextChange's coarse scan: half the grammar's finest
// granularity (a minute), so no window is short enough in real time to fall
// entirely between two samples — including one a spring-forward gap has
// shrunk.
const scanStep = 30 * time.Second

// scanHorizon bounds nextChange's scan. Every valid shift repeats weekly, so
// a boundary either turns up within a week plus a day of slack, or the shift
// covers the entire week and there is none.
const scanHorizon = 8 * 24 * time.Hour

// nextChange finds the first instant after t where the shift's answer differs
// from curIn (which MUST equal the shift's answer at t), scanning forward in
// scanStep increments and bisecting the bracket it lands in to the second.
// Sampling member() directly keeps a boundary whose labeled wall-clock time
// falls in a DST gap at the instant membership really changes.
func (s Shift) nextChange(t time.Time, curIn bool) (time.Time, bool) {
	deadline := t.Add(scanHorizon)
	prev := t
	for cur := t.Add(scanStep); !cur.After(deadline); cur = cur.Add(scanStep) {
		if s.member(cur) != curIn {
			return s.bisectFlip(prev, cur, curIn), true
		}
		prev = cur
	}
	return time.Time{}, false
}

// bisectFlip narrows [lo, hi] — member(lo) == curIn and member(hi) != curIn,
// preserved as loop invariants — to the second, then steps forward from the
// last instant still on lo's side to the first whole second past the flip,
// which is the flip itself (windows are whole minutes, and so are DST
// offsets).
func (s Shift) bisectFlip(lo, hi time.Time, curIn bool) time.Time {
	for hi.Sub(lo) > time.Second {
		mid := lo.Add(hi.Sub(lo) / 2)
		if s.member(mid) == curIn {
			lo = mid
		} else {
			hi = mid
		}
	}
	flip := lo
	if ns := flip.Nanosecond(); ns != 0 {
		flip = flip.Add(time.Second - time.Duration(ns))
	}
	for s.member(flip) == curIn && flip.Before(hi) {
		flip = flip.Add(time.Second)
	}
	return flip
}
