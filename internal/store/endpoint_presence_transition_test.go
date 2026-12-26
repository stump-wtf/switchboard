package store

// Transition claiming and the digest's count-then-mark (SPEC-0022 REQ "Clock-In Digest", issue
// #466). Skipped without SWITCHBOARD_TEST_DATABASE_URL like every database test here.
//
// The evaluator is driven by hand with an injected clock (presence.EvaluateAll), so "09:00
// Tuesday" is a date and not a wait, and a "restart" is a second Store on a fresh pool: a new
// process's worth of state, against the same rows.

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/db"
	"github.com/stump-wtf/switchboard/internal/presence"
)

// digestQueue is the tests' own queue. The package's shared database is not truncated of
// queue_pause rows between tests, and another test leaves "forge" paused, so a todo seeded on
// it is not push-eligible whatever this test does.
const digestQueue = "digest-backlog"

// seedDigestTodo is seedRingingTodo on the tests' own queue: one verified, push-eligible todo.
func seedDigestTodo(t *testing.T, s *Store, ctx context.Context, ep, title string, verified bool) Todo {
	t.Helper()
	uniq := fmt.Sprintf("digest-%s-%d-%s", title, time.Now().UnixNano(), ep)
	_, out, err := s.CreateEventTodos(ctx, EventInput{
		Source: "test-source", Family: "webhook", EventType: "ping",
		ExternalID: uniq, TrustMode: "signed", Verified: verified,
	}, []string{ep}, CreateTodoParams{Queue: digestQueue, Title: title, Source: "test"})
	if err != nil || len(out) != 1 {
		t.Fatalf("seed todo (%s): %v (%d rows)", title, err, len(out))
	}
	return out[0].Todo
}

// tuesday is 2026-01-06T09:00:00Z: a Tuesday's shift start, in the zone the tests' shifts use.
var tuesday = time.Date(2026, time.January, 6, 9, 0, 0, 0, time.UTC)

