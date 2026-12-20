package presence

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ErrInvalidShift wraps every ParseShift rejection: a blank, malformed or
// unknown-zone value, or a window whose start equals its end. The caller maps
// it to its invalid_argument error naming the shift field (SPEC-0022 REQ "Shift
// Schedule" scenario "Invalid shift"); the wrapped text says what was wrong.
var ErrInvalidShift = errors.New("invalid shift")

// weekOrder is Mon..Sun, the order day ranges expand in ("Fri-Mon" is Fri, Sat,
// Sun, Mon) — NOT time.Weekday's Sun-first order.
var weekOrder = [7]time.Weekday{
	time.Monday, time.Tuesday, time.Wednesday, time.Thursday,
	time.Friday, time.Saturday, time.Sunday,
}

// weekIndex returns wd's position in weekOrder (Mon=0 .. Sun=6).
func weekIndex(wd time.Weekday) int { return (int(wd) + 6) % 7 }

var dayNames = map[string]time.Weekday{
	"mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
	"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday, "sun": time.Sunday,
}

var dayLabel = [7]string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}

// window is one expanded, single-day occurrence: in from start up to (not
// including) end, both seconds since that day's local midnight. end is in
// (0, 86400]; 86400 spells 24:00. An end at or before the start is an
// overnight window that runs into the following day.
type window struct {
	day        time.Weekday
	start, end int
}

func (w window) overnight() bool { return w.end <= w.start }

// Shift is a parsed weekly window expression, or nil-able on an endpoint as
// "no shift". The zero Shift is not meaningful; obtain one from ParseShift. It
// carries no clock and does no I/O.
type Shift struct {
	// Zone is the zone name as written after TZ=/CRON_TZ=, or "" when the
	// expression carried no prefix and UTC was assumed.
	Zone string
	loc  *time.Location
	// windows is sorted by (weekIndex(day), start, end) for a stable String.
	windows []window
}

// ParseShift validates and parses s against the weekly-window grammar Harness
// defines for operating_hours (Harness internal/hours/hours.go, mirrored here
// because the two projects do not share a module; the contract is the grammar
// string):
//
//	shift       = [ zone-prefix " " ] window *( ";" window )
//	zone-prefix = ( "TZ=" / "CRON_TZ=" ) zone-name
//	window      = [ day-spec " " ] time "-" time
//	day-spec    = day-item *( "," day-item )
//	day-item    = day / day "-" day
//	day         = "Mon" / "Tue" / "Wed" / "Thu" / "Fri" / "Sat" / "Sun"   ; case-insensitive
//	time        = HH ":" MM                                          ; 00:00 through 24:00
//
// A window without a day spec applies to every day; a day range is inclusive
// and may wrap the week. The start is inclusive, the end exclusive, 24:00 is
// valid only as an end, and an end at or before the start runs into the next
// day. A blank, malformed or unknown-zone value, or a window whose start
// equals its end, is rejected with an error wrapping ErrInvalidShift.
//
// Without a zone prefix the shift is read in UTC rather than the host's zone:
// every instance must reach the same answer from the same stored columns, and
// a server's local zone is deployment state, not stored state.
//
// Governing: SPEC-0022 REQ "Shift Schedule".
func ParseShift(s string) (Shift, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return Shift{}, fmt.Errorf("%w: must not be blank", ErrInvalidShift)
	}
	zoneText, loc, rest, err := parseZonePrefix(trimmed)
	if err != nil {
		return Shift{}, err
	}
	if rest == "" {
		return Shift{}, fmt.Errorf("%w: must specify at least one window", ErrInvalidShift)
	}
	var windows []window
	for _, seg := range strings.Split(rest, ";") {
		ws, err := parseWindow(seg)
		if err != nil {
			return Shift{}, err
		}
		windows = append(windows, ws...)
	}
	sort.Slice(windows, func(i, j int) bool {
		a, b := windows[i], windows[j]
		if weekIndex(a.day) != weekIndex(b.day) {
			return weekIndex(a.day) < weekIndex(b.day)
		}
		if a.start != b.start {
			return a.start < b.start
		}
		return a.end < b.end
	})
	return Shift{Zone: zoneText, loc: loc, windows: windows}, nil
}

// parseZonePrefix splits an optional leading TZ=<zone> or CRON_TZ=<zone> token
// off s (already trimmed) and resolves it against the embedded zone database.
// With no prefix it returns UTC.
func parseZonePrefix(s string) (zone string, loc *time.Location, rest string, err error) {
	if !strings.HasPrefix(s, "TZ=") && !strings.HasPrefix(s, "CRON_TZ=") {
		return "", time.UTC, s, nil
	}
	token := s
	if sp := strings.IndexAny(s, " \t"); sp >= 0 {
		token, rest = s[:sp], strings.TrimSpace(s[sp+1:])
	}
	zone = token[strings.IndexByte(token, '=')+1:]
	if zone == "" {
		return "", nil, "", fmt.Errorf("%w: zone prefix %q: missing zone name", ErrInvalidShift, token)
	}
	if zone == "Local" {
		// time.LoadLocation's "Local" is the host's zone, which is not a named
		// zone every instance agrees on.
		return "", nil, "", fmt.Errorf("%w: unknown time zone %q", ErrInvalidShift, zone)
	}
	loc, err = time.LoadLocation(zone)
	if err != nil {
		return "", nil, "", fmt.Errorf("%w: unknown time zone %q", ErrInvalidShift, zone)
	}
	return zone, loc, rest, nil
}

