package store

// Sending an undelivered relay again (SPEC-0040 REQ-4). DeferRelay gives the relay's claim back and
// stamps when the todo is due; DueRelays hands the due ones to the trigger. The due time is on the
// row, so a restart or another instance picks it up.
//
// Governing: ADR-0060, SPEC-0040 REQ-1, REQ-4.
//
// @joestump 12/29/2026 - Added for stump.wtf/switchboard#704.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// relayDeferBase is the wait before the first re-send; it doubles per deferral in a row.
	relayDeferBase = 30 * time.Second
	// relayDeferCap bounds the wait, so a peer that frees up is asked within minutes.
	relayDeferCap = 5 * time.Minute
	// relayDueRetry is how long a todo handed out by DueRelays stays quiet. The claim that follows
	// clears relay_after; one that never comes (a crash, a full staging queue, a peer clocked out
	// in between) leaves the todo due again after this, instead of forgotten.
	relayDueRetry = 5 * time.Minute
)

// DeferRelay returns a todo the relay holds to `pending`, to be relayed again. With backoff set the
// wait is relayDeferBase doubled per deferral in a row, capped and jittered by 20% so a burst that
// was refused together does not come back together; without it (switchboard called the relay off
// itself) the todo is due at once. The attempt the claim counted is given back: the peer never
// started, so a long wait must not use up max_attempts. ErrConflict when owner no longer holds it.
func (s *Store) DeferRelay(ctx context.Context, endpointID, id, owner string, r Report, backoff bool) (Todo, error) {
	if err := endpointScope(endpointID); err != nil {
		return Todo{}, err
	}
	summary, truncated, artifact := reportArgs(r)
	row := s.pool.QueryRow(ctx, `
		WITH upd AS (
			UPDATE todos SET state='pending', owner=NULL, lease_expires_at=NULL, updated_at=now(),
				a2a_task_id=NULL, relay_token_hash=NULL,
				attempt = GREATEST(attempt - 1, 0),
				relay_deferrals = relay_deferrals + CASE WHEN $7::boolean THEN 1 ELSE 0 END,
				relay_after = CASE WHEN $7::boolean
					THEN now() + make_interval(secs => LEAST($8::float8 * power(2, LEAST(relay_deferrals, 20)), $9::float8)
						* (0.8 + 0.4 * random()))
					ELSE now() END
			WHERE id=$2 AND endpoint_id=$1 AND queue <> 'quarantine' AND state='claimed' AND owner=$3
			RETURNING todos.*
		),
		`+closedArm("released", "'requeued'", "NULLIF($4::text, '')", "$5::boolean", "NULLIF($6::text, '')")+`
		`+closedSelect, endpointID, id, owner, summary, truncated, artifact, backoff,
		relayDeferBase.Seconds(), relayDeferCap.Seconds())
	var closed bool
	t, err := scanTodo(row, &closed)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, s.classifyMiss(ctx, endpointID, id)
	}
	if err != nil {
		return Todo{}, fmt.Errorf("store: defer relay of todo %s: %w", id, err)
	}
	if closed {
		s.countAttemptClosed(t.Queue, "released")
	}
	s.fireTodoHook("pending", t)
	return t, nil
}

// DueRelays returns up to limit todos whose re-send is due, longest waiting first, and stamps each
// so no other instance is handed it. Like RequeueDueRetries it is a system sweep and not endpoint-
// scoped: it reads no todo out to a caller. It re-applies the sender gate, and it leaves alone a
// todo whose peer the relay disabled or whose queue is paused: those stay due.
func (s *Store) DueRelays(ctx context.Context, limit int) ([]Todo, error) {
	rows, err := s.pool.Query(ctx, `
		WITH due AS (
			SELECT t.id FROM todos t JOIN endpoints e ON e.id = t.endpoint_id
			WHERE t.state = 'pending' AND t.queue <> 'quarantine' AND t.relay_after <= now()
				AND e.transport = $1 AND e.state = 'active'
				AND NOT EXISTS (SELECT 1 FROM a2a_peer_relay_health h
					WHERE h.endpoint_id = e.id AND h.disabled_reason IS NOT NULL)
				AND NOT EXISTS (SELECT 1 FROM queue_pause qp WHERE qp.queue = t.queue)
				AND EXISTS (SELECT 1 FROM events ev WHERE ev.id = t.event_id AND (ev.verified OR ev.trust_mode = 'token'))
			ORDER BY t.relay_after, t.id LIMIT $2
			FOR UPDATE OF t SKIP LOCKED
		), upd AS (
			UPDATE todos SET relay_after = now() + make_interval(secs => $3::float8)
			FROM due WHERE todos.id = due.id
			RETURNING todos.*
		)
		SELECT `+todoCols+` FROM upd ORDER BY created_at, id`, TransportA2A, limit, relayDueRetry.Seconds())
	if err != nil {
		return nil, fmt.Errorf("store: due relays: %w", err)
	}
	defer rows.Close()
	var out []Todo
	for rows.Next() {
		t, err := scanTodo(rows)
		if err != nil {
			return nil, fmt.Errorf("store: due relays: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: due relays: %w", err)
	}
	return out, nil
}
