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
