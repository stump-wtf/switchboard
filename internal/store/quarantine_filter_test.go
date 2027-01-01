package store

// The quarantine default filter (ADR-0031, SPEC-0026 REQ-6): every exported todo read and lifecycle
// method in this package excludes quarantine rows, except an explicit allowlist of the owner's own
// surfaces and the quarantine verbs themselves. The test is reflective, in the pattern #371 names
// for synthetic todos: it enumerates every exported *Store method that returns todos or names one,
// and fails if a method is neither exercised below nor allowlisted. A new todo method cannot
// silently hand quarantined work to an agent.
//
// Each exercise forces the held row into the state that method would otherwise act on (claimed with
// an expired lease, failed with a due retry, input-required, …), so the only thing standing between
// the method and the row is the queue filter, not an incidental state mismatch.

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// quarantineAllowlist are the exported todo methods that MAY see or act on quarantine rows, and why.
var quarantineAllowlist = map[string]string{
	"GetTodoOperatorOwned":      "the owner's todo detail on the Board",
	"TodoCounts":                "the owner's Board counts group every queue",
	"ListTodoItems":             "the owner's todo list",
	"GetTodoItem":               "the owner's todo detail",
	"QuarantinedForHuman":       "the quarantine read itself",
	"ApplyQuarantineRelease":    "release: the only way out besides discard and expiry",
	"DiscardQuarantined":        "discard",
	"ExpireQuarantine":          "expiry",
	"QuarantineCounts":          "list_webhooks' count of held items",
	"ListQuarantinedForHuman":   "the owner's Quarantine view (SPEC-0026 REQ-9)",
	"CountQuarantinedForHuman":  "the owner's Quarantine rail badge",
	"CreateTodo":                "writers: a quarantine row needs a reason (CHECK), which only intake sets",
	"CreateEventTodo":           "writer",
	"CreateEventTodos":          "writer",
	"CreateRoutedEventTodos":    "writer",
	"CreateIntakeEventTodos":    "writer: quarantine is created here",
	"CreateForFriend":           "writer: a friend handoff targets the friend's scope queues, never quarantine",
	"SetTodoDoorbellHook":       "hook registration, no todo access (fireDoorbell refuses quarantine itself)",
	"AddTodoTransitionHook":     "hook registration, no todo access",
	"SetTodoReadyHook":          "hook registration, no todo access (fireReady refuses quarantine itself)",
	"AddTodoReadyHook":          "hook registration, no todo access (fireReady refuses quarantine itself)",
	"SetTodoRequeuedHook":       "hook registration, no todo access",
	"SetTodoDeadLetteredHook":   "hook registration, no todo access (fireDeadLettered refuses quarantine itself)",
	"ListLaneItems":             "the owner's Board lanes",
	"TodoAttemptsOperatorOwned": "the owner's attempt history read",
}

type heldFixture struct {
	s     *Store
	ctx   context.Context
	ep    string
	human string
}

// seedHeld creates a fresh quarantine todo, on a verified event, then forces it into the given state.
func (f heldFixture) seedHeld(t *testing.T, state string) string {
	t.Helper()
	key := "held-" + time.Now().Format("150405.000000000")
	evID, out, _, err := f.s.CreateIntakeEventTodos(f.ctx, EventInput{
		Source: "github", Family: "webhook", EventType: "issues", ExternalID: key, TrustMode: "signed",
		Verified: true, Payload: []byte(`{}`), Disposition: DispositionQuarantined,
	}, []string{f.ep}, CreateTodoParams{
		Source: "github", Kind: "webhook", Title: "held", IdempotencyKey: key,
		QuarantineReason: "untrusted_actor", QuarantineDetail: []byte(`{}`),
	})
	if err != nil || len(out) != 1 || evID == 0 {
		t.Fatalf("seed held: %v (%d todos)", err, len(out))
	}
	id := out[0].Todo.ID
	if _, err := f.s.pool.Exec(f.ctx, `UPDATE todos SET state = $2,
		owner = CASE WHEN $2 IN ('claimed','input-required') THEN 'w' END,
		lease_expires_at = CASE WHEN $2 = 'claimed' THEN now() - interval '1 minute' END,
		next_retry_at = CASE WHEN $2 = 'failed' THEN now() - interval '1 minute' END
		WHERE id = $1`, id, state); err != nil {
		t.Fatalf("force state %s: %v", state, err)
	}
	return id
}

