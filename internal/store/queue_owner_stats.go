package store

// Queue owner oldest-pending read
//
// switchboard_queue_oldest_pending_seconds{queue,endpoint} names WHO is behind, not just which
// queue is behind. A queue name is a global namespace (SPEC-0003): more than one endpoint can hold
// a queue called `reviews` or `inbox`, and an aggregate age keyed by queue name alone cannot say
// whose stall it is. A watcher reading that aggregate either guesses (and restarts the wrong
// worker) or refuses (and restarts nobody while the stall ages). The owning endpoint's agent name
// is the bounded, restartable identity the station knows the worker by, so the metric carries it.
//
// One row per (queue, owning agent), zero-filled from the same known set as QueueStats: every queue
// an endpoint's todos have ridden, plus every queue scoped on an endpoint, left-joined back to the
// pending line's oldest item. The A2A states are not pending and are not counted.

import (
	"context"
	"fmt"
)

// QueueOwnerOldest is one queue's oldest pending todo as seen through one owning endpoint's agent.
type QueueOwnerOldest struct {
	Queue    string
	Endpoint string // the owning agent's name (the endpoint belongs to one agent)
	// OldestPendingSeconds is the age of that endpoint's oldest pending todo on this queue, or 0
	// when that endpoint has nothing pending here.
	OldestPendingSeconds float64
}

// QueueOwnerOldest returns one zero-filled row per (queue, owning agent) pair, sorted by queue and
// endpoint name. It is one round trip and honours ctx.
func (s *Store) QueueOwnerOldest(ctx context.Context) ([]QueueOwnerOldest, error) {
	rows, err := s.pool.Query(ctx, `
		WITH counts AS (
			SELECT t.queue, e.agent_id,
			       min(t.created_at) FILTER (WHERE t.state = 'pending') AS oldest_pending
			FROM todos t
			JOIN endpoints e ON e.id = t.endpoint_id
			GROUP BY t.queue, e.agent_id
		), scoped AS (
			SELECT unnest(e.scope_queues) AS queue, e.agent_id
			FROM endpoints e
		), known AS (
			SELECT queue, agent_id FROM counts
			UNION
			SELECT queue, agent_id FROM scoped
		)
		SELECT k.queue, ag.name,
		       COALESCE(GREATEST(EXTRACT(EPOCH FROM now() - c.oldest_pending), 0), 0)::float8
		FROM known k
		JOIN agents ag ON ag.id = k.agent_id
		LEFT JOIN counts c ON c.queue = k.queue AND c.agent_id = k.agent_id
		WHERE k.queue IS NOT NULL
		ORDER BY k.queue, ag.name`)
	if err != nil {
		return nil, fmt.Errorf("store: queue owner oldest: %w", err)
	}
	defer rows.Close()
	var out []QueueOwnerOldest
	for rows.Next() {
		var q QueueOwnerOldest
		if err := rows.Scan(&q.Queue, &q.Endpoint, &q.OldestPendingSeconds); err != nil {
			return nil, fmt.Errorf("store: scan queue owner oldest: %w", err)
		}
		out = append(out, q)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: queue owner oldest: %w", err)
	}
	return out, nil
}
