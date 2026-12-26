package presence

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func mustShift(t *testing.T, s string) Shift {
	t.Helper()
	sh, err := ParseShift(s)
	if err != nil {
		t.Fatalf("ParseShift(%q): %v", s, err)
	}
	return sh
}

// pacific builds an instant on a Los Angeles wall-clock time.
func pacific(y int, mo time.Month, d, h, min int) time.Time {
	return time.Date(y, mo, d, h, min, 0, 0, laLocation)
}

// inPacific reads a zone-less expression in America/Los_Angeles, the zone the
// membership tables build their instants in. A zone-less shift is otherwise
// read in UTC (see ParseShift), which these tables do not exercise.
func inPacific(expr string) string {
	if strings.HasPrefix(expr, "TZ=") || strings.HasPrefix(expr, "CRON_TZ=") {
		return expr
	}
	return "TZ=America/Los_Angeles " + expr
}

// laLocation is the fixed zone the DST tests build instants in. It is the
// test's own handle on the zone, not state the package reads.
var laLocation = func() *time.Location {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		panic(err)
	}
	return loc
}()

func mustLoad(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load zone %s: %v", name, err)
	}
	return loc
}

// TestParseShiftAccepted pins the grammar SPEC-0022 REQ "Shift Schedule" takes
// from Harness operating_hours: zone prefixes, ";"-separated windows, day
// specs (single days, wrapping ranges, comma lists, none), inclusive starts,
// exclusive ends, 24:00 as an end only, and overnight windows.
func TestParseShiftAccepted(t *testing.T) {
	cases := []struct {
		name, expr, want string
	}{
		{"bare window is every day", "09:00-13:00", "Mon 09:00-13:00; Tue 09:00-13:00; Wed 09:00-13:00; Thu 09:00-13:00; Fri 09:00-13:00; Sat 09:00-13:00; Sun 09:00-13:00"},
		{"TZ prefix", "TZ=America/Los_Angeles Mon-Fri 09:00-13:00", "TZ=America/Los_Angeles Mon 09:00-13:00; Tue 09:00-13:00; Wed 09:00-13:00; Thu 09:00-13:00; Fri 09:00-13:00"},
		{"CRON_TZ prefix", "CRON_TZ=UTC Sat,Sun 10:00-12:00", "TZ=UTC Sat 10:00-12:00; Sun 10:00-12:00"},
		{"wrapping range", "Fri-Mon 09:00-17:00", "Mon 09:00-17:00; Fri 09:00-17:00; Sat 09:00-17:00; Sun 09:00-17:00"},
		{"comma list with a range", "Mon,Wed-Fri 09:00-17:00", "Mon 09:00-17:00; Wed 09:00-17:00; Thu 09:00-17:00; Fri 09:00-17:00"},
		{"case-insensitive days, whitespace around commas and ;", " mon , TUE 09:00-17:00 ; Wed 01:00-02:00 ", "Mon 09:00-17:00; Tue 09:00-17:00; Wed 01:00-02:00"},
		{"separated windows", "Mon 09:00-13:00; 13:30-17:00", "Mon 09:00-13:00; Mon 13:30-17:00; Tue 13:30-17:00; Wed 13:30-17:00; Thu 13:30-17:00; Fri 13:30-17:00; Sat 13:30-17:00; Sun 13:30-17:00"},
		{"end of day", "Mon 22:00-24:00", "Mon 22:00-24:00"},
		{"overnight window", "Fri 22:00-02:00", "Fri 22:00-02:00"},
		{"overlapping windows", "Mon 09:00-13:00; Mon 12:00-17:00", "Mon 09:00-13:00; Mon 12:00-17:00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mustShift(t, tc.expr)
			if got.String() != tc.want {
				t.Fatalf("String() = %q, want %q", got.String(), tc.want)
			}
			// The canonical form re-parses to an identical shift.
			if back := mustShift(t, got.String()); back.String() != got.String() || back.Zone != got.Zone {
				t.Fatalf("round trip changed the shift: %q -> %q", got.String(), back.String())
			}
		})
	}
}

