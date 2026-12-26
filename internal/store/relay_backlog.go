package store

// The agent relay's presence surface (SPEC-0040 REQ-6 "Presence", issue #651): the endpoint's
// `ignore_presence` opt-out, and the pending todos a claimed clock-in transition re-fires.
//
// The hold itself is one read: RelayPeer returns the endpoint's presence row and RelayPeer.Held
// decides from it, through presence.Effective like every other presence answer — there is no
// second presence cache and no second transition detector here. A transition is claimed by
// ClaimPresenceTransition (endpoint_presence_transition.go), the same conditional update that
// decides the SPEC-0022 digest; whoever wins it sends the backlog relay.
//
// Governing: ADR-0060 ("Presence"), SPEC-0040 REQ-6; SPEC-0022 REQ-5, REQ "Clock-In Digest".

import (
	"context"
	"fmt"
)

// SetEndpointIgnorePresenceForHuman sets the relay's presence opt-out on an endpoint the human
// owns (SPEC-0040 REQ-6), in the same shape a notify hook carries it (SPEC-0024 REQ-9): a
// boolean on the row, false by default. Ownership is bound into the WHERE clause the way the
// presence writes bind it (writePresenceForHuman): another human's endpoint, an unknown id and a
// revoked one are all ErrNotFound, so a caller learns nothing about an endpoint that is not
// theirs. Nothing else reads the column: the channel doorbell's hold is not opted out by it.
func (s *Store) SetEndpointIgnorePresenceForHuman(ctx context.Context, endpointID, ownerHumanID string, ignore bool) error {
	if err := endpointScope(endpointID); err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE endpoints SET ignore_presence = $3 WHERE id = $1 AND state = 'active'`+
		presenceOwnerPredicate, endpointID, ownerHumanID, ignore)
	if err != nil {
		return fmt.Errorf("store: set endpoint ignore_presence for human: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// RelayBacklogTodos lists the push-eligible pending todos of endpointID, oldest first, at most
// limit: the todos a claimed clock-in transition re-fires one relay each for. The predicate is
// PendingDoorbellTodosSummary's — the rows a doorbell would ring for, under the SPEC-0011 sender
// gate — so a peer is relayed exactly what its return makes deliverable, and nothing that is
// paused (ADR-0048), quarantined or claimed. Whole rows, payload included: the relay carries the
// work (ADR-0060). Reading charges nothing: no ring attempt, no claim, no mark.
func (s *Store) RelayBacklogTodos(ctx context.Context, endpointID string, limit int) ([]Todo, error) {
	if err := endpointScope(endpointID); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT `+todoCols+` FROM todos t
		WHERE t.endpoint_id = $1
		  AND EXISTS (SELECT 1 FROM endpoints ep WHERE ep.id = t.endpoint_id AND ep.state = 'active')
		  AND t.state = 'pending' AND t.queue <> 'quarantine'
		  AND t.event_id IS NOT NULL
		  AND EXISTS (SELECT 1 FROM events ev WHERE ev.id = t.event_id AND (ev.verified OR ev.trust_mode = 'token'))
		  AND NOT EXISTS (SELECT 1 FROM queue_pause qp WHERE qp.queue = t.queue) -- ADR-0048
		ORDER BY t.created_at, t.id LIMIT $2`, endpointID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: relay backlog todos: %w", err)
	}
	defer rows.Close()
	var out []Todo
	for rows.Next() {
		td, err := scanTodo(rows)
		if err != nil {
			return nil, fmt.Errorf("store: relay backlog todos: %w", err)
		}
		out = append(out, td)
	}
	return out, rows.Err()
}
