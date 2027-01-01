package store

// Applying a peer's callback frame to the todo its relay holds (SPEC-0040 REQ-3, REQ-10). The relay
// callback route (internal/relay/callback.go) resolves a frame's token to a todo and hands the
// frame here; this is the only place a frame moves a todo. It locks the todo's row, decides whether
// the relay still holds it, runs the transition through the SAME statements every worker's
// complete, fail, interrupt, cancel and reject use (todos.go, todos_a2a.go), and writes the frame's
// audit row — all in one transaction, so a frame's transition and its record commit together or
// not at all. The hooks and counters a transition owes fire after the commit, exactly as they do on
// the pool-backed paths, so no observer sees a state the database does not hold.
//
// Idempotency is decided under the row lock, by the todo's state alone:
//
//   - a frame for a todo that is terminal is recorded as `terminal` and changes nothing;
//   - a frame whose state the todo is already in is recorded as `duplicate`;
//   - a frame for a todo the relay does not hold — pending, or claimed by another owner — is
//     recorded as `not_held` and changes nothing. The route answers it 409 (REQ-1).
//
// Governing: ADR-0060 ("The push callback is switchboard's own route, token-gated per relay"),
// SPEC-0040 REQ-1 "The relay holds the claim", REQ-3, REQ-10.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// RelayFrame is one accepted callback frame as the route hands it over. State is the A2A task
// state the frame carries ("" for an artifact update without a status); Message is the status
// message's text and Artifacts its artifacts as a JSON array, both bounded by the route. The
// frame's raw body is never stored.
type RelayFrame struct {
	Kind      string
	State     string
	TaskID    string
	Message   string
	Artifacts []byte
}

// RelayFrameOutcome is what a frame did to its todo. The names are the audit row's values.
type RelayFrameOutcome string

const (
	// RelayFrameApplied: the todo moved to the frame's state.
	RelayFrameApplied RelayFrameOutcome = "applied"
	// RelayFrameProgress: a `working`, `submitted` or artifact frame, recorded, and the relay's
	// claim heartbeated where the todo's state allows it.
	RelayFrameProgress RelayFrameOutcome = "progress"
	// RelayFrameDuplicate: the todo was already in the frame's state.
	RelayFrameDuplicate RelayFrameOutcome = "duplicate"
	// RelayFrameTerminal: the todo is terminal; recorded, not mutated.
	RelayFrameTerminal RelayFrameOutcome = "terminal"
	// RelayFrameNotHeld: the relay does not hold the todo; recorded, not mutated.
	RelayFrameNotHeld RelayFrameOutcome = "not_held"
)

// RelayFrameResult is the outcome and the todo as it stands after the frame.
type RelayFrameResult struct {
	Outcome RelayFrameOutcome
	Todo    Todo
}

// frameTimeout bounds one frame's transaction, so a stuck connection cannot hold the row lock.
// It is a ceiling on a wedged or busy database, not a budget for a healthy one: at 5s the callback
// 500'd in ci / ci on a runner contending for one shared Postgres (`go test -race` across every
// package at once) while the same suite passed unloaded, so the bound was the failure, not the
// frame. 30s matches presenceEvaluateTimeout, the other store-touching bound in this shape, and
// stays far under the 5m default lease a progress frame extends, so a stalled frame still expires
// its claim long before the lease does.
const frameTimeout = 30 * time.Second

// ApplyRelayFrame applies f to the todo id in endpointID's scope, under the claim held by owner
// (the relay claimant). ttl is the lease a progress frame extends the claim by; 0 skips the
// heartbeat. The todo is endpoint-scoped like every agent-facing write. Returns ErrNotFound when
// no such todo is in the scope.
func (s *Store) ApplyRelayFrame(ctx context.Context, endpointID, id, owner string, f RelayFrame, ttl time.Duration) (RelayFrameResult, error) {
	return s.applyRelayFrame(ctx, endpointID, id, owner, f, ttl, nil)
}

// ApplyRelayFrameForClaim applies f only if the todo still has the exact claim expected was read
// from. A task query can take longer than a callback or another attempt's heartbeat, so the claim
// snapshot is checked under the row lock before any transition or audit row is written.
func (s *Store) ApplyRelayFrameForClaim(ctx context.Context, expected Todo, f RelayFrame, ttl time.Duration) (RelayFrameResult, error) {
	if f.TaskID != "" && f.TaskID != expected.A2ATaskID {
		return RelayFrameResult{}, ErrConflict
	}
	return s.applyRelayFrame(ctx, expected.EndpointID, expected.ID, expected.Owner, f, ttl, &expected)
}

