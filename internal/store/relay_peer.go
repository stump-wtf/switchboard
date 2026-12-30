package store

// The relay's view of a peer endpoint (SPEC-0040 REQ-1). A peer is an endpoint whose transport
// marker is `a2a` (SPEC-0039, migration 0038) backed by an agent whose card is cached on it: the
// card's own `url` is the work intake the relay POSTs to (ADR-0059, "Card URL is the work
// endpoint"). There is no peers table to join, so this is one read of two rows the wake path can
// make between a todo's commit and its relay. It is deliberately NOT owner-scoped: the caller is
// the relay trigger, a system path with no human to scope to, exactly like the sweeps.
//
// Governing: ADR-0060, SPEC-0040 REQ-1 "Trigger and Sender Gate", REQ-6 "Presence"; SPEC-0039
// REQ "Peer Is an Endpoint".
//
// @joestump 12/21/2026 - Reads the wire version and tenant (#679): the card's top-level
//   protocolVersion or its first supported interface's, COALESCEd across the two eras.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/stump-wtf/switchboard/internal/presence"
)

// RelayPeer is what the relay needs about a peer endpoint at fire time: the backing agent (the
// peer's id, since a peer IS an agent plus an endpoint), the card `url` the relay POSTs to, and
// the endpoint's default lease, which the relay's claim takes like any worker's would.
type RelayPeer struct {
	AgentID string
	// URL is the card's work intake: the top-level `url` member on a v0.3-era card, the first
	// (preferred) `supportedInterfaces` entry's on a 1.0-era one (#679). It is handed to the
	// Sender and never logged.
	URL string
	// ProtocolVersion is the wire version the peer's card names (#679): the card's top-level
	// `protocolVersion`, or the first supported interface's. The sender keys its dialect off it —
	// any "1.x" is spoken to in A2A 1.0, everything else in v0.3.
	ProtocolVersion string
	// Tenant is the first supported interface's routing tenant ("" when the card names none),
	// carried on the 1.0 send's params (#679).
	Tenant string
	// DefaultLeaseTTLSeconds is the endpoint's default lease, nil when it has none.
	DefaultLeaseTTLSeconds *int
	// IgnorePresence is the endpoint's relay opt-out (SPEC-0040 REQ-6, endpoints.ignore_presence):
	// when set, the relay fires under REQ-1 alone whatever the effective presence.
	IgnorePresence bool
	// Presence is the endpoint's stored presence row, for the relay's hold (SPEC-0040 REQ-6): a
	// peer that is effectively `out` is not relayed to until it is back.
	Presence EndpointPresence
}

// RelayPeer resolves the peer behind endpointID: a live endpoint whose transport marker is `a2a`
// and whose agent has a card with a `url` cached. Anything else — an `mcp` endpoint, an unknown,
// revoked or expired one, a peer whose card carries no `url` — is ErrNotFound, so the caller
// treats "not a relay target" and "gone" the same way: no relay, nothing to retry. The URL is read
// from the cached document verbatim; the registration story validated the card when it cached it.
//
// A peer the relay disabled (SPEC-0040 REQ-5, a2a_peer_relay_health) is ErrNotFound here too, so
// the trigger neither claims nor sends for it: nothing is relayed to a disabled peer, and its
// todos stay pending and claimable. A delivered trial (relay_trial.go) or ReenableA2APeerRelay lifts it.
func (s *Store) RelayPeer(ctx context.Context, endpointID string) (RelayPeer, error) {
	return s.relayPeer(ctx, endpointID, false)
}

// RelayPeerForTrial is RelayPeer for the one relay that finds out whether a disabled peer is back.
func (s *Store) RelayPeerForTrial(ctx context.Context, endpointID string) (RelayPeer, error) {
	return s.relayPeer(ctx, endpointID, true)
}

func (s *Store) relayPeer(ctx context.Context, endpointID string, trial bool) (RelayPeer, error) {
	if !isUUID(endpointID) {
		return RelayPeer{}, ErrNotFound
	}
	var p RelayPeer
	err := s.pool.QueryRow(ctx, `
		SELECT ag.id::text,
			COALESCE(ag.runtime_meta->'a2a'->'card'->>'url',
				ag.runtime_meta->'a2a'->'card'->'supportedInterfaces'->0->>'url', ''),
			COALESCE(ag.runtime_meta->'a2a'->'card'->>'protocolVersion',
				ag.runtime_meta->'a2a'->'card'->'supportedInterfaces'->0->>'protocolVersion', ''),
			COALESCE(ag.runtime_meta->'a2a'->'card'->'supportedInterfaces'->0->>'tenant', ''),
			e.default_lease_ttl_seconds,
			e.ignore_presence, `+endpointPresenceColumns+`
		FROM endpoints e JOIN agents ag ON ag.id = e.agent_id
		WHERE e.id = $1 AND e.transport = $2 AND e.state = 'active'
			AND (e.expires_at IS NULL OR e.expires_at > now())
			AND NOT EXISTS (SELECT 1 FROM a2a_peer_relay_health h
				WHERE h.endpoint_id = e.id AND h.disabled_reason IS NOT NULL AND NOT $3::boolean)`,
		endpointID, TransportA2A, trial,
	).Scan(&p.AgentID, &p.URL, &p.ProtocolVersion, &p.Tenant, &p.DefaultLeaseTTLSeconds, &p.IgnorePresence, &p.Presence.Shift,
		&p.Presence.Override, &p.Presence.OverrideUntil, &p.Presence.OverrideSetAt, &p.Presence.OverrideBy,
		&p.Presence.Seen, &p.Presence.ChangedAt, &p.Presence.ChangedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return RelayPeer{}, ErrNotFound
	}
	if err != nil {
		return RelayPeer{}, fmt.Errorf("store: relay peer for endpoint %s: %w", endpointID, err)
	}
	if p.URL == "" {
		// The WHERE matched, so the endpoint is a peer whose cached card has no `url` member.
		return RelayPeer{}, ErrNotFound
	}
	return p, nil
}