// TestParseShiftRejected covers REQ-2 "Invalid shift": a blank, malformed or
// unknown-zone value, or a window whose start equals its end, is rejected with
// an error that wraps ErrInvalidShift and names the offending piece.
func TestParseShiftRejected(t *testing.T) {
	cases := map[string]string{
		"blank":                      "",
		"whitespace only":            "   ",
		"zone with nothing after":    "TZ=America/Los_Angeles",
		"zone prefix without name":   "TZ= Mon 09:00-13:00",
		"unknown zone":               "TZ=Mars/Olympus_Mons Mon 09:00-13:00",
		"unknown zone, CRON_TZ":      "CRON_TZ=Nowhere Mon 09:00-13:00",
		"host-local zone":            "TZ=Local Mon 09:00-13:00",
		"unknown day":                "Monday 09:00-13:00",
		"unknown day in a range":     "Mon-Fund 09:00-13:00",
		"empty day in a list":        "Mon,,Wed 09:00-13:00",
		"empty window":               "Mon 09:00-13:00;",
		"too many fields":            "on Mon 09:00-13:00",
		"no dash":                    "Mon 09:00",
		"two dashes":                 "Mon 09:00-13:00-17:00",
		"one-digit hour":             "Mon 9:00-13:00",
		"zone prefix after a window": "Mon 09:00-13:00 TZ=UTC",
		"no colon":                   "Mon 0900-1300",
		"one-digit hour in a list":   "Mon 9:00-13:00",
		"hour out of range":          "Mon 25:00-26:00",
		"minute out of range":        "Mon 09:60-10:00",
		"24:00 as a start":           "Mon 24:00-09:00",
		"24:30":                      "Mon 09:00-24:30",
		"start equals end":           "Mon 09:00-09:00",
		"start equals end at 24":     "Mon 24:00-24:00",
	}
	for name, expr := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseShift(expr)
			if err == nil {
				t.Fatalf("ParseShift(%q) accepted", expr)
			}
			if !errors.Is(err, ErrInvalidShift) {
				t.Fatalf("ParseShift(%q) error = %v, want one wrapping ErrInvalidShift", expr, err)
			}
			if strings.Contains(expr, "09:00-09:00") && !strings.Contains(err.Error(), "09:00-09:00") {
				t.Fatalf("error %q does not name the offending window", err)
			}
		})
	}
}

// TestParseShiftEmbeddedTZData pins REQ-2's "the zone database MUST be
// embedded": a named zone resolves with ZONEINFO pointed at an empty directory,
// so validation does not depend on the host's zone files.
func TestParseShiftEmbeddedTZData(t *testing.T) {
	empty := t.TempDir()
	t.Setenv("ZONEINFO", empty)
	if _, err := os.ReadDir(empty); err != nil {
		t.Fatalf("empty zone dir: %v", err)
	}
	if _, err := ParseShift("TZ=America/Los_Angeles Mon-Fri 09:00-13:00"); err != nil {
		t.Fatalf("named zone did not resolve with ZONEINFO=%s: %v", empty, err)
	}
	// The embed also holds zones outside the common ones a stripped image might keep.
	if _, err := ParseShift("TZ=Pacific/Chatham Mon 09:00-13:00"); err != nil {
		t.Fatalf("Pacific/Chatham did not resolve from the embedded database: %v", err)
	}
}

