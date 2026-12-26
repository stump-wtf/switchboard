// Doorbell heartbeat: re-ringing pending todos nobody claimed.
//
// The push is a hint and the queue is the ledger, but under push-only delivery that was only half
// true: a doorbell that arrived while every worker was mid-turn, or was dropped by a transport
// fault, was never repeated, so the todo sat pending forever. Fifty rows accumulated that way.
// Skipped without SWITCHBOARD_TEST_DATABASE_URL. Governing: ADR-0013; SPEC-0011.
package store

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/presence"
)

// age backdates a todo's created_at and its ring bookkeeping so a sweep sees it as due.
func age(t *testing.T, s *Store, ctx context.Context, id string, createdAgo time.Duration, attempts int, ringedAgo *time.Duration) {
	t.Helper()
	if ringedAgo == nil {
		_, err := s.pool.Exec(ctx, `UPDATE todos SET created_at = now() - $2::interval,
			ring_attempts = $3, last_ringed_at = NULL WHERE id = $1`, id, createdAgo, attempts)
		if err != nil {
			t.Fatalf("age: %v", err)
		}
		return
	}
	_, err := s.pool.Exec(ctx, `UPDATE todos SET created_at = now() - $2::interval,
		ring_attempts = $3, last_ringed_at = now() - $4::interval WHERE id = $1`,
		id, createdAgo, attempts, *ringedAgo)
	if err != nil {
		t.Fatalf("age: %v", err)
	}
}

// seedRingingTodo enqueues a todo the way the ingest path does — through CreateEventTodos, so it
// carries a delivery event with a trust mode. RingUnclaimed only rings doorbell-eligible rows
// (SPEC-0011 sender gate), so a sweep test must seed the event, not the bare todo.
func seedRingingTodo(t *testing.T, s *Store, ctx context.Context, ep, title string, verified bool, trustMode string) Todo {
	t.Helper()
	uniq := fmt.Sprintf("ring-%s-%d", title, time.Now().UnixNano())
	_, out, err := s.CreateEventTodos(ctx, EventInput{
		Source: "test-source", Family: "webhook", EventType: "ping",
		ExternalID: uniq, TrustMode: trustMode, Verified: verified,
	}, []string{ep}, CreateTodoParams{Queue: "forge", Title: title, Source: "test"})
	if err != nil {
		t.Fatalf("seed todo (%s): %v", title, err)
	}
	if len(out) != 1 {
		t.Fatalf("seed todo (%s): %d rows", title, len(out))
	}
	return out[0].Todo
}

func TestRingUnclaimedRepeatsAnUnpickedDoorbell(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "ring", "forge")

	td := seedRingingTodo(t, s, ctx, ep, "unpicked", true, "signed")

	// Freshly created: still inside the first backoff, so it must NOT be rung — a todo whose
	// original doorbell may still be in flight must not be immediately doubled.
	if got, err := s.RingUnclaimed(ctx, []string{ep}); err != nil || len(got) != 0 {
		t.Fatalf("fresh todo rung too early: %d rows, err %v", len(got), err)
	}

	age(t, s, ctx, td.ID, 10*time.Minute, 0, nil)
	got, err := s.RingUnclaimed(ctx, []string{ep})
	if err != nil {
		t.Fatalf("ring: %v", err)
	}
	if len(got) != 1 || got[0].ID != td.ID {
		t.Fatalf("expected the aged todo to be rung, got %d rows", len(got))
	}

	// Marked in the same statement, so a second sweep immediately after does not re-select it.
	if again, err := s.RingUnclaimed(ctx, []string{ep}); err != nil || len(again) != 0 {
		t.Fatalf("same todo rung twice in a row: %d rows, err %v", len(again), err)
	}
}

// Token-trust self-managed webhooks authenticate by the unguessable ingest URL (SPEC-0006), so
// their deliveries ring the doorbell like verified ones — the reaper must re-ring them too.
func TestRingUnclaimedRepeatsTokenTrustDoorbell(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "ring", "forge")

	td := seedRingingTodo(t, s, ctx, ep, "token-delivery", false, "token")
	age(t, s, ctx, td.ID, 10*time.Minute, 0, nil)

	got, err := s.RingUnclaimed(ctx, []string{ep})
	if err != nil {
		t.Fatalf("ring: %v", err)
	}
	if len(got) != 1 || got[0].ID != td.ID {
		t.Fatalf("expected the token-trust todo to be rung, got %d rows", len(got))
	}
}

