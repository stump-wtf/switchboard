package store

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// Governing: SPEC-0018 REQ "Task State Machine Extension", scenario "Interrupt states return to
// claimed" — a claimed todo entering input-required/auth-required stays owned+leased and returns to
// 'claimed' (not 'pending') when the requirement is supplied, keeping the same owner and lease.
func TestInterruptStatesRetainOwnerAndLease(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "a2a-interrupt", "q")

	td, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "q", Title: "t", IdempotencyKey: "a2a-int"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	claimed, err := s.ClaimTodo(ctx, ep, td.ID, "w", time.Hour)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claimed.Owner != "w" || claimed.LeaseExpiresAt == nil {
		t.Fatalf("post-claim: owner=%q lease=%v; want owner w with a lease", claimed.Owner, claimed.LeaseExpiresAt)
	}
	lease := *claimed.LeaseExpiresAt
	attempt := claimed.Attempt

	for _, state := range []string{StateInputRequired, StateAuthRequired} {
		// Enter the interrupt state: owner and lease are RETAINED, no attempt consumed.
		it, err := s.InterruptTodo(ctx, td.ID, "w", state, []byte(`{"need":"x"}`))
		if err != nil {
			t.Fatalf("interrupt(%s): %v", state, err)
		}
		if it.State != state {
			t.Fatalf("interrupt(%s): state=%s", state, it.State)
		}
		if it.Owner != "w" {
			t.Fatalf("interrupt(%s): owner=%q want w (retained)", state, it.Owner)
		}
		if it.LeaseExpiresAt == nil || !it.LeaseExpiresAt.Equal(lease) {
			t.Fatalf("interrupt(%s): lease=%v want retained %v", state, it.LeaseExpiresAt, lease)
		}
		if it.Attempt != attempt {
			t.Fatalf("interrupt(%s): attempt=%d want %d (no attempt consumed)", state, it.Attempt, attempt)
		}

		// A non-owner must not be able to interrupt or resume it.
		if _, err := s.ResumeTodo(ctx, td.ID, "other", nil); !errors.Is(err, ErrConflict) {
			t.Fatalf("resume(%s) by non-owner should conflict, got %v", state, err)
		}

		// Supplying the requirement returns it to 'claimed' — NOT 'pending' — same owner and lease.
		res, err := s.ResumeTodo(ctx, td.ID, "w", []byte(`{"answer":"y"}`))
		if err != nil {
			t.Fatalf("resume(%s): %v", state, err)
		}
		if res.State != StateClaimed {
			t.Fatalf("resume(%s): state=%s want claimed", state, res.State)
		}
		if res.Owner != "w" {
			t.Fatalf("resume(%s): owner=%q want w (retained)", state, res.Owner)
		}
		if res.LeaseExpiresAt == nil || !res.LeaseExpiresAt.Equal(lease) {
			t.Fatalf("resume(%s): lease=%v want retained %v", state, res.LeaseExpiresAt, lease)
		}
		if res.Attempt != attempt {
			t.Fatalf("resume(%s): attempt=%d want %d", state, res.Attempt, attempt)
		}
	}
}

// Governing: SPEC-0018 REQ "Task State Machine Extension" — InterruptTodo requires a live claim owned
// by the caller and only accepts an interrupt state.
func TestInterruptTodoGuards(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "a2a-guards", "q")

	td, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "q", Title: "t"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// A pending (never-claimed) todo cannot be interrupted.
	if _, err := s.InterruptTodo(ctx, td.ID, "w", StateInputRequired, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("interrupt pending should conflict, got %v", err)
	}
	if _, err := s.ClaimTodo(ctx, ep, td.ID, "w", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}
	// Another owner cannot interrupt someone else's claim.
	if _, err := s.InterruptTodo(ctx, td.ID, "other", StateInputRequired, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("interrupt by non-owner should conflict, got %v", err)
	}
	// A non-interrupt target state is rejected before touching the DB (no ErrConflict/ErrNotFound).
	if _, err := s.InterruptTodo(ctx, td.ID, "w", StateDone, nil); err == nil ||
		errors.Is(err, ErrConflict) || errors.Is(err, ErrNotFound) {
		t.Fatalf("interrupt to a non-interrupt state should be a validation error, got %v", err)
	}
	// A missing todo is ErrNotFound.
	if _, err := s.InterruptTodo(ctx, "td_missing", "w", StateInputRequired, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("interrupt missing should be ErrNotFound, got %v", err)
	}
}

