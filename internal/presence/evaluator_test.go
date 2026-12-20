package presence

// The evaluator against a fake store: what it decides, what it claims, and the reason it names a
// return (SPEC-0022 REQ "Clock-In Digest"). The clock is a date, so nothing here waits.

import (
	"context"
	"errors"
	"testing"
	"time"
)

// tuesdayNine is 2026-01-06T09:00:00Z, a Tuesday's shift start in UTC.
var tuesdayNine = time.Date(2026, time.January, 6, 9, 0, 0, 0, time.UTC)

// transitionFake is the store the evaluator decides through: the candidates it lists, who has
// already moved each row's presence_seen (another instance, or this one before a restart), and
// how many claims were attempted.
type transitionFake struct {
	candidates map[string]Candidate
	claims     int
	err        error
}

func (f *transitionFake) PresenceCandidates(context.Context) ([]Candidate, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []Candidate
	for _, c := range f.candidates {
		out = append(out, c)
	}
	return out, nil
}

func (f *transitionFake) PresenceCandidate(_ context.Context, id string) (Candidate, error) {
	c, ok := f.candidates[id]
	if !ok {
		return Candidate{}, errors.New("not found")
	}
	return c, nil
}

func (f *transitionFake) ClaimPresenceTransition(_ context.Context, id, to, by, reason string) (Transition, bool, error) {
	f.claims++
	if f.err != nil {
		return Transition{}, false, f.err
	}
	c := f.candidates[id]
	// Another instance already decided this change: the conditional update moves no row.
	if c.Seen == to {
		return Transition{}, false, nil
	}
	at := tuesdayNine
	c.Seen, c.ChangedAt = to, &at
	f.candidates[id] = c
	return Transition{EndpointID: id, Slug: c.Slug, To: to, ChangedBy: by, ChangedAt: at, Reason: reason}, true, nil
}

func outOverride(at time.Time) Inputs {
	return Inputs{Override: Out, OverrideBy: "agent", OverrideSetAt: at}
}

// A candidate whose effective presence agrees with presence_seen is not claimed, and a store
// call is not made for it. A departure is claimed with no reason, and a return with one.
func TestEvaluateClaimsOnlyWhatChanged(t *testing.T) {
	shift := mustShift(t, "Mon-Fri 09:00-13:00")
	f := &transitionFake{candidates: map[string]Candidate{
		"quiet":   {ID: "quiet", Slug: "quiet", Seen: In},
		"leaving": {ID: "leaving", Slug: "leaving", Seen: In, Inputs: Inputs{Shift: &shift}},
		"back":    {ID: "back", Slug: "back", Seen: Out, Inputs: Inputs{}},
	}}
	claimed, err := EvaluateAll(context.Background(), f, tuesdayNine.Add(-time.Hour)) // 08:00 Tuesday
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if f.claims != 2 {
		t.Fatalf("%d claims attempted, want 2: an unchanged endpoint is never written", f.claims)
	}
	byID := map[string]Transition{}
	for _, tr := range claimed {
		byID[tr.EndpointID] = tr
	}
	if len(byID) != 2 {
		t.Fatalf("claimed %+v, want one departure and one return", claimed)
	}
	if tr := byID["leaving"]; tr.From != In || tr.To != Out || tr.Reason != "" || tr.ChangedBy != SourceShift {
		t.Fatalf("departure = %+v, want in→out by the shift with no reason", tr)
	}
	if tr := byID["back"]; tr.From != Out || tr.To != In || tr.Reason != ReasonClockIn || tr.ChangedBy != SourceDefault {
		t.Fatalf("return = %+v, want out→in, clock_in, by default", tr)
	}
	// Decided: the same moment evaluated again claims nothing more.
	f.claims = 0
	if again, _ := EvaluateAll(context.Background(), f, tuesdayNine.Add(-time.Hour)); len(again) != 0 || f.claims != 0 {
		t.Fatalf("a second evaluation claimed %+v with %d store writes; want none", again, f.claims)
	}
}