// restartedStore is the same database through a second connection pool: what an instance that
// stopped and started again holds. Nothing of the first instance's memory is reachable from it.
func restartedStore(t *testing.T) *Store {
	t.Helper()
	u, err := url.Parse(os.Getenv("SWITCHBOARD_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	const testDB = "switchboard_test_store"
	if u.Path != "/"+testDB {
		u.Path = "/" + testDB
	}
	pool, err := db.Connect(context.Background(), u.String())
	if err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	t.Cleanup(pool.Close)
	return New(pool)
}

// dbNow is the database's own clock, which MarkDigestRung stamps with.
// A presence write's payload names its writer, and nothing else parses as one: the bare id an
// older instance sends, and a transition's four parts, are not writes with an actor.
func TestPresenceWritePayloadNamesItsWriter(t *testing.T) {
	p := PresenceWritePayload("ep-1", "operator:human-1")
	if id, actor, ok := PresenceWriteActor(p); !ok || id != "ep-1" || actor != "operator:human-1" {
		t.Fatalf("write payload %q read back as %q / %q (%v)", p, id, actor, ok)
	}
	for _, notAWrite := range []string{"ep-1", "", "ep-1|write|", "ep-1|wrote|agent", "|write|agent",
		PresenceTransitionPayload(presence.Transition{EndpointID: "ep-1", To: presence.In, ChangedAt: tuesday, Reason: presence.ReasonClockIn})} {
		if _, _, ok := PresenceWriteActor(notAWrite); ok {
			t.Fatalf("%q read as a write with an actor", notAWrite)
		}
	}
	if _, tr, ok := ParsePresenceTransitionPayload(p); ok || tr != nil {
		t.Fatal("a write's payload parsed as a transition")
	}
}

func dbNow(t *testing.T, s *Store, ctx context.Context) time.Time {
	t.Helper()
	var now time.Time
	if err := s.pool.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		t.Fatalf("database clock: %v", err)
	}
	return now
}

// dbClockAround runs fn between two reads of the database clock and returns them, so a test can
// assert a stamp written by fn is the database's instant and not the application's.
func dbClockAround(t *testing.T, s *Store, ctx context.Context, fn func()) (before, after time.Time) {
	t.Helper()
	before = dbNow(t, s, ctx)
	fn()
	return before, dbNow(t, s, ctx)
}

// seenAndBy reads presence_seen and presence_changed_by straight off the row.
func seenAndBy(t *testing.T, s *Store, ctx context.Context, ep string) (string, string, *time.Time) {
	t.Helper()
	var seen, by string
	var at *time.Time
	if err := s.pool.QueryRow(ctx, `SELECT presence_seen, COALESCE(presence_changed_by, ''), presence_changed_at
		FROM endpoints WHERE id = $1`, ep).Scan(&seen, &by, &at); err != nil {
		t.Fatalf("read presence_seen: %v", err)
	}
	return seen, by, at
}

// ringRow reads one todo's ring accounting.
func ringRow(t *testing.T, s *Store, ctx context.Context, id string) (int, *time.Time) {
	t.Helper()
	var attempts int
	var rung *time.Time
	if err := s.pool.QueryRow(ctx, `SELECT ring_attempts, last_ringed_at FROM todos WHERE id = $1`, id).Scan(&attempts, &rung); err != nil {
		t.Fatalf("read ring row %s: %v", id, err)
	}
	return attempts, rung
}

// claimReason is the reason a bare claim carries: a departure has none, a return names the shift.
func claimReason(to string) string {
	if to == presence.Out {
		return ""
	}
	return presence.ReasonShiftStart
}

// A claimed transition is claimed once. Eight instances evaluate the same endpoint's departure
// and then its return at the same moment; exactly one UPDATE moves the row each time, the rest
// change nothing, and each change produces ONE broadcast, which only the claimant sent.
// Governing: SPEC-0022 REQ "Clock-In Digest", scenario "Two instances see the same transition".
func TestClaimPresenceTransitionDecidesOnce(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "presence-claim", digestQueue)

	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `LISTEN endpoint_presence`); err != nil {
		t.Fatalf("listen: %v", err)
	}

	race := func(to string) {
		t.Helper()
		var claimed atomic.Int32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if _, ok, err := s.ClaimPresenceTransition(ctx, ep, to, "shift", claimReason(to)); err != nil {
					t.Error(err)
					return
				} else if ok {
					claimed.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		if got := claimed.Load(); got != 1 {
			t.Fatalf("claim to %q: %d instances claimed it, want exactly 1", to, got)
		}
		seen, by, at := seenAndBy(t, s, ctx, ep)
		if seen != to || by != "shift" || at == nil {
			t.Fatalf("after the claim: seen = %q by = %q at = %v, want %q/shift/set", seen, by, at, to)
		}
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		n, err := conn.Conn().WaitForNotification(waitCtx)
		if err != nil {
			t.Fatalf("no broadcast for the claim to %q: %v", to, err)
		}
		id, tr, ok := ParsePresenceTransitionPayload(n.Payload)
		if n.Channel != "endpoint_presence" || !ok || id != ep || tr == nil || tr.To != to {
			t.Fatalf("broadcast = %s/%q, want a transition of this endpoint to %s", n.Channel, n.Payload, to)
		}
		// The losers broadcast nothing: a broadcast per evaluating instance would make every
		// hosting instance send a digest for each.
		quietCtx, cancelQuiet := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancelQuiet()
		if extra, err := conn.Conn().WaitForNotification(quietCtx); err == nil {
			t.Fatalf("a losing instance broadcast too: %q", extra.Payload)
		}
	}
	race(presence.Out)
	race(presence.In)

	// A claim that agrees with the row writes nothing: no new instant on the row.
	_, _, before := seenAndBy(t, s, ctx, ep)
	time.Sleep(10 * time.Millisecond)
	if _, ok, err := s.ClaimPresenceTransition(ctx, ep, presence.In, "shift", claimReason(presence.In)); err != nil || ok {
		t.Fatalf("re-claiming an agreed presence: ok = %v err = %v, want false/nil", ok, err)
	}
	if _, _, after := seenAndBy(t, s, ctx, ep); !after.Equal(*before) {
		t.Fatal("a losing claim rewrote presence_changed_at")
	}
}

