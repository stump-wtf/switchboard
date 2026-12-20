package server

// The evaluator's hand-off to the agent relay (SPEC-0040 REQ-6 "Presence", issue #651): a return
// this instance claims delivers the digest AND re-fires the peer endpoint's held todos, one relay
// each, both decided by the same conditional presence_seen claim. Driven through the real evaluator over the real
// store, with a recording sender in place of the peer.
//
// Skips without SWITCHBOARD_TEST_DATABASE_URL like the digest tests it shares a fixture with.
// The re-fire rides the fixture process's own evaluator: a second one on the same database raced
// it for the claim, and when the fixture's won nothing re-fired (one run in eight).

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/relay"
	"github.com/stump-wtf/switchboard/internal/store"
)

// recordingSender is the peer: every relay it is sent is kept.
type recordingSender struct {
	mu     sync.Mutex
	relays []relay.Relay
}

func (s *recordingSender) Send(_ context.Context, r relay.Relay, _ int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.relays = append(s.relays, r)
	return 200, nil
}

func (s *recordingSender) count(t *testing.T) int {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.relays)
}

func (s *recordingSender) relayAt(t *testing.T, i int) relay.Relay {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if i >= len(s.relays) {
		t.Fatalf("the peer received %d relays, want at least %d", len(s.relays), i+1)
	}
	return s.relays[i]
}

// TestOnReturnReFiresOneRelayPerTodo: the endpoint is clocked out, two todos arrive and are
// held, and the evaluator's own sweep that claims the clock-in is what re-fires them — one relay
// per todo, nobody calls the trigger directly.
func TestOnReturnReFiresOneRelayPerTodo(t *testing.T) {
	ctx, f, inst := newDigestFixture(t)
	st := inst.st
	var human, agent string
	if err := inst.pool.QueryRow(ctx, `SELECT a.owner_human_id::text, a.id::text FROM agents a
		JOIN endpoints e ON e.agent_id = a.id WHERE e.id = $1`, f.ep).Scan(&human, &agent); err != nil {
		t.Fatalf("owner: %v", err)
	}
	if _, err := st.SetEndpointTransportForHuman(ctx, f.ep, human, store.TransportA2A); err != nil {
		t.Fatalf("transport: %v", err)
	}
	card, _ := json.Marshal(map[string]any{"name": "peer", "url": "https://a2a.example.test/work"})
	if err := st.ReplaceAgentCardCache(ctx, agent, human, store.AgentCardCache{Card: card,
		SourceURL: "https://a2a.example.test/.well-known/agent-card.json", FetchedAt: time.Now()}); err != nil {
		t.Fatalf("card: %v", err)
	}
	peer := &recordingSender{}
	w := relay.New(relay.Options{Sender: peer, QueueSize: 16, Workers: 1, AttemptTimeout: time.Second,
		Backoff: []time.Duration{time.Millisecond, time.Millisecond}})
	// The trigger's clock is counted: one read per staged todo that reached the presence hold, so
	// the test knows both todos were seen and held before the endpoint comes back in.
	var reads atomic.Int64
	tr := relay.NewTrigger(relay.TriggerOptions{Store: st, Worker: w, Log: testLogger(), ClaimTTL: time.Minute,
		Now: func() time.Time { reads.Add(1); return time.Now() }})
	go tr.Run(ctx)
	t.Cleanup(tr.Stop)
	st.AddTodoReadyHook(tr.OnTodoReady)

	// The fixture is a whole process: its own evaluator already listens on this database and
	// claims the clock-in itself whenever the presence write's notification beats the sweep below.
	// So the re-fire is hung on THAT evaluator, and the test drives that same one: whoever
	// claims the return re-fires, which is the rule under test, not which evaluator the test built.
	inst.eval.setOnIn(onReturn(ctx, inst.h, tr))
	eval := inst.eval
	out := store.Override{Presence: presence.Out, By: store.PresenceByAgent}
	if _, err := st.SetEndpointOverride(ctx, f.ep, out); err != nil {
		t.Fatalf("clock out: %v", err)
	}
	eval.sweep(ctx) // the departure is claimed; nothing is relayed from here on

	var ids []string
	for _, key := range []string{"wired-1", "wired-2"} {
		_, td, _, err := st.CreateEventTodo(ctx,
			store.EventInput{Source: "gitea", Family: "webhook", EventType: "issues", ExternalID: key,
				TrustMode: "signed", Verified: true, Payload: []byte(`{"body":"issue body"}`)},
			store.CreateTodoParams{EndpointID: f.ep, Queue: "reviews", Source: "gitea", Kind: "issue",
				Title: "issue " + key, IdempotencyKey: key})
		if err != nil {
			t.Fatalf("create %s: %v", key, err)
		}
		ids = append(ids, td.ID)
	}
	deadline := time.Now().Add(5 * time.Second)
	for reads.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := reads.Load(); n < 2 || peer.count(t) != 0 {
		t.Fatalf("while out: %d holds decided, %d relays sent; want 2 and 0", n, peer.count(t))
	}
	// Back in: the sweep claims the return, and the claimant's hand-off re-fires each todo.
	if _, err := st.ClearEndpointOverride(ctx, f.ep); err != nil {
		t.Fatalf("clock in: %v", err)
	}
	eval.sweep(ctx)
	deadline = time.Now().Add(5 * time.Second)
	for peer.count(t) < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := peer.count(t); n != 2 {
		t.Fatalf("the peer received %d relays at clock-in, want one per todo (2)", n)
	}
	got := map[string]bool{}
	for i := 0; i < 2; i++ {
		r := peer.relayAt(t, i)
		wi, ok := r.Work.(relay.WorkItem)
		if !ok {
			t.Fatalf("relay %d carries %T, want a full work item", i, r.Work)
		}
		got[wi.TodoID] = true
	}
	for _, id := range ids {
		if !got[id] {
			t.Fatalf("todo %s was not re-fired", id)
		}
	}
	// A second sweep, as a restart's startup pass would run, claims nothing and sends nothing.
	eval.sweep(ctx)
	time.Sleep(50 * time.Millisecond)
	if n := peer.count(t); n != 2 {
		t.Fatalf("the peer received %d relays after a second sweep, want still 2", n)
	}
}
