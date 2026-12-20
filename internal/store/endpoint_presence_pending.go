package store

import (
	"context"
	"fmt"
)

// CountPendingDoorbellTodos counts an endpoint's push-eligible pending todos: the rows a doorbell
// would ring for, read without charging any of them. It is the count half of the `presence`
// verb's `pending` field (SPEC-0022 REQ "Presence Verbs") and of the digest a later story of #462
// sends on clock-in. The predicate is RingUnclaimed's, minus what is about a particular ring:
// pending, outside quarantine, ring budget unspent, past the SPEC-0011 sender gate, and not on a
// paused queue (ADR-0048). Nothing here changes ring_attempts or last_ringed_at.
//
// An unknown endpoint counts zero: the caller is always an authenticated session, and a count is
// never the place to learn an endpoint is gone.
//
// Governing: SPEC-0022 REQ "Presence Verbs"; SPEC-0011 REQ "Doorbell Heartbeat".
func (s *Store) CountPendingDoorbellTodos(ctx context.Context, endpointID string) (int, error) {
	if endpointScope(endpointID) != nil {
		return 0, nil
	}
	var n int
	err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM todos t
		JOIN endpoints ep ON ep.id = t.endpoint_id AND ep.state = 'active'
		WHERE t.endpoint_id = $1
		  AND t.state = 'pending' AND t.queue <> 'quarantine'
		  AND t.ring_attempts < $2
		  -- Sender gate (SPEC-0011): the predicate RingUnclaimed applies, unchanged.
		  AND t.event_id IS NOT NULL
		  AND EXISTS (SELECT 1 FROM events ev WHERE ev.id = t.event_id AND (ev.verified OR ev.trust_mode = 'token'))
		  AND NOT EXISTS (SELECT 1 FROM queue_pause qp WHERE qp.queue = t.queue) -- ADR-0048`,
		endpointID, ringMaxAttempts).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count pending doorbell todos: %w", err)
	}
	return n, nil
}
