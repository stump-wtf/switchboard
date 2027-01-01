package mcp

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stump-wtf/switchboard/internal/store"
)

// fakePeerManager stands in for the operator API's peer paths and records what the verbs asked.
type fakePeerManager struct {
	peers    []Peer
	humanIDs []string
	reg      PeerRegistered
	refresh  PeerRefreshed
	removed  []string // the refs remove_a2a_peer was asked to remove
	err      error
}

func (f *fakePeerManager) RegisterPeer(_ context.Context, humanID string, req PeerRegistration) (PeerRegistered, error) {
	f.humanIDs = append(f.humanIDs, humanID)
	if f.err != nil {
		return PeerRegistered{}, f.err
	}
	f.reg.CardName = "the card's " + req.CardURL
	return f.reg, nil
}

func (f *fakePeerManager) ListPeers(_ context.Context, humanID string) ([]Peer, error) {
	f.humanIDs = append(f.humanIDs, humanID)
	if f.err != nil {
		return nil, f.err
	}
	return f.peers, nil
}

func (f *fakePeerManager) RefreshPeer(_ context.Context, humanID, _ string) (PeerRefreshed, error) {
	f.humanIDs = append(f.humanIDs, humanID)
	return f.refresh, f.err
}

func (f *fakePeerManager) RemovePeer(_ context.Context, humanID, ref string) (PeerRemoved, error) {
	f.humanIDs = append(f.humanIDs, humanID)
	f.removed = append(f.removed, ref)
	if f.err != nil {
		return PeerRemoved{}, f.err
	}
	return PeerRemoved{EndpointID: "ep-1", Slug: ref}, nil
}

var allPeerVerbs = A2APeerVerbs()

