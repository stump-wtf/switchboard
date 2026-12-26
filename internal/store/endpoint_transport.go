package store

// Endpoint Transport Marker
//
// How an endpoint is woken: an `mcp` endpoint rings the Channels doorbell (SPEC-0011); an `a2a`
// endpoint is an external A2A peer relayed to over its card URL (SPEC-0039 / SPEC-0040). The marker
// is owner intent, not runtime state — a peer may hold a credential and never connect, and an mcp
// endpoint may have no session attached — so it lives in its own column (migration 0038), never
// derived from whether a session exists.
//
// Two access paths, one per principal, in the same shape as the endpoint default lease:
//
//   - EndpointTransport reads the live marker by endpoint id alone. The wake path reads it when a
//     todo commits, so it must see the current value, not a value copied at vend time.
//   - SetEndpointTransportForHuman binds ownership in the same UPDATE, for the human API and the
//     peer-management surface that land in later stories (#643 onward). Another human's endpoint
//     is ErrNotFound, exactly like one that does not exist; one the caller owns but has revoked is
//     ErrConflict, the same answer every other write to a revoked endpoint gets.
//
// Changing the marker mutates no todo: todos carry endpoint_id, not a copy of the transport, and
// nothing here reads or rewrites them. Registration sets `a2a` inside its own vend transaction;
// this file exposes only the read and the owner-scoped edit.
//
// Governing: ADR-0059 (external A2A agents register by agent card), SPEC-0039 REQ "Transport
// Marker"; ADR-0008 (the endpoint is the vended capability), ADR-0022 (the endpoint's human is the
// authorization principal).
//
// @joestump-agent 12/19/2026 - Added with migration 0038 for stump.wtf/switchboard#642.

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// The two wake paths an endpoint's transport marker can select (SPEC-0039 REQ "Transport Marker").
// The column defaults to TransportMCP: every endpoint vended before A2A peers is an MCP endpoint.
const (
	TransportMCP = "mcp"
	TransportA2A = "a2a"
)

// ErrInvalidTransport is returned when a transport edit names a value outside the two wake paths.
// The database CHECK (endpoints_transport_check) is the backstop; this refusal names the condition
// before anything is written.
var ErrInvalidTransport = errors.New("store: transport must be mcp or a2a")

// EndpointTransport returns an endpoint's live transport marker. It is keyed by the endpoint id
// alone because its readers — the wake path at todo commit, and the peer surfaces to come — resolve
// the endpoint first and need the current marker, not one captured at vend time. An unknown id is
// ErrNotFound.
func (s *Store) EndpointTransport(ctx context.Context, endpointID string) (string, error) {
	var transport string
	err := s.pool.QueryRow(ctx,
		`SELECT transport FROM endpoints WHERE id = $1`, endpointID,
	).Scan(&transport)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: endpoint transport: %w", err)
	}
	return transport, nil
}

// SetEndpointTransportForHuman sets the transport marker of an ACTIVE endpoint the human owns, with
// the ownership predicate in the UPDATE itself, and returns the stored value. An unknown value is
// ErrInvalidTransport and changes nothing; an endpoint the human does not own, or that does not
// exist, is ErrNotFound; one they own that is revoked is ErrConflict, which the human API answers
// 409 like every other write to a revoked endpoint. The edit changes how todos pinned to the
// endpoint are woken from the next commit on; it mutates no existing todo.
func (s *Store) SetEndpointTransportForHuman(ctx context.Context, endpointID, ownerHumanID, transport string) (string, error) {
	if transport != TransportMCP && transport != TransportA2A {
		return "", ErrInvalidTransport
	}
	var stored string
	err := s.pool.QueryRow(ctx, `
		UPDATE endpoints SET transport = $3
		WHERE id = $1 AND state = 'active'
		  AND agent_id IN (SELECT id FROM agents WHERE owner_human_id = $2)
		RETURNING transport`, endpointID, ownerHumanID, transport,
	).Scan(&stored)
	if err == nil {
		return stored, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("store: set endpoint transport for human: %w", err)
	}
	// Nothing updated: tell "yours, but revoked" apart from "not yours or not there", under the same
	// ownership predicate, so a probe of another human's endpoint learns nothing.
	var state string
	err = s.pool.QueryRow(ctx, `
		SELECT e.state FROM endpoints e JOIN agents ag ON ag.id = e.agent_id
		WHERE e.id = $1 AND ag.owner_human_id = $2`, endpointID, ownerHumanID,
	).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: set endpoint transport for human: %w", err)
	}
	return "", ErrConflict
}
