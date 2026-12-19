package store

// DB-backed tests for the two seams the agent-relay trigger branches at (SPEC-0040 REQ-1): the
// ready hook with more than one subscriber, and the peer read that decides whether an endpoint is
// a relay target.
//
// Governing: ADR-0060 ("One trigger, many wakes", "Transport selection"), SPEC-0040 REQ-1.

import (
	"encoding/json"
	"testing"
	"time"
)

// Both subscribers hear one transition once, under the same sender gate, and clearing removes
// both: the dispatcher and the relay trigger share the seam rather than replacing each other.
func TestAddTodoReadyHookFansOutUnderTheGate(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "ready-fanout", "inbox")
	notify, relayHook := &readyRecorder{}, &readyRecorder{}
	s.SetTodoReadyHook(notify.hook)
	s.AddTodoReadyHook(relayHook.hook)
	defer s.SetTodoReadyHook(nil)

	verified := createEventTodo(t, s, ctx, ep, "rf-1", true, "signed")
	createEventTodo(t, s, ctx, ep, "rf-2", false, "signed")
	for name, rec := range map[string]*readyRecorder{"notify": notify, "relay": relayHook} {
		if got := rec.take(); len(got) != 1 || got[0] != verified.ID+":created:0" {
			t.Fatalf("%s ready fires = %v, want the verified creation only", name, got)
		}
	}
	abandonLease(t, s, ctx, ep, verified.ID)
	if _, err := s.ReapExpired(ctx); err != nil {
		t.Fatalf("reap: %v", err)
	}
	for name, rec := range map[string]*readyRecorder{"notify": notify, "relay": relayHook} {
		if got := rec.take(); len(got) != 1 || got[0] != verified.ID+":requeued:1" {
			t.Fatalf("%s ready fires = %v, want the requeue once", name, got)
		}
	}

	s.SetTodoReadyHook(nil)
	createEventTodo(t, s, ctx, ep, "rf-3", true, "signed")
	if notify.take() != nil || relayHook.take() != nil {
		t.Fatal("a cleared hook still fired")
	}
}

func TestRelayPeer(t *testing.T) {
	s, ctx := testStore(t)
	// A peer: the backing agent's owner is looked up the way the vend path records it.
	var ownerHumanID string
	ep := seedEndpoint(t, s, ctx, "relay-peer", "inbox")
	var agentID string
	if err := s.pool.QueryRow(ctx, `SELECT e.agent_id::text, ag.owner_human_id FROM endpoints e JOIN agents ag ON ag.id = e.agent_id WHERE e.id = $1`, ep).Scan(&agentID, &ownerHumanID); err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	cache := AgentCardCache{SourceURL: "https://a2a.example.com/.well-known/agent-card.json", FetchedAt: time.Now()}

	// Not a peer yet: an mcp endpoint with a card cached is still not a relay target.
	cache.Card, _ = json.Marshal(map[string]string{"name": "peer", "url": "https://a2a.example.com/a2a"})
	if err := s.ReplaceAgentCardCache(ctx, agentID, ownerHumanID, cache); err != nil {
		t.Fatalf("card cache: %v", err)
	}
	if _, err := s.RelayPeer(ctx, ep); err != ErrNotFound {
		t.Fatalf("an mcp endpoint resolved to a peer: %v", err)
	}

	// The marker, without a card url, is not one either.
	if _, err := s.SetEndpointTransportForHuman(ctx, ep, ownerHumanID, TransportA2A); err != nil {
		t.Fatalf("transport: %v", err)
	}
	cache.Card, _ = json.Marshal(map[string]string{"name": "peer"})
	if err := s.ReplaceAgentCardCache(ctx, agentID, ownerHumanID, cache); err != nil {
		t.Fatalf("card cache: %v", err)
	}
	if _, err := s.RelayPeer(ctx, ep); err != ErrNotFound {
		t.Fatalf("a peer whose card has no url resolved: %v", err)
	}

	// A peer: the agent is the peer's id and the card url is the work intake.
	cache.Card, _ = json.Marshal(map[string]string{"name": "peer", "url": "https://a2a.example.com/a2a?api_key=s3cret"})
	if err := s.ReplaceAgentCardCache(ctx, agentID, ownerHumanID, cache); err != nil {
		t.Fatalf("card cache: %v", err)
	}
	p, err := s.RelayPeer(ctx, ep)
	if err != nil || p.AgentID != agentID || p.URL != "https://a2a.example.com/a2a?api_key=s3cret" || p.DefaultLeaseTTLSeconds != nil {
		t.Fatalf("peer = %+v, %v", p, err)
	}

	// Unknown, malformed, and revoked endpoints are all the same answer.
	for _, id := range []string{"00000000-0000-4000-8000-000000000000", "not-a-uuid"} {
		if _, err := s.RelayPeer(ctx, id); err != ErrNotFound {
			t.Fatalf("endpoint %q resolved: %v", id, err)
		}
	}
	if err := s.RevokeEndpoint(ctx, ep, ownerHumanID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := s.RelayPeer(ctx, ep); err != ErrNotFound {
		t.Fatalf("a revoked peer resolved: %v", err)
	}
}
