package relay

// End to end over the real store for SPEC-0040 REQ-6 "Presence" (issue #651): a clocked-out peer
// is not relayed to, a claimed clock-in transition re-fires ONE RELAY PER waiting todo through the
// single-relay path, exactly once across two instances racing on the transition and after a
// restart, and a peer that ignores presence is relayed to as it always was. Skips without
// SWITCHBOARD_TEST_DATABASE_URL; CI provides it.
//
// The clock is injected on both sides — the trigger's Now and presence.Evaluate's `now` — so no
// test waits for a wall-clock boundary.
//
// Governing: ADR-0060 ("Presence"), SPEC-0040 REQ-6; SPEC-0022 REQ "Clock-In Digest".

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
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
	deadline := time.Now().Add(relayWait)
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

// waitForRelays collects exactly n relays, in arrival order, failing if any carries something
// other than a full work item.
// waitForRelays collects exactly n relays, failing if any carries something other than a full
// work item. They are staged oldest first but delivered by concurrent workers, so arrival order
// is not asserted; which todos were relayed is.
func waitForRelays(t *testing.T, e *e2eRelay, n int) []Relay {
	t.Helper()
	out := make([]Relay, 0, n)
	for len(out) < n {
		select {
		case r := <-e.relays:
			if _, ok := r.Work.(WorkItem); !ok {
				t.Fatalf("a clock-in relay carries %T, want a full work item", r.Work)
			}
			out = append(out, r)
		case <-time.After(relayWait):
			t.Fatalf("the peer received %d of %d relays", len(out), n)
		}
	}
	return out
}