// A cleared override leaves the shift or the default deciding, and nothing on the row says who
// cleared it. The write's actor, handed to EvaluateBy, is then who the transition is recorded
// against — never "default" when a writer is known. A live override still names its own origin,
// whatever the actor.
//
// Governing: SPEC-0022 REQ "Presence Error Handling and Audit" (issue #470).
func TestEvaluateByAttributesAClearedOverrideToWhoClearedIt(t *testing.T) {
	cleared := Candidate{ID: "ep", Slug: "ep", Seen: Out} // nothing stored decides: in by default
	for _, c := range []struct {
		actor string
		want  string
	}{
		{"", SourceDefault},            // the periodic evaluator: nobody in particular
		{"agent", "agent"},             // the agent's clock_in cleared its own clock-out
		{"operator:h1", "operator:h1"}, // its human cleared it
	} {
		f := &transitionFake{candidates: map[string]Candidate{"ep": cleared}}
		got, err := EvaluateEndpointBy(context.Background(), f, tuesdayNine, "ep", c.actor)
		if err != nil || len(got) != 1 || got[0].ChangedBy != c.want {
			t.Fatalf("actor %q: claimed %+v (%v), want the return recorded against %q", c.actor, got, err, c.want)
		}
		if got[0].Until != nil || got[0].From != Out || got[0].To != In {
			t.Fatalf("actor %q: the transition itself changed: %+v", c.actor, got[0])
		}
	}
	// An operator's live override decides: it is attributed to the operator who SET it, not to
	// whoever's write triggered the evaluation.
	with := Inputs{Override: In, OverrideBy: "operator:h2", OverrideSetAt: tuesdayNine.Add(-time.Hour)}
	f := &transitionFake{candidates: map[string]Candidate{"ep": {ID: "ep", Slug: "ep", Seen: Out, Inputs: with}}}
	got, err := EvaluateEndpointBy(context.Background(), f, tuesdayNine, "ep", "agent")
	if err != nil || len(got) != 1 || got[0].ChangedBy != "operator:h2" {
		t.Fatalf("a live override: claimed %+v (%v), want it recorded against operator:h2", got, err)
	}
}

// An override that ENDED is recorded against whoever set it, found by the sweep with no writer
// named: the return was made by the agent's or the operator's clock-out reaching its end — its
// own time, or the shift boundary that ends it — not by the shift or by nobody. Before this the
// line read `shift` or `default` for it, and the audit trail lost who sent the endpoint home.
//
// Governing: SPEC-0022 REQ "Presence Error Handling and Audit" (issue #470).
func TestAnEndedOverrideIsRecordedAgainstWhoSetIt(t *testing.T) {
	shift := mustShift(t, "Mon-Fri 09:00-13:00")
	until := tuesdayNine.Add(-time.Hour)
	mondayStart := tuesdayNine.Add(-24 * time.Hour) // Monday 09:00: the first boundary after Sunday
	for _, c := range []struct {
		name string
		in   Inputs
		now  time.Time
		want string
	}{
		{"an agent's, ended by its own time", Inputs{Override: Out, OverrideBy: "agent", OverrideUntil: &until, OverrideSetAt: tuesdayNine.Add(-3 * time.Hour)}, tuesdayNine, "agent"},
		{"an operator's, ended by its own time", Inputs{Override: Out, OverrideBy: "operator:h1", OverrideUntil: &until, OverrideSetAt: tuesdayNine.Add(-3 * time.Hour)}, tuesdayNine, "operator:h1"},
		{"an operator's, ended at a shift boundary", Inputs{Shift: &shift, Override: Out, OverrideBy: "operator:h2", OverrideSetAt: mondayStart.Add(-time.Hour)}, mondayStart, "operator:h2"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &transitionFake{candidates: map[string]Candidate{"ep": {ID: "ep", Slug: "ep", Seen: Out, Inputs: c.in}}}
			got, err := EvaluateEndpoint(context.Background(), f, c.now, "ep") // the sweep: no actor
			if err != nil || len(got) != 1 || got[0].Reason != ReasonOverrideEnd {
				t.Fatalf("claimed %+v (%v), want one return with reason override_end", got, err)
			}
			if got[0].ChangedBy != c.want {
				t.Fatalf("the ended override is recorded against %q, want %q", got[0].ChangedBy, c.want)
			}
		})
	}
}

