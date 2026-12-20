package presence

// The transition evaluator: the one place an endpoint's effective presence is compared with the
// presence last acted upon (presence_seen), and the change is claimed.
//
// The claim is a conditional row update, so a transition is decided once across all instances and
// restarts: whichever instance's UPDATE moves presence_seen is the claimant, and only a claimant
// acts (SPEC-0022 REQ "Clock-In Digest"). This package stays pure — it owns no database, no
// ticker and no process state, which is exactly why a restart cannot double-decide a transition
// or skip one. What it needs from the outside is the TransitionStore below; the clock is passed
// in, so a test decides "09:00 Tuesday" rather than waiting for it.
//
// Governing: ADR-0027 (Endpoint Presence), SPEC-0022 REQ "Presence Model", REQ "Clock-In Digest".

import (
	"context"
	"time"
)

// Digest reasons, the closed vocabulary of the clock-in digest's `meta.reason` (SPEC-0011 REQ
// "Push Notification Shape"). Reconnect is a session event, never a transition's reason: it is
// the digest a stream's first open sends on an endpoint that is already in (digest.go), not one
// the evaluator may claim.
const (
	ReasonClockIn     = "clock_in"
	ReasonOperator    = "operator"
	ReasonShiftStart  = "shift_start"
	ReasonOverrideEnd = "override_end"
	ReasonReconnect   = "reconnect"
)

// Candidate is one endpoint the evaluator may have to decide: its id, the stored inputs
// presence.Effective decides from, and the effective presence last acted upon.
type Candidate struct {
	ID string
	// Slug is the endpoint's slug, for the log line a claimed transition writes.
	Slug   string
	Inputs Inputs
	// ChangedAt is when presence_seen last moved (presence_changed_at), or nil if it never did.
	ChangedAt *time.Time
	// Seen is presence_seen: "in" or "out".
	Seen string
}

// Transition is a claimed change of effective presence: exactly one instance holds it for each
// change, because it is what ClaimPresenceTransition returns from its conditional update.
type Transition struct {
	EndpointID string
	// Slug is the endpoint's slug, for logging.
	Slug string
	// From is the effective presence before the change ("in"/"out").
	From string
	// To is the effective presence after it ("in"/"out").
	To string
	// ChangedBy is who made the change: "agent", "operator:<human_id>" or "shift". It is "default"
	// only when nothing stored decides and no writer was named to the evaluation — a cleared
	// override found by the periodic sweep (EvaluateBy).
	ChangedBy string
	// Reason is the digest's reason for a return (see Reason), and "" for a departure.
	Reason string
	// Until is when the new effective presence next changes on its own — an override's end or the
	// next shift boundary — or nil when nothing stored ends it. For the audit log (SPEC-0022 REQ
	// "Presence Error Handling and Audit").
	Until *time.Time
	// ChangedAt is the database clock's instant of the claim. With EndpointID it identifies the
	// transition, so an instance can tell one endpoint's next return from its last.
	ChangedAt time.Time
}

// TransitionStore is the database the evaluator decides through. Every method is one statement.
type TransitionStore interface {
	// PresenceCandidates lists every active endpoint whose effective presence can differ from
	// presence_seen: one with a shift, an override, or a presence_seen that is not "in".
	PresenceCandidates(ctx context.Context) ([]Candidate, error)
	// PresenceCandidate returns one endpoint's candidate by id.
	PresenceCandidate(ctx context.Context, endpointID string) (Candidate, error)
	// ClaimPresenceTransition moves presence_seen to `to` if it is not already there, and reports
	// whether this call is the one that moved it. Only the instance that moved it may act.
	ClaimPresenceTransition(ctx context.Context, endpointID, to, changedBy, reason string) (Transition, bool, error)
}

// Evaluate compares each candidate's effective presence at now with its presence_seen and claims
// every difference. It returns the transitions THIS call claimed, in candidate order; a change
// another instance claimed first is not in it, and nothing is broadcast or delivered for it here.
// An endpoint whose answer agrees with presence_seen costs one comparison and no write.
//
// An in-to-out change is claimed exactly like a return, so the endpoint's next return is a
// transition again; only a return carries a digest, which is the caller's decision to make.
func Evaluate(ctx context.Context, st TransitionStore, now time.Time, candidates []Candidate) ([]Transition, error) {
	return EvaluateBy(ctx, st, now, candidates, "")
}

// EvaluateBy is Evaluate right after a presence write made by actor (`agent` or
// `operator:<human_id>`; empty for nobody in particular). The actor matters for one case: a
// CLEARED override leaves the shift or the default deciding, and nothing on the row says who
// cleared it. The transition is then recorded against the actor instead of "default" (SPEC-0022
// REQ "Presence Error Handling and Audit"). When a shift or a live override decides, its own
// origin is the attribution and the actor is not used.
func EvaluateBy(ctx context.Context, st TransitionStore, now time.Time, candidates []Candidate, actor string) ([]Transition, error) {
	var claimed []Transition
	for _, c := range candidates {
		to, source, until := Effective(c.Inputs, now)
		if to == c.Seen {
			continue
		}
		by := ChangedBy(c.Inputs, source)
		t := Transition{EndpointID: c.ID, Slug: c.Slug, From: c.Seen, To: to, ChangedBy: by, Until: until}
		t.Reason = Reason(t, c, now)
		// An override that ENDED leaves the shift or the default deciding, so the change would
		// read as the shift's or as nobody's — but it was made by whoever set that override with
		// an end, or inside a shift whose boundary ends it. The row still says who, so the
		// transition is theirs.
		if t.Reason == ReasonOverrideEnd {
			by = ChangedBy(c.Inputs, overrideSource(c.Inputs))
		}
		// A CLEARED override, by contrast, leaves nothing on the row to attribute: the change is
		// the writer's, when the notification named them.
		if by == SourceDefault && actor != "" {
			by = actor
		}
		t.ChangedBy = by
		claimedT, ok, err := st.ClaimPresenceTransition(ctx, c.ID, to, by, t.Reason)
		if err != nil {
			return claimed, err
		}
		if ok {
			// The row's own instant of the claim, not this process's clock, identifies the
			// transition for every instance.
			t.ChangedAt = claimedT.ChangedAt
			claimed = append(claimed, t)
		}
	}
	return claimed, nil
}

