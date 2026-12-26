package store

// Tests for the endpoint presence columns (SPEC-0022 REQ-1 "Presence Model", issue #463): a
// vended endpoint is in with nothing set and reads the same through every endpoint read; the
// override and shift writes round-trip and feed presence.Effective; an invalid value is refused
// before anything is written; an unknown endpoint is ErrNotFound; and every write notifies.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/presence"
)

// A freshly vended endpoint is in, by default, with no shift and no override — through the vend
// result, ListEndpoints, the endpoint cards and the dedicated read alike.
// Governing: SPEC-0022 REQ-1 "Presence Model" (scenario "Default is in").
func TestEndpointPresenceDefaultsToIn(t *testing.T) {
	s, ctx := testStore(t)
	h := mustHuman(t, s, ctx, "pocket|presence-default", "Presence Default")
	ag := mustAgent(t, s, ctx, h.ID, "presence-default-bot")
	ep := mustEndpoint(t, s, ctx, ag.ID, "presence-hash-default")

	assertDefault := func(where string, p EndpointPresence) {
		t.Helper()
		if p.Shift != nil || p.Override != "" || p.OverrideUntil != nil || p.OverrideSetAt != nil ||
			p.OverrideBy != "" || p.ChangedAt != nil || p.ChangedBy != "" {
			t.Fatalf("%s: a default endpoint carries presence state: %+v", where, p)
		}
		if p.Seen != presence.In {
			t.Fatalf("%s: presence_seen = %q, want in", where, p.Seen)
		}
		pres, src, until, err := p.Effective(time.Now())
		if err != nil || pres != presence.In || src != presence.SourceDefault || until != nil {
			t.Fatalf("%s: Effective = (%q, %q, %v, %v), want (in, default, nil)", where, pres, src, until, err)
		}
	}
	assertDefault("vend", ep.Presence)

	eps, err := s.ListEndpoints(ctx, ag.ID)
	if err != nil || len(eps) != 1 {
		t.Fatalf("list endpoints: %v (%d)", err, len(eps))
	}
	assertDefault("ListEndpoints", eps[0].Presence)

	cards, err := s.ListEndpointCards(ctx, h.ID)
	if err != nil || len(cards) != 1 {
		t.Fatalf("list endpoint cards: %v (%d)", err, len(cards))
	}
	assertDefault("ListEndpointCards", cards[0].Presence)

	live, err := s.EndpointPresence(ctx, ep.ID)
	if err != nil {
		t.Fatalf("read endpoint presence: %v", err)
	}
	assertDefault("EndpointPresence", live)

	if _, err := s.EndpointPresence(ctx, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown endpoint presence: err = %v, want ErrNotFound", err)
	}
}