// seedBlockedHold forces a quarantine row into the shape the dependency-hold verbs see — state
// blocked, issue_ref set, one open blocker whose last check is an hour old (stale, so sweep
// candidates include it) — which intake can never write: a quarantined delivery is refused before
// the hold gate runs. The exercises below use it to force the dependency queries to do their own
// excluding rather than trusting the shape to be unreachable. Governing: ADR-0055, SPEC-0026.
// relayClaimHeld forces a held row into the shape an expired relay A2A claim has — owner relay, a
// task id, an expired lease — and returns the exact row snapshot the fenced relay store methods
// expect. The snapshot is read by raw query because the normal read path refuses quarantine; with
// it, a fenced method that forgot its queue filter would match this row instead of conflicting.
func (f heldFixture) relayClaimHeld(t *testing.T) Todo {
	t.Helper()
	id := f.seedHeld(t, "claimed")
	if _, err := f.s.pool.Exec(f.ctx, `UPDATE todos SET owner='relay', a2a_task_id='task-held',
		claimed_at = now() - interval '2 minutes', lease_expires_at = now() - interval '1 minute'
		WHERE id = $1`, id); err != nil {
		t.Fatalf("force relay claim: %v", err)
	}
	td, err := scanTodo(f.s.pool.QueryRow(f.ctx, `SELECT `+todoCols+` FROM todos WHERE id = $1`, id))
	if err != nil {
		t.Fatalf("read held relay claim: %v", err)
	}
	return td
}

func (f heldFixture) seedBlockedHold(t *testing.T, todoID, ref, owner, repo string, number int) {
	t.Helper()
	if _, err := f.s.pool.Exec(f.ctx, `UPDATE todos SET state = 'blocked', issue_ref = $2 WHERE id = $1`, todoID, ref); err != nil {
		t.Fatalf("force blocked: %v", err)
	}
	if _, err := f.s.pool.Exec(f.ctx, `INSERT INTO todo_blockers (todo_id, owner, repo, number, state, checked_at)
		VALUES ($1, $2, $3, $4, 'open', now() - interval '1 hour')`, todoID, owner, repo, number); err != nil {
		t.Fatalf("seed blocker: %v", err)
	}
}

func (f heldFixture) rowState(t *testing.T, id string) string {
	t.Helper()
	var queue, state, owner string
	if err := f.s.pool.QueryRow(f.ctx, `SELECT queue, state, COALESCE(owner,'') FROM todos WHERE id = $1`, id).
		Scan(&queue, &state, &owner); err != nil {
		t.Fatalf("read held row: %v", err)
	}
	return queue + "/" + state + "/" + owner
}

func containsTodo(ts []Todo, id string) bool {
	return slices.ContainsFunc(ts, func(t Todo) bool { return t.ID == id })
}