// Held reports whether the relay is held for this peer at now (SPEC-0040 REQ-6): its effective
// presence is `out` and its owner has not opted out. A peer that ignores presence is never held.
// The answer is computed from the stored row at the instant asked, the same way the doorbell's
// cache and the transition evaluator compute theirs (presence.Effective); a shift that no longer
// parses is an error, and its caller holds the relay rather than guess the endpoint in.
func (p RelayPeer) Held(now time.Time) (bool, error) {
	if p.IgnorePresence {
		return false, nil
	}
	in, err := p.Presence.Inputs()
	if err != nil {
		return false, fmt.Errorf("store: relay peer presence: %w", err)
	}
	return !presence.IsIn(in, now), nil
}

// RelayPeerAuth opens the peer's auth descriptor for the relay's outbound call: the plaintext
// secret, for the sender about to dial. Like RelayPeer it is a system read with no human to scope
// to. A peer with no descriptor is a zero PeerAuthSecret and no error; an endpoint that is not a
// live peer is ErrNotFound. A descriptor that is not sealed ciphertext is refused
// (ErrSecretNotSealed): nothing in this package writes one.
func (s *Store) RelayPeerAuth(ctx context.Context, endpointID string) (PeerAuthSecret, error) {
	if !isUUID(endpointID) {
		return PeerAuthSecret{}, ErrNotFound
	}
	var stored *string
	var scheme, header, clientID, tokenURL string
	err := s.pool.QueryRow(ctx, `
		SELECT ag.runtime_meta->'a2a'->'auth'->>'secret',
			COALESCE(ag.runtime_meta->'a2a'->'auth'->>'scheme', ''),
			COALESCE(ag.runtime_meta->'a2a'->'auth'->>'header', ''),
			COALESCE(ag.runtime_meta->'a2a'->'auth'->>'client_id', ''),
			COALESCE(ag.runtime_meta->'a2a'->'auth'->>'token_url', '')
		FROM endpoints e JOIN agents ag ON ag.id = e.agent_id
		WHERE e.id = $1 AND e.transport = $2 AND e.state = 'active'
			AND (e.expires_at IS NULL OR e.expires_at > now())`,
		endpointID, TransportA2A,
	).Scan(&stored, &scheme, &header, &clientID, &tokenURL)
	if errors.Is(err, pgx.ErrNoRows) {
		return PeerAuthSecret{}, ErrNotFound
	}
	if err != nil {
		return PeerAuthSecret{}, fmt.Errorf("store: relay peer auth for endpoint %s: %w", endpointID, err)
	}
	if stored == nil || scheme == "" {
		return PeerAuthSecret{}, nil
	}
	if s.secretCipher == nil {
		return PeerAuthSecret{}, ErrSecretCipherRequired
	}
	if !strings.HasPrefix(*stored, sealedSecretPrefix) {
		return PeerAuthSecret{}, ErrSecretNotSealed
	}
	plaintext, err := s.secretCipher.Decrypt(*stored)
	if err != nil {
		return PeerAuthSecret{}, fmt.Errorf("store: open relay peer auth secret: %w", err)
	}
	return PeerAuthSecret{Scheme: scheme, Header: header, Secret: plaintext, ClientID: clientID, TokenURL: tokenURL}, nil
}

// SetRelayCallback records what a relay's message/send produced on its todo (SPEC-0040 REQ-2). An
// empty tokenHash leaves the callback token as it is; an empty taskID leaves the task id. The
// token hash is written before the first dial, so a callback that lands while the peer is still
// answering resolves to the todo; the task id is written once a 2xx carries one. The todo is
// matched by id and endpoint only, never by owner: the peer may answer after the relay's claim
// lapsed, and the task id is a fact about the todo, not about the claim. A quarantined todo is
// never relayed, so neither write touches one.
func (s *Store) SetRelayCallback(ctx context.Context, endpointID, id, tokenHash, taskID string) error {
	if err := endpointScope(endpointID); err != nil {
		return err
	}
	_, err := s.pool.Exec(ctx, `
		UPDATE todos SET
			relay_token_hash = CASE WHEN $3::text = '' THEN relay_token_hash ELSE $3::text END,
			a2a_task_id = CASE WHEN $4::text = '' THEN a2a_task_id ELSE $4::text END,
			relay_deferrals = CASE WHEN $4::text = '' THEN relay_deferrals ELSE 0 END
		WHERE id = $2 AND endpoint_id = $1 AND queue <> 'quarantine'`, endpointID, id, tokenHash, taskID)
	if err != nil {
		return fmt.Errorf("store: set relay callback on todo %s: %w", id, err)
	}
	return nil
}

// RelayTodoByToken resolves a per-relay callback token's hash to its todo (SPEC-0040 REQ-3): the
// callback route's lookup, through the store so it works on any instance and after a restart. An
// unknown hash is ErrNotFound, the same answer for every unknown value; a held (quarantine) todo is
// never relayed, so its hash resolves to nothing here.
func (s *Store) RelayTodoByToken(ctx context.Context, tokenHash string) (Todo, error) {
	t, err := scanTodo(s.pool.QueryRow(ctx, `SELECT `+todoCols+` FROM todos WHERE relay_token_hash = $1 AND queue <> 'quarantine'`, tokenHash))
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, ErrNotFound
	}
	if err != nil {
		return Todo{}, fmt.Errorf("store: relay todo by token: %w", err)
	}
	return t, nil
}
