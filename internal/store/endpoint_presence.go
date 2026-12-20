package store

// Endpoint Presence
//
// Whether an endpoint's agent is taking doorbells: `in` or `out`, decided by a shift, an override,
// or the default. The state lives on the endpoint's own row (migration 0043) — there is no
// presence table and no join — and this file is the one place the columns are read and written.
//
// What is stored and what is decided are kept apart. EndpointPresence is the row: the shift text,
// the override and its anchor, and the effective presence last acted upon. Inputs turns it into
// the value the pure package decides from, and only then does presence.Effective answer
// "in or out, by whose decision, until when" (internal/presence, SPEC-0022 REQ-1 "Presence Model").
// Nothing here decides presence itself, so the precedence rule still lives in exactly one function.
//
// This story (#463) exposes the reads and the writes and nothing that calls them: the agent verbs,
// the operator routes, the held-doorbell filter and the digest arrive in later stories of #462.
//
// Every write notifies `endpoint_presence` with the endpoint id, so an instance holding a cached
// copy of these columns can refresh it without polling. The notification costs latency only, never
// work: its failure is deliberately ignored, as with the todo_ready NOTIFY.
//
// Governing: ADR-0027 (Endpoint Presence), SPEC-0022 REQ-1 "Presence Model", REQ-2 "Shift
// Schedule"; ADR-0022 (the endpoint's human is the authorization principal).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/stump-wtf/switchboard/internal/presence"
)

// PresenceOverrideByAgent and the operator prefix are the two origins an override records in
// override_by (SPEC-0022 REQ-1 "Presence Model"). An operator's value is "operator:<human_id>".
const (
	PresenceByAgent     = "agent"
	PresenceByOperator  = "operator"
	presenceNotifyQueue = "endpoint_presence"
)

// ErrInvalidOverride is returned when an override names a presence other than in/out, or an origin
// that is neither "agent" nor "operator:<human_id>". The column CHECK is the backstop; this
// refusal names the condition before anything is written.
var ErrInvalidOverride = errors.New("store: override must be in or out, set by agent or operator:<human_id>")

// EndpointPresence is an endpoint's stored presence state: the columns of migration 0043, verbatim.
type EndpointPresence struct {
	// Shift is the shift text, or nil when the endpoint has none. It is text, not a parsed
	// value, so a row can be read even if the grammar underneath it changes; Inputs parses it.
	Shift *string
	// Override is "in", "out" or "" when no override is set.
	Override string
	// OverrideUntil is the override's optional fixed end; nil = none.
	OverrideUntil *time.Time
	// OverrideSetAt is when the override was set, the anchor its end at the next shift boundary
	// is computed from; nil when no override is set.
	OverrideSetAt *time.Time
	// OverrideBy is "agent", "operator:<human_id>" or "".
	OverrideBy string
	// Seen is the effective presence last acted upon, "in" or "out".
	Seen string
	// ChangedAt and ChangedBy record the last change of effective presence: when, and by the
	// agent, an operator, or the shift.
	ChangedAt *time.Time
	ChangedBy string
}

// endpointPresenceColumns lists the presence columns in the order scanEndpointPresence reads
// them. Append it to a query that selects from endpoints and pass the same row to the scanner.
const endpointPresenceColumns = `shift, COALESCE(presence_override, ''), override_until, override_set_at,
	COALESCE(override_by, ''), presence_seen, presence_changed_at, COALESCE(presence_changed_by, '')`

// scanEndpointPresence reads the eight presence columns, in endpointPresenceColumns order, off a
// single-row query. A multi-row reader (ListEndpoints) scans them into the same fields in the
// same order inside its one Rows.Scan.
func scanEndpointPresence(row pgx.Row, p *EndpointPresence) error {
	if err := row.Scan(&p.Shift, &p.Override, &p.OverrideUntil, &p.OverrideSetAt, &p.OverrideBy,
		&p.Seen, &p.ChangedAt, &p.ChangedBy); err != nil {
		return fmt.Errorf("store: scan endpoint presence: %w", err)
	}
	return nil
}