// Sender gate (SPEC-0011): the reaper republishes through the same path a fresh delivery uses, so
// it must withhold exactly what the create path withholds — unverified (open-trust) deliveries and
// event-less todos degrade to pull, because the todo title is attacker-reachable text and verified
// attribution is the gate (ADR-0013). The gate lives in the wakeup SQL so it cannot be bypassed.
func TestRingUnclaimedNeverRingsUnverifiedOrEventlessTodos(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "ring", "forge")
	long := 24 * time.Hour

	open := seedRingingTodo(t, s, ctx, ep, "unverified open delivery", false, "open")
	age(t, s, ctx, open.ID, 48*time.Hour, 0, &long)

	eventless, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "forge",
		Title: "created without an event", Source: "test"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	age(t, s, ctx, eventless.ID, 48*time.Hour, 0, &long)

	got, err := s.RingUnclaimed(ctx, []string{ep})
	if err != nil {
		t.Fatalf("ring: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("rang %d todos that must degrade to pull: %v", len(got), got)
	}
}

// A todo nobody wants must stop costing model turns. Five doorbells over ~7h is the budget.
func TestRingUnclaimedStopsAtTheAttemptCap(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "ring", "forge")
	td := seedRingingTodo(t, s, ctx, ep, "nobody wants this", true, "signed")
	long := 24 * time.Hour
	age(t, s, ctx, td.ID, 48*time.Hour, ringMaxAttempts, &long)

	if got, err := s.RingUnclaimed(ctx, []string{ep}); err != nil || len(got) != 0 {
		t.Fatalf("a todo at the attempt cap was rung again: %d rows, err %v", len(got), err)
	}
}

// Only pending rows. A claimed todo has a lease and a working owner; ringing it would wake a second
// worker for work already in hand.
func TestRingUnclaimedIgnoresClaimedAndDoneTodos(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "ring", "forge")
	long := 24 * time.Hour

	claimed := seedRingingTodo(t, s, ctx, ep, "in hand", true, "signed")
	age(t, s, ctx, claimed.ID, 48*time.Hour, 0, &long)
	if _, err := s.ClaimTodo(ctx, ep, claimed.ID, "agent:x", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}

	done := seedRingingTodo(t, s, ctx, ep, "finished", true, "signed")
	age(t, s, ctx, done.ID, 48*time.Hour, 0, &long)
	if _, err := s.ClaimTodo(ctx, ep, done.ID, "agent:x", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := s.CompleteTodo(ctx, ep, done.ID, "agent:x", nil); err != nil {
		t.Fatalf("complete: %v", err)
	}

	got, err := s.RingUnclaimed(ctx, []string{ep})
	if err != nil {
		t.Fatalf("ring: %v", err)
	}
	for _, r := range got {
		if r.ID == claimed.ID || r.ID == done.ID {
			t.Fatalf("rang a %s todo: %s", r.State, r.ID)
		}
	}
}

// A backlog is exactly when this matters: waking every worker for fifty rows at once is a token
// bomb, since each push costs a model turn.
func TestRingUnclaimedIsCappedPerSweep(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "ring", "forge")
	long := 24 * time.Hour
	for i := 0; i < ringSweepLimit*3; i++ {
		td := seedRingingTodo(t, s, ctx, ep, fmt.Sprintf("backlog-%d", i), true, "signed")
		age(t, s, ctx, td.ID, 48*time.Hour, 1, &long)
	}
	got, err := s.RingUnclaimed(ctx, []string{ep})
	if err != nil {
		t.Fatalf("ring: %v", err)
	}
	if len(got) != ringSweepLimit {
		t.Fatalf("swept %d todos, want the cap of %d — an unbounded sweep is a token bomb", len(got), ringSweepLimit)
	}
}

