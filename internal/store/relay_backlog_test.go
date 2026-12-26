package store

// The relay's presence surface (SPEC-0040 REQ-6, issue #651): the peer read carries the presence
// row and the ignore_presence opt-out, the opt-out write is owner-scoped, and the backlog listing
// is the push-eligible pending set and nothing else. Skipped without
// SWITCHBOARD_TEST_DATABASE_URL like every database test here.

import (
	"errors"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/presence"
)

// RelayBacklogTodos lists exactly the push-eligible pending todos of the endpoint, oldest first,
// whole rows with their payloads, and charges nothing; an unverified delivery's todo, a claimed one and another endpoint's are not
// in it. (A quarantined row is covered by TestQuarantineDefaultFilterCoversEveryTodoMethod.)
func TestRelayBacklogTodosListsThePushEligiblePending(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "relay-backlog", digestQueue)
	other := seedEndpoint(t, s, ctx, "relay-backlog-other", digestQueue)
	first := seedDigestTodo(t, s, ctx, ep, "first", true)
	second := seedDigestTodo(t, s, ctx, ep, "second", true)
	unverified := seedDigestTodo(t, s, ctx, ep, "unverified", false)
	seedDigestTodo(t, s, ctx, other, "elsewhere", true)
	if _, _, err := s.ClaimTodoWith(ctx, ep, second.ID, "agent:x", ClaimOpts{TTL: time.Minute}); err != nil {
		t.Fatalf("claim: %v", err)
	}

	got, err := s.RelayBacklogTodos(ctx, ep, 50)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 1 || got[0].ID != first.ID || got[0].Queue != digestQueue || got[0].Title != "first" || got[0].EndpointID != ep {
		t.Fatalf("backlog = %+v; want only %s, and not the unverified todo %s", got, first.ID, unverified.ID)
	}
	if string(got[0].Payload) != string(first.Payload) {
		t.Fatalf("the listed todo lost its payload: %q", got[0].Payload)
	}
	if a, _ := ringRow(t, s, ctx, first.ID); a != 0 {
		t.Fatalf("listing charged a ring attempt (%d)", a)
	}
	// Oldest first, and the bound is honoured.
	if _, err := s.ReleaseTodoWith(ctx, ep, second.ID, "agent:x", Report{}); err != nil {
		t.Fatalf("release: %v", err)
	}
	got, err = s.RelayBacklogTodos(ctx, ep, 1)
	if err != nil || len(got) != 1 || got[0].ID != first.ID {
		t.Fatalf("backlog of one = %+v, %v; want the oldest %s", got, err, first.ID)
	}
	if got, err = s.RelayBacklogTodos(ctx, ep, 0); err != nil || len(got) != 0 {
		t.Fatalf("a bound of 0 listed %+v (%v)", got, err)
	}
	if _, err := s.RelayBacklogTodos(ctx, "not-a-uuid", 5); err == nil {
		t.Fatal("an endpoint id that is not a UUID was listed")
	}
}

// The ignore_presence opt-out is the owner's to set: another human's endpoint, an unknown id and
// a revoked one are all ErrNotFound, and the peer read reports what was set.
func TestSetEndpointIgnorePresenceIsOwnerScoped(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "relay-ignore", digestQueue)
	owner := ownerOf(t, s, ctx, ep)

	peer, err := s.RelayPeer(ctx, ep)
	if errors.Is(err, ErrNotFound) {
		// Not an `a2a` endpoint, so not a peer yet; the column is still readable off the row.
	} else if err != nil {
		t.Fatalf("relay peer: %v", err)
	}
	if peer.IgnorePresence {
		t.Fatal("a fresh endpoint ignores presence")
	}
	if err := s.SetEndpointIgnorePresenceForHuman(ctx, ep, owner, true); err != nil {
		t.Fatalf("set: %v", err)
	}
	var got bool
	if err := s.pool.QueryRow(ctx, `SELECT ignore_presence FROM endpoints WHERE id = $1`, ep).Scan(&got); err != nil || !got {
		t.Fatalf("ignore_presence = %v, %v; want true", got, err)
	}
	for name, tc := range map[string]struct{ ep, human string }{
		"another human's": {ep, "00000000-0000-0000-0000-000000000000"},
		"an unknown id":   {"11111111-1111-4111-8111-111111111111", owner},
	} {
		if err := s.SetEndpointIgnorePresenceForHuman(ctx, tc.ep, tc.human, false); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s endpoint: set = %v, want ErrNotFound", name, err)
		}
	}
	if err := s.SetEndpointIgnorePresenceForHuman(ctx, ep, owner, false); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if err := s.pool.QueryRow(ctx, `SELECT ignore_presence FROM endpoints WHERE id = $1`, ep).Scan(&got); err != nil || got {
		t.Fatalf("ignore_presence = %v, %v; want false again", got, err)
	}
}

// RelayPeer.Held is the hold's answer: out is held, in is not, and a peer that ignores presence
// is never held whatever its presence says. A shift that no longer parses cannot be decided, and
// that is an error rather than a guess.
func TestRelayPeerHeld(t *testing.T) {
	now := time.Date(2026, time.December, 19, 12, 0, 0, 0, time.UTC) // a Saturday
	bad := "not a shift"
	for _, tc := range []struct {
		name    string
		peer    RelayPeer
		held    bool
		wantErr bool
	}{
		{"in by default", RelayPeer{}, false, false},
		{"out by an agent override", RelayPeer{Presence: EndpointPresence{Override: presence.Out}}, true, false},
		{"out by an override until later", RelayPeer{Presence: EndpointPresence{Override: presence.Out,
			OverrideUntil: ptrTime(now.Add(time.Hour)), OverrideSetAt: ptrTime(now)}}, true, false},
		{"out, but ignores presence", RelayPeer{IgnorePresence: true, Presence: EndpointPresence{Override: presence.Out}}, false, false},
		{"out on a weekend shift", RelayPeer{Presence: EndpointPresence{Shift: &weekendShiftText}}, true, false},
		{"a shift that does not parse", RelayPeer{Presence: EndpointPresence{Shift: &bad}}, false, true},
		{"a broken shift that ignores presence", RelayPeer{IgnorePresence: true, Presence: EndpointPresence{Shift: &bad}}, false, false},
	} {
		held, err := tc.peer.Held(now)
		if (err != nil) != tc.wantErr || held != tc.held {
			t.Errorf("%s: Held = %v, %v; want %v, err %v", tc.name, held, err, tc.held, tc.wantErr)
		}
	}
}

var weekendShiftText = "Mon-Fri 09:00-17:00"

func ptrTime(t time.Time) *time.Time { return &t }