// REQ-6 scenario "Shift start": an endpoint with shift Mon-Fri 09:00-13:00 holds 7 todos, and
// the evaluator finds its return at 09:00 Tuesday with nobody triggering it. The return is
// claimed with reason shift_start, the backlog counts 7, and marking them moves last_ringed_at
// without spending a ring, so the sweep waits the first backoff from the digest and reaches them
// after it (scenarios "Digest does not starve or double-ring a todo").
func TestEvaluatorClaimsShiftStartAndMarkWaitsBackoff(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "presence-shift-start", digestQueue)
	shift := "Mon-Fri 09:00-13:00"
	if _, err := s.SetEndpointShift(ctx, ep, &shift); err != nil {
		t.Fatalf("set shift: %v", err)
	}
	// Monday 10:00: inside the shift and seen in, so there is nothing to decide.
	if got := len(mustEvaluate(t, ctx, s, tuesday.Add(-23*time.Hour))); got != 0 {
		t.Fatalf("inside the shift on a seen-in endpoint claimed %d transitions", got)
	}
	// Monday 14:00: the shift has put the endpoint out.
	if seen, _, _ := seenAndBy(t, s, ctx, ep); seen != presence.In {
		t.Fatalf("an unevaluated shift end moved presence_seen to %q", seen)
	}
	out := mustEvaluate(t, ctx, s, tuesday.Add(-19*time.Hour))
	if len(out) != 1 || out[0].To != presence.Out || out[0].Reason != "" || out[0].ChangedBy != "shift" {
		t.Fatalf("shift end claimed %+v, want one out transition by the shift with no digest", out)
	}

	var ids []string
	for i := 0; i < 7; i++ {
		td := seedDigestTodo(t, s, ctx, ep, "tuesday", true)
		ids = append(ids, td.ID)
	}
	// 08:59:59 Tuesday, still out by shift.
	if got := len(mustEvaluate(t, ctx, s, tuesday.Add(-time.Second))); got != 0 {
		t.Fatalf("a second before the shift start claimed %d transitions", got)
	}
	claimed := mustEvaluate(t, ctx, s, tuesday)
	if len(claimed) != 1 {
		t.Fatalf("09:00 Tuesday claimed %d transitions, want 1", len(claimed))
	}
	tr := claimed[0]
	if tr.EndpointID != ep || tr.From != presence.Out || tr.To != presence.In ||
		tr.Reason != presence.ReasonShiftStart || tr.ChangedBy != "shift" || tr.ChangedAt.IsZero() {
		t.Fatalf("shift start claimed %+v, want out→in, shift_start, by shift", tr)
	}
	id, got, ok := ParsePresenceTransitionPayload(PresenceTransitionPayload(tr))
	if !ok || id != ep || got == nil || !got.ChangedAt.Equal(tr.ChangedAt) || got.Reason != presence.ReasonShiftStart || got.To != presence.In {
		t.Fatalf("broadcast round trip = %v %v %v", id, got, ok)
	}

	summary, err := s.PendingDoorbellTodosSummary(ctx, ep)
	if err != nil || len(summary) != 7 {
		t.Fatalf("summary = %d rows, %v; want 7", len(summary), err)
	}
	// The mark is stamped with the DATABASE clock, which is the one the sweep reads (issue #470):
	// it falls between the database's own instants either side of the statement.
	before, after := dbClockAround(t, s, ctx, func() {
		if marked, err := s.MarkDigestRung(ctx, ep, ids); err != nil || marked != 7 {
			t.Fatalf("marked %d rows, %v; want 7", marked, err)
		}
	})
	for _, id := range ids {
		attempts, rung := ringRow(t, s, ctx, id)
		if attempts != 0 || rung == nil || rung.Before(before) || rung.After(after) {
			t.Fatalf("%s after the digest: attempts = %d rung = %v, want 0 and a stamp in [%v, %v]", id, attempts, rung, before, after)
		}
	}
	// The sweep's backoff predicate is false until the first step from the digest has elapsed…
	if due, err := s.RingUnclaimed(ctx, []string{ep}); err != nil || len(due) != 0 {
		t.Fatalf("the sweep re-rang %d summarized todos right after the digest (%v)", len(due), err)
	}
	// …and true afterwards: the digest delays a todo's next ring, it never ends it.
	past := 6 * time.Minute
	if _, err := s.pool.Exec(ctx, `UPDATE todos SET last_ringed_at = now() - $2::interval WHERE id = $1`,
		ids[0], past); err != nil {
		t.Fatalf("age the mark: %v", err)
	}
	if due, err := s.RingUnclaimed(ctx, []string{ep}); err != nil || len(due) == 0 || due[0].ID != ids[0] {
		t.Fatalf("a summarized todo's next backoff step did not fire: %d due, %v", len(due), err)
	}

	// Decided once: neither this instance nor a restarted one decides it again.
	for _, instance := range []*Store{s, restartedStore(t)} {
		if again := len(mustEvaluate(t, ctx, instance, tuesday.Add(time.Second))); again != 0 {
			t.Fatalf("a later evaluation claimed %d transitions for an already decided return", again)
		}
	}
}