// The heartbeat must never spend its budget on a revoked endpoint.
//
// A revoked endpoint's todos are undrainable by construction — the credential no longer
// authenticates, so no session can ever receive the push — and because the sweep is oldest-first
// and globally ordered, they are also the OLDEST rows in the table. In production 1,442 pending
// rows across two revoked endpoints absorbed every sweep while the live endpoints holding real
// work were never reached, and the symptom was silent: each ring resolved to no session, so the
// publish returned early and logged neither a delivery nor a drop.
func TestRingUnclaimedSkipsRevokedEndpoints(t *testing.T) {
	s, ctx := testStore(t)
	dead := seedEndpoint(t, s, ctx, "revoked-ep", "forge")
	live := seedEndpoint(t, s, ctx, "live-ep", "forge")
	long := 24 * time.Hour

	// The revoked endpoint's rows are OLDER, so oldest-first ordering would pick them first.
	for i := 0; i < ringSweepLimit*2; i++ {
		td := seedRingingTodo(t, s, ctx, dead, "undrainable", true, "signed")
		age(t, s, ctx, td.ID, 72*time.Hour, 1, &long)
	}
	liveTodo := seedRingingTodo(t, s, ctx, live, "real work someone asked for", true, "signed")
	age(t, s, ctx, liveTodo.ID, time.Hour, 1, &long)

	// Revoke directly: RevokeEndpoint needs the owning human, which this fixture does not model.
	if _, err := s.pool.Exec(ctx, `UPDATE endpoints SET state='revoked' WHERE id=$1`, dead); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	got, err := s.RingUnclaimed(ctx, []string{dead, live})
	if err != nil {
		t.Fatalf("ring: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("the live endpoint's todo was never reached")
	}
	for _, r := range got {
		if r.EndpointID == dead {
			t.Fatalf("rang a todo on a revoked endpoint: %s (%s)", r.ID, r.Title)
		}
	}
	if got[0].ID != liveTodo.ID {
		t.Fatalf("expected the live endpoint's todo, got %s", got[0].Title)
	}
}

// One endpoint's backlog must not starve another's.
//
// Sibling failure to the revoked-endpoint bug above, and the one that outlived it: the sweep was
// globally oldest-first, so the endpoint with the deepest backlog took every slot. In production
// one active endpoint holding 179 rows absorbed the whole budget while two other live endpoints —
// one of them holding a PR review someone had actually asked for — sat at zero rings.
func TestRingUnclaimedRoundRobinsAcrossEndpoints(t *testing.T) {
	s, ctx := testStore(t)
	hog := seedEndpoint(t, s, ctx, "deep-backlog", "forge")
	quiet := seedEndpoint(t, s, ctx, "one-real-job", "forge")
	long := 24 * time.Hour

	// The hog's rows are older, so oldest-first would take every slot before reaching the other.
	for i := 0; i < ringSweepLimit*3; i++ {
		td := seedRingingTodo(t, s, ctx, hog, fmt.Sprintf("backlog-%d", i), true, "signed")
		age(t, s, ctx, td.ID, 72*time.Hour, 1, &long)
	}
	waiting := seedRingingTodo(t, s, ctx, quiet, "the one someone is waiting on", true, "signed")
	age(t, s, ctx, waiting.ID, time.Hour, 1, &long)

	got, err := s.RingUnclaimed(ctx, []string{hog, quiet})
	if err != nil {
		t.Fatalf("ring: %v", err)
	}
	if len(got) != ringSweepLimit {
		t.Fatalf("swept %d todos, want the full budget of %d", len(got), ringSweepLimit)
	}
	var sawQuiet bool
	for _, r := range got {
		if r.ID == waiting.ID {
			sawQuiet = true
		}
	}
	if !sawQuiet {
		t.Fatal("the quiet endpoint's only todo was starved by the backlogged endpoint")
	}
}

// Fairness must not cost throughput: when one endpoint is alone in having work, it still gets the
// whole budget. A naive one-per-endpoint round robin would drain a real backlog at 1 todo/sweep.
func TestRingUnclaimedUsesFullBudgetForASingleEndpoint(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "sole", "forge")
	long := 24 * time.Hour
	for i := 0; i < ringSweepLimit*2; i++ {
		td := seedRingingTodo(t, s, ctx, ep, fmt.Sprintf("solo-%d", i), true, "signed")
		age(t, s, ctx, td.ID, 48*time.Hour, 1, &long)
	}
	got, err := s.RingUnclaimed(ctx, []string{ep})
	if err != nil {
		t.Fatalf("ring: %v", err)
	}
	if len(got) != ringSweepLimit {
		t.Fatalf("swept %d todos for a sole endpoint, want the full budget of %d", len(got), ringSweepLimit)
	}
}

