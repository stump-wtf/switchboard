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

// TestRelayPeerReadsTheV10CardAndOIDCDescriptor covers #679 at the store seam: a peer whose card
// names its work url and wire version only in supportedInterfaces resolves through the FIRST
// interface (the COALESCE in the relay read), and an oidc descriptor opens with its two ends
// intact for the sender's client-credentials exchange.
func TestRelayPeerReadsTheV10CardAndOIDCDescriptor(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	ep := seedEndpoint(t, s, ctx, "relay-v10", "inbox")
	var agentID, ownerHumanID string
	if err := s.pool.QueryRow(ctx, `SELECT e.agent_id::text, ag.owner_human_id FROM endpoints e JOIN agents ag ON ag.id = e.agent_id WHERE e.id = $1`, ep).Scan(&agentID, &ownerHumanID); err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	if _, err := s.SetEndpointTransportForHuman(ctx, ep, ownerHumanID, TransportA2A); err != nil {
		t.Fatalf("transport: %v", err)
	}
	// A 1.0-era card: no top-level url or protocolVersion, both carried per interface. The first
	// entry is the preferred one and names the tenant.
	cache := AgentCardCache{SourceURL: "https://kagent.example/.well-known/agent-card.json", FetchedAt: time.Now()}
	cache.Card, _ = json.Marshal(map[string]any{
		"name": "review_qwen",
		"supportedInterfaces": []map[string]any{
			{"url": "https://kagent.example/agents/kagent/review-qwen", "protocolBinding": "JSONRPC", "protocolVersion": "1.0", "tenant": "kagent/review-qwen"},
			{"url": "https://kagent.example", "protocolBinding": "GRPC", "protocolVersion": "1.0"},
		},
	})
	if err := s.ReplaceAgentCardCache(ctx, agentID, ownerHumanID, cache); err != nil {
		t.Fatalf("card cache: %v", err)
	}
	p, err := s.RelayPeer(ctx, ep)
	if err != nil {
		t.Fatalf("relay peer: %v", err)
	}
	if p.URL != "https://kagent.example/agents/kagent/review-qwen" {
		t.Errorf("url = %q, want the first interface's", p.URL)
	}
	if p.ProtocolVersion != "1.0" {
		t.Errorf("protocol version = %q, want the first interface's", p.ProtocolVersion)
	}
	if p.Tenant != "kagent/review-qwen" {
		t.Errorf("tenant = %q, want the first interface's", p.Tenant)
	}

	// An oidc descriptor opens with its two ends intact: the client id and the token endpoint the
	// sender exchanges the sealed secret at.
	h := mustHuman(t, s, ctx, "pocket|relay-v10-oidc", "Relay V10 OIDC")
	rp := registerParams(h.ID, "relay-v10-oidc")
	rp.Auth = PeerAuthInput{Scheme: PeerAuthSchemeOIDC, Secret: "oidc-client-secret-1", ClientID: "kagent-switchboard", TokenURL: "https://identity.stump.rocks/api/oidc/token"}
	res, err := s.RegisterA2APeer(ctx, rp)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	auth, err := s.RelayPeerAuth(ctx, res.Endpoint.ID)
	if err != nil {
		t.Fatalf("relay peer auth: %v", err)
	}
	if auth.Scheme != PeerAuthSchemeOIDC || auth.Secret != "oidc-client-secret-1" ||
		auth.ClientID != "kagent-switchboard" || auth.TokenURL != "https://identity.stump.rocks/api/oidc/token" {
		t.Fatalf("descriptor = %+v", auth)
	}
}