// An override and a shift round-trip through the row and feed the pure rule: a clock-out on the
// weekday shift is out until the shift's end, then by shift; clearing the override hands the
// endpoint back to the shift; setting no shift makes an endless clock-out endless.
// Governing: SPEC-0022 REQ-1 "Presence Model" (scenarios "A shift boundary ends an override",
// "Override without a shift"); REQ-2 (scenario "Owner sets a shift").
func TestEndpointPresenceWritesFeedEffective(t *testing.T) {
	s, ctx := testStore(t)
	h := mustHuman(t, s, ctx, "pocket|presence-writes", "Presence Writes")
	ag := mustAgent(t, s, ctx, h.ID, "presence-writes-bot")
	ep := mustEndpoint(t, s, ctx, ag.ID, "presence-hash-writes")

	shift := "TZ=America/Los_Angeles Mon-Fri 09:00-13:00"
	p, err := s.SetEndpointShift(ctx, ep.ID, &shift)
	if err != nil {
		t.Fatalf("set shift: %v", err)
	}
	if p.Shift == nil || *p.Shift != shift || p.Override != "" {
		t.Fatalf("after set shift: %+v", p)
	}
	// Scope is untouched by a shift: it is not part of it.
	if again, err := s.EndpointPresence(ctx, ep.ID); err != nil || again.Shift == nil || *again.Shift != shift {
		t.Fatalf("shift did not round-trip: %+v %v", again, err)
	}
	eps, err := s.ListEndpoints(ctx, ag.ID)
	if err != nil || len(eps) != 1 || eps[0].Presence.Shift == nil || *eps[0].Presence.Shift != shift ||
		len(eps[0].ScopeQueues) != len(ep.ScopeQueues) || len(eps[0].ScopeVerbs) != len(ep.ScopeVerbs) {
		t.Fatalf("ListEndpoints after set shift: %+v %v", eps, err)
	}

	mon10 := time.Date(2026, time.March, 9, 10, 0, 0, 0, la())
	p, err = s.SetEndpointOverride(ctx, ep.ID, Override{Presence: presence.Out, By: PresenceByAgent})
	if err != nil {
		t.Fatalf("clock out: %v", err)
	}
	if p.Override != presence.Out || p.OverrideBy != PresenceByAgent || p.OverrideUntil != nil || p.OverrideSetAt == nil {
		t.Fatalf("after clock out: %+v", p)
	}
	// The stored anchor is the database's now; evaluate the rule against this row with the
	// anchor the scenario names, 10:00 Monday inside the shift.
	anchored := p
	anchored.OverrideSetAt = &mon10
	steps := []struct {
		now        time.Time
		want       string
		wantSource string
		wantUntil  string
	}{
		{mon10, presence.Out, presence.SourceAgent, "2026-03-09 13:00"},
		{mon10.Add(3 * time.Hour), presence.Out, presence.SourceShift, "2026-03-10 09:00"},
		{time.Date(2026, time.March, 10, 9, 0, 0, 0, la()), presence.In, presence.SourceShift, "2026-03-10 13:00"},
	}
	for _, step := range steps {
		pres, src, until, err := anchored.Effective(step.now)
		if err != nil || pres != step.want || src != step.wantSource {
			t.Fatalf("at %s: (%q, %q, %v, %v), want (%q, %q)", step.now, pres, src, until, err, step.want, step.wantSource)
		}
		if until == nil || until.Format("2006-01-02 15:04") != step.wantUntil {
			t.Fatalf("at %s: until = %v, want %s", step.now, until, step.wantUntil)
		}
	}

	p, err = s.ClearEndpointOverride(ctx, ep.ID)
	if err != nil || p.Override != "" || p.OverrideBy != "" || p.OverrideSetAt != nil {
		t.Fatalf("clear override: %+v %v", p, err)
	}
	if pres, src, _, err := p.Effective(time.Date(2026, time.March, 9, 20, 0, 0, 0, la())); err != nil ||
		pres != presence.Out || src != presence.SourceShift {
		t.Fatalf("after clear, Monday evening: (%q, %q, %v)", pres, src, err)
	}

	// No shift plus an endless out override stays out indefinitely.
	if _, err := s.SetEndpointShift(ctx, ep.ID, nil); err != nil {
		t.Fatalf("clear shift: %v", err)
	}
	p, err = s.SetEndpointOverride(ctx, ep.ID, Override{Presence: presence.Out, By: "operator:" + h.ID})
	if err != nil {
		t.Fatalf("operator clock out: %v", err)
	}
	pres, src, until, err := p.Effective(time.Now().Add(365 * 24 * time.Hour))
	if err != nil || pres != presence.Out || src != presence.SourceOperator || until != nil {
		t.Fatalf("endless override: (%q, %q, %v, %v)", pres, src, until, err)
	}

	// An operator override with a fixed end ends at it.
	end := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	p, err = s.SetEndpointOverride(ctx, ep.ID, Override{Presence: presence.In, By: "operator:" + h.ID, Until: &end})
	if err != nil || p.OverrideUntil == nil || !p.OverrideUntil.Equal(end) {
		t.Fatalf("override with until: %+v %v", p, err)
	}
	if pres, _, until, _ := p.Effective(end.Add(-time.Minute)); pres != presence.In || until == nil || !until.Equal(end) {
		t.Fatalf("before until: (%q, %v)", pres, until)
	}
}