// The catch-up ring (RingOnAttach): a session that just opened its notification stream is rung at
// once for the work waiting in its scope — no first-backoff wait, unlike the sweep — and the rows
// are charged to the same ring budget so the two mechanisms never double up. Governing: SPEC-0011
// scenario "Reconnecting session is rung for waiting work".
func TestRingOnAttachRingsWaitingWorkAtOnce(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "attach", "forge")
	td := seedRingingTodo(t, s, ctx, ep, "waiting", true, "signed")

	got, err := s.RingOnAttach(ctx, ep, []string{"forge"})
	if err != nil {
		t.Fatalf("ring on attach: %v", err)
	}
	if len(got) != 1 || got[0].ID != td.ID {
		t.Fatalf("expected the fresh todo to be rung on attach, got %d rows", len(got))
	}
	// Charged to the shared budget, and inside the cooldown a re-attach does not repeat it.
	var attempts int
	if err := s.pool.QueryRow(ctx, `SELECT ring_attempts FROM todos WHERE id = $1`, td.ID).Scan(&attempts); err != nil {
		t.Fatalf("query: %v", err)
	}
	if attempts != 1 {
		t.Fatalf("ring_attempts = %d, want 1", attempts)
	}
	if again, err := s.RingOnAttach(ctx, ep, []string{"forge"}); err != nil || len(again) != 0 {
		t.Fatalf("re-attach inside the cooldown rang again: %d rows, err %v", len(again), err)
	}
	// The sweep sees it as just rung, not as due.
	if due, err := s.RingUnclaimed(ctx, []string{ep}); err != nil || len(due) != 0 {
		t.Fatalf("sweep re-rang a todo the attach just rang: %d rows, err %v", len(due), err)
	}
	// Past the cooldown it is due on attach again.
	ago := attachRingCooldown + time.Minute
	age(t, s, ctx, td.ID, 10*time.Minute, 1, &ago)
	if got, err := s.RingOnAttach(ctx, ep, []string{"forge"}); err != nil || len(got) != 1 {
		t.Fatalf("expected the todo to be rung again after the cooldown: %d rows, err %v", len(got), err)
	}
}

// RingOnAttach is endpoint- and queue-scoped (ADR-0022) and applies the sender gate and the ring
// budget exactly as the sweep does.
func TestRingOnAttachIsScopedAndGated(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "attach-a", "forge")
	other := seedEndpoint(t, s, ctx, "attach-b", "forge")
	mine := seedRingingTodo(t, s, ctx, ep, "mine", true, "signed")
	token := seedRingingTodo(t, s, ctx, ep, "token-trust", false, "token")
	seedRingingTodo(t, s, ctx, other, "theirs", true, "signed")
	seedRingingTodo(t, s, ctx, ep, "unverified", false, "open")
	spent := seedRingingTodo(t, s, ctx, ep, "spent", true, "signed")
	age(t, s, ctx, spent.ID, time.Hour, ringMaxAttempts, nil)

	got, err := s.RingOnAttach(ctx, ep, []string{"forge"})
	if err != nil {
		t.Fatalf("ring on attach: %v", err)
	}
	rung := map[string]bool{}
	for _, td := range got {
		rung[td.ID] = true
	}
	if len(got) != 2 || !rung[mine.ID] || !rung[token.ID] {
		t.Fatalf("expected exactly the verified and token-trust todos of this endpoint, got %d rows: %v", len(got), rung)
	}
	// A queue outside the attaching session's scope is not rung, and neither is a bogus scope.
	if got, err := s.RingOnAttach(ctx, other, []string{"reviews"}); err != nil || len(got) != 0 {
		t.Fatalf("out-of-scope queue rung: %d rows, err %v", len(got), err)
	}
	if got, err := s.RingOnAttach(ctx, "", []string{"forge"}); err != nil || len(got) != 0 {
		t.Fatalf("empty endpoint scope rung: %d rows, err %v", len(got), err)
	}
}

// One attach rings at most attachRingLimit rows; the sweep paces the rest.
func TestRingOnAttachIsCapped(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "attach-cap", "forge")
	for i := 0; i < attachRingLimit+2; i++ {
		seedRingingTodo(t, s, ctx, ep, fmt.Sprintf("row-%d", i), true, "signed")
	}
	got, err := s.RingOnAttach(ctx, ep, []string{"forge"})
	if err != nil {
		t.Fatalf("ring on attach: %v", err)
	}
	if len(got) != attachRingLimit {
		t.Fatalf("rung %d rows, want the cap of %d", len(got), attachRingLimit)
	}
}