// mustEvaluate runs one evaluation pass at now and returns what this instance claimed.
func mustEvaluate(t *testing.T, ctx context.Context, s *Store, now time.Time) []presence.Transition {
	t.Helper()
	claimed, err := presence.EvaluateAll(ctx, s, now)
	if err != nil {
		t.Fatalf("evaluate at %s: %v", now, err)
	}
	return claimed
}

// REQ-6 scenario "An override expires during a restart": an instance evaluates before an
// override's end, is replaced by a fresh one that starts after it, and the return is decided
// exactly once — by the conditional update on the row, not by anything the first instance
// remembered. The reason is override_end. Times are relative to the database clock, because
// presence_changed_at is stamped with it.
func TestOverrideExpiryDuringRestartIsDecidedOnce(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "presence-restart", digestQueue)
	// The agent clocked out an hour ago, until an hour from now.
	until := time.Now().Add(time.Hour)
	if _, err := s.SetEndpointOverride(ctx, ep, Override{Presence: presence.Out, By: PresenceByAgent, Until: &until}); err != nil {
		t.Fatalf("set override: %v", err)
	}
	// The instance records the clock-out, and a minute before the end still sees the agent out.
	if got := mustEvaluate(t, ctx, s, until.Add(-2*time.Hour)); len(got) != 1 || got[0].To != presence.Out {
		t.Fatalf("the clock-out claimed %+v, want one departure", got)
	}
	if got := mustEvaluate(t, ctx, s, until.Add(-time.Minute)); len(got) != 0 {
		t.Fatalf("a minute before the override ends claimed %+v", got)
	}
	seedDigestTodo(t, s, ctx, ep, "restart", true)

	// The instance goes away and its replacement starts ten minutes after the end.
	next := restartedStore(t)
	claimed := mustEvaluate(t, ctx, next, until.Add(10*time.Minute))
	if len(claimed) != 1 || claimed[0].To != presence.In || claimed[0].Reason != presence.ReasonOverrideEnd {
		t.Fatalf("the restarted instance claimed %+v, want one in transition with reason override_end", claimed)
	}
	for _, instance := range []*Store{next, s, restartedStore(t)} {
		for _, now := range []time.Time{until.Add(10 * time.Minute), until.Add(time.Hour), until.Add(26 * time.Hour)} {
			if again := mustEvaluate(t, ctx, instance, now); len(again) != 0 {
				t.Fatalf("evaluation at %s claimed %+v for a transition already decided", now, again)
			}
		}
	}
	if seen, _, _ := seenAndBy(t, s, ctx, ep); seen != presence.In {
		t.Fatalf("presence_seen = %q after the return was decided, want in", seen)
	}
}

