package store

// Tests for the endpoint transport marker (SPEC-0039 REQ "Transport Marker", issue #642): every
// vended endpoint defaults to mcp, the owning human can flip it to a2a and back, another human's
// set is refused without changing anything, an unknown value is refused, a revoked endpoint cannot
// be re-marked, and changing the marker touches no todo pinned to the endpoint.

import (
	"context"
	"errors"
	"testing"
)

// A freshly vended endpoint reads mcp — the column default — through the store's Endpoint struct,
// ListEndpoints, and the live EndpointTransport read alike.
// Governing: SPEC-0039 REQ "Transport Marker" (scenario "Pre-existing endpoints read as mcp").
func TestEndpointTransportDefaultsToMCP(t *testing.T) {
	s, ctx := testStore(t)
	h := mustHuman(t, s, ctx, "pocket|transport-default", "Transport Default")
	ag := mustAgent(t, s, ctx, h.ID, "transport-bot")
	ep := mustEndpoint(t, s, ctx, ag.ID, "transport-hash-default")

	if ep.Transport != TransportMCP {
		t.Fatalf("vended endpoint transport = %q, want %q", ep.Transport, TransportMCP)
	}
	live, err := s.EndpointTransport(ctx, ep.ID)
	if err != nil {
		t.Fatalf("read endpoint transport: %v", err)
	}
	if live != TransportMCP {
		t.Fatalf("EndpointTransport = %q, want %q", live, TransportMCP)
	}
	eps, err := s.ListEndpoints(ctx, ag.ID)
	if err != nil || len(eps) != 1 {
		t.Fatalf("list endpoints: %v (%d)", err, len(eps))
	}
	if eps[0].Transport != TransportMCP {
		t.Fatalf("ListEndpoints transport = %q, want %q", eps[0].Transport, TransportMCP)
	}

	// An unknown id is ErrNotFound, not an empty transport.
	if _, err := s.EndpointTransport(ctx, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown endpoint transport: err = %v, want ErrNotFound", err)
	}
}

// The owning human can flip an endpoint to a2a and back; the write and the read agree, the listing
// sees the change, and a todo pinned to the endpoint is byte-for-byte untouched by the edit.
// Governing: SPEC-0039 REQ "Transport Marker" ("changing it MUST NOT mutate any todo");
// issue #642 scope: owner can change transport on an endpoint they own.
func TestOwnerSetsEndpointTransportAndTodosAreUntouched(t *testing.T) {
	s, ctx := testStore(t)
	h := mustHuman(t, s, ctx, "pocket|transport-owner", "Transport Owner")
	ag := mustAgent(t, s, ctx, h.ID, "transport-owner-bot")
	ep := mustEndpoint(t, s, ctx, ag.ID, "transport-hash-owner")

	// Pin a todo to the endpoint and snapshot its whole row, so any side effect of the edit shows.
	td, _, err := s.CreateTodo(ctx, CreateTodoParams{
		EndpointID: ep.ID, Queue: "q", Title: "pinned work", IdempotencyKey: "transport-todo-1",
	})
	if err != nil {
		t.Fatalf("create todo: %v", err)
	}
	rowBefore := todoRowJSON(t, s, ctx, td.ID)

	stored, err := s.SetEndpointTransportForHuman(ctx, ep.ID, h.ID, TransportA2A)
	if err != nil {
		t.Fatalf("owner sets a2a: %v", err)
	}
	if stored != TransportA2A {
		t.Fatalf("set returned %q, want %q", stored, TransportA2A)
	}
	live, err := s.EndpointTransport(ctx, ep.ID)
	if err != nil || live != TransportA2A {
		t.Fatalf("EndpointTransport after set = %q, %v; want %q", live, err, TransportA2A)
	}
	eps, err := s.ListEndpoints(ctx, ag.ID)
	if err != nil || len(eps) != 1 || eps[0].Transport != TransportA2A {
		t.Fatalf("ListEndpoints after set = %+v, %v", eps, err)
	}
	if rowAfter := todoRowJSON(t, s, ctx, td.ID); rowAfter != rowBefore {
		t.Fatalf("changing transport mutated the endpoint's todo:\n before %s\n  after %s", rowBefore, rowAfter)
	}

	// And back again — the owner's edit is a marker change, not a one-way door.
	stored, err = s.SetEndpointTransportForHuman(ctx, ep.ID, h.ID, TransportMCP)
	if err != nil || stored != TransportMCP {
		t.Fatalf("owner sets mcp: stored=%q err=%v", stored, err)
	}
	if live, err := s.EndpointTransport(ctx, ep.ID); err != nil || live != TransportMCP {
		t.Fatalf("EndpointTransport after reset = %q, %v; want %q", live, err, TransportMCP)
	}
	if rowAfter := todoRowJSON(t, s, ctx, td.ID); rowAfter != rowBefore {
		t.Fatalf("changing transport back mutated the todo:\n before %s\n  after %s", rowBefore, rowAfter)
	}
}

