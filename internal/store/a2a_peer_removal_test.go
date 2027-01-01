package store

// A2A peer removal and duplicate-name refusal (issue #701; SPEC-0039 REQ "Peer Removal", REQ
// "Peer Registration"): removing a peer deletes its endpoint, credential, sealed descriptor, card
// cache and backing agent, cascades its todos and webhook routes, and frees its name; registering
// a name one of the human's peers already holds is refused, while the same card URL under
// another name is still a distinct peer. Skipped without SWITCHBOARD_TEST_DATABASE_URL.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// Removing a peer deletes the endpoint and everything keyed to it — credential, descriptor, card,
// todos, webhook routes, relay health — and the backing agent when nothing else refers to it. A
// removed peer cannot be listed, read or authenticated, and its name is free to register again.
func TestRemoveA2APeerDeletesEverythingAndFreesTheName(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	h := mustHuman(t, s, ctx, "pocket|peer-remove-owner", "Peer Remove Owner")

	// An mcp endpoint of the same human owns a webhook routed into the peer.
	agM := mustAgent(t, s, ctx, h.ID, "peer-remove-router")
	epM := mustEndpoint(t, s, ctx, agM.ID, "peer-remove-router-hash")
	res, err := s.RegisterA2APeer(ctx, registerParams(h.ID, "remove-me"))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	ep := res.Endpoint

	wh, err := s.CreateWebhook(ctx, epM.ID, "gitea", "triage", "signed", "peer-remove-tok", "whsec_peer_remove", 5)
	if err != nil {
		t.Fatalf("create webhook: %v", err)
	}
	if err := s.AddWebhookRoute(ctx, wh.ID, ep.ID, h.ID); err != nil {
		t.Fatalf("add route: %v", err)
	}
	if _, _, err := s.CreateTodo(ctx, CreateTodoParams{
		EndpointID: ep.ID, Queue: "inbox", Source: "operator", Kind: "manual",
		Title: "in-flight work", Payload: []byte(`{}`), IdempotencyKey: "remove-me-1",
	}); err != nil {
		t.Fatalf("create todo on peer: %v", err)
	}
	if _, _, err := s.RecordRelayOutcome(ctx, RelayOutcome{EndpointID: ep.ID, ErrorClass: "network"}); err != nil {
		t.Fatalf("record relay outcome: %v", err)
	}

	agentID, err := s.RemoveA2APeer(ctx, ep.ID, h.ID)
	if err != nil {
		t.Fatalf("remove peer: %v", err)
	}
	if agentID != ep.AgentID {
		t.Errorf("removed agent id = %q, want %q", agentID, ep.AgentID)
	}

	if peers, err := s.ListA2APeers(ctx, h.ID); err != nil || len(peers) != 0 {
		t.Errorf("after removal, peers = %+v, %v; want none", peers, err)
	}
	if _, err := s.A2APeerForHuman(ctx, ep.ID, h.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("A2APeerForHuman after removal: err = %v, want ErrNotFound", err)
	}
	if agents, err := s.ListAgents(ctx, h.ID); err != nil || len(agents) != 1 || agents[0].ID == ep.AgentID {
		t.Errorf("agents after removal = %+v, %v; want the peer's backing agent GC'd and the router's kept", agents, err)
	}
	// The stored credential no longer authenticates anything.
	if _, err := s.EndpointByCredHash(ctx, "hash-remove-me"); !errors.Is(err, ErrNotFound) {
		t.Errorf("EndpointByCredHash for the removed peer: err = %v, want ErrNotFound", err)
	}
	if _, err := s.PeerAuthForHuman(ctx, ep.ID, h.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("PeerAuthForHuman after removal: err = %v, want ErrNotFound", err)
	}
	// In-flight todos were erased with the endpoint (ADR-0022).
	if todos, err := s.ListTodos(ctx, ep.ID, []string{"inbox", "deploys"}, "", 10); err != nil || len(todos) != 0 {
		t.Errorf("todos on the removed peer = %+v, %v; want none", todos, err)
	}
	// The webhook route that named the peer cascaded, and delivery no longer resolves it.
	if routes, err := s.ListWebhookRoutes(ctx, wh.ID); err != nil || len(routes) != 0 {
		t.Errorf("webhook routes after removal = %+v, %v; want none", routes, err)
	}
	if targets, err := s.ResolveWebhookTargets(ctx, wh.ID, epM.ID); err != nil || len(targets) != 1 || targets[0] != epM.ID {
		t.Errorf("resolved targets after removal = %v, %v; want only the owner %s", targets, err, epM.ID)
	}
	// The relay health row went with the endpoint: the endpoint is no longer a peer at all.
	if _, err := s.RelayHealthFor(ctx, ep.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("RelayHealthFor after removal: err = %v, want ErrNotFound", err)
	}

	// The name is free again: a rerun of the registration succeeds as a fresh peer.
	again, err := s.RegisterA2APeer(ctx, registerParams(h.ID, "remove-me"))
	if err != nil {
		t.Fatalf("re-register after removal: %v", err)
	}
	if again.Endpoint.ID == ep.ID {
		t.Errorf("re-registered peer reused the removed endpoint id %s", ep.ID)
	}

	// Removing it a second time — and removing it as another human — is ErrNotFound.
	if _, err := s.RemoveA2APeer(ctx, ep.ID, h.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("second removal: err = %v, want ErrNotFound", err)
	}
	other := mustHuman(t, s, ctx, "pocket|peer-remove-other", "Other")
	if _, err := s.RemoveA2APeer(ctx, again.Endpoint.ID, other.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("removal by another human: err = %v, want ErrNotFound", err)
	}
	if _, err := s.RemoveA2APeer(ctx, "not-a-uuid", h.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("malformed id: err = %v, want ErrNotFound", err)
	}
	if peers, err := s.ListA2APeers(ctx, h.ID); err != nil || len(peers) != 1 {
		t.Errorf("the other human's failed removal touched the owner's peer: %+v, %v", peers, err)
	}
}

