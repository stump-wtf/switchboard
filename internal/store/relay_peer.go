package store

// The relay's view of a peer endpoint (SPEC-0040 REQ-1). A peer is an endpoint whose transport
// marker is `a2a` (SPEC-0039, migration 0038) backed by an agent whose card is cached on it: the
// card's own `url` is the work intake the relay POSTs to (ADR-0059, "Card URL is the work
// endpoint"). There is no peers table to join, so this is one read of two rows the wake path can
// make between a todo's commit and its relay. It is deliberately NOT owner-scoped: the caller is
// the relay trigger, a system path with no human to scope to, exactly like the sweeps.
//
// Governing: ADR-0060, SPEC-0040 REQ-1 "Trigger and Sender Gate"; SPEC-0039 REQ "Peer Is an
// Endpoint".

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// RelayPeer is what the relay needs about a peer endpoint at fire time: the backing agent (the
// peer's id, since a peer IS an agent plus an endpoint), the card `url` the relay POSTs to, and
// the endpoint's default lease, which the relay's claim takes like any worker's would.
type RelayPeer struct {
	AgentID string
	// URL is the card's `url` member: the work intake. It is handed to the Sender and never logged.
	URL string
	// DefaultLeaseTTLSeconds is the endpoint's default lease, nil when it has none.
	DefaultLeaseTTLSeconds *int
}

// RelayPeer resolves the peer behind endpointID: a live endpoint whose transport marker is `a2a`
// and whose agent has a card with a `url` cached. Anything else — an `mcp` endpoint, an unknown,
// revoked or expired one, a peer whose card carries no `url` — is ErrNotFound, so the caller
// treats "not a relay target" and "gone" the same way: no relay, nothing to retry. The URL is read
// from the cached document verbatim; the registration story validated the card when it cached it.
func (s *Store) RelayPeer(ctx context.Context, endpointID string) (RelayPeer, error) {
	if !isUUID(endpointID) {
		return RelayPeer{}, ErrNotFound
	}
	var p RelayPeer
	err := s.pool.QueryRow(ctx, `
		SELECT ag.id::text, COALESCE(ag.runtime_meta->'a2a'->'card'->>'url', ''), e.default_lease_ttl_seconds
		FROM endpoints e JOIN agents ag ON ag.id = e.agent_id
		WHERE e.id = $1 AND e.transport = $2 AND e.state = 'active'
			AND (e.expires_at IS NULL OR e.expires_at > now())`,
		endpointID, TransportA2A,
	).Scan(&p.AgentID, &p.URL, &p.DefaultLeaseTTLSeconds)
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