// Setting transport on an endpoint another human owns is refused with ErrNotFound — the same
// answer as an unknown id, so the refusal leaks no existence — and the stored marker is unchanged.
// Governing: issue #642 acceptance criterion 3; ADR-0008, ADR-0022 (ownership in the write).
func TestSetEndpointTransportRefusesNonOwner(t *testing.T) {
	s, ctx := testStore(t)
	owner := mustHuman(t, s, ctx, "pocket|transport-alice", "Alice")
	other := mustHuman(t, s, ctx, "pocket|transport-mallory", "Mallory")
	ag := mustAgent(t, s, ctx, owner.ID, "alices-transport-bot")
	ep := mustEndpoint(t, s, ctx, ag.ID, "transport-hash-alice")

	if _, err := s.SetEndpointTransportForHuman(ctx, ep.ID, other.ID, TransportA2A); !errors.Is(err, ErrNotFound) {
		t.Fatalf("non-owner set: err = %v, want ErrNotFound", err)
	}
	if live, err := s.EndpointTransport(ctx, ep.ID); err != nil || live != TransportMCP {
		t.Fatalf("rejected non-owner set changed the marker: %q, %v", live, err)
	}

	// A missing id answers identically to a cross-owner one.
	if _, err := s.SetEndpointTransportForHuman(ctx, "00000000-0000-0000-0000-000000000000", owner.ID, TransportA2A); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown endpoint set: err = %v, want ErrNotFound", err)
	}

	// An invalid marker is refused before the database, by the owner or anyone, and nothing moves.
	if _, err := s.SetEndpointTransportForHuman(ctx, ep.ID, owner.ID, "grpc"); !errors.Is(err, ErrInvalidTransport) {
		t.Fatalf("invalid transport: err = %v, want ErrInvalidTransport", err)
	}
	if live, err := s.EndpointTransport(ctx, ep.ID); err != nil || live != TransportMCP {
		t.Fatalf("rejected invalid set changed the marker: %q, %v", live, err)
	}
}

// A revoked endpoint cannot be re-marked: its credential is dead, so the marker applies to
// nothing. The owner gets ErrConflict (the shape every other write to a revoked endpoint has), and
// a non-owner still gets ErrNotFound.
func TestSetEndpointTransportRevokedEndpoint(t *testing.T) {
	s, ctx := testStore(t)
	owner := mustHuman(t, s, ctx, "pocket|transport-revoker", "Revoker")
	other := mustHuman(t, s, ctx, "pocket|transport-other", "Other")
	ag := mustAgent(t, s, ctx, owner.ID, "revoker-bot")
	ep := mustEndpoint(t, s, ctx, ag.ID, "transport-hash-revoked")
	if err := s.RevokeEndpoint(ctx, ep.ID, owner.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := s.SetEndpointTransportForHuman(ctx, ep.ID, owner.ID, TransportA2A); !errors.Is(err, ErrConflict) {
		t.Fatalf("owner setting a revoked endpoint: err = %v, want ErrConflict", err)
	}
	if _, err := s.SetEndpointTransportForHuman(ctx, ep.ID, other.ID, TransportA2A); !errors.Is(err, ErrNotFound) {
		t.Fatalf("non-owner setting a revoked endpoint: err = %v, want ErrNotFound", err)
	}
	if live, err := s.EndpointTransport(ctx, ep.ID); err != nil || live != TransportMCP {
		t.Fatalf("revoked endpoint marker changed: %q, %v", live, err)
	}
}

// todoRowJSON snapshots one todo row as Postgres renders it, for before/after comparisons that
// would catch any mutation at all, not just the fields a projection exposes.
func todoRowJSON(t *testing.T, s *Store, ctx context.Context, id string) string {
	t.Helper()
	var row string
	if err := s.pool.QueryRow(ctx, `SELECT row_to_json(t)::text FROM todos t WHERE id = $1`, id).Scan(&row); err != nil {
		t.Fatalf("snapshot todo %s: %v", id, err)
	}
	return row
}