// EvaluateAll is Evaluate over every candidate the store lists: one pass of the periodic sweep.
func EvaluateAll(ctx context.Context, st TransitionStore, now time.Time) ([]Transition, error) {
	candidates, err := st.PresenceCandidates(ctx)
	if err != nil {
		return nil, err
	}
	return Evaluate(ctx, st, now, candidates)
}

// EvaluateEndpoint is Evaluate over one endpoint, right after a presence write named it.
func EvaluateEndpoint(ctx context.Context, st TransitionStore, now time.Time, endpointID string) ([]Transition, error) {
	return EvaluateEndpointBy(ctx, st, now, endpointID, "")
}

// EvaluateEndpointBy is EvaluateEndpoint for a write made by actor (see EvaluateBy).
func EvaluateEndpointBy(ctx context.Context, st TransitionStore, now time.Time, endpointID, actor string) ([]Transition, error) {
	c, err := st.PresenceCandidate(ctx, endpointID)
	if err != nil {
		return nil, err
	}
	return EvaluateBy(ctx, st, now, []Candidate{c}, actor)
}

// overrideSource is the origin of the override on the row: the operator who set it, or the agent.
// It is what an ended override's transition is attributed to (EvaluateBy).
func overrideSource(in Inputs) string {
	if in.OverrideBy == "" || in.OverrideBy == SourceAgent {
		return SourceAgent
	}
	return SourceOperator
}

// ChangedBy is who a transition is recorded against (SPEC-0022 REQ "Presence Error Handling and
// Audit"): the origin of an override that now decides, the shift, or the default.
func ChangedBy(in Inputs, source string) string {
	switch source {
	case SourceOperator:
		if in.OverrideBy != "" {
			return in.OverrideBy
		}
		return SourceOperator
	default:
		return source
	}
}

// MinEvaluateInterval is the longest an instance may go between evaluations (SPEC-0022 REQ
// "Clock-In Digest": at least every 30 seconds). A shift start or an override expiry that nobody
// triggered is detected within one interval.
const MinEvaluateInterval = 30 * time.Second

// overrideEdge is how far either side of an override's end Reason samples, to ask whether that
// instant itself changed the endpoint's presence.
const overrideEdge = time.Second

// Reason names why an endpoint came back, for the digest's `meta.reason`. It answers only for a
// return (To == In); anything else has no digest and no reason.
//
//	agent override     → clock_in        operator override → operator
//	an override ended  → override_end    the shift started  → shift_start
//
// An override "ended" the endpoint's time out when its own end — the earlier of its `until` and
// the first shift boundary after it was set — is the instant presence went from out to in:
// sampled either side of that instant, the override still decided before it and the endpoint is
// in after it. That return is decided once, at or after that instant, so if presence_seen
// already moved at or after it, this return is a later one and belongs to what decides now.
//
// A cleared override is not on the row any more, so a return it caused is named by whatever
// decides now: the shift's start, or the default — which only a clock_in or an operator's clear
// produces, and reads clock_in.
func Reason(t Transition, c Candidate, now time.Time) string {
	if t.To != In {
		return ""
	}
	in := c.Inputs
	_, source, _ := Effective(in, now)
	switch source {
	case SourceAgent:
		return ReasonClockIn
	case SourceOperator:
		return ReasonOperator
	}
	if in.Override == Out {
		if end, ok := overrideEnd(in); ok && !end.After(now) && (c.ChangedAt == nil || c.ChangedAt.Before(end)) {
			before, _, _ := Effective(in, end.Add(-overrideEdge))
			after, _, _ := Effective(in, end.Add(overrideEdge))
			if before == Out && after == In {
				return ReasonOverrideEnd
			}
		}
	}
	if source == SourceShift {
		return ReasonShiftStart
	}
	return ReasonClockIn
}

// overrideEnd is when a stored override ends on its own: its fixed end, the first shift boundary
// after it was set, whichever is earlier — or never, for an endless one with no shift.
func overrideEnd(in Inputs) (time.Time, bool) {
	var until, boundary *time.Time
	if in.OverrideUntil != nil {
		u := *in.OverrideUntil
		until = &u
	}
	if in.Shift != nil && !in.OverrideSetAt.IsZero() {
		if b, ok := in.Shift.NextChange(in.OverrideSetAt); ok {
			boundary = &b
		}
	}
	switch {
	case until != nil && boundary != nil:
		if boundary.Before(*until) {
			return *boundary, true
		}
		return *until, true
	case until != nil:
		return *until, true
	case boundary != nil:
		return *boundary, true
	}
	return time.Time{}, false
}
