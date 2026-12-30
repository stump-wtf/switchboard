package store

// Bringing a disabled A2A peer back (SPEC-0040 REQ-5). Once its wait is over, one waiting todo is
// relayed to it as a trial. RecordRelayOutcome reads the answer: a delivery enables the peer and
// wakes its waiting todos. The wait doubles with every trial until one does.
//
// Governing: ADR-0060, SPEC-0040 REQ-4, REQ-5.
//
// @joestump 12/29/2026 - Added for stump.wtf/switchboard#705.

import (
	"context"
	"fmt"
	"time"
)

const (
	// DefaultPeerTrialAfter is how long a peer stays disabled before its first trial.
	DefaultPeerTrialAfter = 5 * time.Minute
	// peerTrialCap bounds the doubled wait. An operator's longer first wait raises it.
	peerTrialCap = time.Hour
)

// WithPeerDisable sets how many relays may fail in a row before a peer is disabled, and how long
// it then waits for its first trial. A value of zero or less keeps the default.
func WithPeerDisable(failures int, trialAfter time.Duration) Option {
	return func(s *Store) { s.peerFailureLimit, s.peerTrialAfter = failures, trialAfter }
}

func (s *Store) peerFailures() int {
	if s.peerFailureLimit > 0 {
		return s.peerFailureLimit
	}
	return PeerRelayFailureThreshold
}

// peerTrialWaits returns the first wait and its cap, in seconds.
func (s *Store) peerTrialWaits() (first, limit float64) {
	d := s.peerTrialAfter
	if d <= 0 {
		d = DefaultPeerTrialAfter
	}
	return d.Seconds(), max(d, peerTrialCap).Seconds()
}

// relayable is the predicate of a pending todo (alias t) that may be relayed: it passes the sender
// gate, is not held in quarantine and its queue is not paused.
const relayable = `t.state = 'pending' AND t.queue <> 'quarantine'
	AND NOT EXISTS (SELECT 1 FROM queue_pause qp WHERE qp.queue = t.queue)
	AND EXISTS (SELECT 1 FROM events ev WHERE ev.id = t.event_id AND (ev.verified OR ev.trust_mode = 'token'))`

// wakeWaiting makes every relayable todo of the endpoints the CTE `lifted` names due now. Todos that
// arrived while the peer was disabled were never relayed and so carry no due time of their own.
const wakeWaiting = `UPDATE todos t SET relay_after = now() FROM lifted
	WHERE t.endpoint_id = lifted.endpoint_id AND ` + relayable

// PeerTrials returns one todo for each disabled peer whose trial is due, and moves that peer's next
// trial on so no other instance starts the same one. The move also covers a trial that never
// reports back. A todo not tried yet goes before one an earlier trial put off, so a single bad todo
// cannot keep the peer disabled. A peer with nothing waiting stays due.
func (s *Store) PeerTrials(ctx context.Context) ([]Todo, error) {
	first, limit := s.peerTrialWaits()
	rows, err := s.pool.Query(ctx, `
		WITH due AS (
			SELECT h.endpoint_id, pick.id AS todo_id
			FROM a2a_peer_relay_health h
			JOIN endpoints e ON e.id = h.endpoint_id AND e.transport = $1 AND e.state = 'active'
			CROSS JOIN LATERAL (SELECT t.id FROM todos t WHERE t.endpoint_id = h.endpoint_id AND `+relayable+`
				ORDER BY t.relay_after NULLS FIRST, t.created_at, t.id LIMIT 1) pick
			WHERE h.disabled_reason = $2 AND h.next_trial_at <= now()
			FOR UPDATE OF h SKIP LOCKED
		), moved AS (
			UPDATE a2a_peer_relay_health h
			SET trials = h.trials + 1,
			    next_trial_at = now() + make_interval(secs => LEAST($3::float8 * power(2, LEAST(h.trials + 1, 20)), $4::float8))
			FROM due WHERE h.endpoint_id = due.endpoint_id
			RETURNING due.todo_id
		)
		SELECT `+todoCols+` FROM todos WHERE id IN (SELECT todo_id FROM moved) AND queue <> 'quarantine'
		ORDER BY created_at, id`, TransportA2A, PeerDisabledConsecutiveFailures, first, limit)
	if err != nil {
		return nil, fmt.Errorf("store: peer trials: %w", err)
	}
	defer rows.Close()
	var out []Todo
	for rows.Next() {
		t, err := scanTodo(rows)
		if err != nil {
			return nil, fmt.Errorf("store: peer trials: %w", err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: peer trials: %w", err)
	}
	return out, nil
}
