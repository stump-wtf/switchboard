package mcp

// The SPEC-0022 presence self verbs over a fake store: the shape every verb returns, the boundary
// arithmetic of clock_out and clock_in, idempotence on repeated calls, and the `for` cap. The
// store-backed columns (override_by, override_set_at) and the pending count are asserted against
// the real database in presence_verbs_db_test.go.
//
// Governing: ADR-0027; SPEC-0022 REQ "Presence Verbs", REQ "Self Verbs Are Unscoped".

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stump-wtf/switchboard/internal/store"
)

// monday is 2026-01-05, a Monday; every scenario time in this file is a clock time on it.
var monday = time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)

// at is a Monday clock time, in UTC.
func at(hour, min int) time.Time {
	return monday.Add(time.Duration(hour)*time.Hour + time.Duration(min)*time.Minute)
}

const weeklyShift = "Mon-Fri 09:00-13:00"

// presenceHarness is one vended session over a presence fake, plus a second endpoint that no self
// verb may touch.
type presenceHarness struct {
	t     *testing.T
	ctx   context.Context
	f     *presenceFake
	h     *Handler
	cs    *sdk.ClientSession
	epID  string
	other string
}

// newPresenceHarness vends an endpoint holding only `verbs` (never a self verb) with the given shift.
func newPresenceHarness(t *testing.T, now time.Time, shift string, verbs ...string) *presenceHarness {
	t.Helper()
	f := newPresenceFake(now)
	const slug = "presence-agent-99"
	hp := &presenceHarness{t: t, f: f, epID: endpointIDFor(slug), other: endpointIDFor("presence-other-99")}
	var cancel context.CancelFunc
	hp.ctx, cancel = context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)

	f.seed(hp.epID, shift, "", nil, "")
	f.seed(hp.other, "", "", nil, "")
	token := vend(t, f.fakeStore, slug, []string{"reviews"}, verbs)

	h := New(f, slog.New(slog.NewTextHandler(io.Discard, nil)))
	h.now = func() time.Time {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.now
	}
	r := chi.NewRouter()
	r.Mount("/mcp", h.Routes())
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	t.Cleanup(h.Close)
	hp.h = h
	cs, err := connect(t, hp.ctx, ts.URL+"/mcp/"+slug, token)
	if err != nil {
		t.Fatalf("initialize handshake: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	hp.cs = cs
	return hp
}

// advance moves both the handler's clock and the fake's to a Monday clock time.
func (hp *presenceHarness) advance(hour, min int) {
	hp.f.mu.Lock()
	hp.f.now = at(hour, min)
	hp.f.mu.Unlock()
}

// advanceBy moves both clocks forward by d.
func (hp *presenceHarness) advanceBy(d time.Duration) {
	hp.f.mu.Lock()
	hp.f.now = hp.f.now.Add(d)
	hp.f.mu.Unlock()
}

// call is the verb under test, asserting on a JSON view of the structured output.
func (hp *presenceHarness) call(verb string, args map[string]any) map[string]any {
	hp.t.Helper()
	res, err := hp.cs.CallTool(hp.ctx, &sdk.CallToolParams{Name: verb, Arguments: args})
	if err != nil {
		hp.t.Fatalf("tools/call %s: %v", verb, err)
	}
	if res.IsError {
		hp.t.Fatalf("tools/call %s returned tool error: %s", verb, contentText(res))
	}
	b, err := json.Marshal(res.StructuredContent)
	if err != nil {
		hp.t.Fatalf("marshal structured content: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		hp.t.Fatalf("decode structured content: %v", err)
	}
	return out
}

// wantState asserts the fields of the one shape every self verb returns. A zero want string is
// "absent or null"; `override` and `override_until` are absent when no override is set.
func (hp *presenceHarness) wantState(got map[string]any, p, source, until, shift, override, overrideUntil string) {
	hp.t.Helper()
	for field, w := range map[string]string{
		"presence": p, "source": source, "until": until, "shift": shift,
		"override": override, "override_until": overrideUntil,
	} {
		v, ok := got[field]
		if w == "" {
			if ok && v != nil {
				hp.t.Fatalf("%s = %v, want absent or null (result %v)", field, v, got)
			}
			continue
		}
		if !ok || v != w {
			hp.t.Fatalf("%s = %v, want %q (result %v)", field, v, w, got)
		}
	}
}

// otherUntouched asserts the second endpoint's row is exactly what it was seeded as.
func (hp *presenceHarness) otherUntouched() {
	hp.t.Helper()
	if row := hp.f.row(hp.other); row != (store.EndpointPresence{Seen: "in"}) {
		hp.t.Fatalf("another endpoint's presence changed: %+v", row)
	}
}

const (
	rfcMonThi  = "2026-01-05T13:00:00Z"
	rfcMonTwo2 = "2026-01-05T22:00:00Z"
	rfcMonNine = "2026-01-05T09:00:00Z"
	rfcTueNine = "2026-01-06T09:00:00Z"
)

func TestPresenceDefaultIsIn(t *testing.T) {
	hp := newPresenceHarness(t, at(10, 0), "")
	hp.f.pending[hp.epID] = 3
	got := hp.call("presence", map[string]any{})
	hp.wantState(got, "in", "default", "", "", "", "")
	if got["pending"] != float64(3) {
		t.Fatalf("pending = %v, want 3", got["pending"])
	}
	if got["shift_zone"] != "" {
		t.Fatalf("shift_zone = %v, want empty with no shift", got["shift_zone"])
	}
	if hp.f.writeCount() != 0 {
		t.Fatalf("presence wrote %d times, want none", hp.f.writeCount())
	}
}

// REQ-3 "Agent clocks out before stopping": no shift, an out override with no end, by the agent.
func TestClockOutWithoutShiftIsEndless(t *testing.T) {
	hp := newPresenceHarness(t, at(10, 0), "")
	got := hp.call("clock_out", map[string]any{})
	hp.wantState(got, "out", "agent", "", "", "out", "")

	row := hp.f.row(hp.epID)
	if row.OverrideBy != store.PresenceByAgent || row.OverrideUntil != nil {
		t.Fatalf("stored override = %+v, want an endless one by the agent", row)
	}
	if row.OverrideSetAt == nil || !row.OverrideSetAt.Equal(at(10, 0)) {
		t.Fatalf("override_set_at = %v, want the time of the call", row.OverrideSetAt)
	}
	hp.otherUntouched()
}

// REQ-3 "Clock-out expires at the next boundary, not the next shift start": the override ends at
// 13:00 Monday, the shift's END, and the shift decides from there.
func TestClockOutEndsAtNextBoundary(t *testing.T) {
	hp := newPresenceHarness(t, at(10, 0), weeklyShift)
	got := hp.call("clock_out", map[string]any{})
	hp.wantState(got, "out", "agent", rfcMonThi, weeklyShift, "out", rfcMonThi)

	if u := hp.f.row(hp.epID).OverrideUntil; u == nil || !u.Equal(at(13, 0)) {
		t.Fatalf("stored override_until = %v, want 13:00 Monday", u)
	}

	// The override is over at 13:00; the shift keeps the endpoint out, so `presence` now reports
	// the shift as the decision and Tuesday's start as the next change.
	// `presence` answers the next ACTUAL change instead: the override ends at 13:00, the shift keeps
	// the endpoint out past it, and the next change is Tuesday's start.
	hp.wantState(hp.call("presence", map[string]any{}), "out", "agent", rfcTueNine, weeklyShift, "out", rfcMonThi)
	hp.advance(14, 0)
	hp.wantState(hp.call("presence", map[string]any{}), "out", "shift", rfcTueNine, weeklyShift, "out", rfcMonThi)
	// A clock-out made outside the shift ends at the next boundary, which here is its START.
	hp.advance(20, 0)
	hp.call("clock_out", map[string]any{})
	if u := hp.f.row(hp.epID).OverrideUntil; u == nil || !u.Equal(at(9, 0).AddDate(0, 0, 1)) {
		t.Fatalf("stored override_until = %v, want 09:00 Tuesday", u)
	}
}

// REQ-3 "Late clock-in outside a shift".
func TestClockInOutsideShiftRunsForFor(t *testing.T) {
	hp := newPresenceHarness(t, at(20, 0), weeklyShift)
	got := hp.call("clock_in", map[string]any{"for": "2h"})
	hp.wantState(got, "in", "agent", rfcMonTwo2, weeklyShift, "in", rfcMonTwo2)

	row := hp.f.row(hp.epID)
	if row.OverrideBy != store.PresenceByAgent || row.OverrideSetAt == nil || !row.OverrideSetAt.Equal(at(20, 0)) {
		t.Fatalf("stored override = %+v, want an in override by the agent stamped at the call", row)
	}
	hp.advance(22, 0)
	hp.wantState(hp.call("presence", map[string]any{}), "out", "shift", rfcTueNine, weeklyShift, "in", rfcMonTwo2)
}

// REQ-3 "Clock-in cap": the default is 1h.
func TestClockInDefaultsToOneHour(t *testing.T) {
	hp := newPresenceHarness(t, at(20, 0), weeklyShift)
	got := hp.call("clock_in", map[string]any{})
	hp.wantState(got, "in", "agent", "2026-01-05T21:00:00Z", weeklyShift, "in", "2026-01-05T21:00:00Z")
}

// REQ-3 "Clock-in crossing a shift start": in until 09:00, the earlier of 10:00 and the start.
func TestClockInStopsAtShiftStart(t *testing.T) {
	hp := newPresenceHarness(t, at(8, 0), weeklyShift)
	got := hp.call("clock_in", map[string]any{"for": "2h"})
	hp.wantState(got, "in", "agent", rfcMonNine, weeklyShift, "in", rfcMonNine)

	// From 09:00 the shift decides.
	hp.wantState(hp.call("presence", map[string]any{}), "in", "agent", rfcMonThi, weeklyShift, "in", rfcMonNine) // still in at 09:00: no change until 13:00
	hp.advance(9, 30)
	hp.wantState(hp.call("presence", map[string]any{}), "in", "shift", rfcMonThi, weeklyShift, "in", rfcMonNine)
}

// REQ-3 "Clock-in inside a shift only clears a clock-out".
func TestClockInInsideShiftClearsClockOut(t *testing.T) {
	hp := newPresenceHarness(t, at(10, 0), weeklyShift)
	hp.call("clock_out", map[string]any{})
	hp.advance(11, 0)
	got := hp.call("clock_in", map[string]any{"for": "8h"})
	hp.wantState(got, "in", "shift", rfcMonThi, weeklyShift, "", "")
	if row := hp.f.row(hp.epID); row.Override != "" || row.OverrideUntil != nil {
		t.Fatalf("clock_in inside a shift set an override: %+v", row)
	}
	hp.advance(13, 0)
	hp.wantState(hp.call("presence", map[string]any{}), "out", "shift", rfcTueNine, weeklyShift, "", "")
}

func TestClockInForRefusals(t *testing.T) {
	for _, forStr := range []string{"9h", "8h01m", "0", "0s", "-1h", "soon", "2", "1d"} {
		hp := newPresenceHarness(t, at(20, 0), weeklyShift)
		msg := callErr(t, hp.ctx, hp.cs, "clock_in", map[string]any{"for": forStr}, codeInvalidArgument)
		if !strings.Contains(msg, "for") {
			t.Fatalf("clock_in for %q error %q does not name the argument", forStr, msg)
		}
		if row := hp.f.row(hp.epID); row.Override != "" || hp.f.writeCount() != 0 {
			t.Fatalf("clock_in for %q changed presence: %+v, %d writes", forStr, row, hp.f.writeCount())
		}
	}
	// The cap itself is allowed, and still stops at the next shift start.
	hp := newPresenceHarness(t, at(4, 0), weeklyShift)
	hp.wantState(hp.call("clock_in", map[string]any{"for": "8h"}), "in", "agent", rfcMonNine, weeklyShift, "in", rfcMonNine)
}

// REQ-3 "Repeated clock-out" / repeated clock_in: the same state, and no second write — so nothing
// downstream (a digest, another doorbell) can be triggered by the repeat. A repeat neither
// extends nor shortens the clock-in already running.
func TestRepeatedSelfVerbsWriteNothing(t *testing.T) {
	hp := newPresenceHarness(t, at(10, 0), weeklyShift)
	first := hp.call("clock_out", map[string]any{})
	second := hp.call("clock_out", map[string]any{})
	for k, v := range first {
		if second[k] != v {
			t.Fatalf("repeated clock_out %s = %v, want %v", k, second[k], v)
		}
	}
	if n := hp.f.writeCount(); n != 1 {
		t.Fatalf("repeated clock_out wrote %d times, want 1", n)
	}

	hp.advance(20, 0)
	a := hp.call("clock_in", map[string]any{"for": "2h"})
	hp.advance(20, 30)
	b := hp.call("clock_in", map[string]any{"for": "2h"})
	if a["until"] != b["until"] || b["until"] != rfcMonTwo2 {
		t.Fatalf("repeated clock_in until = %v then %v, want %s both times: a repeat must not shorten a clock-in", a["until"], b["until"], rfcMonTwo2)
	}
	if n := hp.f.writeCount(); n != 2 {
		t.Fatalf("repeated clock_in wrote %d times in total, want 2", n)
	}
	hp.otherUntouched()
}

// Security: the 8-hour cap is what bounds an injected clock_in. However often a prompt injection
// makes the agent clock in, no call keeps it in past a shift boundary, and the last one keeps it in
// for at most 8h — so the endpoint still goes out.
func TestInjectedClockInCannotOutlastTheShift(t *testing.T) {
	hp := newPresenceHarness(t, at(12, 59), weeklyShift)
	// Inside the shift a clock_in only clears a clock-out: the shift puts the endpoint out at 13:00.
	for i := 0; i < 5; i++ {
		hp.call("clock_in", map[string]any{"for": "8h"})
	}
	hp.advance(13, 0)
	hp.wantState(hp.call("presence", map[string]any{}), "out", "shift", rfcTueNine, weeklyShift, "", "")

	// Outside it, repeated maximum clock-ins end at the latest 8h after the last call, and never
	// past the next shift start once the endpoint is inside one.
	hp.advance(13, 1)
	for i := 0; i < 20; i++ {
		hp.call("clock_in", map[string]any{"for": "8h"})
		hp.advanceBy(time.Minute)
	}
	// Twenty maximum clock-ins, the last at 13:20: still out by 21:01 + 8h at the very latest.
	hp.advanceBy(8 * time.Hour)
	hp.wantState(hp.call("presence", map[string]any{}), "out", "shift", rfcTueNine, weeklyShift, "in", "2026-01-05T21:01:00Z")
}

// A zone-less shift is read in UTC, and the verb says so.
func TestPresenceReportsZoneLessShiftAsUTC(t *testing.T) {
	hp := newPresenceHarness(t, at(20, 0), "Mon-Fri 09:00-13:00")
	got := hp.call("presence", map[string]any{})
	if got["shift_zone"] != "UTC" {
		t.Fatalf("shift_zone = %v, want UTC", got["shift_zone"])
	}
	if note, _ := got["note"].(string); !strings.Contains(note, "no TZ= prefix") || !strings.Contains(note, "UTC") {
		t.Fatalf("note = %q, want it to say the shift has no TZ= prefix and is read in UTC", got["note"])
	}

	// A zoned shift names its zone and carries no note.
	hp.f.mu.Lock()
	*hp.f.rows[hp.epID].Shift = "TZ=America/Los_Angeles Mon-Fri 09:00-13:00"
	hp.f.mu.Unlock()
	got = hp.call("presence", map[string]any{})
	if got["shift_zone"] != "America/Los_Angeles" {
		t.Fatalf("shift_zone = %v, want America/Los_Angeles", got["shift_zone"])
	}
	if _, ok := got["note"]; ok {
		t.Fatalf("a zoned shift carries a note: %v", got)
	}
	// 20:00 UTC is 12:00 in Los Angeles: inside the shift, until 13:00 Pacific (21:00 UTC).
	if got["presence"] != "in" || got["until"] != "2026-01-05T21:00:00Z" {
		t.Fatalf("zoned shift decided %v until %v, want in until 21:00Z", got["presence"], got["until"])
	}
}

func TestPresenceStoreFailuresAreInternal(t *testing.T) {
	hp := newPresenceHarness(t, at(10, 0), "")
	hp.f.mu.Lock()
	hp.f.readErr = context.DeadlineExceeded
	hp.f.mu.Unlock()
	for _, v := range SelfVerbs() {
		if msg := callErr(t, hp.ctx, hp.cs, v, map[string]any{}, codeInternal); strings.Contains(msg, "Deadline") {
			t.Fatalf("%s leaked the store error: %q", v, msg)
		}
	}

	// A store without the presence seam answers the same stable code rather than a fabricated state.
	f := newFakeStore()
	token := vend(t, f, "agent-a-11111111", nil, nil)
	ts := newTestServer(t, f)
	cs, err := connect(t, hp.ctx, ts.URL+"/mcp/agent-a-11111111", token)
	if err != nil {
		t.Fatalf("initialize handshake: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	callErr(t, hp.ctx, cs, "clock_out", map[string]any{}, codeInternal)
}

// An operator's override outlives the agent's self verbs (issue #468, settled for SPEC-0022 REQ-7:
// an operator override "lasts until the operator clears it or sets presence again"). Read literally,
// REQ "Presence Verbs" had clock_in clear "any" out override — which with no shift left an endpoint
// in with no end after its operator had time-boxed it out, and had clock_out replace an operator's
// in unconditionally. The verb now refuses, with a reason, and writes nothing.

// clock_in does not clear an operator's time-boxed clock-out, with or without a shift.
func TestClockInCannotEndAnOperatorClockOut(t *testing.T) {
	for _, tc := range []struct{ label, shift string }{
		{"no shift", ""}, {"inside a shift", weeklyShift},
	} {
		hp := newPresenceHarness(t, at(10, 0), tc.shift)
		until := at(12, 0)
		hp.f.seed(hp.epID, tc.shift, "out", &until, "operator:human-1")
		before := hp.f.row(hp.epID)

		msg := callErr(t, hp.ctx, hp.cs, "clock_in", nil, codeConflict)
		if !strings.Contains(msg, "clocked this endpoint out until "+rfcMonNoon) || !strings.Contains(msg, "clock_in cannot end it") {
			t.Fatalf("%s: refusal %q does not say who decided and until when", tc.label, msg)
		}
		if row := hp.f.row(hp.epID); row != before || hp.f.writeCount() != 0 {
			t.Fatalf("%s: a refused clock_in changed presence: %+v, %d writes", tc.label, row, hp.f.writeCount())
		}
		hp.wantState(hp.call("presence", nil), "out", "operator", rfcMonNoon, tc.shift, "out", rfcMonNoon)
	}
	// With no end, the refusal says so.
	hp := newPresenceHarness(t, at(10, 0), "")
	hp.f.seed(hp.epID, "", "out", nil, "operator:human-1")
	msg := callErr(t, hp.ctx, hp.cs, "clock_in", map[string]any{"for": "2h"}, codeConflict)
	if !strings.Contains(msg, "clocked this endpoint out with no end") {
		t.Fatalf("refusal %q does not say the clock-out has no end", msg)
	}
	if hp.f.writeCount() != 0 {
		t.Fatalf("a refused clock_in wrote %d times", hp.f.writeCount())
	}
}

// clock_out does not replace an operator's clock-in.
func TestClockOutCannotEndAnOperatorClockIn(t *testing.T) {
	for _, tc := range []struct {
		label, shift string
		until        *time.Time
	}{
		{"no shift, no end", "", nil}, {"time-boxed", "", timePtr(at(18, 0))}, {"inside a shift", weeklyShift, nil},
	} {
		hp := newPresenceHarness(t, at(10, 0), tc.shift)
		hp.f.seed(hp.epID, tc.shift, "in", tc.until, "operator:human-1")
		before := hp.f.row(hp.epID)

		msg := callErr(t, hp.ctx, hp.cs, "clock_out", nil, codeConflict)
		if !strings.Contains(msg, "clock_out cannot end it") || !strings.Contains(msg, "clocked this endpoint in") {
			t.Fatalf("%s: refusal %q does not say who decided", tc.label, msg)
		}
		if row := hp.f.row(hp.epID); row != before || hp.f.writeCount() != 0 {
			t.Fatalf("%s: a refused clock_out changed presence: %+v, %d writes", tc.label, row, hp.f.writeCount())
		}
		hp.otherUntouched()
	}
}

// A verb that agrees with the operator's decision is a no-op: it answers the state and writes
// nothing, so it neither shortens nor extends what the operator set.
func TestSelfVerbsAgreeingWithOperatorWriteNothing(t *testing.T) {
	hp := newPresenceHarness(t, at(10, 0), "")
	until := at(12, 0)
	hp.f.seed(hp.epID, "", "in", &until, "operator:human-1")
	hp.wantState(hp.call("clock_in", map[string]any{"for": "8h"}), "in", "operator", rfcMonNoon, "", "in", rfcMonNoon)

	hp.f.seed(hp.epID, "", "out", &until, "operator:human-1")
	hp.wantState(hp.call("clock_out", nil), "out", "operator", rfcMonNoon, "", "out", rfcMonNoon)
	if hp.f.writeCount() != 0 {
		t.Fatalf("a verb agreeing with the operator wrote %d times", hp.f.writeCount())
	}
}

// An operator override that is no longer live blocks nothing: once its end has passed, or a shift
// boundary has ended it, the agent's verbs act on the row as before.
func TestSelfVerbsActOnceTheOperatorOverrideHasEnded(t *testing.T) {
	// Its time box has passed.
	hp := newPresenceHarness(t, at(10, 0), "")
	until := at(11, 0)
	hp.f.seed(hp.epID, "", "out", &until, "operator:human-1")
	hp.advance(12, 0)
	hp.wantState(hp.call("clock_out", nil), "out", "agent", "", "", "out", "")
	if row := hp.f.row(hp.epID); row.OverrideBy != store.PresenceByAgent {
		t.Fatalf("after the operator's end the agent's override was not set: %+v", row)
	}

	// A shift boundary ended it: set at 10:00 inside the shift, ended at 13:00.
	hp = newPresenceHarness(t, at(10, 0), weeklyShift)
	hp.f.seed(hp.epID, weeklyShift, "in", nil, "operator:human-1")
	hp.advance(14, 0)
	hp.wantState(hp.call("clock_in", map[string]any{"for": "2h"}), "in", "agent", rfcMonFou, weeklyShift, "in", rfcMonFou)
}

const rfcMonNoon = "2026-01-05T12:00:00Z"
const rfcMonFou = "2026-01-05T16:00:00Z"

// timePtr is a pointer to t, for seeding a time-boxed override.
func timePtr(t time.Time) *time.Time { return &t }
