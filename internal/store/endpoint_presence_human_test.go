package store

// Tests for the owner-scoped presence reads and writes (SPEC-0022 REQ-7 "Operator Presence
// Controls", REQ-2 "Shift Schedule"; issue #468): ownership is bound into each statement, so
// another human's endpoint and an unknown id are the same ErrNotFound and nothing changes, and a
// revoked endpoint the human owns is ErrConflict.

import (
	"context"
	"errors"
	"testing"

	"github.com/stump-wtf/switchboard/internal/presence"
)

// presencePair vends one endpoint for each of two humans, so a foreign write has a real target.
func presencePair(t *testing.T, s *Store, ctx context.Context, tag string) (Human, Endpoint, Human, Endpoint) {
	mine := mustHuman(t, s, ctx, "pocket|presence-mine-"+tag, "Presence Mine "+tag)
	mineEp := mustEndpoint(t, s, ctx, mustAgent(t, s, ctx, mine.ID, "presence-mine-bot-"+tag).ID, "presence-hash-mine-"+tag)
	theirs := mustHuman(t, s, ctx, "pocket|presence-theirs-"+tag, "Presence Theirs "+tag)
	theirsEp := mustEndpoint(t, s, ctx, mustAgent(t, s, ctx, theirs.ID, "presence-theirs-bot-"+tag).ID, "presence-hash-theirs-"+tag)
	return mine, mineEp, theirs, theirsEp
}

// No human can read or change another human's presence or shift: every owner-scoped call answers
// ErrNotFound for a foreign endpoint, the row is byte-for-byte what it was, and the answer is the
// same one an unknown id gets.
// Governing: SPEC-0022 REQ-7 scenario "Foreign endpoint"; Security "one human cannot read or
// change another human's presence".
func TestPresenceForHumanIsOwnerScoped(t *testing.T) {
	s, ctx := testStore(t)
	mine, mineEp, theirs, theirsEp := presencePair(t, s, ctx, "scoped")
	by := PresenceByOperator + ":" + theirs.ID
	shift := "TZ=America/Los_Angeles Mon-Fri 09:00-13:00"

	before, err := s.EndpointPresence(ctx, theirsEp.ID)
	if err != nil {
		t.Fatalf("read foreign endpoint: %v", err)
	}
	calls := map[string]func() error{
		"read": func() error { _, e := s.EndpointPresenceForHuman(ctx, theirsEp.ID, mine.ID); return e },
		"set": func() error {
			_, e := s.SetEndpointOverrideForHuman(ctx, theirsEp.ID, mine.ID, Override{Presence: presence.Out, By: by})
			return e
		},
		"clear": func() error { _, e := s.ClearEndpointOverrideForHuman(ctx, theirsEp.ID, mine.ID); return e },
		"shift": func() error { _, e := s.SetEndpointShiftForHuman(ctx, theirsEp.ID, mine.ID, &shift); return e },
		"unset": func() error { _, e := s.SetEndpointShiftForHuman(ctx, theirsEp.ID, mine.ID, nil); return e },
		"unknown": func() error {
			_, e := s.SetEndpointOverrideForHuman(ctx, "00000000-0000-0000-0000-000000000000", mine.ID, Override{Presence: presence.Out, By: by})
			return e
		},
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s: err = %v, want ErrNotFound", name, err)
		}
	}
	after, err := s.EndpointPresence(ctx, theirsEp.ID)
	if err != nil || after != before {
		t.Fatalf("a foreign call changed the row: before %+v after %+v %v", before, after, err)
	}
	// The owner's own id is the one that works, with the shift recorded verbatim.
	if _, err := s.SetEndpointShiftForHuman(ctx, mineEp.ID, mine.ID, &shift); err != nil {
		t.Fatalf("owner sets a shift: %v", err)
	}
	p, err := s.EndpointPresenceForHuman(ctx, mineEp.ID, mine.ID)
	if err != nil || p.Shift == nil || *p.Shift != shift {
		t.Fatalf("owner read: %+v %v", p, err)
	}
}

// A write to a revoked endpoint the human owns is ErrConflict, and nothing changes.
func TestPresenceForHumanRefusesRevoked(t *testing.T) {
	s, ctx := testStore(t)
	mine, mineEp, _, _ := presencePair(t, s, ctx, "revoked")
	if err := s.RevokeEndpoint(ctx, mineEp.ID, mine.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	shift := "Mon 09:00-13:00"
	for name, err := range map[string]error{
		"set": func() error {
			_, e := s.SetEndpointOverrideForHuman(ctx, mineEp.ID, mine.ID, Override{Presence: presence.In, By: PresenceByOperator + ":" + mine.ID})
			return e
		}(),
		"clear": func() error { _, e := s.ClearEndpointOverrideForHuman(ctx, mineEp.ID, mine.ID); return e }(),
		"shift": func() error { _, e := s.SetEndpointShiftForHuman(ctx, mineEp.ID, mine.ID, &shift); return e }(),
	} {
		if !errors.Is(err, ErrConflict) {
			t.Fatalf("%s on a revoked endpoint: err = %v, want ErrConflict", name, err)
		}
	}
	if p, err := s.EndpointPresenceForHuman(ctx, mineEp.ID, mine.ID); err != nil || p.Override != "" || p.Shift != nil {
		t.Fatalf("a refused write changed a revoked row: %+v %v", p, err)
	}
}