// TestShiftIn covers the membership rule: start inclusive, end exclusive,
// overnight windows, every-day windows, wrapping ranges and unions of
// overlapping windows, read in the shift's zone whatever zone now is in.
func TestShiftIn(t *testing.T) {
	// Monday 2026-03-09 in Los Angeles.
	at := func(d, h, min int) time.Time { return pacific(2026, time.March, d, h, min) }
	cases := []struct {
		name string
		expr string
		t    time.Time
		in   bool
	}{
		{"before the start", "TZ=America/Los_Angeles Mon-Fri 09:00-13:00", at(9, 8, 59), false},
		{"start is inclusive", "Mon-Fri 09:00-13:00", at(9, 9, 0), true},
		{"inside", "Mon-Fri 09:00-13:00", at(9, 10, 0), true},
		{"last minute", "Mon-Fri 09:00-13:00", at(9, 12, 59), true},
		{"end is exclusive", "Mon-Fri 09:00-13:00", at(9, 13, 0), false},
		{"evening", "Mon-Fri 09:00-13:00", at(9, 20, 0), false},
		{"Saturday is out", "Mon-Fri 09:00-13:00", at(14, 10, 0), false},
		{"same instant expressed in UTC", "Mon-Fri 09:00-13:00", at(9, 10, 0).UTC(), true},
		{"overnight, same day", "Fri 22:00-02:00", at(13, 23, 0), true},
		{"overnight, next day", "Fri 22:00-02:00", at(14, 1, 0), true},
		{"overnight, past its end", "Fri 22:00-02:00", at(14, 2, 0), false},
		{"overnight, not its day", "Fri 22:00-02:00", at(12, 23, 0), false},
		{"end of day", "Mon 22:00-24:00", at(9, 23, 59), true},
		{"end of day, exclusive", "Mon 22:00-24:00", at(10, 0, 0), false},
		{"wrapping range includes Sunday", "TZ=America/Los_Angeles Fri-Mon 09:00-17:00", at(15, 10, 0), true},
		{"wrapping range excludes Tuesday", "Fri-Mon 09:00-17:00", at(10, 10, 0), false},
		{"overlapping windows, the gap", "Mon 09:00-11:00; Mon 12:00-15:00", at(9, 11, 30), false},
		{"overlapping windows, the union", "Mon 09:00-11:00; Mon 12:00-15:00", at(9, 14, 0), true},
		{"a zone prefix governs membership", "TZ=America/Los_Angeles Mon 09:00-10:00", time.Date(2026, time.March, 9, 16, 30, 0, 0, time.UTC), true},
		{"a zone prefix, outside in UTC terms", "TZ=America/Los_Angeles Mon 09:00-10:00", time.Date(2026, time.March, 9, 17, 30, 0, 0, time.UTC), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sh := mustShift(t, inPacific(tc.expr))
			in, _, _ := sh.In(tc.t)
			if in != tc.in {
				t.Fatalf("In(%s) = %v, want %v", tc.t, in, tc.in)
			}
		})
	}
}

// TestShiftNextChange pins until: the instant strictly after now at which the
// shift's answer changes, across a window end, a window start, an overnight
// end and the wrap into the next week.
func TestShiftNextChange(t *testing.T) {
	at := func(d, h, min int) time.Time { return pacific(2026, time.March, d, h, min) }
	cases := []struct {
		name string
		expr string
		t    time.Time
		want time.Time
	}{
		{"inside, to the end", "Mon-Fri 09:00-13:00", at(9, 10, 0), at(9, 13, 0)},
		{"outside, to the start", "Mon-Fri 09:00-13:00", at(9, 8, 0), at(9, 9, 0)},
		{"Monday evening, to Tuesday", "Mon-Fri 09:00-13:00", at(9, 20, 0), at(10, 9, 0)},
		{"Friday evening, to Monday", "Mon-Fri 09:00-13:00", at(13, 20, 0), at(16, 9, 0)},
		{"exactly on the end, to the next start", "Mon-Fri 09:00-13:00", at(9, 13, 0), at(10, 9, 0)},
		{"exactly on the start, to the end", "Mon-Fri 09:00-13:00", at(9, 9, 0), at(9, 13, 0)},
		{"overnight, to its end next day", "Fri 22:00-02:00", at(13, 23, 0), at(14, 2, 0)},
		{"overnight, from before it", "Fri 22:00-02:00", at(13, 12, 0), at(13, 22, 0)},
		{"end of day, to midnight", "Mon 22:00-24:00", at(9, 23, 0), at(10, 0, 0)},
		{"sub-second now still lands on the boundary", "Mon-Fri 09:00-13:00", at(9, 8, 0).Add(500 * time.Millisecond), at(9, 9, 0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, next, ok := mustShift(t, inPacific(tc.expr)).In(tc.t)
			if !ok {
				t.Fatalf("In(%s) reported no boundary, want %s", tc.t, tc.want)
			}
			if !next.Equal(tc.want) {
				t.Fatalf("next = %s, want %s", next, tc.want)
			}
			if !next.After(tc.t) {
				t.Fatalf("next %s is not strictly after now %s", next, tc.t)
			}
		})
	}
	t.Run("a shift covering the whole week has no boundary", func(t *testing.T) {
		if _, _, ok := mustShift(t, "00:00-24:00").In(at(9, 10, 0)); ok {
			t.Fatal("whole-week shift reported a boundary")
		}
	})
	t.Run("NextChange agrees with In", func(t *testing.T) {
		sh := mustShift(t, "TZ=America/Los_Angeles Mon-Fri 09:00-13:00")
		now := at(11, 11, 0)
		_, viaIn, _ := sh.In(now)
		viaNext, ok := sh.NextChange(now)
		if !ok || !viaIn.Equal(viaNext) {
			t.Fatalf("NextChange = %s (%v), In's next = %s", viaNext, ok, viaIn)
		}
	})
}

