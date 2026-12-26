package main

// The presence and shift verbs against the fake deployment: each sends the method and body its
// route expects, prints the state a human can read, and says what it was told about precedence
// and the zone. Issue #468.

// Governing: SPEC-0022 REQ-7 "Operator Presence Controls", REQ-2; SPEC-0035 REQ "CLI Parity".

import (
	"strings"
	"testing"
	"time"
)

// clockTest is a logged-in CLI on a fake deployment with one pending todo waiting.
func clockTest(t *testing.T) (*testCLI, *fakeDeployment) {
	t.Helper()
	tc := newTestCLI(t)
	f := newFakeDeployment(t)
	tc.loggedIn(t, f, tc.clock.Add(time.Hour))
	f.mu.Lock()
	f.presenceState = map[string]any{"pending": float64(3)}
	f.mu.Unlock()
	return tc, f
}

func TestEndpointClockOutSendsPutAndPrintsState(t *testing.T) {
	tc, f := clockTest(t)
	f.mu.Lock()
	f.presenceNote = "set by you; it ends at until, and the agent's clock_in cannot end it"
	f.mu.Unlock()
	if code := tc.run(t, "endpoint", "clock-out", "my-agent", "--until", "90m"); code != exitOK {
		t.Fatalf("clock-out: code %d, stdout %q, stderr %q", code, tc.stdout.String(), tc.stderr.String())
	}
	f.mu.Lock()
	call, body := f.presenceCalls[len(f.presenceCalls)-1], f.presenceBody
	f.mu.Unlock()
	// The duration counts from the CLI's own clock, not from the login.
	want := tc.clock.Add(90 * time.Minute).UTC().Format(time.RFC3339)
	if call != "PUT /presence my-agent" || body["presence"] != "out" || body["until"] != want {
		t.Fatalf("clock-out sent %s %v, want PUT presence out until %s", call, body, want)
	}
	out := tc.stdout.String()
	for _, want := range []string{"Clocked out my-agent: out, set by you until " + want, "3 todos waiting", "clock_in cannot end it"} {
		if !strings.Contains(out, want) {
			t.Errorf("clock-out output is missing %q: %q", want, out)
		}
	}
}

func TestEndpointClockInOmittingUntilSendsNull(t *testing.T) {
	tc, f := clockTest(t)
	if code := tc.run(t, "endpoint", "clock-in", "my-agent"); code != exitOK {
		t.Fatalf("clock-in: code %d, stderr %q", code, tc.stderr.String())
	}
	f.mu.Lock()
	call, body := f.presenceCalls[0], f.presenceBody
	f.mu.Unlock()
	v, has := body["until"]
	if call != "PUT /presence my-agent" || body["presence"] != "in" || !has || v != nil {
		t.Fatalf("clock-in sent %s %v, want PUT presence in with an explicit null until", call, body)
	}
	if !strings.Contains(tc.stdout.String(), "Clocked in my-agent: in, set by you.") {
		t.Errorf("clock-in does not say the override has no end: %q", tc.stdout.String())
	}
}

func TestEndpointClockUntilForms(t *testing.T) {
	for _, form := range []struct {
		flag string
		want func(now time.Time) string
	}{
		{"2h", func(now time.Time) string { return now.Add(2 * time.Hour).UTC().Format(time.RFC3339) }},
		{"2026-03-09T13:00:00Z", func(time.Time) string { return "2026-03-09T13:00:00Z" }},
	} {
		c, f := clockTest(t)
		if code := c.run(t, "endpoint", "clock-out", "my-agent", "--until", form.flag); code != exitOK {
			t.Fatalf("--until %s: code %d, stderr %q", form.flag, code, c.stderr.String())
		}
		f.mu.Lock()
		got := f.presenceBody["until"]
		f.mu.Unlock()
		if want := form.want(c.clock); got != want {
			t.Errorf("--until %s sent %v, want %s", form.flag, got, want)
		}
	}
	for _, bad := range []string{"tomorrow", "-1h", "0"} {
		c, _ := clockTest(t)
		if code := c.run(t, "endpoint", "clock-in", "my-agent", "--until", bad); code != exitUsage {
			t.Errorf("--until %s: code %d, want a usage error: %q", bad, code, c.stderr.String())
		}
	}
}

