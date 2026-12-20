package relay

// End to end over the real store for SPEC-0040 REQ-6 "Presence" (issue #651): a clocked-out peer
// is not relayed to, a claimed clock-in transition produces ONE backlog relay, across two
// instances racing on the transition and after a restart, and a peer that ignores presence is
// relayed to as it always was. Skips without SWITCHBOARD_TEST_DATABASE_URL; CI provides it.
//
// The clock is injected on both sides — the trigger's Now and presence.Evaluate's `now` — so no
// test waits for a wall-clock boundary.
//
// Governing: ADR-0060 ("Presence"), SPEC-0040 REQ-6; SPEC-0022 REQ "Clock-In Digest".

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
)

// A shift that keeps an endpoint out all weekend, read in UTC.
var weekendShift = "Mon-Fri 09:00-17:00"

var (
	saturday = time.Date(2026, time.December, 19, 12, 0, 0, 0, time.UTC)
	monday   = time.Date(2026, time.December, 21, 10, 0, 0, 0, time.UTC)
)

// steppedClock is a clock a test moves by hand.
type steppedClock struct {
	mu    sync.Mutex
	t     time.Time
	reads atomic.Int64 // how many times the trigger asked, one per staged todo that reached the hold
}

func (c *steppedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads.Add(1)
	return c.t
}