// A later SetTodoReadyHook cannot silently drop what is already subscribed (#648, from the #654
// review): the first setter stands, a second changes nothing, nil still clears, and Add still
// subscribes beside.
func TestSetTodoReadyHookRefusesASecondSetter(t *testing.T) {
	s, _ := testStore(t)
	first, second, added := &readyRecorder{}, &readyRecorder{}, &readyRecorder{}
	s.SetTodoReadyHook(first.hook)
	s.SetTodoReadyHook(second.hook)
	s.fireReady(Todo{ID: "t-1"}, ReadyCreated)
	if got := first.take(); len(got) != 1 {
		t.Fatalf("the first subscriber heard %v, want the transition", got)
	}
	if second.take() != nil {
		t.Fatal("a second setter replaced the first subscriber")
	}
	s.AddTodoReadyHook(added.hook)
	s.fireReady(Todo{ID: "t-2"}, ReadyCreated)
	if got := added.take(); len(got) != 1 || got[0] != "t-2:created:0" {
		t.Fatalf("added subscriber heard %v", got)
	}
	if got := first.take(); len(got) != 1 {
		t.Fatalf("the first subscriber stopped hearing: %v", got)
	}
	s.SetTodoReadyHook(nil)
	s.fireReady(Todo{ID: "t-3"}, ReadyCreated)
	if len(first.take()) != 0 || len(added.take()) != 0 {
		t.Fatal("a cleared hook still fired")
	}
	s.SetTodoReadyHook(second.hook)
	s.fireReady(Todo{ID: "t-4"}, ReadyCreated)
	if got := second.take(); len(got) != 1 {
		t.Fatalf("after a clear the setter works again: %v", got)
	}
}

// The relay's system reads (SPEC-0040 REQ-2, REQ-3): the peer's descriptor opens without an owner,
// the callback token is stored only as a hash, and that hash resolves back to the todo.
func TestRelayCallbackState(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	h := mustHuman(t, s, ctx, "pocket|relay-cb", "Relay CB")
	res, err := s.RegisterA2APeer(ctx, registerParams(h.ID, "relay-cb"))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	mcp := seedEndpoint(t, s, ctx, "relay-cb-mcp", "inbox")

	auth, err := s.RelayPeerAuth(ctx, res.Endpoint.ID)
	if err != nil || auth.Scheme != PeerAuthSchemeBearer || auth.Secret == "" {
		t.Fatalf("relay peer auth = %+v, %v", auth, err)
	}
	if _, err := s.RelayPeerAuth(ctx, mcp); err != ErrNotFound {
		t.Fatalf("an mcp endpoint opened a descriptor: %v", err)
	}
	if _, err := s.RelayPeerAuth(ctx, "not-a-uuid"); err != ErrNotFound {
		t.Fatalf("a malformed endpoint id: %v", err)
	}

	td := createEventTodoIn(t, s, ctx, res.Endpoint.ID, res.Endpoint.ScopeQueues[0], "relay-cb-1", true, "signed")
	if found, err := s.RelayTodoByToken(ctx, "unknown-hash"); err != ErrNotFound || found.ID != "" {
		t.Fatalf("unknown token = %+v, %v", found, err)
	}
	if err := s.SetRelayCallback(ctx, res.Endpoint.ID, td.ID, "hash-of-token", ""); err != nil {
		t.Fatalf("set token: %v", err)
	}
	if err := s.SetRelayCallback(ctx, res.Endpoint.ID, td.ID, "", "task-9"); err != nil {
		t.Fatalf("set task: %v", err)
	}
	found, err := s.RelayTodoByToken(ctx, "hash-of-token")
	if err != nil || found.ID != td.ID || found.EndpointID != res.Endpoint.ID {
		t.Fatalf("by token = %+v, %v", found.ID, err)
	}
	var storedTask, storedHash string
	if err := s.pool.QueryRow(ctx, `SELECT a2a_task_id, relay_token_hash FROM todos WHERE id = $1`, td.ID).Scan(&storedTask, &storedHash); err != nil {
		t.Fatalf("read: %v", err)
	}
	if storedTask != "task-9" || storedHash != "hash-of-token" {
		t.Fatalf("stored task %q hash %q", storedTask, storedHash)
	}
	// A token belongs to one relay: a second todo cannot claim the same hash.
	other := createEventTodoIn(t, s, ctx, res.Endpoint.ID, res.Endpoint.ScopeQueues[0], "relay-cb-2", true, "signed")
	if err := s.SetRelayCallback(ctx, res.Endpoint.ID, other.ID, "hash-of-token", ""); err == nil {
		t.Fatal("two todos hold one callback token")
	}
	// An unknown todo is not an error and changes nothing.
	if err := s.SetRelayCallback(ctx, res.Endpoint.ID, "11111111-1111-4111-8111-111111111111", "h2", "t2"); err != nil {
		t.Fatalf("unknown todo: %v", err)
	}
}