// waitPrepared blocks until every one of the n todos a create loop staged has been resolved by
// a staging worker, so the staging queue is drained and each todo's presence hold has been decided
// while the endpoint is still out. Without it a test that then clears the override races the
// workers: notices left buffered are prepared after the endpoint is in, claimed early, and the
// backlog reads a different pending set than the test means to assert.
func waitPrepared(t *testing.T, e *e2eRelay, n int) {
	t.Helper()
	deadline := time.Now().Add(relayWait)
	for e.tr.Prepared() < int64(n) {
		if time.Now().After(deadline) {
			t.Fatalf("only %d of %d staged todos were prepared", e.tr.Prepared(), n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// sameJSON compares two JSON documents by value: the row's payload comes back re-encoded.
func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatalf("payload %s: %v", a, err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatalf("payload %s: %v", b, err)
	}
	return reflect.DeepEqual(x, y)
}

func relayIDs(rs []Relay) []string {
	ids := make([]string, 0, len(rs))
	for _, r := range rs {
		ids = append(ids, r.TodoID)
	}
	return ids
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

// The hold, and the clock-in re-fire: a peer on a weekday shift, on a Saturday, gets no relay
// for 3 push-eligible todos; they stay `pending`; at clock-in it gets one relay per todo, oldest
// first, each a full work item with its payload, claimed on its behalf with its own callback.
func TestE2EHeldWhileOutThenOneRelayPerTodoAtClockIn(t *testing.T) {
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

	// Clock-in on Monday: the claimant re-fires one relay per todo.
	clock.set(monday)
	e.tr.RelayBacklog(ctx, mustClockIn(t, ctx, st, peer, monday))
	items := waitForRelays(t, e, 3)
	assertIDs(t, relayIDs(items), want)
	byID := map[string]Relay{}
	for _, r := range items {
		byID[r.TodoID] = r
	}
	// What the dial does with a relay's token (Poster.recordCallbackToken), so the callback of
	// each relay resolves to its own todo and to no other (REQ-3, unchanged route).
	for _, r := range items {
		if err := (&Poster{Store: st}).recordCallbackToken(ctx, r); err != nil {
			t.Fatalf("record callback token: %v", err)
		}
	}
	for _, id := range want {
		r := byID[id]
		wi := r.Work.(WorkItem)
		td := todoState(t, ctx, st, peer, id)
		if wi.Queue != td.Queue || wi.Title != td.Title || !sameJSON(t, wi.Payload, td.Payload) || !sameJSON(t, wi.Payload, []byte(`{"body":"issue body"}`)) {
			t.Errorf("relay for %s = %+v; want the todo's queue, title and payload", id, wi)
		}
		got, err := st.RelayTodoByToken(ctx, cred.Hash(r.Token))
		if err != nil || got.ID != id {
			t.Fatalf("the callback of %s's relay resolves to %s (%v)", id, got.ID, err)
		}
	}
	e.assertNoRelay(t)
	assertClaimedByRelay(t, ctx, st, peer, want)
}

// A `failed` frame for one re-fired todo fails that todo alone: its siblings stay claimed by the
// relay, untouched, as with any set of single relays.
func TestE2EFailedFrameTouchesOneReFiredTodo(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	human, _, peer := e2eEndpoint(t, ctx, st, "frame-peer", true)
	clock := &steppedClock{t: saturday}
	if _, err := st.SetEndpointShiftForHuman(ctx, peer, human, &weekendShift); err != nil {
		t.Fatalf("shift: %v", err)
	}
	e := e2eStartClock(t, st, nil, clock.now)
	clockedOut(t, ctx, st, peer, saturday)
	a := create(t, ctx, st, peer, "frame-a", true).ID
	b := create(t, ctx, st, peer, "frame-b", true).ID
	clock.waitReads(t, 2)
	clock.set(monday)
	e.tr.RelayBacklog(ctx, mustClockIn(t, ctx, st, peer, monday))
	items := waitForRelays(t, e, 2)
	assertIDs(t, relayIDs(items), []string{a, b})
	if _, err := st.ApplyRelayFrame(ctx, peer, b, RelayClaimant, store.RelayFrame{Kind: "status-update", State: "failed"}, time.Minute); err != nil {
		t.Fatalf("apply failed frame: %v", err)
	}
	if td := todoState(t, ctx, st, peer, b); td.State != "failed" {
		t.Fatalf("the failed todo is %s, want failed", td.State)
	}
	if td := todoState(t, ctx, st, peer, a); td.State != "claimed" || td.Owner != RelayClaimant {
		t.Fatalf("the sibling is %s/%q; want still claimed by the relay", td.State, td.Owner)
	}
}

// A re-fired relay that is not delivered gives its claim back, as every single relay does: the
// peer answered 404, and the todo is `pending` and claimable again.
func TestE2EUndeliveredReFireReleasesItsClaim(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	_, _, peer := e2eEndpoint(t, ctx, st, "gone-peer", true)
	if _, err := st.SetEndpointOverride(ctx, peer, store.Override{Presence: presence.Out, By: store.PresenceByAgent}); err != nil {
		t.Fatalf("override out: %v", err)
	}
	clock := &steppedClock{t: saturday}
	e := e2eStartClock(t, st, func(context.Context, Relay, int) (int, error) { return 404, nil }, clock.now)
	clockedOut(t, ctx, st, peer, saturday)
	id := create(t, ctx, st, peer, "gone-1", true).ID
	clock.waitReads(t, 1)
	if _, err := st.ClearEndpointOverride(ctx, peer); err != nil {
		t.Fatalf("clock in: %v", err)
	}
	e.tr.RelayBacklog(ctx, mustClockIn(t, ctx, st, peer, monday))
	waitForRelays(t, e, 1)
	deadline := time.Now().Add(relayWait)
	for {
		td := todoState(t, ctx, st, peer, id)
		if td.State == "pending" && td.Owner == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after an undelivered re-fire the todo is %s/%q; want pending and unclaimed", td.State, td.Owner)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Exactly one pass across two instances: both evaluate the same transition at the same moment;
// the conditional presence_seen update lets exactly one claim it, and only that one re-fires, so
// the peer gets one relay per todo in total and not two.
func TestE2EReFireOnceAcrossTwoRacingInstances(t *testing.T) {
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
	// Exactly one relay per todo exists, all on exactly one instance.
	loser, winner := e1, e2
	if _, ok := winners[0]; ok {
		loser, winner = e2, e1
	}
	items := waitForRelays(t, winner, 2)
	if len(items) != 2 {
		t.Fatalf("the claimant sent %d relays, want one per todo (2)", len(items))
	}
	loser.assertNoRelay(t)
	winner.assertNoRelay(t)
	if n := e1.sends.Load() + e2.sends.Load(); n != 2 {
		t.Fatalf("%d relays were sent across both instances, want 2 (one per todo, once)", n)
	}
}

// Exactly one pass across a restart: the claimant re-fired, went down, and the replacement
// instance's startup evaluation finds the transition already decided — so nothing is sent twice.
// And a claimant that died BETWEEN the claim and the re-fire loses that pass for good: the claim
// is spent, nothing is sent, and the todos are still `pending` and claimable by pull.
func TestE2EReFireOnceAcrossARestart(t *testing.T) {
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
	clock.set(monday)
	first.tr.RelayBacklog(ctx, mustClockIn(t, ctx, st, peer, monday))
	assertIDs(t, relayIDs(waitForRelays(t, first, 3)), want)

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
	if second.sends.Load() != 0 || first.sends.Load() != 3 {
		t.Fatalf("relays sent: first %d, second %d; want 3 and 0", first.sends.Load(), second.sends.Load())
	}
	assertClaimedByRelay(t, ctx, st2, peer, want)

	// The lost-claimant case on a second endpoint: claimed, never re-fired, instance gone.
	clock.set(saturday)
	human2, _, late := e2eEndpoint(t, ctx, st2, "late-peer", true)
	if _, err := st2.SetEndpointShiftForHuman(ctx, late, human2, &weekendShift); err != nil {
		t.Fatalf("shift: %v", err)
	}
	clockedOut(t, ctx, st2, late, saturday)
	td := create(t, ctx, st2, late, "late-1", true).ID
	clock.waitReads(t, 4)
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
		t.Fatalf("pull after a lost re-fire = %v, %s; want the todo", err, next.ID)
	}
}

// The acceptance criterion "An endpoint with ignore_presence relays while out": REQ-1 alone
// governs the peer, so each todo is relayed as it commits, and a clock-in re-fires nothing.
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
	assertIDs(t, relayIDs(waitForRelays(t, e, 2)), want)
	clock.set(monday)
	e.tr.RelayBacklog(ctx, mustClockIn(t, ctx, st, peer, monday))
	e.assertNoRelay(t)
	if n := e.sends.Load(); n != 2 {
		t.Fatalf("%d relays were sent, want the 2 single ones and no re-fire", n)
	}
}

// A peer that is `out` again by the time the re-fire runs gets nothing: the transition was
// claimed, but the single-relay path holds each todo again. They wait for the next return.
func TestE2EReFireHeldWhenOutAgain(t *testing.T) {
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
	// Back in: the claimant has the transition, but before its re-fire runs the agent clocks out
	// again.
	if _, err := st.ClearEndpointOverride(ctx, peer); err != nil {
		t.Fatalf("clear override: %v", err)
	}
	tr := mustClockIn(t, ctx, st, peer, monday)
	if _, err := st.SetEndpointOverride(ctx, peer, agentOut); err != nil {
		t.Fatalf("override out again: %v", err)
	}
	e.tr.RelayBacklog(ctx, tr)
	clock.waitReads(t, 2) // the re-fired todo reached the hold and was held there
	e.assertNoRelay(t)
	if td := todoState(t, ctx, st, peer, id); td.State != "pending" || td.Owner != "" {
		t.Fatalf("todo is %s/%q, want pending and unclaimed", td.State, td.Owner)
	}
}

// assertIDs checks that the relays cover exactly want, as a set (delivery order is concurrent).
func assertIDs(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("relayed %d todos %v, want %d: %v", len(got), got, len(want), want)
	}
	g, w := slices.Clone(got), slices.Clone(want)
	slices.Sort(g)
	slices.Sort(w)
	if !slices.Equal(g, w) {
		t.Fatalf("relayed %v, want exactly %v", g, w)
	}
}

// The cap: one transition re-fires at most MaxBacklogTodos, the oldest; the rest stay `pending`
// and unclaimed. The delivery queue is sized for the whole pass, so what is measured is the cap
// and not REQ-4's queue shedding.
func TestE2EReFireIsCappedOldestFirst(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	_, _, peer := e2eEndpoint(t, ctx, st, "cap-peer", true)
	if _, err := st.SetEndpointOverride(ctx, peer, store.Override{Presence: presence.Out, By: store.PresenceByAgent}); err != nil {
		t.Fatalf("override out: %v", err)
	}
	e := e2eStartClock(t, st, nil, nil, MaxBacklogTodos+8)
	clockedOut(t, ctx, st, peer, time.Now())
	var want []string
	for i := 0; i < MaxBacklogTodos+2; i++ {
		want = append(want, create(t, ctx, st, peer, fmt.Sprintf("cap-%03d", i), true).ID)
	}
	waitPrepared(t, e, len(want))
	if _, err := st.ClearEndpointOverride(ctx, peer); err != nil {
		t.Fatalf("clock in: %v", err)
	}
	e.tr.RelayBacklog(ctx, mustClockIn(t, ctx, st, peer, time.Now()))
	assertIDs(t, relayIDs(waitForRelays(t, e, MaxBacklogTodos)), want[:MaxBacklogTodos])
	e.assertNoRelay(t)
	for _, id := range want[MaxBacklogTodos:] {
		if td := todoState(t, ctx, st, peer, id); td.State != "pending" || td.Owner != "" {
			t.Fatalf("a todo past the cap is %s/%q; want pending and unclaimed", td.State, td.Owner)
		}
	}
}

// TestE2EToDoPastTheCapWaitsForTheNextClockIn: a todo past MaxBacklogTodos is not lost from
// push. It is not relayed by the transition that capped it, and nothing else reaches it — it was
// never staged, so no retry or lease expiry re-fires it — but the endpoint's next claimed
// out-to-in transition relays it. A second sweep with no departure in between sends nothing.
func TestE2EToDoPastTheCapWaitsForTheNextClockIn(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	_, _, peer := e2eEndpoint(t, ctx, st, "cap-again-peer", true)
	if _, err := st.SetEndpointOverride(ctx, peer, store.Override{Presence: presence.Out, By: store.PresenceByAgent}); err != nil {
		t.Fatalf("override out: %v", err)
	}
	e := e2eStartClock(t, st, nil, nil, MaxBacklogTodos+2)
	clockedOut(t, ctx, st, peer, time.Now())
	var want []string
	for i := 0; i < MaxBacklogTodos+2; i++ {
		want = append(want, create(t, ctx, st, peer, fmt.Sprintf("cap2-%03d", i), true).ID)
	}
	waitPrepared(t, e, len(want))
	left := want[MaxBacklogTodos:]
	if _, err := st.ClearEndpointOverride(ctx, peer); err != nil {
		t.Fatalf("clock in: %v", err)
	}
	e.tr.RelayBacklog(ctx, mustClockIn(t, ctx, st, peer, time.Now()))
	assertIDs(t, relayIDs(waitForRelays(t, e, MaxBacklogTodos)), want[:MaxBacklogTodos])
	for _, id := range left {
		if td := todoState(t, ctx, st, peer, id); td.State != "pending" || td.Owner != "" {
			t.Fatalf("a todo past the cap is %s/%q; want pending and unclaimed", td.State, td.Owner)
		}
	}
	// Out again and back: the next claimed return relays exactly what the cap left behind.
	if _, err := st.SetEndpointOverride(ctx, peer, store.Override{Presence: presence.Out, By: store.PresenceByAgent}); err != nil {
		t.Fatalf("override out again: %v", err)
	}
	clockedOut(t, ctx, st, peer, time.Now())
	if _, err := st.ClearEndpointOverride(ctx, peer); err != nil {
		t.Fatalf("clock in again: %v", err)
	}
	e.tr.RelayBacklog(ctx, mustClockIn(t, ctx, st, peer, time.Now()))
	assertIDs(t, relayIDs(waitForRelays(t, e, len(left))), left)
	assertClaimedByRelay(t, ctx, st, peer, left)
	e.assertNoRelay(t)
}