// A ring that resolves to no attached session must not spend the re-ring budget. The sweep charged
// every row it selected, whether or not anything could hear it, so an agent that was away for five
// sweep cycles came back to a spent budget and silence — the rings had gone to an empty room, and
// RingOnAttach, which shares the ledger, had nothing left to hand it. The sweep now selects only
// rows whose endpoint has a session attached to the instance sweeping (SPEC-0011 REQ "Doorbell
// Heartbeat"); everything else keeps its full budget for its consumer's return.
// Regression: stump.wtf/switchboard#574.
func TestRingUnclaimedSparesAnUnattachedEndpoint(t *testing.T) {
	s, ctx := testStore(t)
	away := seedEndpoint(t, s, ctx, "away-ep", "forge")
	busy := seedEndpoint(t, s, ctx, "busy-ep", "forge")
	long := 24 * time.Hour

	absent := seedRingingTodo(t, s, ctx, away, "waiting for its agent", true, "signed")
	age(t, s, ctx, absent.ID, 48*time.Hour, 0, &long)
	present := seedRingingTodo(t, s, ctx, busy, "reachable right now", true, "signed")
	age(t, s, ctx, present.ID, 48*time.Hour, 0, &long)

	for i := 0; i < ringMaxAttempts; i++ {
		got, err := s.RingUnclaimed(ctx, []string{busy})
		if err != nil {
			t.Fatalf("sweep %d: %v", i, err)
		}
		if len(got) == 0 {
			t.Fatalf("sweep %d rang nothing while an endpoint was attached", i)
		}
		age(t, s, ctx, present.ID, 48*time.Hour, ringMaxAttempts-1, &long)
	}

	// The ledger is the proof, not the returned slice: an uncharged row keeps its attempt count and
	// its aged last_ringed_at, while a charged one would have been stamped now().
	var untouched bool
	if err := s.pool.QueryRow(ctx, `SELECT ring_attempts = 0 AND last_ringed_at < now() - interval '1 hour'
		FROM todos WHERE id = $1`, absent.ID).Scan(&untouched); err != nil {
		t.Fatalf("ledger: %v", err)
	}
	if !untouched {
		t.Fatal("a sweep charged a row no session could receive")
	}
	if got, err := s.RingOnAttach(ctx, away, []string{"forge"}); err != nil || len(got) != 1 {
		t.Fatalf("returning consumer got %d rows (%v), want its waiting todo", len(got), err)
	}
}

// Nothing attached anywhere on this instance: the sweep does nothing at all, and the work is still
// there when the consumer returns. Governing: SPEC-0011 REQ "Doorbell Heartbeat", ADR-0013 (the
// queue is the ledger; a push nobody can hear is not a ring).
func TestRingUnclaimedWithNoReceiversChargesNothing(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "dark", "forge")
	td := seedRingingTodo(t, s, ctx, ep, "nobody is listening", true, "signed")
	long := 24 * time.Hour
	age(t, s, ctx, td.ID, 48*time.Hour, 0, &long)

	for i := 0; i < ringMaxAttempts; i++ {
		if got, err := s.RingUnclaimed(ctx, nil); err != nil || len(got) != 0 {
			t.Fatalf("sweep %d with no receivers rang %d rows (%v)", i, len(got), err)
		}
	}
	if got, err := s.RingOnAttach(ctx, ep, []string{"forge"}); err != nil || len(got) != 1 || got[0].ID != td.ID {
		t.Fatalf("returning consumer got %d rows (%v): sweeps spent its budget ringing an empty room", len(got), err)
	}
}