// REQ-6 scenario "Transition claimed while no session can receive it": presence_seen advances
// whether or not anyone could take the digest, and nothing re-delivers it later. At the store
// there is no session at all, which is exactly the scenario's condition.
func TestClaimedTransitionIsNeverRedelivered(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "presence-nosession", digestQueue)
	until := tuesday.Add(time.Hour)
	if _, err := s.SetEndpointOverride(ctx, ep, Override{Presence: presence.Out, By: "operator:human-1", Until: &until}); err != nil {
		t.Fatalf("set override: %v", err)
	}
	if got := mustEvaluate(t, ctx, s, until.Add(-time.Hour)); len(got) != 1 || got[0].ChangedBy != "operator:human-1" {
		t.Fatalf("operator clock-out claimed %+v, want one by operator:human-1", got)
	}
	// The evaluator finds the expiry long after the fact, with a backlog waiting.
	td := seedDigestTodo(t, s, ctx, ep, "unsent", true)
	claimed := mustEvaluate(t, ctx, s, until.Add(2*time.Hour))
	if len(claimed) != 1 || claimed[0].To != presence.In {
		t.Fatalf("claim = %+v, want one return", claimed)
	}
	for i := 0; i < 3; i++ {
		if again := mustEvaluate(t, ctx, s, until.Add(2*time.Hour)); len(again) != 0 {
			t.Fatalf("evaluation %d re-delivered the transition: %+v", i, again)
		}
	}
	if attempts, rung := ringRow(t, s, ctx, td.ID); attempts != 0 || rung != nil {
		t.Fatalf("a digest nobody received charged the todo: attempts = %d rung = %v", attempts, rung)
	}
	// And a return needs a departure first: the next clock-out is a new transition.
	if _, err := s.SetEndpointOverride(ctx, ep, Override{Presence: presence.Out, By: PresenceByAgent}); err != nil {
		t.Fatalf("clock out again: %v", err)
	}
	if got := mustEvaluate(t, ctx, s, until.Add(3*time.Hour)); len(got) != 1 || got[0].To != presence.Out {
		t.Fatalf("second clock-out claimed %+v, want one out transition", got)
	}
	// Candidates are only the endpoints that can differ: this one while out, never a default one.
	def := seedEndpoint(t, s, ctx, "presence-default-candidate", digestQueue)
	all, err := s.PresenceCandidates(ctx)
	if err != nil {
		t.Fatalf("candidates: %v", err)
	}
	var haveOut, haveDefault bool
	for _, c := range all {
		haveOut = haveOut || c.ID == ep
		haveDefault = haveDefault || c.ID == def
	}
	if !haveOut || haveDefault {
		t.Fatalf("candidates: out endpoint listed = %v, default endpoint listed = %v; want true/false", haveOut, haveDefault)
	}
}

// The mark is scoped to the counted ids and to rows still pending (REQ-6 scenarios "A todo
// arriving during the digest is not swept into the mark"; "Only a digest actually written marks
// its todos"). A todo created after the count keeps its schedule; one claimed in between is not
// marked; another endpoint's todo with the same queue is untouched.
// Issue #470, from the #667 review: the mark is the database's now(), the clock RingUnclaimed's
// backoff predicate reads. The signature takes no application instant, so an instance whose clock
// runs ahead of or behind the database cannot stamp a summarized todo into the sweep's past and
// have it re-rung before its backoff from the digest elapses.
func TestMarkDigestRungStampsWithTheDatabaseClock(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "presence-dbclock", digestQueue)
	todo := seedDigestTodo(t, s, ctx, ep, "summarized", true)

	var stamped time.Time
	before, after := dbClockAround(t, s, ctx, func() {
		if n, err := s.MarkDigestRung(ctx, ep, []string{todo.ID}); err != nil || n != 1 {
			t.Fatalf("marked %d rows, %v; want 1", n, err)
		}
		if _, rung := ringRow(t, s, ctx, todo.ID); rung == nil {
			t.Fatal("the summarized todo was not marked")
		} else {
			stamped = *rung
		}
	})
	if stamped.Before(before) || stamped.After(after) {
		t.Fatalf("last_ringed_at = %v, want an instant of the database clock in [%v, %v]", stamped, before, after)
	}
	// On the database's own clock the mark is fresh, so no backoff from it has elapsed yet.
	var elapsed float64
	if err := s.pool.QueryRow(ctx, `SELECT EXTRACT(EPOCH FROM now() - last_ringed_at) FROM todos WHERE id = $1`, todo.ID).Scan(&elapsed); err != nil {
		t.Fatalf("age of the mark: %v", err)
	}
	if elapsed < 0 || elapsed > time.Minute.Seconds() {
		t.Fatalf("the mark is %.0fs old on the database clock; want a fresh one", elapsed)
	}
}