// An instance that loses the claim acts on nothing: the row already says what it would have
// written (another instance got there first, or this one did before a restart), and the loser's
// result is empty rather than a transition it may broadcast or deliver.
func TestEvaluateLoserClaimsNothing(t *testing.T) {
	f := &transitionFake{candidates: map[string]Candidate{"ep": {ID: "ep", Slug: "ep", Seen: In, Inputs: outOverride(tuesdayNine.Add(-2 * time.Hour))}}}
	now := tuesdayNine.Add(-time.Hour)
	first, err := EvaluateEndpoint(context.Background(), f, now, "ep")
	if err != nil || len(first) != 1 || first[0].To != Out {
		t.Fatalf("the claimant: %+v, %v; want the departure", first, err)
	}
	second, err := EvaluateEndpoint(context.Background(), f, now, "ep")
	if err != nil || len(second) != 0 {
		t.Fatalf("the loser claimed %+v, %v; want nothing", second, err)
	}
	// EvaluateEndpoint names the endpoint it was asked for and no other.
	if _, err := EvaluateEndpoint(context.Background(), f, now, "unknown"); err == nil {
		t.Fatal("an unknown endpoint evaluated without an error")
	}
	f2 := &transitionFake{err: errors.New("down")}
	if _, err := EvaluateAll(context.Background(), f2, now); err == nil {
		t.Fatal("a failed candidate read evaluated without an error")
	}
	f3 := &transitionFake{candidates: map[string]Candidate{"ep": {ID: "ep", Seen: In, Inputs: outOverride(now)}}, err: errors.New("down")}
	if _, err := EvaluateAll(context.Background(), f3, now); err == nil {
		t.Fatal("a failed claim evaluated without an error")
	}
}

// Reason is the digest's reason, by what brought the endpoint back. ChangedAt is when
// presence_seen last moved: nil for a return nobody has decided yet.
func TestReasonNamesWhatBroughtTheEndpointBack(t *testing.T) {
	shift := mustShift(t, "Mon-Fri 09:00-13:00")
	until := tuesdayNine.Add(time.Hour)
	mondayStart := tuesdayNine.Add(-24 * time.Hour)
	cases := []struct {
		name      string
		in        Inputs
		now       time.Time
		changedAt *time.Time
		want      string
	}{
		{"agent clock-in outside a shift", Inputs{Shift: &shift, Override: In, OverrideBy: "agent", OverrideUntil: &until, OverrideSetAt: tuesdayNine.Add(-time.Hour)}, tuesdayNine.Add(-time.Hour), nil, ReasonClockIn},
		{"operator clock-in", Inputs{Override: In, OverrideBy: "operator:h1", OverrideUntil: &until, OverrideSetAt: tuesdayNine.Add(-time.Hour)}, tuesdayNine, nil, ReasonOperator},
		{"cleared clock-out: the shift decides", Inputs{Shift: &shift}, tuesdayNine, nil, ReasonShiftStart},
		{"shift start after an out override ended at a shift start the day before", Inputs{Shift: &shift, Override: Out, OverrideBy: "agent", OverrideSetAt: mondayStart.Add(-2 * time.Hour)}, tuesdayNine, &mondayStart, ReasonShiftStart},
		{"an out override ends at a shift start, decided on the spot", Inputs{Shift: &shift, Override: Out, OverrideBy: "operator:h1", OverrideSetAt: mondayStart.Add(-time.Hour)}, mondayStart, nil, ReasonOverrideEnd},
		{"override ends by its own time, into the default", Inputs{Override: Out, OverrideBy: "agent", OverrideUntil: &until, OverrideSetAt: tuesdayNine.Add(-time.Hour)}, tuesdayNine.Add(2 * time.Hour), nil, ReasonOverrideEnd},
		{"override ended during a restart, found long after", Inputs{Override: Out, OverrideBy: "agent", OverrideUntil: &until, OverrideSetAt: tuesdayNine.Add(-time.Hour)}, tuesdayNine.Add(3 * time.Hour), ptrTime(tuesdayNine.Add(-time.Hour)), ReasonOverrideEnd},
		{"cleared clock-out, no shift", Inputs{}, tuesdayNine, nil, ReasonClockIn},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, source, _ := Effective(c.in, c.now)
			tr := Transition{To: p, ChangedBy: ChangedBy(c.in, source)}
			if got := Reason(tr, Candidate{Inputs: c.in, ChangedAt: c.changedAt}, c.now); got != c.want {
				t.Fatalf("Reason = %q, want %q", got, c.want)
			}
		})
	}
	// A departure has no digest and so no reason; an agent's return is recorded against the
	// agent and an operator's against the operator who decided.
	if got := Reason(Transition{To: Out}, Candidate{}, tuesdayNine); got != "" {
		t.Fatalf("a departure has reason %q", got)
	}
	if by := ChangedBy(Inputs{OverrideBy: "operator:h1"}, SourceOperator); by != "operator:h1" {
		t.Fatalf("operator change recorded by %q", by)
	}
	if by := ChangedBy(Inputs{}, SourceShift); by != "shift" {
		t.Fatalf("shift change recorded by %q", by)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }
