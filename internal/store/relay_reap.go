package store

// Expired relay claims that can still be reconciled with their A2A peer. These are the claims the
// ordinary lease reaper would otherwise requeue without asking the peer what happened.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ExpiredRelayClaims lists expired relay-owned A2A claims in a stable order. A zero or negative
// limit uses a small bounded default so one reaper pass cannot turn into an unbounded query.
func (s *Store) ExpiredRelayClaims(ctx context.Context, owner string, limit int) ([]Todo, error) {
	if limit <= 0 {
		limit = 32
	}
	rows, err := s.pool.Query(ctx, `SELECT `+todoCols+` FROM todos
		WHERE state='claimed' AND owner=$1 AND queue <> 'quarantine'
		AND a2a_task_id IS NOT NULL AND a2a_task_id <> ''
		AND lease_expires_at IS NOT NULL AND lease_expires_at < now()
		ORDER BY lease_expires_at, id LIMIT $2`, owner, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list expired relay claims: %w", err)
	}
	defer rows.Close()
	var out []Todo
	for rows.Next() {
		t, err := scanTodo(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan expired relay claim: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list expired relay claims: %w", err)
	}
	return out, nil
}

// HeartbeatRelayClaim fences a reconciler to one exact claim by moving its lease to a probe or
// retry deadline. The update is conditional on the snapshot, so a callback, a newer attempt, or
// another reaper that won the race makes it conflict. The returned snapshot is what a later guarded
// frame or exact fallback reap must match. The lease need not still be expired: the reconciler uses
// the same exact fence to defer a transient query failure without opening a reaper race.
func (s *Store) HeartbeatRelayClaim(ctx context.Context, expected Todo, ttl time.Duration) (Todo, error) {
	if expected.Owner == "" || expected.A2ATaskID == "" || expected.ClaimedAt == nil || expected.LeaseExpiresAt == nil {
		return Todo{}, ErrConflict
	}
	row := s.pool.QueryRow(ctx, `WITH upd AS (
		UPDATE todos SET lease_expires_at=now()+$3::interval, updated_at=now()
		WHERE id=$1 AND endpoint_id=$2 AND queue <> 'quarantine' AND state='claimed'
		AND owner=$4 AND attempt=$5 AND a2a_task_id=$6
		AND claimed_at=$7 AND lease_expires_at=$8
		RETURNING todos.*
	)`+heartbeatTail,
		expected.ID, expected.EndpointID, ttl.String(), expected.Owner, expected.Attempt,
		expected.A2ATaskID, expected.ClaimedAt, expected.LeaseExpiresAt)
	t, err := scanTodo(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, ErrConflict
	}
	if err != nil {
		return Todo{}, fmt.Errorf("store: fence relay claim for todo %s: %w", expected.ID, err)
	}
	return t, nil
}

// ReapRelayClaim gives up on one fenced relay claim after an unusable task query. Unlike the
// ordinary lease sweep, it deliberately does not require lease_expires_at < now(): expected is the
// snapshot returned by HeartbeatRelayClaim, whose probe lease may still be in the future. The exact
// snapshot fence makes that safe and prevents a callback, heartbeat, or newer attempt from being
// reaped underneath the query. The transition, attempt close, hooks, and metrics are shared with
// ReapExpired.
func (s *Store) ReapRelayClaim(ctx context.Context, expected Todo) (bool, error) {
	if expected.Owner != "relay" || expected.State != "claimed" || expected.A2ATaskID == "" ||
		expected.ClaimedAt == nil || expected.LeaseExpiresAt == nil {
		return false, ErrConflict
	}
	if err := endpointScope(expected.EndpointID); err != nil {
		return false, err
	}
	n, err := s.reapExpired(ctx, `id=$1 AND endpoint_id=$2 AND queue <> 'quarantine'
		AND state='claimed' AND owner=$3 AND attempt=$4 AND a2a_task_id=$5
		AND claimed_at=$6 AND lease_expires_at=$7`,
		expected.ID, expected.EndpointID, expected.Owner, expected.Attempt,
		expected.A2ATaskID, expected.ClaimedAt, expected.LeaseExpiresAt)
	if err != nil {
		return false, err
	}
	return n == 1, nil
}