func TestMarkDigestRungMarksOnlyTheCountedPendingRows(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "presence-mark", digestQueue)
	other := seedEndpoint(t, s, ctx, "presence-mark-other", digestQueue)

	counted := seedDigestTodo(t, s, ctx, ep, "counted", true)
	claimedLater := seedDigestTodo(t, s, ctx, ep, "claimed-later", true)
	summary, err := s.PendingDoorbellTodosSummary(ctx, ep)
	if err != nil || len(summary) != 2 {
		t.Fatalf("summary = %d rows, %v; want 2", len(summary), err)
	}
	// Between the count and the mark: one todo arrives, one is claimed.
	arrived := seedDigestTodo(t, s, ctx, ep, "arrived-later", true)
	if _, err := s.ClaimTodo(ctx, ep, claimedLater.ID, "agent:a", time.Minute); err != nil {
		t.Fatalf("claim: %v", err)
	}
	foreign := seedDigestTodo(t, s, ctx, other, "elsewhere", true)

	marked, err := s.MarkDigestRung(ctx, ep, []string{counted.ID, claimedLater.ID, foreign.ID})
	if err != nil || marked != 1 {
		t.Fatalf("marked %d rows, %v; want 1", marked, err)
	}
	if attempts, rung := ringRow(t, s, ctx, counted.ID); attempts != 0 || rung == nil || rung.Before(dbNow(t, s, ctx).Add(-time.Minute)) {
		t.Fatalf("counted: attempts = %d rung = %v, want 0 and a stamp at about the database's now", attempts, rung)
	}
	for _, id := range []string{arrived.ID, foreign.ID} {
		if attempts, rung := ringRow(t, s, ctx, id); attempts != 0 || rung != nil {
			// A todo the digest never summarized is rung on its own schedule.
			t.Fatalf("%s was swept into the mark: attempts = %d rung = %v", id, attempts, rung)
		}
	}
	if attempts, rung := ringRow(t, s, ctx, claimedLater.ID); attempts != 0 || rung != nil {
		t.Fatalf("a claimed todo was marked: attempts = %d rung = %v", attempts, rung)
	}
	// Nothing with no ids; an unknown endpoint marks nothing.
	if n, err := s.MarkDigestRung(ctx, ep, nil); err != nil || n != 0 {
		t.Fatalf("no ids: marked %d, %v", n, err)
	}
	if n, err := s.MarkDigestRung(ctx, "00000000-0000-0000-0000-000000000000", []string{counted.ID}); err != nil || n != 0 {
		t.Fatalf("unknown endpoint: marked %d, %v", n, err)
	}
	// The summary is the ring predicate: it leaves out an unverified delivery and a spent row.
	if _, err := s.pool.Exec(ctx, `UPDATE todos SET ring_attempts = $2 WHERE id = $1`, counted.ID, ringMaxAttempts); err != nil {
		t.Fatalf("spend: %v", err)
	}
	seedDigestTodo(t, s, ctx, ep, "unverified", false)
	summary, err = s.PendingDoorbellTodosSummary(ctx, ep)
	if err != nil || len(summary) != 1 || summary[0].ID != arrived.ID {
		t.Fatalf("summary = %+v, %v; want only the todo that arrived after the count", summary, err)
	}
	if summary, err = s.PendingDoorbellTodosSummary(ctx, "not-an-endpoint"); err != nil || len(summary) != 0 {
		t.Fatalf("malformed scope: %d rows, %v", len(summary), err)
	}
}

