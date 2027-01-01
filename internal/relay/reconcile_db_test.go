package relay

import (
	"context"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/store"
)

// Acceptance for #702: the peer accepts, goes silent past the endpoint's default lease, and then
// finishes. Reconciliation must keep the original claim alive, and the eventual terminal response
// must finish that same todo without a second relay.
func TestE2ESilentAcceptedTaskIsReconciledWithoutAnotherRelay(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	_, _, peer := e2eEndpoint(t, ctx, st, "silent-peer", true)
	seconds := 60
	if _, err := st.SetEndpointDefaultLease(ctx, peer, &seconds); err != nil {
		t.Fatalf("set endpoint default lease: %v", err)
	}
	e := e2eStart(t, st, func(ctx context.Context, r Relay, _ int) (int, error) {
		if err := st.SetRelayCallback(ctx, r.EndpointID, r.TodoID, "", "task-silent"); err != nil {
			return 0, err
		}
		return 200, nil
	})
	// Use the endpoint default rather than the fast TTL used by the other relay tests. The test
	// ages the row explicitly, so it does not need to wait a minute in CI.
	e.tr.opts.ClaimTTL = 0
	td := create(t, ctx, st, peer, "e2e-silent-accepted", true)
	e.waitRelay(t)
	deadline := time.Now().Add(relayWait)
	for {
		held := todoState(t, ctx, st, peer, td.ID)
		if held.A2ATaskID == "task-silent" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the accepted task id was not recorded")
		}
		time.Sleep(10 * time.Millisecond)
	}

	getter := &stagedTaskGetter{states: []a2a.TaskState{a2a.TaskStateWorking, a2a.TaskStateCompleted}}
	if _, err := pool.Exec(ctx, `UPDATE todos SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, td.ID); err != nil {
		t.Fatalf("age lease: %v", err)
	}
	if err := ReconcileExpired(ctx, st, getter); err != nil {
		t.Fatalf("reconcile working task: %v", err)
	}
	if n, err := st.ReapExpiredSkippingRelayA2A(ctx); err != nil || n != 0 {
		t.Fatalf("ordinary reaper after working response: n=%d err=%v, want 0", n, err)
	}
	if got := e.sends.Load(); got != 1 {
		t.Fatalf("sends after working response = %d, want 1", got)
	}

	// Let the renewed lease lapse as well, then answer with completion. This is the second half of
	// the reported sequence: silence, then the peer's final state.
	if _, err := pool.Exec(ctx, `UPDATE todos SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, td.ID); err != nil {
		t.Fatalf("age renewed lease: %v", err)
	}
	if err := ReconcileExpired(ctx, st, getter); err != nil {
		t.Fatalf("reconcile completed task: %v", err)
	}
	held := todoState(t, ctx, st, peer, td.ID)
	if held.State != "done" {
		t.Fatalf("todo state = %s, want done (todo=%+v)", held.State, held)
	}
	if got := e.sends.Load(); got != 1 {
		t.Fatalf("sends after completion = %d, want exactly one relay", got)
	}
	e.assertNoRelay(t)
}