func TestQuarantineDefaultFilterCoversEveryTodoMethod(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "held-filter", "q")
	var human string
	if err := s.pool.QueryRow(ctx, `SELECT ag.owner_human_id::text FROM endpoints e JOIN agents ag ON ag.id = e.agent_id
		WHERE e.id = $1`, ep).Scan(&human); err != nil {
		t.Fatalf("owner: %v", err)
	}
	f := heldFixture{s: s, ctx: ctx, ep: ep, human: human}
	ttl := time.Minute
	q := []string{QueueQuarantine}
	var rang []Todo
	s.SetTodoDoorbellHook(func(t Todo) { rang = append(rang, t) })
	t.Cleanup(func() { s.SetTodoDoorbellHook(nil) })

	// Each exercise returns an error when the method saw or changed the held row.
	exercises := map[string]func(t *testing.T) error{
		"ListDeadLetters": func(t *testing.T) error {
			id := f.seedHeld(t, "failed")
			if _, err := s.pool.Exec(ctx, `UPDATE todos SET next_retry_at = NULL WHERE id = $1`, id); err != nil {
				return fmt.Errorf("make the held row a dead letter: %v", err)
			}
			items, err := s.ListDeadLetters(ctx, f.human, "", 100)
			if err != nil {
				return err
			}
			for _, it := range items {
				if it.ID == id {
					return fmt.Errorf("ListDeadLetters listed the held dead letter")
				}
			}
			return nil
		},
		"ClaimTodo": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			if _, err := s.ClaimTodo(ctx, ep, id, "w", ttl); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("ClaimTodo = %v, want not found", err)
			}
			return unchanged(t, f, id, "quarantine/pending/")
		},
		"ClaimNext": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			if got, err := s.ClaimNext(ctx, ep, q, "w", ttl); err == nil && got.ID == id {
				return fmt.Errorf("ClaimNext handed out the held todo")
			}
			return unchanged(t, f, id, "quarantine/pending/")
		},
		"ClaimTodoWith": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			if _, _, err := s.ClaimTodoWith(ctx, ep, id, "w", ClaimOpts{TTL: ttl}); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("ClaimTodoWith = %v, want not found", err)
			}
			return unchanged(t, f, id, "quarantine/pending/")
		},
		"ClaimNextWith": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			if got, _, err := s.ClaimNextWith(ctx, ep, q, "w", ClaimOpts{TTL: ttl}); err == nil && got.ID == id {
				return fmt.Errorf("ClaimNextWith handed out the held todo")
			}
			return unchanged(t, f, id, "quarantine/pending/")
		},
		"CompleteTodoWith": func(t *testing.T) error {
			id := f.seedHeld(t, "claimed")
			if _, err := s.CompleteTodoWith(ctx, ep, id, "w", Report{Summary: "done"}); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("CompleteTodoWith = %v, want not found", err)
			}
			return unchanged(t, f, id, "quarantine/claimed/w")
		},
		"FailTodoWith": func(t *testing.T) error {
			id := f.seedHeld(t, "claimed")
			if _, err := s.FailTodoWith(ctx, ep, id, "w", Report{Summary: "no"}); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("FailTodoWith = %v, want not found", err)
			}
			return unchanged(t, f, id, "quarantine/claimed/w")
		},
		"ReleaseTodoWith": func(t *testing.T) error {
			id := f.seedHeld(t, "claimed")
			if _, err := s.ReleaseTodoWith(ctx, ep, id, "w", Report{Summary: "later"}); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("ReleaseTodoWith = %v, want not found", err)
			}
			return unchanged(t, f, id, "quarantine/claimed/w")
		},
		"DeferRelay": func(t *testing.T) error {
			id := f.seedHeld(t, "claimed")
			if _, err := s.DeferRelay(ctx, ep, id, "w", Report{Summary: "later"}, true); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("DeferRelay = %v, want not found", err)
			}
			return unchanged(t, f, id, "quarantine/claimed/w")
		},
		"DueRelays": func(t *testing.T) error {
			// Everything but the quarantine filter would let this row through: a peer endpoint, a
			// verified delivery and a re-send that is due.
			id := f.seedHeld(t, "pending")
			if _, err := s.pool.Exec(ctx, `UPDATE todos SET relay_after = now() WHERE id = $1`, id); err != nil {
				return err
			}
			var was string
			if err := s.pool.QueryRow(ctx, `SELECT transport FROM endpoints WHERE id = $1`, ep).Scan(&was); err != nil {
				return err
			}
			if _, err := s.pool.Exec(ctx, `UPDATE endpoints SET transport = $2 WHERE id = $1`, ep, TransportA2A); err != nil {
				return err
			}
			defer func() { _, _ = s.pool.Exec(ctx, `UPDATE endpoints SET transport = $2 WHERE id = $1`, ep, was) }()
			got, err := s.DueRelays(ctx, 50)
			if err != nil {
				return err
			}
			for _, d := range got {
				if d.ID == id {
					return fmt.Errorf("DueRelays handed out the held todo")
				}
			}
			return unchanged(t, f, id, "quarantine/pending/")
		},
		"TodoAttempts": func(t *testing.T) error {
			// The agent-facing attempt history: a held item's id must not resolve for its endpoint.
			id := f.seedHeld(t, "pending")
			if _, _, _, err := s.TodoAttempts(ctx, ep, id, 20); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("TodoAttempts = %v, want not found", err)
			}
			return nil
		},
		"ClaimTodoOperatorOwned": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			if _, err := s.ClaimTodoOperatorOwned(ctx, human, id, "w", ttl); err == nil {
				return fmt.Errorf("ClaimTodoOperatorOwned claimed the held todo")
			}
			return unchanged(t, f, id, "quarantine/pending/")
		},
		"HeartbeatTodo": func(t *testing.T) error {
			id := f.seedHeld(t, "claimed")
			if _, err := s.HeartbeatTodo(ctx, ep, id, "w", ttl); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("HeartbeatTodo = %v, want not found", err)
			}
			return unchanged(t, f, id, "quarantine/claimed/w")
		},
		"HeartbeatTodoWith": func(t *testing.T) error {
			id := f.seedHeld(t, "claimed")
			if _, err := s.HeartbeatTodoWith(ctx, ep, id, "w", ttl, nil); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("HeartbeatTodoWith = %v, want not found", err)
			}
			return unchanged(t, f, id, "quarantine/claimed/w")
		},
		"HeartbeatTodoOperatorOwned": func(t *testing.T) error {
			id := f.seedHeld(t, "claimed")
			if _, err := s.HeartbeatTodoOperatorOwned(ctx, human, id, "w", ttl); err == nil {
				return fmt.Errorf("HeartbeatTodoOperatorOwned extended the held todo")
			}
			return nil
		},
		"CompleteTodo": func(t *testing.T) error {
			id := f.seedHeld(t, "claimed")
			if _, err := s.CompleteTodo(ctx, ep, id, "w", nil); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("CompleteTodo = %v, want not found", err)
			}
			return unchanged(t, f, id, "quarantine/claimed/w")
		},
		"CompleteTodoOperatorOwned": func(t *testing.T) error {
			id := f.seedHeld(t, "claimed")
			if _, err := s.CompleteTodoOperatorOwned(ctx, human, id, "w", nil); err == nil {
				return fmt.Errorf("CompleteTodoOperatorOwned completed the held todo")
			}
			return unchanged(t, f, id, "quarantine/claimed/w")
		},
		"FailTodo": func(t *testing.T) error {
			id := f.seedHeld(t, "claimed")
			if _, err := s.FailTodo(ctx, ep, id, "w", nil); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("FailTodo = %v, want not found", err)
			}
			return unchanged(t, f, id, "quarantine/claimed/w")
		},
		"FailTodoOperatorOwned": func(t *testing.T) error {
			id := f.seedHeld(t, "claimed")
			if _, err := s.FailTodoOperatorOwned(ctx, human, id, "w", nil); err == nil {
				return fmt.Errorf("FailTodoOperatorOwned failed the held todo")
			}
			return unchanged(t, f, id, "quarantine/claimed/w")
		},
		"ReleaseTodo": func(t *testing.T) error {
			id := f.seedHeld(t, "claimed")
			if _, err := s.ReleaseTodo(ctx, ep, id, "w"); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("ReleaseTodo = %v, want not found", err)
			}
			return unchanged(t, f, id, "quarantine/claimed/w")
		},
		"ReleaseTodoOperatorOwned": func(t *testing.T) error {
			id := f.seedHeld(t, "claimed")
			if _, err := s.ReleaseTodoOperatorOwned(ctx, human, id, "w"); err == nil {
				return fmt.Errorf("ReleaseTodoOperatorOwned released the held todo")
			}
			return unchanged(t, f, id, "quarantine/claimed/w")
		},
		"RetryTodo": func(t *testing.T) error {
			id := f.seedHeld(t, "failed")
			if _, err := s.RetryTodo(ctx, ep, id); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("RetryTodo = %v, want not found", err)
			}
			return unchanged(t, f, id, "quarantine/failed/")
		},
		"RetryTodoOperatorOwned": func(t *testing.T) error {
			id := f.seedHeld(t, "failed")
			if _, err := s.RetryTodoOperatorOwned(ctx, human, id); err == nil {
				return fmt.Errorf("RetryTodoOperatorOwned re-queued the held todo")
			}
			return unchanged(t, f, id, "quarantine/failed/")
		},
		"RequeueDueRetries": func(t *testing.T) error {
			id := f.seedHeld(t, "failed")
			if _, err := s.RequeueDueRetries(ctx); err != nil {
				return err
			}
			return unchanged(t, f, id, "quarantine/failed/")
		},
		"ReapExpired": func(t *testing.T) error {
			id := f.seedHeld(t, "claimed")
			if _, err := s.ReapExpired(ctx); err != nil {
				return err
			}
			return unchanged(t, f, id, "quarantine/claimed/w")
		},
		"ListTodos": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			got, err := s.ListTodos(ctx, ep, append(q, "q"), "", 200)
			if err != nil || containsTodo(got, id) {
				return fmt.Errorf("ListTodos = %v (%v), listed the held todo", len(got), err)
			}
			return nil
		},
		"ListTodosA2A": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			got, total, err := s.ListTodosA2A(ctx, ep, append(q, "q"), "", nil, 200)
			if err != nil || containsTodo(got, id) {
				return fmt.Errorf("ListTodosA2A = %v (total %d, %v), listed the held todo", len(got), total, err)
			}
			// The totalSize count rides the same read: it must exclude the held row too.
			if total != 0 {
				return fmt.Errorf("ListTodosA2A total = %d, want 0: the count counted the held todo", total)
			}
			return nil
		},
		"GetTodo": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			if _, err := s.GetTodo(ctx, ep, id); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("GetTodo = %v, want not found", err)
			}
			return nil
		},
		"SetRelayCallback": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			if err := s.SetRelayCallback(ctx, ep, id, "held-hash", "task-x"); err != nil {
				return fmt.Errorf("SetRelayCallback = %v", err)
			}
			if _, err := s.RelayTodoByToken(ctx, "held-hash"); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("a held todo took relay state: RelayTodoByToken = %v", err)
			}
			return unchanged(t, f, id, "quarantine/pending/")
		},
		"RelayTodoByToken": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			if _, err := f.s.pool.Exec(ctx, `UPDATE todos SET relay_token_hash = 'held-lookup' WHERE id = $1`, id); err != nil {
				return fmt.Errorf("plant hash: %v", err)
			}
			if _, err := s.RelayTodoByToken(ctx, "held-lookup"); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("RelayTodoByToken = %v, want not found", err)
			}
			return nil
		},
		"ExpiredRelayClaims": func(t *testing.T) error {
			held := f.relayClaimHeld(t)
			got, err := s.ExpiredRelayClaims(ctx, "relay", 0)
			if err != nil || containsTodo(got, held.ID) {
				return fmt.Errorf("ExpiredRelayClaims = %v (%v), listed the held todo", len(got), err)
			}
			return nil
		},
		"ReapExpiredSkippingRelayA2A": func(t *testing.T) error {
			held := f.relayClaimHeld(t)
			if _, err := s.ReapExpiredSkippingRelayA2A(ctx); err != nil {
				return err
			}
			return unchanged(t, f, held.ID, "quarantine/claimed/relay")
		},
		"HeartbeatRelayClaim": func(t *testing.T) error {
			held := f.relayClaimHeld(t)
			if _, err := s.HeartbeatRelayClaim(ctx, held, time.Minute); !errors.Is(err, ErrConflict) {
				return fmt.Errorf("HeartbeatRelayClaim = %v, want conflict: the held todo moved", err)
			}
			return unchanged(t, f, held.ID, "quarantine/claimed/relay")
		},
		"ReapRelayClaim": func(t *testing.T) error {
			held := f.relayClaimHeld(t)
			if reaped, err := s.ReapRelayClaim(ctx, held); err != nil || reaped {
				return fmt.Errorf("ReapRelayClaim = (%t, %v), want not reaped: the held todo moved", reaped, err)
			}
			return unchanged(t, f, held.ID, "quarantine/claimed/relay")
		},
		"ApplyRelayFrameForClaim": func(t *testing.T) error {
			held := f.relayClaimHeld(t)
			_, err := s.ApplyRelayFrameForClaim(ctx, held, RelayFrame{Kind: "status-update", TaskID: held.A2ATaskID}, time.Minute)
			if !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("ApplyRelayFrameForClaim = %v, want not found: the frame never reached the held todo", err)
			}
			return unchanged(t, f, held.ID, "quarantine/claimed/relay")
		},
		"PendingDoorbellTodos": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			got, err := s.PendingDoorbellTodos(ctx, ep, QueueQuarantine, 200)
			if err != nil || containsTodo(got, id) {
				return fmt.Errorf("PendingDoorbellTodos offered the held todo (%v)", err)
			}
			return nil
		},
		"CountPendingDoorbellTodos": func(t *testing.T) error {
			f.seedHeld(t, "pending")
			n, err := s.CountPendingDoorbellTodos(ctx, ep)
			if err != nil || n != 0 {
				return fmt.Errorf("CountPendingDoorbellTodos = %d (%v), counted the held todo", n, err)
			}
			return nil
		},
		"HeldTodosByQueue": func(t *testing.T) error {
			f.seedHeld(t, "pending")
			got, err := s.HeldTodosByQueue(ctx, ep)
			if err != nil || len(got) != 0 {
				return fmt.Errorf("HeldTodosByQueue = %v (%v), counted the held todo", got, err)
			}
			return nil
		},
		"PendingDoorbellTodosSummary": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			got, err := s.PendingDoorbellTodosSummary(ctx, ep)
			if err != nil {
				return fmt.Errorf("PendingDoorbellTodosSummary: %v", err)
			}
			for _, d := range got {
				if d.ID == id {
					return fmt.Errorf("PendingDoorbellTodosSummary counted the held todo")
				}
			}
			return nil
		},
		"RelayBacklogTodos": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			got, err := s.RelayBacklogTodos(ctx, ep, 50)
			if err != nil {
				return fmt.Errorf("RelayBacklogTodos: %v", err)
			}
			for _, d := range got {
				if d.ID == id {
					return fmt.Errorf("RelayBacklogTodos listed the held todo")
				}
			}
			return nil
		},
		"PendingReconnectTodosSummary": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			got, err := s.PendingReconnectTodosSummary(ctx, ep, time.Now().Add(-time.Minute))
			if err != nil {
				return fmt.Errorf("PendingReconnectTodosSummary: %v", err)
			}
			for _, d := range got {
				if d.ID == id {
					return fmt.Errorf("PendingReconnectTodosSummary counted the held todo")
				}
			}
			return nil
		},
		"MarkDigestRung": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			if n, err := s.MarkDigestRung(ctx, ep, []string{id}); err != nil || n != 0 {
				return fmt.Errorf("MarkDigestRung marked %d rows (%v); a held todo is never summarized", n, err)
			}
			return nil
		},
		"PendingDoorbellTodosByQueue": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			got, err := s.PendingDoorbellTodosByQueue(ctx, QueueQuarantine, 200)
			if err != nil || containsTodo(got, id) {
				return fmt.Errorf("PendingDoorbellTodosByQueue offered the held todo (%v)", err)
			}
			return nil
		},
		"RingUnclaimed": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			got, err := s.RingUnclaimed(ctx, []string{ep})
			if err != nil || containsTodo(got, id) {
				return fmt.Errorf("RingUnclaimed rang the held todo (%v)", err)
			}
			return nil
		},
		// Aged past the stall threshold, so a missing quarantine filter would surface the held row as
		// its queue's stalled work rather than passing for the wrong reason.
		"NudgeStalledQueues": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			if _, err := s.pool.Exec(ctx,
				`UPDATE todos SET created_at = now() - interval '10 minutes' WHERE id = $1`, id); err != nil {
				t.Fatalf("age held row: %v", err)
			}
			got, err := s.NudgeStalledQueues(ctx)
			if err != nil || containsTodo(got, id) {
				return fmt.Errorf("NudgeStalledQueues named the held todo (%v)", err)
			}
			return unchanged(t, f, id, "quarantine/pending/")
		},
		"RingOnAttach": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			got, err := s.RingOnAttach(ctx, ep, append(q, "q"))
			if err != nil || containsTodo(got, id) {
				return fmt.Errorf("RingOnAttach rang the held todo (%v)", err)
			}
			return nil
		},
		"CancelTodo": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			if _, err := s.CancelTodo(ctx, id, nil); err == nil {
				return fmt.Errorf("CancelTodo cancelled the held todo")
			}
			return unchanged(t, f, id, "quarantine/pending/")
		},
		"RejectTodo": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			if _, err := s.RejectTodo(ctx, id, nil); err == nil {
				return fmt.Errorf("RejectTodo rejected the held todo")
			}
			return unchanged(t, f, id, "quarantine/pending/")
		},
		"InterruptTodo": func(t *testing.T) error {
			id := f.seedHeld(t, "claimed")
			if _, err := s.InterruptTodo(ctx, id, "w", "input-required", nil); err == nil {
				return fmt.Errorf("InterruptTodo interrupted the held todo")
			}
			return unchanged(t, f, id, "quarantine/claimed/w")
		},
		"ResumeTodo": func(t *testing.T) error {
			id := f.seedHeld(t, "input-required")
			if _, err := s.ResumeTodo(ctx, id, "w", nil); err == nil {
				return fmt.Errorf("ResumeTodo resumed the held todo")
			}
			return unchanged(t, f, id, "quarantine/input-required/w")
		},
		"HoldTodo": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			if _, err := s.HoldTodo(ctx, id, "octo/repo#1", []BlockerRef{{Owner: "octo", Repo: "repo", Number: 7, State: "open"}}); err == nil {
				return fmt.Errorf("HoldTodo held a quarantine row")
			}
			return unchanged(t, f, id, "quarantine/pending/")
		},
		"ReleaseHeldTodo": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			f.seedBlockedHold(t, id, "octo/repo#2", "octo", "repo", 7)
			if _, err := s.ReleaseHeldTodo(ctx, id); !errors.Is(err, ErrNotFound) {
				return fmt.Errorf("ReleaseHeldTodo = %v, want not found", err)
			}
			return unchanged(t, f, id, "quarantine/blocked/")
		},
		"HeldTodoForIssue": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			f.seedBlockedHold(t, id, "octo/repo#3", "octo", "repo", 7)
			if _, found, err := s.HeldTodoForIssue(ctx, ep, QueueQuarantine, "octo/repo#3"); err != nil || found {
				return fmt.Errorf("HeldTodoForIssue found the held quarantine row (%v)", err)
			}
			return nil
		},
		"BlockersForTodos": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			f.seedBlockedHold(t, id, "octo/repo#4", "octo", "repo", 7)
			byID, err := s.BlockersForTodos(ctx, []string{id})
			if err != nil {
				return err
			}
			if len(byID[id]) != 0 {
				return fmt.Errorf("BlockersForTodos reported refs for a quarantine row: %+v", byID[id])
			}
			return nil
		},
		"MarkBlockerState": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			f.seedBlockedHold(t, id, "octo/repo#5", "octo", "mark", 9)
			released, err := s.MarkBlockerState(ctx, "octo", "mark", 9, "closed")
			if err != nil {
				return err
			}
			if containsTodo(released, id) {
				return fmt.Errorf("MarkBlockerState released a quarantine row")
			}
			return unchanged(t, f, id, "quarantine/blocked/")
		},
		"HeldTodosDependingOn": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			f.seedBlockedHold(t, id, "octo/repo#6", "octo", "dep", 4)
			got, err := s.HeldTodosDependingOn(ctx, "octo", "dep", 4)
			if err != nil {
				return err
			}
			if containsTodo(got, id) {
				return fmt.Errorf("HeldTodosDependingOn named a quarantine row")
			}
			return nil
		},
		"TodosWithHolds": func(t *testing.T) error {
			id := f.seedHeld(t, "pending")
			f.seedBlockedHold(t, id, "octo/repo#7", "octo", "sweep", 5)
			got, err := s.TodosWithHolds(ctx, time.Minute, 50)
			if err != nil {
				return err
			}
			for _, tw := range got {
				if tw.Todo.ID == id {
					return fmt.Errorf("TodosWithHolds offered a quarantine row to the re-check sweep")
				}
			}
			return nil
		},
	}

	// Reflective coverage: every exported method that returns todos, or names one, is exercised or
	// allowlisted. The two sweeps return counts, so they are listed explicitly.
	todoTypes := []reflect.Type{
		reflect.TypeOf(Todo{}), reflect.TypeOf([]Todo{}), reflect.TypeOf(TodoItem{}),
		reflect.TypeOf([]TodoItem{}), reflect.TypeOf([]CreatedTodo{}), reflect.TypeOf(TodoCounts{}),
	}
	st := reflect.TypeOf(s)
	for i := 0; i < st.NumMethod(); i++ {
		m := st.Method(i)
		touches := strings.Contains(m.Name, "Todo")
		for o := 0; o < m.Type.NumOut(); o++ {
			if slices.Contains(todoTypes, m.Type.Out(o)) {
				touches = true
			}
		}
		if !touches {
			continue
		}
		if _, ok := quarantineAllowlist[m.Name]; ok {
			continue
		}
		if _, ok := exercises[m.Name]; !ok {
			t.Errorf("store method %s reads or changes todos but is neither exercised against a quarantine row "+
				"here nor allowlisted: apply the queue <> 'quarantine' filter and add it to the exercises", m.Name)
		}
	}
	for _, name := range []string{"RequeueDueRetries", "ReapExpired", "ReapExpiredSkippingRelayA2A", "ReapRelayClaim"} {
		if _, ok := exercises[name]; !ok {
			t.Errorf("sweep %s is not exercised", name)
		}
	}

	for name, run := range exercises {
		t.Run(name, func(t *testing.T) {
			if err := run(t); err != nil {
				t.Fatal(err)
			}
		})
	}
	if len(rang) != 0 {
		t.Fatalf("doorbells rang for %d quarantine todos, want none", len(rang))
	}
}

func unchanged(t *testing.T, f heldFixture, id, want string) error {
	t.Helper()
	if got := f.rowState(t, id); got != want {
		return fmt.Errorf("held row is now %s, want %s untouched", got, want)
	}
	return nil
}