func TestEndpointPresenceReadsAndClears(t *testing.T) {
	tc, f := clockTest(t)
	f.mu.Lock()
	f.presenceState = map[string]any{"presence": "out", "source": "operator", "until": "2026-01-05T12:00:00Z",
		"shift": "TZ=America/Los_Angeles Mon-Fri 09:00-13:00", "shift_zone": "America/Los_Angeles", "override": "out",
		"override_until": "2026-01-05T12:00:00Z", "pending": float64(3)}
	f.mu.Unlock()
	if code := tc.run(t, "endpoint", "presence", "my-agent"); code != exitOK {
		t.Fatalf("presence: code %d, stderr %q", code, tc.stderr.String())
	}
	out := tc.stdout.String()
	for _, want := range []string{
		"my-agent is out by operator, changing at 2026-01-05T12:00:00Z; 3 todos waiting for a doorbell.",
		"Shift: TZ=America/Los_Angeles Mon-Fri 09:00-13:00 (read in America/Los_Angeles)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("presence output is missing %q: %q", want, out)
		}
	}
	f.mu.Lock()
	call := f.presenceCalls[0]
	f.mu.Unlock()
	if call != "GET /presence my-agent" {
		t.Fatalf("presence sent %s", call)
	}

	// --clear is DELETE, and prints the route's note.
	tc, f = clockTest(t)
	f.mu.Lock()
	f.presenceNote = "override cleared by you: the shift decides while one is set"
	f.mu.Unlock()
	if code := tc.run(t, "endpoint", "presence", "my-agent", "--clear"); code != exitOK {
		t.Fatalf("presence --clear: code %d, stderr %q", code, tc.stderr.String())
	}
	f.mu.Lock()
	call = f.presenceCalls[0]
	f.mu.Unlock()
	if call != "DELETE /presence my-agent" || !strings.Contains(tc.stdout.String(), "override cleared by you") {
		t.Fatalf("presence --clear sent %s and printed %q", call, tc.stdout.String())
	}
}

func TestEndpointShiftSetsAndClears(t *testing.T) {
	tc, f := clockTest(t)
	shift := "TZ=America/Los_Angeles Mon-Fri 09:00-13:00"
	// The server reports the zone a shift is read in; the CLI only prints it.
	f.mu.Lock()
	f.presenceState = map[string]any{"shift_zone": "America/Los_Angeles", "source": "shift"}
	f.mu.Unlock()
	if code := tc.run(t, "endpoint", "shift", "my-agent", shift); code != exitOK {
		t.Fatalf("shift: code %d, stderr %q", code, tc.stderr.String())
	}
	f.mu.Lock()
	call, body := f.presenceCalls[0], f.presenceBody
	f.mu.Unlock()
	if call != "PUT /shift my-agent" || body["shift"] != shift {
		t.Fatalf("shift sent %s %v", call, body)
	}
	out := tc.stdout.String()
	for _, want := range []string{"Set the shift on my-agent: " + shift + " (read in America/Los_Angeles).", "No re-vend"} {
		if !strings.Contains(out, want) {
			t.Errorf("shift output is missing %q: %q", want, out)
		}
	}

	tc, f = clockTest(t)
	if code := tc.run(t, "endpoint", "shift", "my-agent", "--clear"); code != exitOK {
		t.Fatalf("shift --clear: code %d, stderr %q", code, tc.stderr.String())
	}
	f.mu.Lock()
	call, body = f.presenceCalls[0], f.presenceBody
	f.mu.Unlock()
	v, has := body["shift"]
	if call != "PUT /shift my-agent" || !has || v != nil {
		t.Fatalf("shift --clear sent %s %v, want PUT shift null", call, body)
	}
	if !strings.Contains(tc.stdout.String(), "Cleared the shift on my-agent.") {
		t.Errorf("shift --clear printed %q", tc.stdout.String())
	}
}

func TestEndpointShiftHelpSaysWriteTZ(t *testing.T) {
	tc, _ := clockTest(t)
	// -h is help, exit 0; a missing or doubled argument is a usage error. All print the flag text.
	for _, args := range [][]string{{"endpoint", "shift", "-h"}, {"endpoint", "shift", "my-agent"}, {"endpoint", "shift", "my-agent", "--clear", "x"}} {
		tc.run(t, args...)
	}
	if out := tc.stderr.String(); !strings.Contains(out, "no TZ= prefix is read in") || !strings.Contains(out, "TZ=America/Los_Angeles") {
		t.Errorf("the shift help does not tell the operator to write TZ=: %q", out)
	}
}

func TestEndpointPresenceReportsTheServersRefusal(t *testing.T) {
	tc, f := clockTest(t)
	f.mu.Lock()
	f.presenceFail = 404
	f.mu.Unlock()
	if code := tc.run(t, "endpoint", "clock-out", "not-mine"); code != exitFailure {
		t.Fatalf("a foreign endpoint: code %d, want failure: %q", code, tc.stderr.String())
	}
	if !strings.Contains(tc.stderr.String(), "no endpoint by that name or id belongs to you") {
		t.Errorf("the server's not-found is not shown: %q", tc.stderr.String())
	}
}