// Governing: SPEC-0018 REQ "Task State Machine Extension", scenario "Rejected is distinct from
// failed" — a todo rejected before ever being claimed goes to 'rejected', not 'failed', and is NOT
// eligible for retry/backoff.
func TestRejectedIsDistinctFromFailed(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "a2a-reject", "q")

	td, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "q", Title: "t", IdempotencyKey: "a2a-rej"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	rej, err := s.RejectTodo(ctx, td.ID, []byte(`{"reason":"policy"}`))
	if err != nil {
		t.Fatalf("reject: %v", err)
	}
	if rej.State != StateRejected {
		t.Fatalf("reject: state=%s want rejected", rej.State)
	}
	// Distinct from failed: no scheduled retry window is ever set.
	if rej.NextRetryAt != nil {
		t.Fatalf("reject: NextRetryAt=%v want nil (never retried)", rej.NextRetryAt)
	}
	// Not eligible for the retry/backoff behavior 'failed' gets: the retry-due scheduler ignores it…
	n, err := s.RequeueDueRetries(ctx)
	if err != nil {
		t.Fatalf("requeue: %v", err)
	}
	if n != 0 {
		t.Fatalf("requeue picked up a rejected todo (n=%d); rejected must not be retried", n)
	}
	// …the claim scan never re-surfaces it…
	if _, err := s.ClaimTodo(ctx, ep, td.ID, "w", time.Hour); !errors.Is(err, ErrConflict) {
		t.Fatalf("claim rejected should conflict, got %v", err)
	}
	// …and the explicit operator RetryTodo (which only re-enqueues 'failed') refuses it.
	if _, err := s.RetryTodoOperatorOwned(ctx, ownerOf(t, s, ctx, ep), td.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("RetryTodo on rejected should conflict (only failed is retryable), got %v", err)
	}
	// Re-fetch confirms it is still 'rejected' — nothing moved it.
	got, err := s.GetTodoOperatorOwned(ctx, ownerOf(t, s, ctx, ep), td.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.State != StateRejected {
		t.Fatalf("post-retry-attempts: state=%s want rejected", got.State)
	}

	// Reject only applies before a claim: a claimed todo cannot be rejected (it would be a cancel).
	td2, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "q", Title: "t2", IdempotencyKey: "a2a-rej2"})
	if err != nil {
		t.Fatalf("create2: %v", err)
	}
	if _, err := s.ClaimTodo(ctx, ep, td2.ID, "w", time.Hour); err != nil {
		t.Fatalf("claim2: %v", err)
	}
	if _, err := s.RejectTodo(ctx, td2.ID, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("reject claimed should conflict, got %v", err)
	}
}