// The reconnect digest counts only what nobody has surfaced in its window (#467, SPEC-0022 REQ
// "Clock-In Digest" scenarios "Reconnect after a night off" and "Reconnect loop"). A todo marked
// by a clock-in digest, or rung by a doorbell, since the window opened is left out — so a
// returning endpoint is not told the same backlog twice — while a never-rung todo and one last
// surfaced before the window both count. And once the reconnect digest's own mark is written, the
// attach catch-up that follows it on the same stream finds nothing to ring (scenario "Reconnect
// digest replaces individual rings"): a marked row is inside the attach ring's cooldown.
func TestPendingReconnectTodosSummaryCountsOnlyTheUnsurfaced(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "presence-reconnect", digestQueue)

	night := []Todo{seedDigestTodo(t, s, ctx, ep, "night-1", true), seedDigestTodo(t, s, ctx, ep, "night-2", true),
		seedDigestTodo(t, s, ctx, ep, "night-3", true)}
	ids := []string{night[0].ID, night[1].ID, night[2].ID}

	// Nobody attached all night: everything counts, whatever the window.
	window := 10 * time.Minute
	if got, err := s.PendingReconnectTodosSummary(ctx, ep, time.Now().Add(-window)); err != nil || len(got) != 3 {
		t.Fatalf("night's backlog: %d rows, %v; want 3", len(got), err)
	}
	if got, err := s.PendingReconnectTodosSummary(ctx, ep, time.Now()); err != nil || len(got) != 3 {
		t.Fatalf("never-rung todos with a window at now: %d rows, %v; want 3", len(got), err)
	}

	// The clock-in digest summarized two of them a minute ago; the third was rung two hours ago.
	clockIn := dbNow(t, s, ctx)
	if n, err := s.MarkDigestRung(ctx, ep, ids[:2]); err != nil || n != 2 {
		t.Fatalf("clock-in mark: %d rows, %v", n, err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE todos SET ring_attempts = 1, last_ringed_at = now() - interval '2 hours' WHERE id = $1`, ids[2]); err != nil {
		t.Fatalf("ring the third: %v", err)
	}
	since := clockIn.Add(-time.Minute) // the window opened before the clock-in digest
	got, err := s.PendingReconnectTodosSummary(ctx, ep, since)
	if err != nil || len(got) != 1 || got[0].ID != ids[2] {
		t.Fatalf("reconnect summary = %+v, %v; want only the todo the clock-in digest did not summarize", got, err)
	}
	if all, err := s.PendingDoorbellTodosSummary(ctx, ep); err != nil || len(all) != 3 {
		t.Fatalf("the clock-in summary changed: %d rows, %v; want 3", len(all), err)
	}
	// A window that opened after every surfacing: the whole backlog counts again, once.
	if got, err = s.PendingReconnectTodosSummary(ctx, ep, clockIn.Add(time.Second)); err != nil || len(got) != 3 {
		t.Fatalf("window after every surfacing: %+v, %v; want 3", got, err)
	}
	// A window opening exactly at a surfacing leaves that todo out: strictly older counts.
	if got, err = s.PendingReconnectTodosSummary(ctx, ep, clockIn); err != nil || len(got) != 1 || got[0].ID != ids[2] {
		t.Fatalf("window at the mark: %+v, %v; want only the third", got, err)
	}

	// The reconnect digest goes out and marks what it counted, at the digest time.
	at := dbNow(t, s, ctx)
	if n, err := s.MarkDigestRung(ctx, ep, []string{ids[2]}); err != nil || n != 1 {
		t.Fatalf("reconnect mark: %d rows, %v", n, err)
	}
	if rung, err := s.RingOnAttach(ctx, ep, []string{digestQueue}); err != nil || len(rung) != 0 {
		t.Fatalf("the attach catch-up rang %d todo(s) the digest just summarized (%v)", len(rung), err)
	}
	if attempts, _ := ringRow(t, s, ctx, ids[2]); attempts != 1 {
		t.Fatalf("the attach catch-up spent a ring on a summarized todo: attempts = %d", attempts)
	}
	if got, err = s.PendingReconnectTodosSummary(ctx, ep, at.Add(-window)); err != nil || len(got) != 0 {
		t.Fatalf("after the reconnect digest: %+v, %v; want nothing unsummarized", got, err)
	}
	if malformed, err := s.PendingReconnectTodosSummary(ctx, "not-an-endpoint", since); err != nil || len(malformed) != 0 {
		t.Fatalf("malformed scope: %d rows, %v", len(malformed), err)
	}
}
