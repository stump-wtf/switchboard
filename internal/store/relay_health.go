package store

// The relay health of an A2A peer (SPEC-0040 REQ-5). One row per peer in a2a_peer_relay_health
// (migration 0041), written by the worker's outcome paths: every finished relay reports what it
// produced, a delivered one resets the run of failures, and at ten in a row the peer is disabled.
//
// Concurrency: each outcome is ONE statement that reads and writes the counter in the database
// (INSERT ... ON CONFLICT DO UPDATE, under the row lock Postgres takes for it), never a read in
// Go followed by a write. Two relays that finish at once on different instances therefore both
// count, and the threshold fires exactly once: the statement reports whether THIS write was the
// one that set the reason.
//
// Governing: ADR-0060 (agent relay), SPEC-0040 REQ-5 "Peer Health and Auto-Disable"; SPEC-0039
// REQ "Peer Health and Visibility", REQ "Concurrency Safety".

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// PeerRelayFailureThreshold is how many relays may fail in a row before the peer is disabled, unless
// the operator set another number (WithPeerDisable).
const PeerRelayFailureThreshold = 10

// PeerDisabledConsecutiveFailures is the disabled_reason the relay sets at the threshold.
const PeerDisabledConsecutiveFailures = "consecutive_failures"

// RelayHealth is a peer's relay health as its owner's listings show it (SPEC-0039 REQ "Peer
// Health and Visibility"). Nothing here came from a response body or a URL.
type RelayHealth struct {
	// LastRelayAt is when the last relay finished; nil on a peer never relayed to.
	LastRelayAt *time.Time
	// LastStatus is the HTTP status the last relay's final attempt answered; nil when it failed
	// before a response (a network error, a timeout, a refused address).
	LastStatus *int
	// LastError is the classified word for the last relay's failure (timeout, tls, rejected_ssrf,
	// network, 4xx, 5xx); "" when the last relay was delivered.
	LastError string
	// ConsecutiveFailures is how many relays failed in a row.
	ConsecutiveFailures int
	// DisabledReason is "consecutive_failures" while the relay has disabled the peer, else "".
	DisabledReason string
	// DisabledAt is when the relay disabled the peer; nil when it did not.
	DisabledAt *time.Time
	// NextTrialAt is when a disabled peer is next tried; nil while it is enabled.
	NextTrialAt *time.Time
	// Reenabled is set only on the answer of a RecordRelayOutcome that lifted the disable.
	Reenabled bool
}

// RelayOutcome is what one finished relay reports for its peer (relay.Delivery).
type RelayOutcome struct {
	EndpointID string
	Delivered  bool
	// Status is the final attempt's HTTP status; 0 when it failed before a response.
	Status int
	// ErrorClass is the attempt's result label (relay.Result*): a classified word, never an
	// error's own text.
	ErrorClass string
}

// ErrInvalidRelayOutcome is an outcome the store refuses to record: an unknown endpoint or a
// class outside the bounded set.
var ErrInvalidRelayOutcome = errors.New("store: invalid relay outcome")

// relayErrorClasses is the bounded label set last_error may hold (SPEC-0040 REQ-7's results).
var relayErrorClasses = map[string]bool{
	"2xx": true, "3xx": true, "4xx": true, "5xx": true,
	"timeout": true, "network": true, "tls": true, "rejected_ssrf": true,
	"rpc_error": true, "rpc_refused": true,
}