// Governing: SPEC-0018 REQ "CancelTask Is Idempotent" / "Task State Machine Extension" — cancel moves
// a live todo to the terminal 'canceled' state (distinct from failed: never retried), and a second
// cancel of an already-canceled todo is reported as a conflict for the handler to translate into an
// idempotent success.
func TestCancelTerminalAndDistinctFromFailed(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "a2a-cancel", "q")

	// Cancel a pending todo.
	pend, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "q", Title: "t", IdempotencyKey: "a2a-can1"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	c, err := s.CancelTodo(ctx, pend.ID, []byte(`{"reason":"caller canceled"}`))
	if err != nil {
		t.Fatalf("cancel pending: %v", err)
	}
	if c.State != StateCanceled {
		t.Fatalf("cancel: state=%s want canceled", c.State)
	}
	if c.Owner != "" || c.LeaseExpiresAt != nil || c.NextRetryAt != nil {
		t.Fatalf("cancel: owner=%q lease=%v retry=%v; want all cleared", c.Owner, c.LeaseExpiresAt, c.NextRetryAt)
	}
	// Terminal and distinct from failed: not retryable, not re-claimable, not requeued.
	if _, err := s.RetryTodoOperatorOwned(ctx, ownerOf(t, s, ctx, ep), pend.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("RetryTodo on canceled should conflict, got %v", err)
	}
	if _, err := s.ClaimTodo(ctx, ep, pend.ID, "w", time.Hour); !errors.Is(err, ErrConflict) {
		t.Fatalf("claim canceled should conflict, got %v", err)
	}
	// Idempotency signal: a second cancel finds it already terminal → ErrConflict (handler maps to
	// a no-op success).
	if _, err := s.CancelTodo(ctx, pend.ID, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("second cancel should conflict (already terminal), got %v", err)
	}

	// Cancel a claimed todo too (a worker is mid-flight): still terminal, owner cleared.
	cl, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "q", Title: "t2", IdempotencyKey: "a2a-can2"})
	if err != nil {
		t.Fatalf("create2: %v", err)
	}
	if _, err := s.ClaimTodo(ctx, ep, cl.ID, "w", time.Hour); err != nil {
		t.Fatalf("claim2: %v", err)
	}
	c2, err := s.CancelTodo(ctx, cl.ID, nil)
	if err != nil {
		t.Fatalf("cancel claimed: %v", err)
	}
	if c2.State != StateCanceled || c2.Owner != "" {
		t.Fatalf("cancel claimed: state=%s owner=%q want canceled with owner cleared", c2.State, c2.Owner)
	}

	// Cancel is valid from an interrupt state too: a task paused on input/auth is in-progress work
	// and must be cancelable (SPEC-0018 REQ "CancelTask Is Idempotent" — out of claimable/in-progress).
	intr, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "q", Title: "t3", IdempotencyKey: "a2a-can3"})
	if err != nil {
		t.Fatalf("create3: %v", err)
	}
	if _, err := s.ClaimTodo(ctx, ep, intr.ID, "w", time.Hour); err != nil {
		t.Fatalf("claim3: %v", err)
	}
	if _, err := s.InterruptTodo(ctx, intr.ID, "w", StateInputRequired, nil); err != nil {
		t.Fatalf("interrupt3: %v", err)
	}
	c3, err := s.CancelTodo(ctx, intr.ID, nil)
	if err != nil {
		t.Fatalf("cancel interrupted: %v", err)
	}
	if c3.State != StateCanceled || c3.Owner != "" {
		t.Fatalf("cancel interrupted: state=%s owner=%q want canceled with owner cleared", c3.State, c3.Owner)
	}

	// A dead-lettered 'failed' todo is a resting state, not in-flight: cancel is not its move.
	dl, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "q", Title: "t4", IdempotencyKey: "a2a-can4"})
	if err != nil {
		t.Fatalf("create4: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := s.ClaimTodo(ctx, ep, dl.ID, "w", time.Hour); err != nil {
			t.Fatalf("claim4 %d: %v", i, err)
		}
		if _, err := s.FailTodoOperatorOwned(ctx, ownerOf(t, s, ctx, ep), dl.ID, "w", nil); err != nil {
			t.Fatalf("fail4 %d: %v", i, err)
		}
		if i < 4 {
			if _, err := s.pool.Exec(ctx, `UPDATE todos SET next_retry_at = now() - interval '1 second' WHERE id=$1`, dl.ID); err != nil {
				t.Fatalf("rewind4 %d: %v", i, err)
			}
		}
	}
	if _, err := s.CancelTodo(ctx, dl.ID, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("cancel dead-lettered failed should conflict, got %v", err)
	}

	// Missing todo → ErrNotFound.
	if _, err := s.CancelTodo(ctx, "td_missing", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cancel missing should be ErrNotFound, got %v", err)
	}
}

// Governing: SPEC-0018 REQ "Database Operation Standards", scenario "State transition and audit
// record are atomic" — each A2A transition commits its state change and its outcome (result) record
// together and fires exactly one transition hook, only after the durable commit.
func TestA2ATransitionsFireHookAfterCommit(t *testing.T) {
	s, ctx := testStore(t)

	var verbs []string
	var states []string
	s.SetTodoTransitionHook(func(verb string, td Todo) {
		verbs = append(verbs, verb)
		states = append(states, td.State)
	})
	defer s.SetTodoTransitionHook(nil)

	ep := seedEndpoint(t, s, ctx, "a2a-hooks", "q")

	// Reject fires 'rejected'.
	r, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "q", Title: "t", IdempotencyKey: "hk-rej"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	verbs, states = nil, nil
	if _, err := s.RejectTodo(ctx, r.ID, []byte(`{"reason":"x"}`)); err != nil {
		t.Fatalf("reject: %v", err)
	}
	if len(verbs) != 1 || verbs[0] != "rejected" || states[0] != StateRejected {
		t.Fatalf("reject hook = %v/%v, want [rejected]/[rejected]", verbs, states)
	}

	// Interrupt fires the interrupt state verb; resume fires 'claimed'.
	c, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "q", Title: "t2", IdempotencyKey: "hk-int"})
	if err != nil {
		t.Fatalf("create2: %v", err)
	}
	if _, err := s.ClaimTodo(ctx, ep, c.ID, "w", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}
	verbs, states = nil, nil
	if _, err := s.InterruptTodo(ctx, c.ID, "w", StateAuthRequired, nil); err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	if len(verbs) != 1 || verbs[0] != StateAuthRequired {
		t.Fatalf("interrupt hook = %v, want [auth-required]", verbs)
	}
	verbs, states = nil, nil
	if _, err := s.ResumeTodo(ctx, c.ID, "w", nil); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if len(verbs) != 1 || verbs[0] != "claimed" {
		t.Fatalf("resume hook = %v, want [claimed]", verbs)
	}

	// Cancel fires 'canceled'.
	verbs, states = nil, nil
	if _, err := s.CancelTodo(ctx, c.ID, nil); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if len(verbs) != 1 || verbs[0] != "canceled" {
		t.Fatalf("cancel hook = %v, want [canceled]", verbs)
	}
}