// waitReads blocks until the trigger has asked the clock n times, so every staged todo has had
// its hold decided — the test's proof that the held todos were seen and not relayed, without a
// wall-clock sleep that could pass only because a slow runner had not got there yet.
func (c *steppedClock) waitReads(t *testing.T, n int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for c.reads.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("the trigger read the clock %d times, want at least %d", c.reads.Load(), n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (c *steppedClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// clockIn claims the out-to-in transition of endpointID at `now`, the way the evaluator does on
// the claimant: presence.Evaluate over the endpoint's candidate. It reports whether THIS call won
// the claim. It does not fail the test, so a goroutine can call it.
func clockIn(ctx context.Context, st *store.Store, endpointID string, now time.Time) (presence.Transition, bool, error) {
	c, err := st.PresenceCandidate(ctx, endpointID)
	if err != nil {
		return presence.Transition{}, false, err
	}
	claimed, err := presence.Evaluate(ctx, st, now, []presence.Candidate{c})
	if err != nil {
		return presence.Transition{}, false, err
	}
	if len(claimed) > 1 {
		return presence.Transition{}, false, fmt.Errorf("%d transitions claimed for one endpoint, want at most one", len(claimed))
	}
	if len(claimed) == 0 {
		return presence.Transition{}, false, nil
	}
	return claimed[0], true, nil
}

// mustClockIn is clockIn for the main goroutine, failing the test unless the claim is won.
func mustClockIn(t *testing.T, ctx context.Context, st *store.Store, endpointID string, now time.Time) presence.Transition {
	t.Helper()
	tr, won, err := clockIn(ctx, st, endpointID, now)
	if err != nil {
		t.Fatalf("claim the clock-in: %v", err)
	}
	if !won {
		t.Fatal("the clock-in transition was not claimed")
	}
	return tr
}

// sweepAt is one pass of the periodic evaluator at `now` over every candidate, as
// runPresenceEvaluator does: it returns the transitions this pass claimed.
func sweepAt(ctx context.Context, st *store.Store, now time.Time) ([]presence.Transition, error) {
	return presence.EvaluateAll(ctx, st, now)
}

// clockedOut claims the endpoint's in-to-out transition at `out`, the way the evaluator's startup
// sweep finds a weekend: presence_seen starts at "in", so a return is a transition only once the
// departure has been decided too.
func clockedOut(t *testing.T, ctx context.Context, st *store.Store, endpointID string, out time.Time) {
	t.Helper()
	c, err := st.PresenceCandidate(ctx, endpointID)
	if err != nil {
		t.Fatalf("candidate: %v", err)
	}
	claimed, err := presence.Evaluate(ctx, st, out, []presence.Candidate{c})
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if len(claimed) != 1 || claimed[0].To != presence.Out {
		t.Fatalf("clock-out claimed %+v, want one in-to-out transition", claimed)
	}
}

func mustBacklog(t *testing.T, r Relay) Backlog {
	t.Helper()
	b, ok := r.Work.(Backlog)
	if !ok {
		t.Fatalf("relay for todo %s carries %T, want a Backlog", r.TodoID, r.Work)
	}
	return b
}

func backlogIDs(b Backlog) []string {
	ids := make([]string, 0, len(b.Items))
	for _, it := range b.Items {
		ids = append(ids, it.TodoID)
	}
	return ids
}

func assertIDs(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("backlog covers %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("backlog covers %v, want %v (oldest first)", got, want)
		}
	}
}

// assertClaimedByRelay checks that every todo of ids is claimed by the relay and none other.
func assertClaimedByRelay(t *testing.T, ctx context.Context, st *store.Store, endpointID string, ids []string) {
	t.Helper()
	for _, id := range ids {
		td, err := st.GetTodo(ctx, endpointID, id)
		if err != nil {
			t.Fatalf("get todo: %v", err)
		}
		if td.State != "claimed" || td.Owner != RelayClaimant {
			t.Errorf("todo %s is %s/%q, want claimed by the relay", id, td.State, td.Owner)
		}
	}
}

// The acceptance criterion "Clocked-out endpoint holds its relay": a peer on a weekday shift, on a
// Saturday, gets no relay for 3 push-eligible todos; they stay `pending`; at clock-in it gets one
// backlog relay naming all 3, each claimed on its behalf with its own resolvable callback.
func TestE2EBacklogHeldWhileOutThenOneRelayAtClockIn(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	human, _, peer := e2eEndpoint(t, ctx, st, "shift-peer", true)
	clock := &steppedClock{t: saturday}
	if _, err := st.SetEndpointShiftForHuman(ctx, peer, human, &weekendShift); err != nil {
		t.Fatalf("shift: %v", err)
	}
	e := e2eStartClock(t, st, nil, clock.now)

	clockedOut(t, ctx, st, peer, saturday)

	var want []string
	for _, key := range []string{"held-1", "held-2", "held-3"} {
		want = append(want, create(t, ctx, st, peer, key, true).ID)
	}
	clock.waitReads(t, 3)
	e.assertNoRelay(t)
	for _, id := range want {
		if td := todoState(t, ctx, st, peer, id); td.State != "pending" || td.Owner != "" {
			t.Fatalf("while out, todo %s is %s/%q; want pending and unclaimed", id, td.State, td.Owner)
		}
	}
	if e.sends.Load() != 0 {
		t.Fatalf("%d relays were sent while the endpoint was out", e.sends.Load())
	}

	// Clock-in on Monday: the claimant sends one backlog relay.
	clock.set(monday)
	e.tr.RelayBacklog(ctx, mustClockIn(t, ctx, st, peer, monday))
	b := mustBacklog(t, e.waitRelay(t))
	assertIDs(t, backlogIDs(b), want)
	if b.Reason != presence.ReasonShiftStart || len(b.Queues()) != 1 || b.Queues()[0] != "inbox" {
		t.Fatalf("backlog reason %q queues %v; want shift_start and [inbox]", b.Reason, b.Queues())
	}
	e.assertNoRelay(t)
	assertClaimedByRelay(t, ctx, st, peer, want)
	// What the dial does with those tokens (Poster.recordCallbackToken) makes each item's
	// callback resolve to its own todo and to no other (REQ-3, unchanged route).
	if err := (&Poster{Store: st}).recordCallbackToken(ctx, Relay{EndpointID: peer, Work: b}); err != nil {
		t.Fatalf("record callback tokens: %v", err)
	}
	for i, it := range b.Items {
		td, err := st.RelayTodoByToken(ctx, cred.Hash(it.Token))
		if err != nil || td.ID != want[i] {
			t.Fatalf("item %d's callback resolves to %s (%v), want %s", i, td.ID, err, want[i])
		}
	}
}

// A `failed` frame for one todo of a backlog fails that todo alone: its siblings stay claimed by
// the relay, untouched.
func TestE2EBacklogFailedFrameTouchesOneTodo(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	human, _, peer := e2eEndpoint(t, ctx, st, "frame-peer", true)
	clock := &steppedClock{t: saturday}
	if _, err := st.SetEndpointShiftForHuman(ctx, peer, human, &weekendShift); err != nil {
		t.Fatalf("shift: %v", err)
	}
	e := e2eStartClock(t, st, nil, clock.now)
	clockedOut(t, ctx, st, peer, saturday)
	create(t, ctx, st, peer, "frame-a", true)
	create(t, ctx, st, peer, "frame-b", true)
	clock.waitReads(t, 2)
	clock.set(monday)
	e.tr.RelayBacklog(ctx, mustClockIn(t, ctx, st, peer, monday))
	b := mustBacklog(t, e.waitRelay(t))
	// A backlog of two carries no single top-level callback: the route sees each item's token.
	if len(b.Items) != 2 {
		t.Fatalf("backlog has %d items, want 2", len(b.Items))
	}
	frame := store.RelayFrame{Kind: "status-update", State: "failed"}
	second := b.Items[1].TodoID
	if _, err := st.ApplyRelayFrame(ctx, peer, second, RelayClaimant, frame, time.Minute); err != nil {
		t.Fatalf("apply failed frame: %v", err)
	}
	if td := todoState(t, ctx, st, peer, second); td.State != "failed" {
		t.Fatalf("the failed todo is %s, want failed", td.State)
	}
	if td := todoState(t, ctx, st, peer, b.Items[0].TodoID); td.State != "claimed" || td.Owner != RelayClaimant {
		t.Fatalf("the sibling is %s/%q; want still claimed by the relay", td.State, td.Owner)
	}
}

// The acceptance criterion "The backlog relay fires once across two instances": both instances
// evaluate the same transition at the same moment; the conditional presence_seen update lets
// exactly one claim it, and only that one sends a backlog relay.
func TestE2EBacklogOnceAcrossTwoRacingInstances(t *testing.T) {
	pool, ctx := e2ePool(t)
	st1, st2 := store.New(pool), store.New(pool)
	human, _, peer := e2eEndpoint(t, ctx, st1, "race-peer", true)
	clock := &steppedClock{t: saturday}
	if _, err := st1.SetEndpointShiftForHuman(ctx, peer, human, &weekendShift); err != nil {
		t.Fatalf("shift: %v", err)
	}
	e1 := e2eStartClock(t, st1, nil, clock.now)
	e2 := e2eStartClock(t, st2, nil, clock.now)
	clockedOut(t, ctx, st1, peer, saturday)
	for _, key := range []string{"race-1", "race-2"} {
		create(t, ctx, st1, peer, key, true)
	}
	clock.waitReads(t, 2)
	e1.assertNoRelay(t)

	clock.set(monday)
	start := make(chan struct{})
	var wins atomic.Int32
	var wg sync.WaitGroup
	var mu sync.Mutex
	winners := map[int]presence.Transition{}
	for i, tc := range []struct {
		st *store.Store
		tr *Trigger
	}{{st1, e1.tr}, {st2, e2.tr}} {
		wg.Add(1)
		go func(i int, st *store.Store, tr *Trigger) {
			defer wg.Done()
			<-start
			if t2, won, cerr := clockIn(ctx, st, peer, monday); cerr != nil {
				t.Errorf("evaluate: %v", cerr)
			} else if won {
				wins.Add(1)
				mu.Lock()
				winners[i] = t2
				mu.Unlock()
				tr.RelayBacklog(ctx, t2)
			}
		}(i, tc.st, tc.tr)
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("%d instances claimed one transition, want exactly 1", wins.Load())
	}
	// Exactly one backlog relay exists, on exactly one instance, naming both todos.
	var got []Relay
	ch := e1.relays
	if _, ok := winners[1]; ok {
		ch = e2.relays
	}
	select {
	case r := <-ch:
		got = append(got, r)
	case <-time.After(5 * time.Second):
		t.Fatal("the claimant sent no backlog relay")
	}
	e1.assertNoRelay(t)
	e2.assertNoRelay(t)
	if n := e1.sends.Load() + e2.sends.Load(); n != 1 {
		t.Fatalf("%d relays were sent across both instances, want 1", n)
	}
	if b := mustBacklog(t, got[0]); len(b.Items) != 2 {
		t.Fatalf("the backlog names %d todos, want 2", len(b.Items))
	}
}

// The acceptance criterion, the restart half: the claimant delivered its backlog, went down, and
// the replacement instance's startup evaluation finds the transition already decided — so no
// second backlog relay is ever sent. And a claimant that died BETWEEN the claim and the send
// loses that backlog for good: the claim is spent, nothing is sent twice, and the todos are still
// `pending` and claimable by pull.
func TestE2EBacklogOnceAcrossARestart(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	human, _, peer := e2eEndpoint(t, ctx, st, "restart-peer", true)
	clock := &steppedClock{t: saturday}
	if _, err := st.SetEndpointShiftForHuman(ctx, peer, human, &weekendShift); err != nil {
		t.Fatalf("shift: %v", err)
	}
	first := e2eStartClock(t, st, nil, clock.now)
	clockedOut(t, ctx, st, peer, saturday)
	var want []string
	for _, key := range []string{"restart-1", "restart-2", "restart-3"} {
		want = append(want, create(t, ctx, st, peer, key, true).ID)
	}
	clock.waitReads(t, 3)
	first.assertNoRelay(t)
	clock.set(monday)
	first.tr.RelayBacklog(ctx, mustClockIn(t, ctx, st, peer, monday))
	assertIDs(t, backlogIDs(mustBacklog(t, first.waitRelay(t))), want)

	// "Restart": the first instance stops; a second, on its own store, runs what
	// runPresenceEvaluator runs at startup — a full sweep — and then the endpoint's evaluation.
	first.tr.Stop()
	st2 := store.New(pool)
	second := e2eStartClock(t, st2, nil, clock.now)
	claimed, err := sweepAt(ctx, st2, monday)
	if err != nil {
		t.Fatalf("startup sweep: %v", err)
	}
	if len(claimed) != 0 {
		t.Fatalf("the startup sweep claimed %d transitions after a restart, want 0", len(claimed))
	}
	if _, won, _ := clockIn(ctx, st2, peer, monday); won {
		t.Fatal("a restart re-claimed an already-decided transition")
	}
	second.assertNoRelay(t)
	if second.sends.Load() != 0 || first.sends.Load() != 1 {
		t.Fatalf("relays sent: first %d, second %d; want 1 and 0", first.sends.Load(), second.sends.Load())
	}
	assertClaimedByRelay(t, ctx, st2, peer, want)

	// The lost-claimant case on a second endpoint: claimed, never sent, instance gone.
	clock.set(saturday)
	human2, _, late := e2eEndpoint(t, ctx, st2, "late-peer", true)
	if _, err := st2.SetEndpointShiftForHuman(ctx, late, human2, &weekendShift); err != nil {
		t.Fatalf("shift: %v", err)
	}
	clockedOut(t, ctx, st2, late, saturday)
	td := create(t, ctx, st2, late, "late-1", true).ID
	clock.waitReads(t, 1)
	second.assertNoRelay(t) // still Saturday for it: held
	mustClockIn(t, ctx, st2, late, monday)
	// ... and the instance dies here, before RelayBacklog. The replacement claims nothing.
	second.tr.Stop()
	st3 := store.New(pool)
	third := e2eStartClock(t, st3, nil, clock.now)
	if _, won, _ := clockIn(ctx, st3, late, monday); won {
		t.Fatal("a restart re-claimed a transition a dead instance had already decided")
	}
	third.assertNoRelay(t)
	if td3 := todoState(t, ctx, st3, late, td); td3.State != "pending" || td3.Owner != "" {
		t.Fatalf("the unsent todo is %s/%q; want pending and claimable", td3.State, td3.Owner)
	}
	if next, err := st3.ClaimNext(ctx, late, []string{"inbox"}, "agent:puller", time.Minute); err != nil || next.ID != td {
		t.Fatalf("pull after a lost backlog = %v, %s; want the todo", err, next.ID)
	}
}

// The acceptance criterion "An endpoint with ignore_presence relays while out": REQ-1 alone
// governs the peer, so each todo is relayed as it commits, and a clock-in sends no backlog.
func TestE2EIgnorePresenceRelaysWhileOut(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	human, _, peer := e2eEndpoint(t, ctx, st, "ondemand-peer", true)
	clock := &steppedClock{t: saturday}
	if _, err := st.SetEndpointShiftForHuman(ctx, peer, human, &weekendShift); err != nil {
		t.Fatalf("shift: %v", err)
	}
	if err := st.SetEndpointIgnorePresenceForHuman(ctx, peer, human, true); err != nil {
		t.Fatalf("ignore_presence: %v", err)
	}
	e := e2eStartClock(t, st, nil, clock.now)
	clockedOut(t, ctx, st, peer, saturday)
	var want []string
	for _, key := range []string{"ondemand-1", "ondemand-2"} {
		want = append(want, create(t, ctx, st, peer, key, true).ID)
	}
	for range want {
		if r := e.waitRelay(t); r.TodoID == "" {
			t.Fatal("a relay with no todo")
		}
	}
	clock.set(monday)
	e.tr.RelayBacklog(ctx, mustClockIn(t, ctx, st, peer, monday))
	e.assertNoRelay(t)
	if n := e.sends.Load(); n != 2 {
		t.Fatalf("%d relays were sent, want the 2 single ones and no backlog", n)
	}
}

// A peer that is `out` again by the time the backlog runs gets none: the transition was claimed,
// but nothing is sent to an endpoint that is not in. Its todos wait for the next return.
func TestE2EBacklogSkippedWhenOutAgain(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	_, _, peer := e2eEndpoint(t, ctx, st, "flip-peer", true)
	clock := &steppedClock{t: saturday}
	agentOut := store.Override{Presence: presence.Out, By: store.PresenceByAgent}
	if _, err := st.SetEndpointOverride(ctx, peer, agentOut); err != nil {
		t.Fatalf("override out: %v", err)
	}
	e := e2eStartClock(t, st, nil, clock.now)
	clockedOut(t, ctx, st, peer, saturday)
	id := create(t, ctx, st, peer, "flip-1", true).ID
	clock.waitReads(t, 1)
	e.assertNoRelay(t)
	// Back in: the claimant has the transition, but before its backlog runs the agent clocks
	// out again.
	if _, err := st.ClearEndpointOverride(ctx, peer); err != nil {
		t.Fatalf("clear override: %v", err)
	}
	tr := mustClockIn(t, ctx, st, peer, monday)
	if _, err := st.SetEndpointOverride(ctx, peer, agentOut); err != nil {
		t.Fatalf("override out again: %v", err)
	}
	e.tr.RelayBacklog(ctx, tr)
	e.assertNoRelay(t)
	if td := todoState(t, ctx, st, peer, id); td.State != "pending" || td.Owner != "" {
		t.Fatalf("todo is %s/%q, want pending and unclaimed", td.State, td.Owner)
	}
}

// A backlog that is not delivered gives back every claim it took: the peer answered 404 to the
// one attempt REQ-4 retries nothing for, and each todo is `pending` and claimable again, as a
// single relay's todo is.
func TestE2EBacklogUndeliveredReleasesEveryClaim(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	_, _, peer := e2eEndpoint(t, ctx, st, "gone-peer", true)
	if _, err := st.SetEndpointOverride(ctx, peer, store.Override{Presence: presence.Out, By: store.PresenceByAgent}); err != nil {
		t.Fatalf("override out: %v", err)
	}
	clock := &steppedClock{t: saturday}
	e := e2eStartClock(t, st, func(context.Context, Relay, int) (int, error) { return 404, nil }, clock.now)
	clockedOut(t, ctx, st, peer, saturday)
	var ids []string
	for _, key := range []string{"gone-1", "gone-2"} {
		ids = append(ids, create(t, ctx, st, peer, key, true).ID)
	}
	clock.waitReads(t, 2)
	if _, err := st.ClearEndpointOverride(ctx, peer); err != nil {
		t.Fatalf("clock in: %v", err)
	}
	e.tr.RelayBacklog(ctx, mustClockIn(t, ctx, st, peer, monday))
	mustBacklog(t, e.waitRelay(t))
	deadline := time.Now().Add(5 * time.Second)
	for {
		pending := 0
		for _, id := range ids {
			if td := todoState(t, ctx, st, peer, id); td.State == "pending" && td.Owner == "" {
				pending++
			}
		}
		if pending == len(ids) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after an undelivered backlog %d of %d todos are back to pending", pending, len(ids))
		}
		time.Sleep(5 * time.Millisecond)
	}
}
