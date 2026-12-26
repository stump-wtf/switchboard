package store

// Transition claiming for endpoint presence (SPEC-0022 REQ "Clock-In Digest", issue #466).
//
// An endpoint's return is decided once across all instances and restarts by a conditional update
// of presence_seen: the claim. Whoever's UPDATE moves the row is the claimant, and only a claimant
// broadcasts; an UPDATE that moves nothing means another instance, or an earlier life of this one,
// already decided it. Nothing here is process state, so a restart can neither double-decide a
// transition nor skip one (scenario "An override expires during a restart").
//
// The digest's count and its mark live here too, as two statements on purpose. Counting is
// separated from marking by a network write, so the mark is scoped to the ids that were counted
// and never recomputed: a todo that arrived in between was never summarized and keeps its
// schedule, and one claimed in between is no longer pending, so it is not marked.
//
// Governing: ADR-0027 (Endpoint Presence), SPEC-0022 REQ "Clock-In Digest", REQ "Presence Error
// Handling and Audit"; SPEC-0011 REQ "Push Notification Shape" (the digest).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/stump-wtf/switchboard/internal/presence"
)

// PresenceTransitionPayload separates the parts of the transition broadcast on
// endpoint_presence: "<endpoint_id>|<to>|<changed_at>|<reason>". An id is a UUID, which has no
// colon, a presence is one word and a reason is one snake_case word, so the splits are exact
// whatever the timestamp's zone writes. The payload a presence WRITE sends is the bare endpoint
// id, and stays that.
const presenceTransitionSep = "|"

// PresenceTransitionPayload builds the broadcast a claimant sends: one notification, naming the
// endpoint, the presence it now has, and the instant that identifies this transition.
func PresenceTransitionPayload(t presence.Transition) string {
	return t.EndpointID + presenceTransitionSep + t.To + presenceTransitionSep +
		t.ChangedAt.UTC().Format(time.RFC3339Nano) + presenceTransitionSep + t.Reason
}

// PresenceWritePayload builds a presence WRITE's notification: "<endpoint_id>|write|<actor>",
// naming who wrote, so the evaluation it triggers can record a cleared override against them.
// Only a three-part payload is a write's; a transition's has four.
func PresenceWritePayload(endpointID, actor string) string {
	return endpointID + presenceTransitionSep + "write" + presenceTransitionSep + actor
}

// PresenceWriteActor reads a write's payload: the endpoint and who wrote. ok is false for any
// other payload — the bare endpoint id an older instance sends, or a transition's.
func PresenceWriteActor(payload string) (endpointID, actor string, ok bool) {
	parts := strings.Split(payload, presenceTransitionSep)
	if len(parts) != 3 || parts[0] == "" || parts[1] != "write" || parts[2] == "" {
		return "", "", false
	}
	return parts[0], parts[2], true
}

// ParsePresenceTransitionPayload reads a payload on endpoint_presence. A bare endpoint id is a
// presence write: it names the endpoint and no transition. A transition payload names both.
func ParsePresenceTransitionPayload(payload string) (endpointID string, transition *presence.Transition, ok bool) {
	parts := strings.Split(payload, presenceTransitionSep)
	if len(parts) == 1 && parts[0] != "" {
		return parts[0], nil, true
	}
	if len(parts) != 4 || parts[0] == "" || (parts[1] != presence.In && parts[1] != presence.Out) {
		return "", nil, false
	}
	at, err := time.Parse(time.RFC3339Nano, parts[2])
	if err != nil || (parts[1] == presence.In) != (parts[3] != "") {
		return "", nil, false
	}
	return parts[0], &presence.Transition{EndpointID: parts[0], To: parts[1], ChangedAt: at, Reason: parts[3]}, true
}

// scanPresenceCandidate reads one candidate: the endpoint id, then the presence columns.
func scanPresenceCandidate(row pgx.Row) (presence.Candidate, error) {
	var c presence.Candidate
	var p EndpointPresence
	if err := row.Scan(&c.ID, &c.Slug, &p.Shift, &p.Override, &p.OverrideUntil, &p.OverrideSetAt, &p.OverrideBy,
		&p.Seen, &p.ChangedAt, &p.ChangedBy); err != nil {
		return c, fmt.Errorf("store: scan presence candidate: %w", err)
	}
	c.Seen, c.ChangedAt = p.Seen, p.ChangedAt
	in, err := p.Inputs()
	if err != nil {
		return c, err
	}
	c.Inputs = in
	return c, nil
}