// Governing: SPEC-0018 REQ "GetTask and ListTasks" — ListTodosA2A is the read backend for
// ListTasks: newest-first (created_at DESC, id DESC) over the endpoint's granted queues, an
// optional state filter, and a (created_at, id) keyset cursor that never skips or repeats a row
// across pages, including when a todo is inserted mid-walk or rows share created_at.
func TestListTodosA2ACursorPagination(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "a2a-list", "q1", "q2")

	base := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	mk := func(i int, queue, state string, at time.Time, key string) Todo {
		td, _, err := s.CreateTodo(ctx, CreateTodoParams{
			EndpointID: ep, Queue: queue, Title: "t" + key, IdempotencyKey: key,
		})
		if err != nil {
			t.Fatalf("create %s: %v", key, err)
		}
		if _, err := s.pool.Exec(ctx,
			`UPDATE todos SET created_at = $2, state = $3 WHERE id = $1`, td.ID, at, state); err != nil {
			t.Fatalf("set created_at %s: %v", key, err)
		}
		td.CreatedAt = at
		td.State = state
		return td
	}
	// Five todos, one hour apart, newest last; two of them share a queue.
	t1 := mk(1, "q1", StatePending, base, "l1")
	t2 := mk(2, "q2", StateClaimed, base.Add(time.Hour), "l2")
	t3 := mk(3, "q1", StatePending, base.Add(2*time.Hour), "l3")
	t4 := mk(4, "q2", StateDone, base.Add(3*time.Hour), "l4")
	t5 := mk(5, "q1", StateClaimed, base.Add(4*time.Hour), "l5")

	// Page 1: the two newest.
	page1, total, err := s.ListTodosA2A(ctx, ep, []string{"q1", "q2"}, "", nil, 2)
	if err != nil {
		t.Fatalf("page1: %v", err)
	}
	if total != 5 {
		t.Fatalf("total = %d, want 5", total)
	}
	if len(page1) != 2 || page1[0].ID != t5.ID || page1[1].ID != t4.ID {
		t.Fatalf("page1 = %v, want [%s %s]", page1IDs(page1), t5.ID, t4.ID)
	}

	// Mid-walk inserts: one sorting between the served pages, one sharing t3's created_at so the
	// id tiebreak decides its place.
	mid := mk(6, "q1", StatePending, base.Add(2*time.Hour+30*time.Minute), "l6")
	shared := mk(7, "q2", StatePending, base.Add(2*time.Hour), "l7")

	// Continue the walk with the page-1 cursor; page size 2.
	cursor := &TodoCursor{CreatedAt: page1[1].CreatedAt, ID: page1[1].ID}
	seen := map[string]bool{t5.ID: true, t4.ID: true}
	seenOrder := []string{t5.ID, t4.ID}
	for page := 0; page < 10; page++ {
		rows, _, err := s.ListTodosA2A(ctx, ep, []string{"q1", "q2"}, "", cursor, 2)
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			if seen[row.ID] {
				t.Fatalf("todo %s repeated across pages", row.ID)
			}
			seen[row.ID] = true
			seenOrder = append(seenOrder, row.ID)
		}
		last := rows[len(rows)-1]
		cursor = &TodoCursor{CreatedAt: last.CreatedAt, ID: last.ID}
	}
	// Every todo must appear exactly once, in created_at DESC order (id only breaks ties).
	for _, td := range []Todo{t1, t2, t3, t4, t5, mid, shared} {
		if !seen[td.ID] {
			t.Fatalf("todo %s missing from the walk: %v", td.ID, seenOrder)
		}
	}
	// created_at DESC order holds: t6 (2.5h) must precede t3 and t7 (both 2h), which must
	// precede t2 (1h), which must precede t1 (0h).
	pos := map[string]int{}
	for i, id := range seenOrder {
		pos[id] = i
	}
	descHolds := pos[mid.ID] < pos[t3.ID] && pos[mid.ID] < pos[shared.ID] &&
		pos[t3.ID] < pos[t2.ID] && pos[t2.ID] < pos[t1.ID]
	if !descHolds {
		t.Fatalf("walk order = %v, want created_at DESC with t6 between t4 and the 2h rows", seenOrder)
	}
	// The id tiebreak orders the two rows sharing t3's created_at deterministically (DESC).
	if pos[t3.ID] == pos[shared.ID] {
		t.Fatalf("rows sharing created_at collapsed: %v", seenOrder)
	}
	if (t3.ID > shared.ID) != (pos[t3.ID] < pos[shared.ID]) {
		t.Fatalf("created_at tie not ordered by id DESC: t3=%s shared=%s order=%v", t3.ID, shared.ID, seenOrder)
	}

	// The state filter narrows the listing and the total with it.
	claimed, totalClaimed, err := s.ListTodosA2A(ctx, ep, []string{"q1", "q2"}, StateClaimed, nil, 10)
	if err != nil {
		t.Fatalf("claimed: %v", err)
	}
	if totalClaimed != 2 || len(claimed) != 2 {
		t.Fatalf("claimed listing = %d rows (total %d), want 2", len(claimed), totalClaimed)
	}
	for _, row := range claimed {
		if row.State != StateClaimed {
			t.Fatalf("claimed row %s has state %s", row.ID, row.State)
		}
	}

	// Endpoint scoping: a stranger on the same queue names sees nothing, and a todo of another
	// endpoint never leaks in.
	stranger := seedEndpoint(t, s, ctx, "a2a-list-stranger", "q1")
	if rows, total, err := s.ListTodosA2A(ctx, stranger, []string{"q1"}, "", nil, 10); err != nil || len(rows) != 0 || total != 0 {
		t.Fatalf("stranger listing = %v (total %d, err %v), want none", rows, total, err)
	}

	// A malformed or absent endpoint scope owns nothing — an empty page, not an error.
	if rows, total, err := s.ListTodosA2A(ctx, "", []string{"q1"}, "", nil, 10); err != nil || len(rows) != 0 || total != 0 {
		t.Fatalf("empty-scope listing = %v (total %d, err %v), want an empty page", rows, total, err)
	}
}