// Inputs converts the row into what presence.Effective decides from. A shift that no longer parses
// is an error rather than a silently ignored schedule: the endpoint's human set it, and treating
// it as absent would report the endpoint in when it should be out.
func (p EndpointPresence) Inputs() (presence.Inputs, error) {
	in := presence.Inputs{
		Override:      p.Override,
		OverrideUntil: p.OverrideUntil,
		OverrideBy:    p.OverrideBy,
	}
	if p.OverrideSetAt != nil {
		in.OverrideSetAt = *p.OverrideSetAt
	}
	if p.Shift != nil && *p.Shift != "" {
		sh, err := presence.ParseShift(*p.Shift)
		if err != nil {
			return presence.Inputs{}, fmt.Errorf("endpoint shift %q: %w", *p.Shift, err)
		}
		in.Shift = &sh
	}
	return in, nil
}

// Effective returns the endpoint's effective presence at now. It is the row plus the pure rule:
// no state of its own, so two instances reading the same row agree.
func (p EndpointPresence) Effective(now time.Time) (presenceStr, source string, until *time.Time, err error) {
	in, err := p.Inputs()
	if err != nil {
		return "", "", nil, err
	}
	presenceStr, source, until = presence.Effective(in, now)
	return presenceStr, source, until, nil
}

// EndpointPresence returns an endpoint's stored presence state by endpoint id, active or not. An
// unknown id is ErrNotFound.
func (s *Store) EndpointPresence(ctx context.Context, endpointID string) (EndpointPresence, error) {
	var p EndpointPresence
	err := scanEndpointPresence(s.pool.QueryRow(ctx,
		`SELECT `+endpointPresenceColumns+` FROM endpoints WHERE id = $1`, endpointID), &p)
	if errors.Is(err, pgx.ErrNoRows) {
		return EndpointPresence{}, ErrNotFound
	}
	if err != nil {
		return EndpointPresence{}, err
	}
	return p, nil
}

// EndpointPresenceInputs reads the presence inputs of several endpoints in ONE query, keyed by
// endpoint id. It is the batch read the MCP handler's presence cache refreshes through (SPEC-0022
// REQ-5 "Held Doorbells"): on a notification for one endpoint, and on the periodic re-read of every
// endpoint with a session on this instance. Shifts come back already parsed, so the hot path never
// re-parses one per todo. An unknown or revoked id is simply absent from the result.
func (s *Store) EndpointPresenceInputs(ctx context.Context, endpointIDs []string) (map[string]presence.Inputs, error) {
	if len(endpointIDs) == 0 {
		return map[string]presence.Inputs{}, nil
	}
	rows, err := s.pool.Query(ctx, `SELECT id, `+endpointPresenceColumns+`
		FROM endpoints WHERE id = ANY($1::uuid[])`, endpointIDs)
	if err != nil {
		return nil, fmt.Errorf("store: read endpoint presence: %w", err)
	}
	defer rows.Close()
	out := make(map[string]presence.Inputs, len(endpointIDs))
	for rows.Next() {
		var id string
		var p EndpointPresence
		if err := rows.Scan(&id, &p.Shift, &p.Override, &p.OverrideUntil, &p.OverrideSetAt, &p.OverrideBy,
			&p.Seen, &p.ChangedAt, &p.ChangedBy); err != nil {
			return nil, fmt.Errorf("store: scan endpoint presence: %w", err)
		}
		in, err := p.Inputs()
		if err != nil {
			return nil, err
		}
		out[id] = in
	}
	return out, rows.Err()
}

// notifyPresence tells every instance that this endpoint's presence columns moved. Latency only.
func (s *Store) notifyPresence(ctx context.Context, endpointID string) {
	_, _ = s.pool.Exec(ctx, `SELECT pg_notify('`+presenceNotifyQueue+`', $1)`, endpointID)
}

// Override is an override to set on an endpoint: which presence, who set it, and its optional
// fixed end. By is "agent" or "operator:<human_id>". A nil Until leaves the override endless,
// except where a shift boundary ends it (SPEC-0022 REQ-1 "Presence Model").
type Override struct {
	Presence string
	By       string
	Until    *time.Time
}