// presenceCandidateQuery lists the endpoints whose effective presence CAN differ from
// presence_seen: one with a shift, one with an override, and one whose presence_seen is not "in"
// (an endpoint whose clock-out was just cleared). An endpoint with none of those is in by default
// and in as seen, so there is nothing to decide and it is never read. Only active endpoints: a
// revoked one can hold no session to receive anything, and would otherwise be evaluated on every
// sweep for a shift that no longer matters.
const presenceCandidateQuery = ` FROM endpoints
	WHERE state = 'active' AND (shift IS NOT NULL OR presence_override IS NOT NULL OR presence_seen <> 'in')`

// PresenceCandidates lists every endpoint the periodic evaluator has to decide.
func (s *Store) PresenceCandidates(ctx context.Context) ([]presence.Candidate, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, slug, `+endpointPresenceColumns+presenceCandidateQuery)
	if err != nil {
		return nil, fmt.Errorf("store: list presence candidates: %w", err)
	}
	defer rows.Close()
	var out []presence.Candidate
	for rows.Next() {
		c, err := scanPresenceCandidate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PresenceCandidate returns one endpoint's candidate by id, active or not: the evaluator runs on
// it immediately after a presence write named the endpoint, before a revocation could race in.
// An unknown id is ErrNotFound.
func (s *Store) PresenceCandidate(ctx context.Context, endpointID string) (presence.Candidate, error) {
	c, err := scanPresenceCandidate(s.pool.QueryRow(ctx,
		`SELECT id, slug, `+endpointPresenceColumns+` FROM endpoints WHERE id = $1`, endpointID))
	if errors.Is(err, pgx.ErrNoRows) {
		return presence.Candidate{}, ErrNotFound
	}
	return c, err
}

// ClaimPresenceTransition is the claim (SPEC-0022 REQ "Clock-In Digest"): it moves presence_seen
// to `to` ONLY if the row still says something else, and reports whether this call is the one that
// moved it. reason is the digest reason presence.Reason decided for a return, and "" for a
// departure; it rides the broadcast so a receiving instance need not re-derive it. Two instances evaluating one shift start race here; the database serializes them on
// the row, the second finds presence_seen already equal to `to`, and its update changes nothing.
//
// Only a successful claim broadcasts, from inside this same function, so "only the claimant
// broadcasts" is structural rather than a rule each caller must remember: a broadcast per
// evaluating instance would make every hosting instance send a digest for each. An in-to-out
// change is claimed and broadcast the same way, with no digest.
//
// The broadcast is latency only, like every NOTIFY here: its failure is ignored. The claimant
// delivers from what this returns, and an instance that never hears the broadcast loses that
// transition's digest for its own session, by design (at-most-once).
func (s *Store) ClaimPresenceTransition(ctx context.Context, endpointID, to, changedBy, reason string) (presence.Transition, bool, error) {
	if (to != presence.In && to != presence.Out) || (to == presence.Out && reason != "") {
		return presence.Transition{}, false, fmt.Errorf("store: claim presence transition: unknown presence %q", to)
	}
	var t presence.Transition
	err := s.pool.QueryRow(ctx, `
		UPDATE endpoints SET presence_seen = $2, presence_changed_at = now(), presence_changed_by = $3
		WHERE id = $1 AND presence_seen <> $2
		RETURNING id, presence_seen, presence_changed_at`, endpointID, to, changedBy).
		Scan(&t.EndpointID, &t.To, &t.ChangedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return presence.Transition{}, false, nil // already decided: by another instance, or before a restart
	}
	if err != nil {
		return presence.Transition{}, false, fmt.Errorf("store: claim presence transition: %w", err)
	}
	t.ChangedBy, t.Reason = changedBy, reason
	_, _ = s.pool.Exec(ctx, `SELECT pg_notify('`+presenceNotifyQueue+`', $1)`, PresenceTransitionPayload(t))
	return t, true, nil
}

// DigestTodo is one push-eligible pending todo the digest counted: its id, to mark after a
// successful write, and its queue, to group by. Nothing else about the row leaves the store —
// the digest carries no title, payload or other webhook-derived text (SPEC-0022 Security).
type DigestTodo struct {
	ID    string
	Queue string
	// CreatedAt is when the todo was created; the oldest counted row's is the digest's "waited
	// since". Rows come back oldest first.
	CreatedAt time.Time
}

// PendingDoorbellTodosSummary is the digest's count: the rows CountPendingDoorbellTodos counts,
// with their ids and queues, read without charging any of them. Same predicate as RingUnclaimed
// minus what is about a particular ring, so a digest summarizes exactly what a doorbell would
// ring for. Endpoint-scoped, so one endpoint's counts are never computed for another.
func (s *Store) PendingDoorbellTodosSummary(ctx context.Context, endpointID string) ([]DigestTodo, error) {
	if endpointScope(endpointID) != nil {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, pendingDoorbellTodosSQL+digestOrder, endpointID, ringMaxAttempts)
	if err != nil {
		return nil, fmt.Errorf("store: pending doorbell todos summary: %w", err)
	}
	return scanDigestTodos(rows)
}

// PendingReconnectTodosSummary is the reconnect digest's count (#467): what
// PendingDoorbellTodosSummary counts, less every todo already surfaced since `since` — rung by a
// doorbell, or marked by an earlier digest's MarkDigestRung. A returning endpoint that got its
// clock-in digest must not be told the same backlog twice, so the reconnect digest counts only
// what that digest did not summarize; a todo surfaces again here once `since` has passed it, which
// is the reconnect gate's own window. Never-rung todos (last_ringed_at IS NULL) always count: the
// night's backlog, held or unfetchable, is exactly what the reconnect digest exists for.
//
// Governing: SPEC-0022 REQ "Clock-In Digest", scenarios "Reconnect after a night off", "Reconnect
// loop" (one digest per window, and never the same todos twice in it).
func (s *Store) PendingReconnectTodosSummary(ctx context.Context, endpointID string, since time.Time) ([]DigestTodo, error) {
	if endpointScope(endpointID) != nil {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, pendingDoorbellTodosSQL+`
		  AND (t.last_ringed_at IS NULL OR t.last_ringed_at < $3)`+digestOrder, endpointID, ringMaxAttempts, since)
	if err != nil {
		return nil, fmt.Errorf("store: pending reconnect todos summary: %w", err)
	}
	return scanDigestTodos(rows)
}

// scanDigestTodos reads a digest count's rows, oldest first.
func scanDigestTodos(rows pgx.Rows) ([]DigestTodo, error) {
	defer rows.Close()
	var out []DigestTodo
	for rows.Next() {
		var d DigestTodo
		if err := rows.Scan(&d.ID, &d.Queue, &d.CreatedAt); err != nil {
			return nil, fmt.Errorf("store: pending doorbell todos summary: %w", err)
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// pendingDoorbellTodosSQL is the digest count both summaries share: the rows a doorbell would ring
// for, read without charging any of them. Its WHERE clause ends on the queue-pause predicate, so a
// summary may append to it; each ends with digestOrder.
const (
	pendingDoorbellTodosSQL = `
		SELECT t.id, t.queue, t.created_at FROM todos t
		JOIN endpoints ep ON ep.id = t.endpoint_id AND ep.state = 'active'
		WHERE t.endpoint_id = $1
		  AND t.state = 'pending' AND t.queue <> 'quarantine'
		  AND t.ring_attempts < $2
		  -- Sender gate (SPEC-0011): the predicate RingUnclaimed applies, unchanged.
		  AND t.event_id IS NOT NULL
		  AND EXISTS (SELECT 1 FROM events ev WHERE ev.id = t.event_id AND (ev.verified OR ev.trust_mode = 'token'))
		  AND NOT EXISTS (SELECT 1 FROM queue_pause qp WHERE qp.queue = t.queue) -- ADR-0048
`
	// digestOrder is the tail both digest counts end with: oldest first, so summary[0] is the wait.
	digestOrder = `
		ORDER BY t.created_at, t.id`
)

// MarkDigestRung sets last_ringed_at on exactly the counted rows — the ids handed in, never a
// queue or endpoint predicate, and never a second read of the backlog — without touching
// ring_attempts.
//
// The stamp is the database's `now()`, the same clock RingUnclaimed's backoff predicate compares
// against (issue #470, from the #667 review). It was the application's clock, so an instance
// running more than a backoff step ahead of the database could stamp a todo into its own future,
// and one running behind stamped it into its past and had the sweep re-ring a digest-marked todo
// early. The digest time the handler logged is not needed here: the sweep only ever reads this
// column against the database clock, so it must be written with it too. Only rows still pending and unquarantined on that endpoint are marked: a todo claimed or completed
// between the count and the mark has no use for last_ringed_at, and a row that is not one of the
// counted ids cannot be marked by accident. Returns how many rows were marked.
//
// A marked todo therefore waits its next backoff from the digest, un-rung twice for the same
// window and never starved (SPEC-0022 scenarios "Digest does not starve or double-ring a todo",
// "A todo arriving during the digest is not swept into the mark").
func (s *Store) MarkDigestRung(ctx context.Context, endpointID string, ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE todos SET last_ringed_at = now()
		WHERE endpoint_id = $1 AND id = ANY($2::text[]) AND state = 'pending' AND queue <> 'quarantine'`, endpointID, ids)
	if err != nil {
		return 0, fmt.Errorf("store: mark digest rung: %w", err)
	}
	return tag.RowsAffected(), nil
}