func (s *Store) applyRelayFrame(ctx context.Context, endpointID, id, owner string, f RelayFrame, ttl time.Duration, expected *Todo) (RelayFrameResult, error) {
	if err := endpointScope(endpointID); err != nil {
		return RelayFrameResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, frameTimeout)
	defer cancel()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return RelayFrameResult{}, fmt.Errorf("store: apply relay frame to todo %s: begin: %w", id, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	locked, err := scanTodo(tx.QueryRow(ctx, `SELECT `+todoCols+` FROM todos
		WHERE id=$1 AND endpoint_id=$2 AND queue <> 'quarantine' FOR UPDATE`, id, endpointID))
	if errors.Is(err, pgx.ErrNoRows) {
		return RelayFrameResult{}, ErrNotFound
	}
	if err != nil {
		return RelayFrameResult{}, fmt.Errorf("store: apply relay frame to todo %s: lock: %w", id, err)
	}
	if expected != nil && !sameRelayClaim(*expected, locked) {
		return RelayFrameResult{}, ErrConflict
	}
	before := locked.State
	held := locked.Owner == owner && (before == "claimed" || IsInterruptState(before))

	// todo is the todo as this frame leaves it: the row read under the lock, unless a transition
	// or heartbeat replaced it. It is read once, under the lock, so the answer describes the row the
	// decision was made on.
	todo := locked
	outcome := RelayFrameNotHeld
	var after string
	var post func()
	switch {
	case f.State == "" || f.State == "working" || f.State == "submitted":
		// Progress: never a state change. A claimed todo's lease is extended so a long turn does
		// not look like a dead peer (REQ-1); an interrupted row keeps the lease its claim set and
		// cannot be heartbeated (ADR-0046), so the frame is only recorded there.
		after = before
		switch {
		case held:
			outcome = RelayFrameProgress
		case isTerminalState(before):
			outcome = RelayFrameTerminal
		}
		if held && before == "claimed" && ttl > 0 {
			t, err := heartbeatTodoQ(ctx, tx, endpointID, id, owner, ttl, nil)
			if err != nil {
				return RelayFrameResult{}, fmt.Errorf("store: apply relay frame to todo %s: heartbeat: %w", id, err)
			}
			after, todo = t.State, t
		}
	case isTerminalFrameState(f.State):
		after = before
		switch {
		case !held:
			if isTerminalState(before) {
				outcome = RelayFrameTerminal
			}
		default:
			t, fn, err := s.applyTerminalFrame(ctx, tx, endpointID, id, owner, before, f)
			if err != nil {
				return RelayFrameResult{}, err
			}
			outcome, after, post, todo = RelayFrameApplied, t.State, fn, t
		}
	case IsInterruptState(f.State):
		after = before
		switch {
		case !held:
			if isTerminalState(before) {
				outcome = RelayFrameTerminal
			}
		case before == f.State:
			outcome = RelayFrameDuplicate
		default:
			// A todo interrupted in the other interrupt state goes back to claimed first, as a
			// terminal frame below does, so the interrupt statement sees the state it is written for.
			if IsInterruptState(before) {
				if err := resumeHeld(ctx, tx, id, owner); err != nil {
					return RelayFrameResult{}, err
				}
			}
			t, err := interruptTodoQ(ctx, tx, id, owner, f.State, frameResult(f))
			if err != nil {
				return RelayFrameResult{}, fmt.Errorf("store: apply relay frame to todo %s: interrupt: %w", id, err)
			}
			todo = t
			outcome, after, post = RelayFrameApplied, t.State, func() { s.fireTodoHook(t.State, t) }
		}
	default:
		return RelayFrameResult{}, fmt.Errorf("store: apply relay frame to todo %s: unsupported frame state %q", id, f.State)
	}

	artifacts := f.Artifacts
	if len(artifacts) == 0 || !json.Valid(artifacts) {
		artifacts = []byte("[]")
	}
	_, err = tx.Exec(ctx, `INSERT INTO todo_relay_frames
		(todo_id, endpoint_id, kind, state, task_id, status_message, artifacts, outcome, state_before, state_after)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9, $10)`,
		id, endpointID, f.Kind, f.State, f.TaskID, f.Message, string(artifacts), string(outcome), before, after)
	if err != nil {
		return RelayFrameResult{}, fmt.Errorf("store: apply relay frame to todo %s: record: %w", id, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return RelayFrameResult{}, fmt.Errorf("store: apply relay frame to todo %s: commit: %w", id, err)
	}
	if post != nil {
		post()
	}
	return RelayFrameResult{Outcome: outcome, Todo: todo}, nil
}

// applyTerminalFrame runs the terminal transition a frame's state names, on the transaction that
// holds the row. A todo interrupted under the relay goes back to claimed first, so the terminal
// statements see the state they are written for. It returns the todo, and what the committed
// transition owes.
func (s *Store) applyTerminalFrame(ctx context.Context, tx pgx.Tx, endpointID, id, owner, before string, f RelayFrame) (Todo, func(), error) {
	if IsInterruptState(before) {
		if err := resumeHeld(ctx, tx, id, owner); err != nil {
			return Todo{}, nil, err
		}
	}
	// A `completed` frame that carries no artifacts of its own completes with the artifacts the
	// peer streamed in earlier frames (artifact updates), which is how a peer that sends the Task
	// last delivers its output. Read under the same lock, from the trail.
	if f.State == "completed" && (len(f.Artifacts) == 0 || string(f.Artifacts) == "[]") {
		var earlier []byte
		err := tx.QueryRow(ctx, `SELECT artifacts FROM todo_relay_frames
			WHERE todo_id=$1 AND artifacts <> '[]'::jsonb ORDER BY id DESC LIMIT 1`, id).Scan(&earlier)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return Todo{}, nil, fmt.Errorf("store: apply relay frame to todo %s: earlier artifacts: %w", id, err)
		}
		if len(earlier) > 0 {
			f.Artifacts = earlier
		}
	}
	switch f.State {
	case "completed":
		t, closed, err := completeTodoQ(ctx, tx, endpointID, id, owner, Report{Result: frameResult(f), Summary: f.Message})
		if err != nil {
			return Todo{}, nil, fmt.Errorf("store: apply relay frame to todo %s: complete: %w", id, err)
		}
		return t, func() { afterComplete(s, t, closed) }, nil
	case "failed":
		t, fin, eligible, err := failTodoQ(ctx, tx, endpointID, id, owner, Report{Result: frameResult(f), Summary: f.Message})
		if err != nil {
			return Todo{}, nil, fmt.Errorf("store: apply relay frame to todo %s: fail: %w", id, err)
		}
		return t, func() { afterFail(s, t, fin, eligible) }, nil
	case "canceled":
		t, closed, err := cancelTodoQ(ctx, tx, id, frameResult(f))
		if err != nil {
			return Todo{}, nil, fmt.Errorf("store: apply relay frame to todo %s: cancel: %w", id, err)
		}
		return t, func() { afterCancel(s, t, closed) }, nil
	case "rejected":
		t, err := rejectTodoQ(ctx, tx, id, frameResult(f), owner)
		if err != nil {
			return Todo{}, nil, fmt.Errorf("store: apply relay frame to todo %s: reject: %w", id, err)
		}
		return t, func() { s.fireTodoHook("rejected", t) }, nil
	}
	return Todo{}, nil, fmt.Errorf("store: apply relay frame to todo %s: unsupported frame state %q", id, f.State)
}

// resumeHeld returns an interrupted todo the relay still holds to `claimed`, inside the caller's
// transaction. It is ResumeTodo's row change without its hook: the hook that matters is the one the
// terminal transition fires after the commit.
func resumeHeld(ctx context.Context, tx pgx.Tx, id, owner string) error {
	if _, err := tx.Exec(ctx, `UPDATE todos SET state='claimed', interrupted_at=NULL, updated_at=now()
		WHERE id=$1 AND owner=$2 AND state IN ('input-required', 'auth-required')`, id, owner); err != nil {
		return fmt.Errorf("store: apply relay frame to todo %s: resume: %w", id, err)
	}
	return nil
}

// frameResult is the result a frame leaves on its todo: the peer's task state, the task id, the
// status message's text and the artifacts. The todo's result is where every terminal transition
// records what the worker produced, so a `completed` frame's artifacts land in it (REQ-3) and a
// `failed` or interrupt frame carries the peer's reason the same way.
func frameResult(f RelayFrame) []byte {
	artifacts := f.Artifacts
	if len(artifacts) == 0 || !json.Valid(artifacts) {
		artifacts = []byte("[]")
	}
	b, err := json.Marshal(struct {
		State     string          `json:"state"`
		TaskID    string          `json:"task_id,omitempty"`
		Message   string          `json:"message,omitempty"`
		Artifacts json.RawMessage `json:"artifacts"`
	}{State: f.State, TaskID: f.TaskID, Message: f.Message, Artifacts: artifacts})
	if err != nil {
		return []byte(fmt.Sprintf(`{"state":%q,"artifacts":[]}`, f.State))
	}
	return b
}

// isTerminalFrameState reports whether s is an A2A task state that ends a todo. `completed` is
// A2A's name for the todo state machine's `done`.
func isTerminalFrameState(s string) bool {
	switch s {
	case "completed", "failed", "canceled", "rejected":
		return true
	}
	return false
}

// isTerminalState reports whether s is one of the todo state machine's terminal states.
func isTerminalState(s string) bool {
	switch s {
	case "done", "failed", "canceled", "rejected":
		return true
	}
	return false
}

// sameRelayClaim identifies the claim a reconciler read, not merely the todo. In particular the
// lease timestamp changes on every heartbeat, so a delayed task response cannot extend or finish a
// newer claim after a callback has already made progress.
func sameRelayClaim(want, got Todo) bool {
	if want.ID != got.ID || want.EndpointID != got.EndpointID || want.State != got.State ||
		want.Owner != got.Owner || want.Attempt != got.Attempt || want.A2ATaskID != got.A2ATaskID {
		return false
	}
	switch {
	case want.LeaseExpiresAt == nil || got.LeaseExpiresAt == nil:
		return want.LeaseExpiresAt == nil && got.LeaseExpiresAt == nil
	case !want.LeaseExpiresAt.Equal(*got.LeaseExpiresAt):
		return false
	}
	switch {
	case want.ClaimedAt == nil || got.ClaimedAt == nil:
		return want.ClaimedAt == nil && got.ClaimedAt == nil
	default:
		return want.ClaimedAt.Equal(*got.ClaimedAt)
	}
}
