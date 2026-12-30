package relay

// The re-send over a real database: a todo its peer had no room for comes back and is delivered
// (stump.wtf/switchboard#704). Skips without SWITCHBOARD_TEST_DATABASE_URL; CI provides it.

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/store"
)

func TestE2EBusyPeerIsRelayedAgainUntilItHasRoom(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	_, _, peer := e2eEndpoint(t, ctx, st, "busy-peer", true)
	var full atomic.Bool
	full.Store(true)
	e := e2eStart(t, st, func(context.Context, Relay, int) (int, error) {
		if full.Load() {
			return 200, &RPCError{Class: ErrBusy, Code: -32004}
		}
		return 200, nil
	})
	id := create(t, ctx, st, peer, "busy-1", true).ID
	waitPending := func() {
		t.Helper()
		for deadline := time.Now().Add(relayWait); ; time.Sleep(5 * time.Millisecond) {
			if td := todoState(t, ctx, st, peer, id); td.State == "pending" && td.Owner == "" {
				if td.Attempt != 0 {
					t.Fatalf("a refused start spent an attempt: %d", td.Attempt)
				}
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the todo was not given back")
			}
		}
	}
	makeDue := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE todos SET relay_after = now() WHERE id = $1 AND relay_after IS NOT NULL`, id); err != nil {
			t.Fatal(err)
		}
		e.tr.relayDue(ctx)
	}
	// More refusals than max_attempts: waiting for room must never dead-letter the todo.
	for i := 0; i < 5; i++ {
		e.waitRelay(t)
		waitPending()
		if i == 0 { // not due yet: the first wait is 30s, jittered
			e.tr.relayDue(ctx)
			e.assertNoRelay(t)
		}
		if i == 4 {
			full.Store(false)
		}
		makeDue()
	}
	e.waitRelay(t)
	assertClaimedByRelay(t, ctx, st, peer, []string{id})
	h, err := st.RelayHealthFor(ctx, peer)
	if err != nil || h.ConsecutiveFailures != 0 || h.DisabledReason != "" {
		t.Fatalf("health = %+v, %v; a busy peer is not a failing one", h, err)
	}
}

// A peer that died comes back by itself: one trial at a time while it is down, then everything that
// waited (stump.wtf/switchboard#705).
func TestE2EDisabledPeerComesBack(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool, store.WithPeerDisable(1, time.Minute))
	_, _, peer := e2eEndpoint(t, ctx, st, "dead-peer", true)
	var up atomic.Bool
	e := e2eStart(t, st, func(context.Context, Relay, int) (int, error) {
		if up.Load() {
			return 200, nil
		}
		return 404, nil
	})
	settled := func(id string) {
		t.Helper()
		for deadline := time.Now().Add(relayWait); ; time.Sleep(5 * time.Millisecond) {
			if td := todoState(t, ctx, st, peer, id); td.State == "pending" && td.Owner == "" {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("todo %s was not given back", id)
			}
		}
	}
	trial := func() {
		t.Helper()
		if _, err := pool.Exec(ctx, `UPDATE a2a_peer_relay_health SET next_trial_at = now()`); err != nil {
			t.Fatal(err)
		}
		e.tr.relayDue(ctx)
	}
	first := create(t, ctx, st, peer, "back-1", true).ID
	e.waitRelay(t)
	settled(first)
	ids := []string{first, create(t, ctx, st, peer, "back-2", true).ID, create(t, ctx, st, peer, "back-3", true).ID}
	e.assertNoRelay(t) // disabled

	trial()
	tried := e.waitRelay(t)
	e.assertNoRelay(t) // one, not all three
	settled(tried.TodoID)

	up.Store(true)
	trial()
	e.waitRelay(t)
	for deadline := time.Now().Add(relayWait); ; time.Sleep(5 * time.Millisecond) {
		if h, err := st.RelayHealthFor(ctx, peer); err == nil && h.DisabledReason == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a delivered trial did not enable the peer")
		}
	}
	e.tr.relayDue(ctx)
	waitForRelays(t, e, 2)
	assertClaimedByRelay(t, ctx, st, peer, ids)
}