// An invalid shift, presence or origin is refused before anything is written, and the stored
// state is unchanged.
// Governing: SPEC-0022 REQ-2 (scenario "Invalid shift": the stored shift is unchanged).
func TestEndpointPresenceRefusesInvalidValues(t *testing.T) {
	s, ctx := testStore(t)
	h := mustHuman(t, s, ctx, "pocket|presence-invalid", "Presence Invalid")
	ag := mustAgent(t, s, ctx, h.ID, "presence-invalid-bot")
	ep := mustEndpoint(t, s, ctx, ag.ID, "presence-hash-invalid")

	bad := "Mon 09:00-09:00"
	if _, err := s.SetEndpointShift(ctx, ep.ID, &bad); !errors.Is(err, presence.ErrInvalidShift) {
		t.Fatalf("an invalid shift: err = %v, want one wrapping presence.ErrInvalidShift", err)
	}
	for _, label := range []string{"blank", "unknown zone"} {
		v := map[string]string{"blank": "  ", "unknown zone": "TZ=Mars/Olympus_Mons Mon 09:00-13:00"}[label]
		if _, err := s.SetEndpointShift(ctx, ep.ID, &v); !errors.Is(err, presence.ErrInvalidShift) {
			t.Fatalf("%s shift: err = %v, want one wrapping presence.ErrInvalidShift", label, err)
		}
	}
	for _, o := range []Override{
		{Presence: "away", By: PresenceByAgent},
		{Presence: presence.Out, By: ""},
		{Presence: presence.Out, By: "operator:"},
		{Presence: presence.Out, By: "operator:a b"},
		{Presence: presence.Out, By: "shift"},
	} {
		if _, err := s.SetEndpointOverride(ctx, ep.ID, o); !errors.Is(err, ErrInvalidOverride) {
			t.Fatalf("override %+v: err = %v, want ErrInvalidOverride", o, err)
		}
	}
	p, err := s.EndpointPresence(ctx, ep.ID)
	if err != nil || p.Shift != nil || p.Override != "" || p.OverrideSetAt != nil {
		t.Fatalf("a refused write changed the row: %+v %v", p, err)
	}
	// An invalid value is refused before the endpoint is even looked up; a valid one is not found.
	for _, err := range []error{
		func() error {
			sh := "Mon 09:00-13:00"
			_, e := s.SetEndpointShift(ctx, "00000000-0000-0000-0000-000000000000", &sh)
			return e
		}(),
		func() error {
			_, e := s.SetEndpointOverride(ctx, "00000000-0000-0000-0000-000000000000", Override{Presence: presence.Out, By: PresenceByAgent})
			return e
		}(),
		func() error { _, e := s.ClearEndpointOverride(ctx, "00000000-0000-0000-0000-000000000000"); return e }(),
	} {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown endpoint: err = %v, want ErrNotFound", err)
		}
	}
}

// Every presence write notifies endpoint_presence with the endpoint id, so an instance holding a
// cached copy of the columns can refresh it without polling.
func TestEndpointPresenceWritesNotify(t *testing.T) {
	s, ctx := testStore(t)
	h := mustHuman(t, s, ctx, "pocket|presence-notify", "Presence Notify")
	ag := mustAgent(t, s, ctx, h.ID, "presence-notify-bot")
	ep := mustEndpoint(t, s, ctx, ag.ID, "presence-hash-notify")

	// A dedicated connection, so the LISTEN is not rounded up into the pool behind the writer.
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `LISTEN endpoint_presence`); err != nil {
		t.Fatalf("listen: %v", err)
	}
	// Drain whatever an earlier test left queued on this connection; none is expected.
	drainCtx, cancelDrain := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancelDrain()
	_, _ = conn.Conn().WaitForNotification(drainCtx)

	expect := func(after string) {
		t.Helper()
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		n, err := conn.Conn().WaitForNotification(waitCtx)
		if err != nil {
			t.Fatalf("no notification after %s: %v", after, err)
		}
		if n.Channel != "endpoint_presence" || n.Payload != ep.ID {
			t.Fatalf("notification after %s = %s/%q, want endpoint_presence/%s", after, n.Channel, n.Payload, ep.ID)
		}
	}
	shift := "Mon 09:00-13:00"
	if _, err := s.SetEndpointShift(ctx, ep.ID, &shift); err != nil {
		t.Fatalf("set shift: %v", err)
	}
	expect("set shift")
	if _, err := s.SetEndpointOverride(ctx, ep.ID, Override{Presence: presence.Out, By: PresenceByAgent}); err != nil {
		t.Fatalf("set override: %v", err)
	}
	expect("set override")
	if _, err := s.ClearEndpointOverride(ctx, ep.ID); err != nil {
		t.Fatalf("clear override: %v", err)
	}
	expect("clear override")
}

// la is the zone the wall-clock expectations above are built in.
func la() *time.Location {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		panic(err)
	}
	return loc
}