// SPEC-0022 REQ-5 "Held Doorbells", the delivery-accounting bug ADR-0027 records: an endpoint that
// is out is not a receiver, so across a whole night of sweeps its todo is neither selected nor
// charged. Before the receiver list carried presence, each sweep incremented ring_attempts for a
// ring PublishTodoReady then dropped, and the todo had no re-ring left when its agent returned.
// The reaper's other sweeps are untouched: lease recovery and the retry scheduler still run over
// the out endpoint's rows, because neither takes a receiver list.
// Governing: SPEC-0011 REQ "Doorbell Heartbeat"; ADR-0027.
func TestRingUnclaimedSpendsNothingOnAnOutOfEndpoint(t *testing.T) {
	s, ctx := testStore(t)
	away := seedEndpoint(t, s, ctx, "away", "forge")
	here := seedEndpoint(t, s, ctx, "here", "forge")
	// The agent clocks out: what the Handler's receiver list is built from.
	if _, err := s.SetEndpointOverride(ctx, away, Override{Presence: presence.Out, By: PresenceByAgent}); err != nil {
		t.Fatalf("clock out: %v", err)
	}
	night := seedRingingTodo(t, s, ctx, away, "arrived at the start of a night off", true, "signed")
	day := seedRingingTodo(t, s, ctx, here, "the agent is in for this one", true, "signed")
	long := 24 * time.Hour
	age(t, s, ctx, night.ID, 48*time.Hour, 0, &long)
	age(t, s, ctx, day.ID, 48*time.Hour, 0, &long)

	for i := 0; i < ringMaxAttempts; i++ {
		got, err := s.RingUnclaimed(ctx, []string{here})
		if err != nil {
			t.Fatalf("sweep %d: %v", i, err)
		}
		for _, td := range got {
			if td.EndpointID == away {
				t.Fatalf("sweep %d selected an out endpoint's todo %s", i, td.ID)
			}
		}
		age(t, s, ctx, day.ID, 48*time.Hour, i+1, &long) // keep the in-endpoint's todo due, sweep after sweep
	}
	var untouched bool
	if err := s.pool.QueryRow(ctx, `SELECT ring_attempts = 0 AND last_ringed_at < now() - interval '1 hour'
		FROM todos WHERE id = $1`, night.ID).Scan(&untouched); err != nil {
		t.Fatalf("ledger: %v", err)
	}
	if !untouched {
		t.Fatal("a sweep charged an out endpoint's todo for a ring that could not be sent")
	}

	// Lease recovery and retry scheduling never took a receiver list; an out endpoint's rows are
	// still reaped and requeued exactly as before.
	var pending bool
	if _, err := s.pool.Exec(ctx, `UPDATE todos SET state = 'claimed', lease_expires_at = now() - interval '1 hour'
		WHERE id = $1`, night.ID); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if n, err := s.ReapExpired(ctx); err != nil || n != 1 {
		t.Fatalf("ReapExpired = %d, %v; want the out endpoint's expired lease reaped", n, err)
	}
	if err := s.pool.QueryRow(ctx, `SELECT state = 'pending' FROM todos WHERE id = $1`, night.ID).Scan(&pending); err != nil || !pending {
		t.Fatalf("after the reap: pending = %v (%v)", pending, err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE todos SET state = 'failed', next_retry_at = now() - interval '1 hour'
		WHERE id = $1`, night.ID); err != nil {
		t.Fatalf("fail: %v", err)
	}
	if n, err := s.RequeueDueRetries(ctx); err != nil || n != 1 {
		t.Fatalf("RequeueDueRetries = %d, %v; want the out endpoint's due retry scheduled", n, err)
	}
	if err := s.pool.QueryRow(ctx, `SELECT state = 'pending' AND ring_attempts = 0 FROM todos WHERE id = $1`, night.ID).Scan(&pending); err != nil || !pending {
		t.Fatalf("after the retry: back and uncharged = %v (%v)", pending, err)
	}
}

// EndpointPresenceInputs is the batched read the doorbell cache refreshes through: every id asked
// for comes back with a parsed shift, an id that does not exist is absent, and nothing is asked for
// twice. Governing: SPEC-0022 REQ-5 "Held Doorbells".
func TestEndpointPresenceInputsReadsSeveralEndpointsAtOnce(t *testing.T) {
	s, ctx := testStore(t)
	a := seedEndpoint(t, s, ctx, "inputs-a")
	b := seedEndpoint(t, s, ctx, "inputs-b")
	shift := "TZ=America/Los_Angeles Mon-Fri 09:00-13:00"
	if _, err := s.SetEndpointShift(ctx, b, &shift); err != nil {
		t.Fatalf("set shift: %v", err)
	}
	if _, err := s.SetEndpointOverride(ctx, b, Override{Presence: presence.Out, By: PresenceByAgent}); err != nil {
		t.Fatalf("set override: %v", err)
	}

	got, err := s.EndpointPresenceInputs(ctx, []string{a, b, "00000000-0000-0000-0000-000000000000"})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("%d endpoints came back, want the two that exist", len(got))
	}
	if got[a].Shift != nil || got[a].Override != "" {
		t.Fatalf("endpoint a = %+v, want the bare default", got[a])
	}
	if got[b].Shift == nil || got[b].Override != presence.Out || got[b].OverrideBy != PresenceByAgent || got[b].OverrideSetAt.IsZero() {
		t.Fatalf("endpoint b = %+v, want its parsed shift and its out override", got[b])
	}
	if empty, err := s.EndpointPresenceInputs(ctx, nil); err != nil || len(empty) != 0 {
		t.Fatalf("no ids = %v, %v; want nothing read", empty, err)
	}
}
