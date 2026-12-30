package store

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"
)

// DeferRelay's wait doubles and is capped, a give-back without backoff is due at once, and one due
// todo goes to one caller however many ask (SPEC-0040 REQ-4, stump.wtf/switchboard#704).
func TestDeferRelayAndDueRelays(t *testing.T) {
	st, ctx, _ := testStoreWithCipher(t)
	ep := relayPeer(t, st, ctx, "defer-peer")
	td := relayDeferTodo(t, ctx, st, ep, "defer-1")

	claim := func() {
		t.Helper()
		if _, _, err := st.ClaimTodoWith(ctx, ep, td.ID, "relay", ClaimOpts{TTL: time.Minute}); err != nil {
			t.Fatalf("claim: %v", err)
		}
		var due *time.Time
		if err := st.pool.QueryRow(ctx, `SELECT relay_after FROM todos WHERE id = $1`, td.ID).Scan(&due); err != nil || due != nil {
			t.Fatalf("after a claim relay_after = %v, %v; want cleared", due, err)
		}
	}
	for i, want := range []float64{30, 60, 120, 240, 300, 300} {
		claim()
		got, err := st.DeferRelay(ctx, ep, td.ID, "relay", Report{Summary: "relay not delivered: busy"}, true)
		if err != nil || got.State != "pending" || got.Attempt != 0 {
			t.Fatalf("defer %d = %s attempt %d, %v", i, got.State, got.Attempt, err)
		}
		var wait float64
		if err := st.pool.QueryRow(ctx, `SELECT extract(epoch FROM relay_after - updated_at)::float8 FROM todos WHERE id = $1`, td.ID).Scan(&wait); err != nil {
			t.Fatal(err)
		}
		if wait < want*0.79 || wait > want*1.21 {
			t.Fatalf("defer %d waits %.0fs, want about %.0fs", i, wait, want)
		}
	}
	if _, err := st.DeferRelay(ctx, ep, td.ID, "relay", Report{}, true); err != ErrConflict {
		t.Fatalf("defer of a todo nobody holds = %v, want ErrConflict", err)
	}
	if due, err := st.DueRelays(ctx, 10); err != nil || len(due) != 0 {
		t.Fatalf("due before its time = %v, %v", due, err)
	}
	claim()
	if _, err := st.DeferRelay(ctx, ep, td.ID, "relay", Report{}, false); err != nil {
		t.Fatal(err)
	}

	// Two more due todos, then eight callers at once: every todo is handed out exactly once.
	want := []string{td.ID}
	for _, key := range []string{"defer-2", "defer-3"} {
		other := relayDeferTodo(t, ctx, st, ep, key)
		if _, err := st.pool.Exec(ctx, `UPDATE todos SET relay_after = now() WHERE id = $1`, other.ID); err != nil {
			t.Fatal(err)
		}
		want = append(want, other.ID)
	}
	var (
		mu  sync.Mutex
		got []string
		wg  sync.WaitGroup
	)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			due, err := st.DueRelays(ctx, 10)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				t.Errorf("due: %v", err)
			}
			for _, d := range due {
				got = append(got, d.ID)
			}
		}()
	}
	wg.Wait()
	sort.Strings(got)
	sort.Strings(want)
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("handed out %v, want each of %v once", got, want)
	}
}

func relayDeferTodo(t *testing.T, ctx context.Context, st *Store, endpointID, key string) Todo {
	t.Helper()
	_, td, _, err := st.CreateEventTodo(ctx,
		EventInput{Source: "gitea", Family: "webhook", EventType: "issues", ExternalID: key, TrustMode: "signed", Verified: true, Payload: []byte(`{}`)},
		CreateTodoParams{EndpointID: endpointID, Queue: "inbox", Source: "gitea", Kind: "issue", Title: key, Payload: []byte(`{}`), IdempotencyKey: key})
	if err != nil {
		t.Fatalf("create %s: %v", key, err)
	}
	return td
}

// A due todo waits, still due, while its peer is disabled or its queue is paused, and one from an
// unverified delivery is never handed out.
func TestDueRelaysGates(t *testing.T) {
	st, ctx, _ := testStoreWithCipher(t)
	ep := relayPeer(t, st, ctx, "gate-peer")
	td := relayDeferTodo(t, ctx, st, ep, "gate-1")
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := st.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(when string, n int) {
		t.Helper()
		exec(`UPDATE todos SET relay_after = now() WHERE id = $1`, td.ID)
		if due, err := st.DueRelays(ctx, 10); err != nil || len(due) != n {
			t.Fatalf("%s: due = %d, %v; want %d", when, len(due), err, n)
		}
	}
	expect("ready", 1)
	for i := 0; i < PeerRelayFailureThreshold; i++ {
		if _, _, err := st.RecordRelayOutcome(ctx, RelayOutcome{EndpointID: ep, ErrorClass: "rpc_error", Status: 200}); err != nil {
			t.Fatal(err)
		}
	}
	expect("peer disabled", 0)
	if err := st.ReenableA2APeerRelay(ctx, ep); err != nil {
		t.Fatal(err)
	}
	expect("peer enabled again", 1)
	exec(`INSERT INTO queue_pause (queue) VALUES ('inbox')`)
	expect("queue paused", 0)
	exec(`DELETE FROM queue_pause`)
	expect("queue resumed", 1)
	exec(`UPDATE events SET verified = false, trust_mode = 'unsigned' WHERE id = (SELECT event_id FROM todos WHERE id = $1)`, td.ID)
	expect("unverified", 0)
}
