package store

import (
	"sync"
	"testing"
	"time"
)

// The operator's limit disables, a trial is handed to one caller, the wait doubles to its cap, and
// a delivery wakes every waiting todo, those that arrived while the peer was off included
// (SPEC-0040 REQ-5, stump.wtf/switchboard#705).
func TestPeerTrials(t *testing.T) {
	st, ctx, _ := testStoreWithCipher(t)
	WithPeerDisable(3, 20*time.Minute)(st)
	ep := relayPeer(t, st, ctx, "trial-peer")
	fail := func() (RelayHealth, bool) {
		t.Helper()
		h, just, err := st.RecordRelayOutcome(ctx, failedRelay(ep, "network", 0))
		if err != nil {
			t.Fatal(err)
		}
		return h, just
	}
	wait := func() float64 {
		t.Helper()
		var s float64
		if err := st.pool.QueryRow(ctx, `SELECT extract(epoch FROM next_trial_at - now())::float8 FROM a2a_peer_relay_health WHERE endpoint_id = $1`, ep).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	about := func(what string, want float64) {
		t.Helper()
		if got := wait(); got < want-30 || got > want+1 {
			t.Fatalf("%s: next trial in %.0fs, want %.0fs", what, got, want)
		}
	}
	trials := func() []Todo {
		t.Helper()
		if _, err := st.pool.Exec(ctx, `UPDATE a2a_peer_relay_health SET next_trial_at = now() WHERE endpoint_id = $1`, ep); err != nil {
			t.Fatal(err)
		}
		var (
			mu  sync.Mutex
			out []Todo
			wg  sync.WaitGroup
		)
		for i := 0; i < 6; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got, err := st.PeerTrials(ctx)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					t.Errorf("trials: %v", err)
				}
				out = append(out, got...)
			}()
		}
		wg.Wait()
		return out
	}

	fail()
	if _, just := fail(); just {
		t.Fatal("disabled before the operator's limit")
	}
	if h, just := fail(); !just || h.NextTrialAt == nil {
		t.Fatalf("the third failure did not disable: %+v", h)
	}
	about("just disabled", 1200)
	fail() // relays under way when it was disabled must not push the trial back
	fail()
	about("after late failures", 1200)
	if got := trials(); len(got) != 0 {
		t.Fatalf("a trial with nothing waiting: %v", got)
	}

	a, b := relayDeferTodo(t, ctx, st, ep, "trial-a"), relayDeferTodo(t, ctx, st, ep, "trial-b")
	if got := trials(); len(got) != 1 || got[0].ID != a.ID {
		t.Fatalf("first trial = %v, want only the oldest todo", got)
	}
	about("after one trial", 2400)
	// The todo the failed trial put off lets the next one go first.
	if _, err := st.pool.Exec(ctx, `UPDATE todos SET relay_after = now() + interval '1 minute' WHERE id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	if got := trials(); len(got) != 1 || got[0].ID != b.ID {
		t.Fatalf("second trial = %v, want the untried todo", got)
	}
	about("capped", 3600)
	if _, err := st.RelayPeerForTrial(ctx, ep); err != nil {
		t.Fatalf("a trial cannot resolve its peer: %v", err)
	}
	if due, err := st.DueRelays(ctx, 10); err != nil || len(due) != 0 {
		t.Fatalf("due while disabled = %v, %v", due, err)
	}

	assertWoken := func(how string) {
		t.Helper()
		if due, err := st.DueRelays(ctx, 10); err != nil || len(due) != 2 {
			t.Fatalf("%s woke %d todos, %v; want both", how, len(due), err)
		}
	}
	if h, _, err := st.RecordRelayOutcome(ctx, RelayOutcome{EndpointID: ep, Delivered: true}); err != nil || !h.Reenabled {
		t.Fatalf("delivery: %+v, %v", h, err)
	}
	assertWoken("a delivery")
	for i := 0; i < 3; i++ {
		fail()
	}
	about("disabled a second time", 1200)
	if err := st.ReenableA2APeerRelay(ctx, ep); err != nil {
		t.Fatal(err)
	}
	assertWoken("a refresh")
}