// A revoked peer can still be removed (that is the retire flow: revoke, then remove), and a
// non-peer endpoint is refused so this method cannot delete a vended worker endpoint.
func TestRemoveA2APeerTakesRevokedPeersAndOnlyPeers(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	h := mustHuman(t, s, ctx, "pocket|peer-remove-revoked", "Peer Remove Revoked")

	res, err := s.RegisterA2APeer(ctx, registerParams(h.ID, "revoked-then-removed"))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := s.RevokeEndpoint(ctx, res.Endpoint.ID, h.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if _, err := s.RemoveA2APeer(ctx, res.Endpoint.ID, h.ID); err != nil {
		t.Fatalf("remove a revoked peer: %v", err)
	}
	if peers, err := s.ListA2APeers(ctx, h.ID); err != nil || len(peers) != 0 {
		t.Errorf("peers after removing the revoked one = %+v, %v", peers, err)
	}

	// A vended (mcp) endpoint is not a peer: RemoveA2APeer refuses and leaves it in place.
	ag := mustAgent(t, s, ctx, h.ID, "plain-worker")
	ep := mustEndpoint(t, s, ctx, ag.ID, "plain-worker-hash")
	if _, err := s.RemoveA2APeer(ctx, ep.ID, h.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("RemoveA2APeer on a non-peer: err = %v, want ErrNotFound", err)
	}
	if cards, err := s.ListEndpointCards(ctx, h.ID); err != nil || len(cards) != 1 || cards[0].ID != ep.ID {
		t.Errorf("a refused peer removal touched the vended endpoint: %+v, %v", cards, err)
	}
}

// A second registration of a name one of the human's peers already holds — case-insensitively,
// revoked or active — is ErrPeerNameTaken and writes nothing. The same card URL under a different
// name is a distinct peer, not a duplicate (SPEC-0039 Concurrency Safety).
func TestRegisterA2APeerRefusesADuplicateNameButNotADuplicateCardURL(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	h := mustHuman(t, s, ctx, "pocket|peer-dup-owner", "Peer Dup Owner")

	if _, err := s.RegisterA2APeer(ctx, registerParams(h.ID, "dup-peer")); err != nil {
		t.Fatalf("first register: %v", err)
	}
	// Case-insensitive: "DUP-PEER" is the same name. Distinct slug/hash so the refusal is
	// demonstrably the name check, not a unique index on something else.
	dup := registerParams(h.ID, "DUP-PEER")
	dup.CredHash, dup.Slug = "hash-dup-upper", "slug-dup-upper"
	if _, err := s.RegisterA2APeer(ctx, dup); !errors.Is(err, ErrPeerNameTaken) {
		t.Fatalf("duplicate name: err = %v, want ErrPeerNameTaken", err)
	}
	if peers, err := s.ListA2APeers(ctx, h.ID); err != nil || len(peers) != 1 {
		t.Fatalf("after the refused duplicate, peers = %+v, %v; want only the first", peers, err)
	}

	// The same card URL (registerParams' fixture URL) under another name is a distinct peer.
	otherName := registerParams(h.ID, "other-name")
	otherName.CredHash, otherName.Slug = "hash-other-name", "slug-other-name"
	if _, err := s.RegisterA2APeer(ctx, otherName); err != nil {
		t.Fatalf("same card URL, different name: %v", err)
	}
	if peers, err := s.ListA2APeers(ctx, h.ID); err != nil || len(peers) != 2 {
		t.Fatalf("peers after a same-URL distinct-name register = %+v, %v; want 2", peers, err)
	}

	// A revoked peer still holds its name until it is removed.
	first, err := s.A2APeerByName(t, ctx, h.ID, "dup-peer")
	if err != nil {
		t.Fatalf("find the first peer: %v", err)
	}
	if err := s.RevokeEndpoint(ctx, first, h.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	afterRevoke := registerParams(h.ID, "dup-peer")
	afterRevoke.CredHash, afterRevoke.Slug = "hash-dup-revoked", "slug-dup-revoked"
	if _, err := s.RegisterA2APeer(ctx, afterRevoke); !errors.Is(err, ErrPeerNameTaken) {
		t.Fatalf("register while the old peer is revoked: err = %v, want ErrPeerNameTaken", err)
	}
	// Removing it frees the name.
	if _, err := s.RemoveA2APeer(ctx, first, h.ID); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, err := s.RegisterA2APeer(ctx, afterRevoke); err != nil {
		t.Fatalf("register after removal freed the name: %v", err)
	}

	// Another human may use the same name: the check is per owner.
	other := mustHuman(t, s, ctx, "pocket|peer-dup-other", "Other")
	if _, err := s.RegisterA2APeer(ctx, registerParams(other.ID, "dup-peer")); err != nil {
		t.Errorf("another human's same-named peer was refused: %v", err)
	}
}

// A2APeerByName is a test-only lookup: the endpoint id of the peer carrying name for owner.
func (s *Store) A2APeerByName(t *testing.T, ctx context.Context, ownerID, name string) (string, error) {
	t.Helper()
	peers, err := s.ListA2APeers(ctx, ownerID)
	if err != nil {
		return "", err
	}
	for _, p := range peers {
		if strings.EqualFold(p.Name, name) {
			return p.EndpointID, nil
		}
	}
	return "", fmt.Errorf("no peer named %q", name)
}

// Concurrent registrations of one name by one human: the advisory lock serializes them, so
// exactly one commits and the other is ErrPeerNameTaken — never two peers answering to one name.
func TestRegisterA2APeerConcurrentSameNameLeavesOnePeer(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	h := mustHuman(t, s, ctx, "pocket|peer-race-owner", "Peer Race Owner")

	const n = 4
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		p := registerParams(h.ID, "raced-peer")
		p.CredHash = fmt.Sprintf("hash-raced-%d", i)
		p.Slug = fmt.Sprintf("slug-raced-%d", i)
		wg.Add(1)
		go func(i int, p RegisterPeerParams) {
			defer wg.Done()
			_, errs[i] = s.RegisterA2APeer(ctx, p)
		}(i, p)
	}
	wg.Wait()

	ok, conflict := 0, 0
	for i, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrPeerNameTaken):
			conflict++
		default:
			t.Errorf("registration %d failed unexpectedly: %v", i, err)
		}
	}
	if ok != 1 || conflict != n-1 {
		t.Fatalf("concurrent same-name registrations: %d succeeded, %d ErrPeerNameTaken; want 1 and %d", ok, conflict, n-1)
	}
	if peers, err := s.ListA2APeers(ctx, h.ID); err != nil || len(peers) != 1 {
		t.Fatalf("peers after the race = %+v, %v; want exactly one", peers, err)
	}
}