// TestShiftDST pins REQ-2's DST behaviour on both 2026 transition days of
// America/Los_Angeles: membership is wall-clock, so a transition shortens or
// lengthens a window instead of skipping or repeating it.
func TestShiftDST(t *testing.T) {
	// Spring forward: 2026-03-08 02:00 PST -> 03:00 PDT. Fall back: 2026-11-01
	// 02:00 PDT -> 01:00 PST.
	const span = "TZ=America/Los_Angeles Sun 01:00-05:00"
	const acrossGap = "TZ=America/Los_Angeles Sun 02:00-03:00"
	const acrossFold = "TZ=America/Los_Angeles Sun 00:30-03:30"

	t.Run("spring forward shortens a window spanning the gap", func(t *testing.T) {
		sh := mustShift(t, span)
		start, end := pacific(2026, time.March, 8, 1, 0), pacific(2026, time.March, 8, 5, 0)
		if got := end.Sub(start); got != 3*time.Hour {
			t.Fatalf("window 01:00-05:00 lasts %v on the spring-forward day, want 3h (4h minus the skipped hour)", got)
		}
		if in, _, _ := sh.In(start); !in {
			t.Fatal("01:00 is not in")
		}
		if in, _, _ := sh.In(end.Add(-time.Second)); !in {
			t.Fatal("04:59:59 is not in")
		}
		if in, _, _ := sh.In(end); in {
			t.Fatal("05:00 is in")
		}
		// The skipped hour is never sampled: 02:30 does not exist that day.
		for tt := start; tt.Before(end); tt = tt.Add(15 * time.Minute) {
			if in, _, _ := sh.In(tt); !in {
				t.Fatalf("a hole at %s inside a window that spans the gap", tt)
			}
		}
	})
	t.Run("a window wholly inside the gap has no instants", func(t *testing.T) {
		sh := mustShift(t, acrossGap)
		day := pacific(2026, time.March, 8, 0, 0)
		for tt := day; tt.Before(day.Add(24 * time.Hour)); tt = tt.Add(time.Minute) {
			if sh.member(tt) {
				t.Fatalf("02:00-03:00 was in at %s on the day that hour is skipped", tt)
			}
		}
	})
	t.Run("fall back lengthens a window spanning the fold", func(t *testing.T) {
		sh := mustShift(t, span)
		start, end := pacific(2026, time.November, 1, 1, 0), pacific(2026, time.November, 1, 5, 0)
		if got := end.Sub(start); got != 5*time.Hour {
			t.Fatalf("window 01:00-05:00 lasts %v on the fall-back day, want 5h (4h plus the repeated hour)", got)
		}
		if in, _, _ := sh.In(start); !in {
			t.Fatal("01:00 PDT is not in")
		}
		if in, _, _ := sh.In(end.Add(-time.Second)); !in {
			t.Fatal("04:59:59 is not in")
		}
		if in, _, _ := sh.In(end); in {
			t.Fatal("05:00 is in")
		}
	})
	t.Run("fall back keeps the window in through the repeated hour", func(t *testing.T) {
		sh := mustShift(t, acrossFold)
		first130 := pacific(2026, time.November, 1, 1, 30) // 01:30 PDT, the first pass
		second130 := first130.Add(time.Hour)               // 01:30 PST, the second pass
		if in, _, _ := sh.In(first130); !in {
			t.Fatal("01:30 PDT is not in")
		}
		if in, _, _ := sh.In(second130.Add(time.Minute)); !in {
			t.Fatal("01:31 PST is not in")
		}
		end := pacific(2026, time.November, 1, 3, 30)
		if in, _, ok := sh.In(end); in || !ok {
			t.Fatalf("03:30 PST: in = %v, want out", in)
		}
		if _, next, _ := sh.In(end.Add(-time.Second)); !next.Equal(end) {
			t.Fatalf("boundary after 03:29:59 = %s, want the single 03:30 %s", next, end)
		}
	})
	// @joestump-agent 12/19/2026 - PR #661's body claims a window ending inside the
	// repeated hour ends at that end's first occurrence, and no test held it.
	t.Run("fall back: a window ending in the repeated hour ends at the first occurrence", func(t *testing.T) {
		sh := mustShift(t, "TZ=America/Los_Angeles Sun 00:30-01:30")
		end := pacific(2026, time.November, 1, 1, 30) // 01:30 PDT, the first pass
		if got := end.Sub(pacific(2026, time.November, 1, 0, 30)); got != time.Hour {
			t.Fatalf("window 00:30-01:30 lasts %v on the fall-back day, want 1h", got)
		}
		if in, _, _ := sh.In(end.Add(-time.Second)); !in {
			t.Fatal("01:29:59 PDT is not in")
		}
		if in, _, _ := sh.In(end); in {
			t.Fatal("01:30 PDT is in: the window ran past its first occurrence")
		}
		if _, next, ok := sh.In(pacific(2026, time.November, 1, 0, 45)); !ok || !next.Equal(end) {
			t.Fatalf("next from 00:45 PDT = %v (%v), want the 01:30 PDT %s", next, ok, end)
		}
	})
	t.Run("the boundary tracks the shortened window", func(t *testing.T) {
		sh := mustShift(t, span)
		now := pacific(2026, time.March, 8, 3, 30)
		if _, next, ok := sh.In(now); !ok || !next.Equal(pacific(2026, time.March, 8, 5, 0)) {
			t.Fatalf("next = %v, want 05:00 PDT", next)
		}
		now = pacific(2026, time.November, 1, 3, 30)
		if _, next, ok := sh.In(now); !ok || !next.Equal(pacific(2026, time.November, 1, 5, 0)) {
			t.Fatalf("next = %v, want 05:00 PST", next)
		}
	})
}

// TestShiftPureWithinZone checks that the same instant is answered identically
// however it is expressed: Effective must not depend on the caller's location.
func TestShiftPureWithinZone(t *testing.T) {
	sh := mustShift(t, "TZ=America/Los_Angeles Mon-Fri 09:00-13:00")
	a := time.Date(2026, time.March, 9, 17, 0, 0, 0, time.UTC)
	b := a.In(mustLoad(t, "Asia/Tokyo"))
	ia, na, _ := sh.In(a)
	ib, nb, _ := sh.In(b)
	if ia != ib || !na.Equal(nb) {
		t.Fatalf("zone-dependent answer: %v/%v vs %v/%v", ia, na, ib, nb)
	}
}