func peerSession(t *testing.T, ctx context.Context, verbs []string, pm PeerManager) *sdk.ClientSession {
	t.Helper()
	f := newFakeStore()
	token := vend(t, f, defaultTestSlug, []string{"inbox"}, verbs)
	ts, h := newTestServerHandler(t, f)
	if pm != nil {
		h.SetPeerManager(pm)
	}
	cs, err := connect(t, ctx, ts.URL+"/mcp/"+defaultTestSlug, token)
	if err != nil {
		t.Fatalf("initialize handshake: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// Scenario "Not in the default grant": the peer verbs are in no default verb set, and an
// ungranted one is forbidden with the manager never reached (SPEC-0039 "verbs act only within the
// caller's owner scope"; SPEC-0014 REQ "Agent Tool Surface over MCP").
func TestA2APeerVerbsAreGrantedPerEndpoint(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, v := range A2APeerVerbs() {
		if slices.Contains(AllVerbs(), v) || slices.Contains(DefaultVendVerbs(), v) || !slices.Contains(VerbOrder(), v) {
			t.Errorf("%s: in a default grant or not grantable", v)
		}
	}
	pm := &fakePeerManager{}
	cs := peerSession(t, ctx, []string{"claim_todo"}, pm)
	callErr(t, ctx, cs, "register_a2a_peer", map[string]any{"card_url": "https://p.example/card"}, codeForbidden)
	callErr(t, ctx, cs, "list_a2a_peers", map[string]any{}, codeForbidden)
	callErr(t, ctx, cs, "refresh_a2a_peer", map[string]any{"ref": "ep-1"}, codeForbidden)
	callErr(t, ctx, cs, "remove_a2a_peer", map[string]any{"ref": "ep-1"}, codeForbidden)
	if len(pm.humanIDs) != 0 {
		t.Fatalf("an ungranted peer verb reached the manager: %v", pm.humanIDs)
	}
	// Unwired: a granted verb answers unavailable, never a nil dereference.
	callErr(t, ctx, peerSession(t, ctx, allPeerVerbs, nil), "list_a2a_peers", map[string]any{}, codeUnavailable)
}

// register_a2a_peer is the operator API's registration: the descriptor travels to it, and the
// credential and the secret come back ONCE, in this result.
func TestRegisterA2APeerRevealsSecretsOnce(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pm := &fakePeerManager{reg: PeerRegistered{
		EndpointID: "ep-9", Slug: "kagent", MCPURL: "https://sb.example/mcp/kagent", Token: "sbk_peer_token_1",
		Queues: []string{"inbox"}, Verbs: []string{"claim"}, CardName: "kagent", CardURL: "https://p.example/rpc",
		AuthScheme: "bearer", AuthSecret: "peer-secret-value-2",
	}}
	cs := peerSession(t, ctx, allPeerVerbs, pm)
	var created registerA2APeerOut
	callOK(t, ctx, cs, "register_a2a_peer", map[string]any{
		"card_url": " https://p.example/card ", "queues": []string{"inbox"}, "auth": map[string]any{"scheme": "bearer", "secret": "peer-secret-value-2"},
	}, &created)
	if created.Token != "sbk_peer_token_1" || created.AuthSecret != "peer-secret-value-2" || created.EndpointID != "ep-9" || created.Card.URL != "https://p.example/rpc" {
		t.Fatalf("register = %+v", created)
	}
	// The verbs act on the calling endpoint's OWNER: that is the human the manager was given.
	if len(pm.humanIDs) != 1 {
		t.Fatalf("register reached the manager %d time(s)", len(pm.humanIDs))
	}

	// The oidc scheme's two ends come back in the register result (#679): the client id of the
	// client-credentials grant and the token endpoint it is exchanged at.
	pm.reg = PeerRegistered{
		EndpointID: "ep-10", Slug: "kagent-qwen", MCPURL: "https://sb.example/mcp/kagent-qwen", Token: "sbk_peer_token_2",
		Queues: []string{"qwen"}, Verbs: []string{"claim"}, CardName: "review_qwen", CardURL: "https://kagent.example/rpc",
		AuthScheme: "oidc", AuthSecret: "oidc-secret-value-3",
		ClientID: "kagent-switchboard", TokenURL: "https://identity.stump.rocks/api/oidc/token",
	}
	var oidcCreated registerA2APeerOut
	callOK(t, ctx, cs, "register_a2a_peer", map[string]any{
		"card_url": "https://kagent.example/card", "queues": []string{"qwen"},
		"auth": map[string]any{"scheme": "oidc", "secret": "oidc-secret-value-3", "client_id": "kagent-switchboard", "token_url": "https://identity.stump.rocks/api/oidc/token"},
	}, &oidcCreated)
	if oidcCreated.ClientID != "kagent-switchboard" || oidcCreated.TokenURL != "https://identity.stump.rocks/api/oidc/token" {
		t.Errorf("oidc register = %+v, want the client id and token endpoint", oidcCreated)
	}
	if oidcCreated.AuthScheme != "oidc" || oidcCreated.AuthSecret != "oidc-secret-value-3" {
		t.Errorf("oidc auth = %+v", oidcCreated)
	}
	if oidcCreated.Card.URL != "https://kagent.example/rpc" {
		t.Errorf("oidc card url = %q, want the card's work url", oidcCreated.Card.URL)
	}

	// A refusal comes back as invalid_argument with the API's own safe text; nothing internal leaks.
	pm.err = RefusePeer("card: card url resolves to a private address")
	msg := callErr(t, ctx, cs, "register_a2a_peer", map[string]any{"card_url": "https://10.0.0.5/card"}, codeInvalidArgument)
	if !strings.Contains(msg, "invalid_argument: mcp: peer request refused: card: card url resolves to a private address") {
		t.Errorf("refusal = %q", msg)
	}
	pm.err = errors.New("pg: connection reset by peer secret=xyz")
	msg = callErr(t, ctx, cs, "register_a2a_peer", map[string]any{"card_url": "https://p.example/card"}, codeInternal)
	if strings.Contains(msg, "xyz") {
		t.Errorf("an internal error's text reached the caller: %q", msg)
	}
	pm.err = ErrPeerUnavailable
	callErr(t, ctx, cs, "register_a2a_peer", map[string]any{"card_url": "https://p.example/card"}, codeInvalidArgument)
}

// list_a2a_peers shows enabled and its reason, the card URL, the fetch time and the last refresh
// outcome; never a secret.
func TestListA2APeersShowsHealthAndNeverASecret(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pm := &fakePeerManager{peers: []Peer{
		{EndpointID: "ep-1", Slug: "on", Name: "Up", Enabled: true, CardURL: "https://a.example/card", CardWorkURL: "https://a.example/rpc",
			FetchedAt: "2026-12-01T00:00:00Z", AuthScheme: "oidc",
			ClientID: "kagent-switchboard", TokenURL: "https://identity.stump.rocks/api/oidc/token",
			Queues: []string{"inbox"}, Verbs: []string{"claim"},
			LastRefresh: &PeerRefreshOutcome{At: "2026-12-02T00:00:00Z", Outcome: "ok"}},
		{EndpointID: "ep-2", Slug: "off", Name: "Down", Enabled: false, DisabledReason: "consecutive_failures", CardURL: "https://b.example/card",
			FetchedAt: "2026-12-01T00:00:00Z", AuthScheme: "bearer",
			// SPEC-0040 REQ-5: the relay health rides the listing — a classified word, a status, a run.
			Relay: PeerRelayHealth{LastRelayAt: ptrString("2026-12-03T00:00:00Z"), LastStatus: ptrInt(503), LastError: "5xx",
				ConsecutiveFailures: 10, DisabledAt: ptrString("2026-12-03T00:00:00Z")},
			LastRefresh: &PeerRefreshOutcome{At: "2026-12-03T00:00:00Z", Outcome: "failed", Error: "card url answered status 503"}},
	}}
	var listed listA2APeersOut
	callOK(t, ctx, peerSession(t, ctx, allPeerVerbs, pm), "list_a2a_peers", map[string]any{}, &listed)
	raw := callRaw(t, ctx, peerSession(t, ctx, allPeerVerbs, pm), "list_a2a_peers", map[string]any{})
	if len(listed.Peers) != 2 {
		t.Fatalf("listed %+v", listed)
	}
	on, off := listed.Peers[0], listed.Peers[1]
	if !on.Enabled || on.DisabledReason != "" || on.CardURL != "https://a.example/card" || on.FetchedAt == "" || on.LastRefresh == nil || on.LastRefresh.Outcome != "ok" {
		t.Errorf("enabled peer = %+v", on)
	}
	// An oidc peer's listing carries the descriptor's two ends (#679), the same pair the register
	// result reveals, so an operator can see which client and token endpoint a peer mints from.
	if on.AuthScheme != "oidc" || on.ClientID != "kagent-switchboard" || on.TokenURL != "https://identity.stump.rocks/api/oidc/token" {
		t.Errorf("oidc peer listing = %+v, want the scheme, client id and token endpoint", on)
	}
	if off.Enabled || off.DisabledReason != "consecutive_failures" || off.LastRefresh.Outcome != "failed" || !strings.Contains(off.LastRefresh.Error, "503") {
		t.Errorf("disabled peer = %+v", off)
	}
	if off.Relay.ConsecutiveFailures != 10 || off.Relay.LastError != "5xx" || off.Relay.LastStatus == nil || *off.Relay.LastStatus != 503 ||
		off.Relay.DisabledAt == nil || !strings.Contains(raw, `"consecutive_failures":10`) {
		t.Errorf("the listing does not show the relay health: %+v\n%s", off.Relay, raw)
	}
	if on.Relay.ConsecutiveFailures != 0 || on.Relay.LastRelayAt != nil || on.Relay.LastStatus != nil || on.Relay.LastError != "" || on.Relay.DisabledAt != nil {
		t.Errorf("a peer never relayed to shows relay health: %+v", on.Relay)
	}
	if !strings.Contains(raw, `"relay":{"consecutive_failures":0,"last_relay_at":null,"last_status":null}`) {
		t.Errorf("a peer never relayed to carries last_error or disabled_at: %s", raw)
	}
	for _, secret := range []string{"auth_secret", `"token":`, "peer-secret"} {
		if strings.Contains(raw, secret) {
			t.Errorf("the listing carries %q: %s", secret, raw)
		}
	}
	if !strings.Contains(raw, `"token_url":"https://identity.stump.rocks/api/oidc/token"`) {
		t.Errorf("the oidc peer's token endpoint is missing from the listing: %s", raw)
	}
	if len(pm.humanIDs) != 2 || pm.humanIDs[0] == "" {
		t.Errorf("the listing was not scoped to the caller's owner: %v", pm.humanIDs)
	}
}

// refresh_a2a_peer reports whether the card was replaced and how the refresh went; a failed one
// is a result, not an error, because the old card is kept.
func TestRefreshA2APeerReportsTheOutcome(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pm := &fakePeerManager{refresh: PeerRefreshed{Changed: false, Peer: Peer{
		EndpointID: "ep-1", Slug: "p", Enabled: true, CardWorkURL: "https://old.example/rpc",
		AuthScheme: "oidc", ClientID: "kagent-switchboard", TokenURL: "https://identity.stump.rocks/api/oidc/token",
		LastRefresh: &PeerRefreshOutcome{At: "2026-12-03T00:00:00Z", Outcome: "failed", Error: "card url answered status 503"}}}}
	cs := peerSession(t, ctx, allPeerVerbs, pm)
	var out refreshA2APeerOut
	callOK(t, ctx, cs, "refresh_a2a_peer", map[string]any{"ref": " p "}, &out)
	if out.Changed || !out.Enabled || out.CardWorkURL != "https://old.example/rpc" || out.LastRefresh.Outcome != "failed" {
		t.Fatalf("refresh = %+v", out)
	}
	// The oidc descriptor's two ends ride the refresh too (#679), the same pair the register
	// result reveals and the listing carries.
	if out.ClientID != "kagent-switchboard" || out.TokenURL != "https://identity.stump.rocks/api/oidc/token" {
		t.Errorf("refresh = %+v, want the oidc client id and token endpoint", out)
	}
	callErr(t, ctx, cs, "refresh_a2a_peer", map[string]any{"ref": "  "}, codeInvalidArgument)
	pm.err = RefusePeer("no peer by that name or id belongs to you")
	callErr(t, ctx, cs, "refresh_a2a_peer", map[string]any{"ref": "nope"}, codeInvalidArgument)
	pm.err = errors.New("store: down")
	callErr(t, ctx, cs, "refresh_a2a_peer", map[string]any{"ref": "ep-1"}, codeInternal)

	// A peer with no recorded outcome (this refresh's write lost to a newer card) is an answer
	// without last_refresh, not a panic that takes the session down.
	pm.err = nil
	pm.refresh = PeerRefreshed{Changed: false, Peer: Peer{EndpointID: "ep-1", Slug: "p", Enabled: true, CardWorkURL: "https://new.example/rpc"}}
	var noOutcome refreshA2APeerOut
	callOK(t, ctx, cs, "refresh_a2a_peer", map[string]any{"ref": "p"}, &noOutcome)
	if noOutcome.LastRefresh != nil || noOutcome.CardWorkURL != "https://new.example/rpc" {
		t.Errorf("a refresh with no recorded outcome = %+v", noOutcome)
	}
	if raw := callRaw(t, ctx, cs, "refresh_a2a_peer", map[string]any{"ref": "p"}); strings.Contains(raw, "last_refresh") {
		t.Errorf("an absent outcome was rendered: %s", raw)
	}
}

// remove_a2a_peer deletes within the calling endpoint's owner scope; a ref that resolves to
// nothing (unknown, someone else's, already removed) is not_found, and an empty ref is refused
// before the manager is reached.
func TestRemoveA2APeerActsOnTheOwnerAndReportsNotFound(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pm := &fakePeerManager{}
	cs := peerSession(t, ctx, allPeerVerbs, pm)
	var out removeA2APeerOut
	callOK(t, ctx, cs, "remove_a2a_peer", map[string]any{"ref": " kagent "}, &out)
	if !out.Removed || out.EndpointID != "ep-1" || out.Slug != "kagent" {
		t.Fatalf("remove = %+v", out)
	}
	if len(pm.humanIDs) != 1 || pm.humanIDs[0] == "" {
		t.Fatalf("remove was not scoped to the caller's owner: %v", pm.humanIDs)
	}
	if len(pm.removed) != 1 || pm.removed[0] != "kagent" {
		t.Fatalf("ref reached the manager as %v, want the trimmed ref", pm.removed)
	}
	// An empty ref never reaches the manager.
	callErr(t, ctx, cs, "remove_a2a_peer", map[string]any{"ref": "  "}, codeInvalidArgument)
	if len(pm.removed) != 1 {
		t.Errorf("an empty ref reached the manager: %v", pm.removed)
	}
	// Already gone / not the caller's: the manager's ErrNotFound is codeNotFound, fixed prose.
	pm.err = store.ErrNotFound
	msg := callErr(t, ctx, cs, "remove_a2a_peer", map[string]any{"ref": "nope"}, codeNotFound)
	if !strings.Contains(msg, "no peer by that name or id belongs to you") {
		t.Errorf("not-found message = %q", msg)
	}
	// An internal failure is generic and carries none of its own text.
	pm.err = errors.New("store: connection refused secret=xyz")
	msg = callErr(t, ctx, cs, "remove_a2a_peer", map[string]any{"ref": "ep-1"}, codeInternal)
	if strings.Contains(msg, "xyz") || strings.Contains(msg, "connection refused") {
		t.Errorf("an internal error's text reached the caller: %q", msg)
	}
}

func ptrString(s string) *string { return &s }
func ptrInt(i int) *int          { return &i }