// RecordRelayOutcome writes one finished relay's outcome for its peer endpoint, in one statement.
// A delivered relay resets the failure run; a failed one adds to it, and the statement that takes
// the run to the failure limit sets disabled_reason and returns JustDisabled = true — once,
// however many relays finish at once. A delivery to a disabled peer (its trial, or a relay that was
// under way when it was disabled) lifts the disable, reports health.Reenabled and makes the peer's
// waiting todos due; a failure of a disabled peer leaves its next trial where PeerTrials put it.
//
// The returned RelayHealth is the row as this write left it. An endpoint that is not an a2a peer
// is ErrNotFound and nothing is written.
func (s *Store) RecordRelayOutcome(ctx context.Context, o RelayOutcome) (health RelayHealth, justDisabled bool, err error) {
	if !isUUID(o.EndpointID) {
		return RelayHealth{}, false, ErrNotFound
	}
	class := ""
	var status *int
	if !o.Delivered {
		if !relayErrorClasses[o.ErrorClass] {
			return RelayHealth{}, false, fmt.Errorf("%w: unknown error class", ErrInvalidRelayOutcome)
		}
		class = o.ErrorClass
		if o.Status > 0 {
			status = &o.Status
		}
	}
	//
	// "Was this the write that disabled the peer" is read off the row this statement wrote, with
	// no second read: a disabling write stamps disabled_at and last_relay_at with the same value,
	// and only that write leaves them equal (a delivery moves last_relay_at alone; a later
	// failure on a disabled peer moves last_relay_at and keeps disabled_at). So two outcomes that
	// both take the run past the threshold report it once, in whatever order the database writes them.
	//
	// The stamp is not now() alone: two statements that start in the same microsecond get the same
	// now(), and a later failure on the just-disabled peer would then read as a second disable
	// (seen once in 30 runs of the race test). Each write's stamp is therefore strictly later than
	// the one already on the row, which makes it unique by construction on every instance's clock.
	first, _ := s.peerTrialWaits()
	row := s.pool.QueryRow(ctx, `
		WITH peer AS (
			SELECT e.id FROM endpoints e WHERE e.id = $1 AND e.transport = $2
		), was AS (
			SELECT endpoint_id FROM a2a_peer_relay_health WHERE endpoint_id = $1 AND disabled_reason = $7::text
		), written AS (
			INSERT INTO a2a_peer_relay_health AS h
				(endpoint_id, last_relay_at, last_status, last_error, consecutive_failures,
				 disabled_reason, disabled_at, next_trial_at)
			SELECT p.id, now(), $4::integer, $5::text, CASE WHEN $3 THEN 0 ELSE 1 END,
				-- A limit of 1 is reached by a peer's very first relay.
				CASE WHEN NOT $3 AND $6 <= 1 THEN $7::text END,
				CASE WHEN NOT $3 AND $6 <= 1 THEN now() END,
				CASE WHEN NOT $3 AND $6 <= 1 THEN now() + make_interval(secs => $8::float8) END
			FROM peer p
			ON CONFLICT (endpoint_id) DO UPDATE
			SET last_relay_at = GREATEST(EXCLUDED.last_relay_at, h.last_relay_at + interval '1 microsecond'),
			    last_status = EXCLUDED.last_status,
			    last_error = EXCLUDED.last_error,
			    consecutive_failures = CASE WHEN $3 THEN 0 ELSE h.consecutive_failures + 1 END,
			    -- A failure that takes the run to the limit disables; a delivery lifts that disable.
			    disabled_reason = CASE WHEN $3 THEN NULLIF(h.disabled_reason, $7::text)
			        WHEN h.consecutive_failures + 1 >= $6 THEN $7::text ELSE h.disabled_reason END,
			    -- PeerTrials counts the trials: relays under way when the peer was disabled fail too.
			    trials = CASE WHEN $3 THEN 0 ELSE h.trials END,
			    next_trial_at = CASE WHEN $3 THEN NULL
			        WHEN h.disabled_reason IS NOT NULL THEN h.next_trial_at
			        WHEN h.consecutive_failures + 1 >= $6 THEN now() + make_interval(secs => $8::float8)
			        ELSE NULL END,
			    disabled_at = CASE WHEN $3 AND h.disabled_reason = $7::text THEN NULL
			        WHEN NOT $3 AND h.consecutive_failures + 1 >= $6
			        THEN COALESCE(h.disabled_at, GREATEST(EXCLUDED.last_relay_at, h.last_relay_at + interval '1 microsecond'))
			        ELSE h.disabled_at END
			RETURNING h.endpoint_id, h.last_relay_at, h.last_status, h.last_error, h.consecutive_failures,
				h.disabled_reason, h.disabled_at, h.next_trial_at
		), lifted AS (
			SELECT w.endpoint_id FROM written w JOIN was ON was.endpoint_id = w.endpoint_id WHERE w.disabled_reason IS NULL
		), woken AS (
			`+wakeWaiting+`
		)
		SELECT w.last_relay_at, w.last_status, COALESCE(w.last_error, ''), w.consecutive_failures,
			COALESCE(w.disabled_reason, ''), w.disabled_at, w.next_trial_at, EXISTS (SELECT 1 FROM lifted),
			w.disabled_at IS NOT NULL AND w.disabled_at = w.last_relay_at
		FROM written w`, o.EndpointID, TransportA2A, o.Delivered, status, class,
		s.peerFailures(), PeerDisabledConsecutiveFailures, first)
	health, err = scanRelayHealth(row, &justDisabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return RelayHealth{}, false, ErrNotFound
	}
	if err != nil {
		return RelayHealth{}, false, fmt.Errorf("store: record relay outcome for endpoint %s: %w", o.EndpointID, err)
	}
	return health, justDisabled, nil
}

