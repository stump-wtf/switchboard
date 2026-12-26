package web

// The presence card's pure pieces: the source label names who decided, and the "until" phrase is
// readable text with the day whenever the change is not today.
// Governing: ADR-0027; SPEC-0022 REQ-7.

import (
	"strings"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/store"
)

func TestPresenceSourceLabel(t *testing.T) {
	op := store.EndpointPresence{Override: "out", OverrideBy: "operator:h1"}
	cases := []struct {
		name   string
		row    store.EndpointPresence
		source string
		state  string
		want   string
	}{
		{"default", store.EndpointPresence{}, "default", "in", "default"},
		{"shift", store.EndpointPresence{}, "shift", "out", "shift"},
		{"operator out", op, "operator", "out", "set by you"},
		{"agent out", store.EndpointPresence{Override: "out", OverrideBy: "agent"}, "agent", "out", "clocked out by the agent"},
		{"agent in", store.EndpointPresence{Override: "in", OverrideBy: "agent"}, "agent", "in", "clocked in by the agent"},
		{"odd origin", store.EndpointPresence{Override: "out", OverrideBy: "watcher"}, "agent", "out", "set by watcher"},
		{"operator in over shift", store.EndpointPresence{Override: "in", OverrideBy: "operator:h1"}, "shift", "in", "set by you"},
	}
	for _, c := range cases {
		if got := presenceSourceLabel(c.row, c.source, c.state); got != c.want {
			t.Errorf("%s: presenceSourceLabel = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestUntilPhrase(t *testing.T) {
	now := time.Date(2026, 3, 9, 10, 0, 0, 0, time.UTC)
	if got := untilPhrase("out", now.Add(2*time.Hour), now); got != "in at 12:00" {
		t.Errorf("same-day until = %q, want %q", got, "in at 12:00")
	}
	if got := untilPhrase("in", now.Add(48*time.Hour), now); got != "out Wed at 10:00" {
		t.Errorf("other-day until = %q, want %q", got, "out Wed at 10:00")
	}
}

func TestShiftHelpNamesTheUTCDefault(t *testing.T) {
	if !strings.Contains(shiftHelp, "TZ=") || !strings.Contains(shiftHelp, "read in UTC") {
		t.Errorf("the shift help does not tell the operator to write TZ= and that a bare shift is UTC: %q", shiftHelp)
	}
}
