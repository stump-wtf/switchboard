// Package presence decides whether an endpoint is in or out (ADR-0027, SPEC-0022).
//
// It is deliberately pure: no database, no clock of its own, no package-level
// state. Effective turns stored columns plus a caller-supplied now into the
// endpoint's effective presence, so the precedence rule lives in exactly one
// function instead of being re-derived by the verbs, the doorbell filter, the
// sweep, the evaluator and the API.
//
// Governing: ADR-0027 (Endpoint Presence), SPEC-0022 REQ "Presence Model", REQ
// "Shift Schedule".
package presence

import "time"

// Presence values, the vocabulary of presence_seen, presence_override and
// Effective's first result.
const (
	In  = "in"
	Out = "out"
)

// Sources of an effective presence: the shift decided it, an agent verb did,
// an operator route did, or nothing was set and the default answered.
const (
	SourceDefault  = "default"
	SourceShift    = "shift"
	SourceAgent    = "agent"
	SourceOperator = "operator"
)

// Inputs is an endpoint's presence state as stored on its row, passed by value.
// Nothing here is computed: every field is a column of endpoints.
type Inputs struct {
	// Shift is nil when the endpoint has no shift.
	Shift *Shift
	// Override is "", "in" or "out".
	Override string
	// OverrideUntil is the optional fixed end of the override; nil = none.
	OverrideUntil *time.Time
	// OverrideSetAt is when the override was set — the anchor its end at the
	// next shift boundary is computed from. The zero value means "not
	// anchored", and no boundary ends such an override.
	OverrideSetAt time.Time
	// OverrideBy is "agent", "operator:<human_id>" or "" ; it decides the
	// source an override reports.
	OverrideBy string
}

// Result is what Effective decided.
type Result struct {
	// Presence is "in" or "out".
	Presence string
	// Source is one of SourceDefault, SourceShift, SourceAgent, SourceOperator.
	Source string
	// Until is when the effective presence next changes, or nil when it never
	// does on the stored state: no shift and an endless override, or the
	// default.
	Until *time.Time
}

// Effective applies SPEC-0022 REQ "Presence Model", in order:
//
//  1. a live override decides — one whose OverrideUntil is nil or after now,
//     and which no shift boundary has ended since OverrideSetAt;
//  2. otherwise a set shift decides: in inside it, out outside it;
//  3. otherwise the endpoint is in.
//
// An override ends at the first shift boundary after it was set, whether that
// boundary is a shift start or a shift end, even if OverrideUntil is later or
// nil. It is pure: the same Inputs and the same now always agree.
func Effective(in Inputs, now time.Time) (presence, source string, until *time.Time) {
	return effective(in, now, true)
}

// IsIn reports whether in is "in" at now, and nothing else. It is Effective's decision without
// Effective's "until": the hot paths (a doorbell fan-out, the sweep's receiver list) only need the
// answer, and finding the next change scans up to a week in 30-second steps. Same Inputs, same
// now, IsIn and Effective always agree. With no live override that is the whole saving; with one,
// the boundary that ends the override is still looked up, because it is part of the answer.
func IsIn(in Inputs, now time.Time) bool {
	presence, _, _ := effective(in, now, false)
	return presence == In
}

func effective(in Inputs, now time.Time, withUntil bool) (presence, source string, until *time.Time) {
	if live, end := overrideLive(in, now, withUntil); live {
		switch in.OverrideBy {
		case "", "agent":
			source = SourceAgent
		default:
			source = SourceOperator
		}
		if in.OverrideUntil != nil && (end == nil || in.OverrideUntil.Before(*end)) {
			u := *in.OverrideUntil
			until = &u
		} else {
			until = end
		}
		return in.Override, source, until
	}
	if in.Shift != nil {
		isIn := in.Shift.member(now)
		if withUntil {
			if next, ok := in.Shift.NextChange(now); ok {
				until = &next
			}
		}
		if isIn {
			return In, SourceShift, until
		}
		return Out, SourceShift, until
	}
	return In, SourceDefault, nil
}

// overrideLive reports whether in's override decides at now, and the instant
// the shift boundary that will end it arrives (nil when none does). withUntil
// false skips returning that instant, never finding it: a boundary that has
// already passed ENDS the override, so the liveness answer needs it either way.
// What IsIn saves is Effective's scan forward from now, not this one lookup.
func overrideLive(in Inputs, now time.Time, withUntil bool) (live bool, boundaryEnd *time.Time) {
	if in.Override != In && in.Override != Out {
		return false, nil
	}
	if in.OverrideUntil != nil && !in.OverrideUntil.After(now) {
		return false, nil
	}
	if in.Shift == nil || in.OverrideSetAt.IsZero() {
		return true, nil
	}
	// The boundary is strictly after the instant the override was set, so a
	// clock-out made exactly on a boundary outlives that boundary.
	end, ok := in.Shift.NextChange(in.OverrideSetAt)
	if !ok {
		return true, nil
	}
	if !end.After(now) {
		return false, nil
	}
	if withUntil {
		return true, &end
	}
	return true, nil
}