// scanRelayHealth reads one health row: the columns and whether that write disabled the peer.
func scanRelayHealth(row pgx.Row, justDisabled *bool) (RelayHealth, error) {
	var h RelayHealth
	err := row.Scan(&h.LastRelayAt, &h.LastStatus, &h.LastError, &h.ConsecutiveFailures, &h.DisabledReason, &h.DisabledAt, &h.NextTrialAt, &h.Reenabled, justDisabled)
	return h, err
}

// RelayHealthFor returns a peer's relay health. A peer never relayed to has no row: that is the
// zero RelayHealth (no last relay, no failures, enabled) and no error. An endpoint that is not an
// a2a peer is ErrNotFound.
func (s *Store) RelayHealthFor(ctx context.Context, endpointID string) (RelayHealth, error) {
	if !isUUID(endpointID) {
		return RelayHealth{}, ErrNotFound
	}
	h, err := scanRelayHealth(s.pool.QueryRow(ctx, `
		SELECT h.last_relay_at, h.last_status, COALESCE(h.last_error, ''), h.consecutive_failures,
			COALESCE(h.disabled_reason, ''), h.disabled_at, h.next_trial_at, false, false
		FROM a2a_peer_relay_health h
		WHERE h.endpoint_id = $1 AND EXISTS (SELECT 1 FROM endpoints e WHERE e.id = h.endpoint_id AND e.transport = $2)`,
		endpointID, TransportA2A), new(bool))
	if errors.Is(err, pgx.ErrNoRows) {
		// No row yet: never relayed to, or not a peer.
		var peer bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM endpoints WHERE id = $1 AND transport = $2)`,
			endpointID, TransportA2A).Scan(&peer); err != nil {
			return RelayHealth{}, fmt.Errorf("store: read relay health for endpoint %s: %w", endpointID, err)
		}
		if !peer {
			return RelayHealth{}, ErrNotFound
		}
		return RelayHealth{}, nil
	}
	if err != nil {
		return RelayHealth{}, fmt.Errorf("store: read relay health for endpoint %s: %w", endpointID, err)
	}
	return h, nil
}

// ReenableA2APeerRelay lifts the relay's disable of a peer: the manual re-enable of REQ-5, run by
// a successful refresh_a2a_peer. It clears the reason and the failure run and nothing else — the
// endpoint's own state (revoked) is the owner's, not the relay's. An endpoint that is not an a2a
// peer is ErrNotFound; a peer the relay never disabled is left as it is.
func (s *Store) ReenableA2APeerRelay(ctx context.Context, endpointID string) error {
	if !isUUID(endpointID) {
		return ErrNotFound
	}
	var lifted int
	err := s.pool.QueryRow(ctx, `
		WITH lifted AS (UPDATE a2a_peer_relay_health h
		SET disabled_reason = NULL, disabled_at = NULL, consecutive_failures = 0, trials = 0, next_trial_at = NULL
		WHERE h.endpoint_id = $1 AND h.disabled_reason = $2
			AND EXISTS (SELECT 1 FROM endpoints e WHERE e.id = h.endpoint_id AND e.transport = $3)
		RETURNING h.endpoint_id
		), woken AS (
			`+wakeWaiting+`
		)
		SELECT count(*) FROM lifted`,
		endpointID, PeerDisabledConsecutiveFailures, TransportA2A).Scan(&lifted)
	if err != nil {
		return fmt.Errorf("store: re-enable peer relay for endpoint %s: %w", endpointID, err)
	}
	if lifted == 0 {
		// Not disabled by the relay. Only "not a peer" is an error, and RelayHealthFor says so.
		if _, err := s.RelayHealthFor(ctx, endpointID); err != nil {
			return err
		}
	}
	return nil
}
