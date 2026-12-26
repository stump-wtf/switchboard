package store

// CountPendingDoorbellTodos (the `presence` verb's `pending`, SPEC-0022 REQ "Presence Verbs"): it
// counts exactly the rows a doorbell would ring for and charges none of them. Skipped without
// SWITCHBOARD_TEST_DATABASE_URL like every database test here.

import (
	"testing"
	"time"
)

func TestCountPendingDoorbellTodosIsTheRingPredicate(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "presence-count", "forge")
	other := seedEndpoint(t, s, ctx, "presence-count-other", "forge")

	count := func(want int, why string) {
		t.Helper()
		if got, err := s.CountPendingDoorbellTodos(ctx, ep); err != nil || got != want {
			t.Fatalf("%s: count = %d, %v; want %d", why, got, err, want)
		}
	}
	count(0, "empty")

	eligible := seedRingingTodo(t, s, ctx, ep, "eligible", true, "signed")
	seedRingingTodo(t, s, ctx, ep, "token-trust", false, "token")
	// Not push-eligible: an unverified delivery (SPEC-0011 sender gate).
	seedRingingTodo(t, s, ctx, ep, "unverified", false, "signed")
	// Not this endpoint's.
	seedRingingTodo(t, s, ctx, other, "elsewhere", true, "signed")
	// No ring budget left.
	spent := seedRingingTodo(t, s, ctx, ep, "spent", true, "signed")
	age(t, s, ctx, spent.ID, time.Hour, ringMaxAttempts, nil)
	// A paused queue rings nothing (ADR-0048).
	operator := mustHuman(t, s, ctx, "pocket|presence-count-operator", "Presence Count Operator")
	if err := s.PauseQueue(ctx, "forge", operator.ID, "test"); err != nil {
		t.Fatalf("pause: %v", err)
	}
	count(0, "paused")

	if _, err := s.ResumeQueue(ctx, "forge"); err != nil {
		t.Fatalf("resume: %v", err)
	}
	count(2, "resumed")

	// Claimed and completed rows are not pending.
	if _, err := s.ClaimTodo(ctx, ep, eligible.ID, "agent:a", time.Minute); err != nil {
		t.Fatalf("claim: %v", err)
	}
	count(1, "one claimed")
	if _, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "forge", Title: "event-less", Source: "test"}); err != nil {
		t.Fatalf("bare todo: %v", err)
	}
	count(1, "an event-less todo is not push-eligible")

	// The count is a read: no row was charged.
	for _, id := range []string{eligible.ID, spent.ID} {
		var attempts int
		var rung *time.Time
		if err := s.pool.QueryRow(ctx, `SELECT ring_attempts, last_ringed_at FROM todos WHERE id = $1`, id).Scan(&attempts, &rung); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		if rung != nil {
			t.Fatalf("counting charged a ring on %s", id)
		}
	}

	// An unknown endpoint counts zero rather than failing the verb that asked.
	if got, err := s.CountPendingDoorbellTodos(ctx, "00000000-0000-0000-0000-000000000000"); err != nil || got != 0 {
		t.Fatalf("unknown endpoint: count = %d, %v; want 0", got, err)
	}
}