// SetEndpointOverride sets an endpoint's override in place, stamping override_set_at with the
// database clock as the anchor its end at the next shift boundary is computed from. It replaces
// any override already set. An unknown endpoint is ErrNotFound; an unknown presence or origin is
// ErrInvalidOverride and changes nothing.
//
// It does not update presence_seen: the transition is claimed by the evaluator, once across
// instances, not by whoever happened to write (SPEC-0022 REQ "Clock-In Digest").
func (s *Store) SetEndpointOverride(ctx context.Context, endpointID string, o Override) (EndpointPresence, error) {
	if o.Presence != presence.In && o.Presence != presence.Out {
		return EndpointPresence{}, ErrInvalidOverride
	}
	if o.By != PresenceByAgent && !isValidOverrideBy(o.By) {
		return EndpointPresence{}, ErrInvalidOverride
	}
	var p EndpointPresence
	err := scanEndpointPresence(s.pool.QueryRow(ctx, `
		UPDATE endpoints SET presence_override = $2, override_by = $3, override_until = $4, override_set_at = now()
		WHERE id = $1
		RETURNING `+endpointPresenceColumns, endpointID, o.Presence, o.By, o.Until), &p)
	if errors.Is(err, pgx.ErrNoRows) {
		return EndpointPresence{}, ErrNotFound
	}
	if err != nil {
		return EndpointPresence{}, fmt.Errorf("store: set endpoint override: %w", err)
	}
	s.notifyPresence(ctx, endpointID)
	return p, nil
}

// ClearEndpointOverride removes an endpoint's override, whichever way it leaned. An endpoint with
// no override is left as it is. An unknown endpoint is ErrNotFound.
func (s *Store) ClearEndpointOverride(ctx context.Context, endpointID string) (EndpointPresence, error) {
	var p EndpointPresence
	err := scanEndpointPresence(s.pool.QueryRow(ctx, `
		UPDATE endpoints SET presence_override = NULL, override_by = NULL, override_until = NULL, override_set_at = NULL
		WHERE id = $1
		RETURNING `+endpointPresenceColumns, endpointID), &p)
	if errors.Is(err, pgx.ErrNoRows) {
		return EndpointPresence{}, ErrNotFound
	}
	if err != nil {
		return EndpointPresence{}, fmt.Errorf("store: clear endpoint override: %w", err)
	}
	s.notifyPresence(ctx, endpointID)
	return p, nil
}

// SetEndpointShift stores an endpoint's shift, or clears it when shift is nil. The value is
// validated here against the grammar, so nothing that bypasses a caller's own check can store a
// shift that cannot be read back. An invalid shift wraps presence.ErrInvalidShift; an unknown
// endpoint is ErrNotFound. A shift is not scope: the endpoint's credential and scope are untouched
// (SPEC-0022 REQ-2 "Shift Schedule").
func (s *Store) SetEndpointShift(ctx context.Context, endpointID string, shift *string) (EndpointPresence, error) {
	if shift != nil {
		if _, err := presence.ParseShift(*shift); err != nil {
			return EndpointPresence{}, fmt.Errorf("store: set endpoint shift: %w", err)
		}
	}
	var p EndpointPresence
	err := scanEndpointPresence(s.pool.QueryRow(ctx, `
		UPDATE endpoints SET shift = $2 WHERE id = $1
		RETURNING `+endpointPresenceColumns, endpointID, shift), &p)
	if errors.Is(err, pgx.ErrNoRows) {
		return EndpointPresence{}, ErrNotFound
	}
	if err != nil {
		return EndpointPresence{}, fmt.Errorf("store: set endpoint shift: %w", err)
	}
	s.notifyPresence(ctx, endpointID)
	return p, nil
}

// isValidOverrideBy reports whether by is an operator origin with a human id after the prefix.
func isValidOverrideBy(by string) bool {
	if len(by) <= len(PresenceByOperator)+1 || by[:len(PresenceByOperator)+1] != PresenceByOperator+":" {
		return false
	}
	return !strings.ContainsAny(by[len(PresenceByOperator)+1:], " \t")
}