func page1IDs(rows []Todo) []string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.ID)
	}
	return out
}

// Governing: SPEC-0018 REQ "CancelTask Is Idempotent" — canceling a todo a worker holds claimed
// clears the claim and fires the committed-transition hook with 'canceled', the same doorbell path
// every other lifecycle move uses, so the worker learns of the cancel through the store's hook.
func TestCancelTodoClaimedSignalsHook(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "a2a-cancel-hook", "q")

	td, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "q", Title: "t", IdempotencyKey: "can-hook"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	claimed, err := s.ClaimTodo(ctx, ep, td.ID, "worker-1", time.Hour)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if claimed.Owner != "worker-1" || claimed.LeaseExpiresAt == nil {
		t.Fatalf("post-claim: owner=%q lease=%v; want an owned lease", claimed.Owner, claimed.LeaseExpiresAt)
	}

	var verbs []string
	var got Todo
	s.SetTodoTransitionHook(func(verb string, td Todo) {
		verbs = append(verbs, verb)
		got = td
	})
	defer s.SetTodoTransitionHook(nil)

	c, err := s.CancelTodo(ctx, td.ID, []byte(`{"reason":"caller canceled"}`))
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if c.State != StateCanceled {
		t.Fatalf("cancel: state=%s, want canceled", c.State)
	}
	if c.Owner != "" || c.LeaseExpiresAt != nil {
		t.Fatalf("cancel: owner=%q lease=%v; want the claim cleared", c.Owner, c.LeaseExpiresAt)
	}
	if len(verbs) != 1 || verbs[0] != "canceled" {
		t.Fatalf("hook verbs = %v, want exactly [canceled]", verbs)
	}
	if got.ID != td.ID || got.State != StateCanceled {
		t.Fatalf("hook todo = %s/%s, want %s/canceled", got.ID, got.State, td.ID)
	}
	// The audit record rides the hook: compare parsed JSON, since jsonb re-serializes spacing.
	var gotResult, wantResult map[string]string
	if err := json.Unmarshal(got.Result, &gotResult); err != nil {
		t.Fatalf("unmarshal hook result %s: %v", got.Result, err)
	}
	if err := json.Unmarshal([]byte(`{"reason":"caller canceled"}`), &wantResult); err != nil {
		t.Fatalf("unmarshal want: %v", err)
	}
	if gotResult["reason"] != wantResult["reason"] {
		t.Fatalf("hook result = %s, want the committed audit record", got.Result)
	}

	// The idempotent second cancel: the row exists but is no longer cancelable, so the store
	// reports ErrConflict — the signal the A2A handler turns into a no-op success.
	if _, err := s.CancelTodo(ctx, td.ID, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("second cancel = %v, want ErrConflict", err)
	}
}
