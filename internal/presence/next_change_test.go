package presence

import (
	"testing"
	"time"
)

// NextChange walks past a boundary the shift agrees with: an out override ending at a shift's end
// is still out until the shift's next start (SPEC-0022 REQ "Presence Verbs": `until` is "when
// effective presence next changes").
func TestNextChangeSkipsABoundaryTheShiftAgreesWith(t *testing.T) {
	shift, err := ParseShift("Mon-Fri 09:00-13:00")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	monday := time.Date(2026, time.January, 5, 10, 0, 0, 0, time.UTC)
	end := monday.Add(3 * time.Hour) // 13:00 Monday

	in := Inputs{Shift: &shift, Override: Out, OverrideSetAt: monday, OverrideUntil: &end}
	p, source, until := Effective(in, monday.Add(time.Hour))
	if p != Out || source != SourceAgent || until == nil || !until.Equal(end) {
		t.Fatalf("Effective = (%q, %q, %v), want the override's own end", p, source, until)
	}
	if got := NextChange(in, monday.Add(time.Hour)); got == nil || !got.Equal(time.Date(2026, time.January, 6, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("NextChange = %v, want 09:00 Tuesday: still out past 13:00 by shift", got)
	}

	// A boundary the two disagree on is the change.
	in.Override = In
	if got := NextChange(in, monday.Add(time.Hour)); got == nil || !got.Equal(end) {
		t.Fatalf("NextChange = %v, want 13:00 Monday: the shift puts the endpoint out", got)
	}

	// An endless clock-out with no shift never changes; the default never does.
	if got := NextChange(Inputs{Override: Out}, monday); got != nil {
		t.Fatalf("NextChange with no shift = %v, want nil", got)
	}
	if got := NextChange(Inputs{}, monday); got != nil {
		t.Fatalf("NextChange by default = %v, want nil", got)
	}
	// With a shift and nothing set, it is the shift's next boundary.
	if got := NextChange(Inputs{Shift: &shift}, monday); got == nil || !got.Equal(end) {
		t.Fatalf("NextChange by shift = %v, want 13:00 Monday", got)
	}
}