// parseWindow parses one ";"-separated segment into its per-day occurrences.
func parseWindow(seg string) ([]window, error) {
	trimmed := strings.TrimSpace(seg)
	if trimmed == "" {
		return nil, fmt.Errorf("%w: empty window (check for a stray \";\")", ErrInvalidShift)
	}
	fields := strings.Fields(trimmed)
	var dayToken, timeToken string
	switch len(fields) {
	case 1:
		timeToken = fields[0]
	default:
		// Whitespace around ";" and "," is ignored, so a day spec may be split
		// across fields ("Mon , Tue 09:00-17:00"); the time range is the last one.
		dayToken, timeToken = strings.Join(fields[:len(fields)-1], " "), fields[len(fields)-1]
	}
	days, err := parseDaySpec(dayToken)
	if err != nil {
		return nil, fmt.Errorf("%w: window %q: %w", ErrInvalidShift, trimmed, err)
	}
	start, end, err := parseTimeRange(timeToken)
	if err != nil {
		return nil, fmt.Errorf("%w: window %q: %w", ErrInvalidShift, trimmed, err)
	}
	if start == end {
		return nil, fmt.Errorf("%w: window %q: start and end must not be equal", ErrInvalidShift, trimmed)
	}
	out := make([]window, len(days))
	for i, d := range days {
		out[i] = window{day: d, start: start, end: end}
	}
	return out, nil
}

// parseDaySpec expands a comma-separated day-item list, ranges in week order.
// An empty token means every day.
func parseDaySpec(token string) ([]time.Weekday, error) {
	if token == "" {
		return weekOrder[:], nil
	}
	var days []time.Weekday
	seen := map[time.Weekday]bool{}
	add := func(wd time.Weekday) {
		if !seen[wd] {
			seen[wd] = true
			days = append(days, wd)
		}
	}
	for _, item := range strings.Split(token, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			return nil, fmt.Errorf("day list %q: empty day (check for a stray \",\")", token)
		}
		if a, b, ok := strings.Cut(item, "-"); ok {
			from, err := parseDay(a)
			if err != nil {
				return nil, err
			}
			to, err := parseDay(b)
			if err != nil {
				return nil, err
			}
			for i, n := weekIndex(from), 0; n < 7; i, n = (i+1)%7, n+1 {
				add(weekOrder[i])
				if i == weekIndex(to) {
					break
				}
			}
		} else {
			wd, err := parseDay(item)
			if err != nil {
				return nil, err
			}
			add(wd)
		}
	}
	return days, nil
}

func parseDay(s string) (time.Weekday, error) {
	wd, ok := dayNames[strings.ToLower(strings.TrimSpace(s))]
	if !ok {
		return 0, fmt.Errorf("unknown day %q (want Mon, Tue, Wed, Thu, Fri, Sat, or Sun)", s)
	}
	return wd, nil
}

// parseTimeRange parses "HH:MM-HH:MM" into start/end seconds since midnight.
func parseTimeRange(token string) (start, end int, err error) {
	if strings.Count(token, "-") != 1 {
		return 0, 0, fmt.Errorf("malformed time range %q (want \"HH:MM-HH:MM\")", token)
	}
	a, b, _ := strings.Cut(token, "-")
	if start, err = parseTime(a, false); err != nil {
		return 0, 0, fmt.Errorf("start %w", err)
	}
	if end, err = parseTime(b, true); err != nil {
		return 0, 0, fmt.Errorf("end %w", err)
	}
	return start, end, nil
}

// parseTime parses "HH:MM" into seconds since midnight; allow24 permits the
// single value 24:00.
func parseTime(s string, allow24 bool) (int, error) {
	hh, mm, ok := strings.Cut(s, ":")
	if !ok {
		return 0, fmt.Errorf("time %q: malformed (want \"HH:MM\")", s)
	}
	h, herr := strconv.Atoi(hh)
	m, merr := strconv.Atoi(mm)
	if herr != nil || len(hh) != 2 {
		return 0, fmt.Errorf("time %q: malformed hour", s)
	}
	if merr != nil || len(mm) != 2 {
		return 0, fmt.Errorf("time %q: malformed minute", s)
	}
	if h == 24 && m == 0 {
		if !allow24 {
			return 0, fmt.Errorf("time %q: 24:00 is valid only as a window's end", s)
		}
		return 24 * 3600, nil
	}
	if h < 0 || h > 23 || m < 0 || m > 59 {
		return 0, fmt.Errorf("time %q: out of range (want 00:00 through 23:59, or 24:00 as an end)", s)
	}
	return h*3600 + m*60, nil
}

// String renders the shift back into the grammar in canonical form (every day
// range and list expanded to one window per day, sorted), which ParseShift
// accepts and which evaluates identically.
func (s Shift) String() string {
	var b strings.Builder
	if s.Zone != "" {
		b.WriteString("TZ=")
		b.WriteString(s.Zone)
		b.WriteByte(' ')
	}
	parts := make([]string, len(s.windows))
	for i, w := range s.windows {
		parts[i] = fmt.Sprintf("%s %02d:%02d-%02d:%02d", dayLabel[weekIndex(w.day)], w.start/3600, (w.start%3600)/60, w.end/3600, (w.end%3600)/60)
	}
	b.WriteString(strings.Join(parts, "; "))
	return b.String()
}
