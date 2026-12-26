package web

// The Peers view and the per-peer page, rendered from the templates with no database: the list
// carries a peer's card fields and its descriptor's scheme but no secret, the register form is
// one POST with the CSRF token, the one-time reveal renders both secrets exactly where it is
// placed and nowhere else on the page, a refusal keeps the typed values, and with no registrar
// wired the form says so. Governing: ADR-0059, SPEC-0039 REQ "Peer Registration", REQ "Peer
// Auth Descriptor".

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/store"
)

func samplePeerCards() []peerCardView {
	return []peerCardView{{
		ID: "ep-1", Slug: "kagent-gateway-ab12", Name: "kagent-gateway", Description: "runs turns",
		State: "active", Queues: []string{"inbox", "deploys"}, WorkHost: "https://peer.example.com",
		CardHost: "https://cards.example.com", Skills: []string{"deploy"}, AuthScheme: "bearer",
		CredentialPrefix: "sbk_peer01", DetailURL: "/peers/ep-1",
	}}
}

func TestPeersPageListsPeersWithoutSecretsAndCarriesTheForm(t *testing.T) {
	h := newTestHandler(t)
	body := renderPage(t, h, "peers", view{
		Title: "Peers", Human: testHuman(), CSRF: "abc123", Shell: shell{Active: "peers", DBConnected: true},
		PeersPage: &peersView{AuthScheme: "none"}, PeerCards: samplePeerCards(),
	})
	for _, want := range []string{
		`href="/peers/ep-1"`, "kagent-gateway", "runs turns", "inbox", "deploys",
		"https://peer.example.com", "sbk_peer01…", "<code>bearer</code>",
		`method="post" action="/peers"`, `name="csrf_token" value="abc123"`,
		`name="card_url"`, `name="auth_secret" type="password"`, `data-sb-nav="a" href="/peers" aria-current="page"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("peers page missing %q", want)
		}
	}
	if strings.Contains(body, "data-sb-peer-reveal") {
		t.Error("a plain GET renders a reveal block")
	}
	empty := renderPage(t, h, "peers", view{Title: "Peers", Human: testHuman(), PeersPage: &peersView{}})
	if !strings.Contains(empty, "data-sb-peers-empty") {
		t.Error("an empty view does not say so")
	}
}

// The reveal — the response to the registering POST — is the one place either secret renders.
func TestPeersPageRevealsBothSecretsOnceOnTheRegisteringResponse(t *testing.T) {
	h := newTestHandler(t)
	body := renderPage(t, h, "peers", view{
		Title: "Peers", Human: testHuman(), Shell: shell{Active: "peers"},
		PeersPage: &peersView{AuthScheme: "bearer", Reveal: &PeerRegistrationResult{
			EndpointID: "ep-9", Slug: "kagent-gateway-cd34", State: "active", Transport: "a2a",
			MCPURL: "https://sb.example.com/mcp/kagent-gateway-cd34", Token: "sbk_token_once",
			Queues: []string{"inbox"}, Verbs: []string{"claim"}, CardName: "kagent-gateway",
			AuthScheme: "bearer", AuthSecret: "descriptor_secret_once",
		}},
		PeerCards: samplePeerCards(),
	})
	if strings.Count(body, "sbk_token_once") != 1 || strings.Count(body, "descriptor_secret_once") != 1 {
		t.Errorf("each secret must render exactly once: token %d, descriptor %d",
			strings.Count(body, "sbk_token_once"), strings.Count(body, "descriptor_secret_once"))
	}
	if strings.Contains(body, `name="auth_secret" value=`) || strings.Contains(body, `action="/peers"`) {
		t.Error("the reveal response still renders the register form, or pre-fills the secret")
	}
	// A peer registered with no descriptor shows no secret block.
	none := renderPage(t, h, "peers", view{Title: "Peers", Human: testHuman(),
		PeersPage: &peersView{Reveal: &PeerRegistrationResult{CardName: "x", AuthScheme: "none", Token: "sbk_t"}}})
	if strings.Contains(none, "Auth descriptor secret") {
		t.Error("a none descriptor renders a secret block")
	}
}

func TestPeersPageRefusalKeepsValuesAndDropsTheSecret(t *testing.T) {
	h := newTestHandler(t)
	body := renderPage(t, h, "peers", view{
		Title: "Peers", Human: testHuman(), PeersPage: &peersView{
			Error: "card: card url resolves to a private address", CardURL: "https://peer.example.com/card",
			Name: "kept", Queues: "inbox, deploys", AuthScheme: "api_key", AuthHeader: "X-API-Key",
		},
	})
	for _, want := range []string{`role="alert" data-sb-peer-error`, "resolves to a private address",
		`value="https://peer.example.com/card"`, `value="kept"`, `value="inbox, deploys"`,
		`value="X-API-Key"`, `value="api_key" checked`} {
		if !strings.Contains(body, want) {
			t.Errorf("refused form missing %q", want)
		}
	}
	if i := strings.Index(body, `name="auth_secret"`); i >= 0 && strings.Contains(body[i:i+120], "value=") {
		t.Error("the secret field carries a value on re-render")
	}
	un := renderPage(t, h, "peers", view{Title: "Peers", Human: testHuman(), PeersPage: &peersView{Unavailable: true}})
	if !strings.Contains(un, "unavailable") || !strings.Contains(un, "disabled") {
		t.Error("with no registrar the form neither says so nor disables its submit")
	}
}

// The register form carries the oidc scheme's two ends and the oidc radio (#679), a refusal
// re-render preserves the selection and the typed values, and the reveal shows the client id and
// the token endpoint beside the one-time secret.
func TestPeersPageCarriesTheOIDCFormFields(t *testing.T) {
	h := newTestHandler(t)
	// The form: the oidc radio and the two oidc inputs render on a plain GET.
	body := renderPage(t, h, "peers", view{
		Title: "Peers", Human: testHuman(), Shell: shell{Active: "peers", DBConnected: true},
		PeersPage: &peersView{AuthScheme: "none"}, PeerCards: samplePeerCards(),
	})
	for _, want := range []string{`name="auth_client_id"`, `name="auth_token_url"`, `value="oidc"`} {
		if !strings.Contains(body, want) {
			t.Errorf("peers page missing %q", want)
		}
	}
	// A refusal re-render preserves the oidc selection and the typed values.
	refused := renderPage(t, h, "peers", view{
		Title: "Peers", Human: testHuman(), PeersPage: &peersView{
			Error: "an oidc descriptor requires a token url", CardURL: "https://peer.example.com/card",
			Name: "kept", Queues: "qwen", AuthScheme: "oidc", AuthClientID: "kagent-switchboard",
			AuthTokenURL: "https://identity.example.com/api/oidc/token",
		},
	})
	for _, want := range []string{`value="oidc" checked`, `value="kagent-switchboard"`, `value="https://identity.example.com/api/oidc/token"`} {
		if !strings.Contains(refused, want) {
			t.Errorf("refused form missing %q", want)
		}
	}
	// The reveal shows the client id and the token endpoint beside the one-time secret.
	reveal := renderPage(t, h, "peers", view{
		Title: "Peers", Human: testHuman(), Shell: shell{Active: "peers"},
		PeersPage: &peersView{AuthScheme: "oidc", Reveal: &PeerRegistrationResult{
			EndpointID: "ep-11", Slug: "kagent-qwen-ef56", State: "active", Transport: "a2a",
			MCPURL: "https://sb.example.com/mcp/kagent-qwen-ef56", Token: "sbk_token_oidc",
			Queues: []string{"qwen"}, Verbs: []string{"claim"}, CardName: "review_qwen",
			AuthScheme: "oidc", AuthSecret: "oidc-secret-once",
			ClientID: "kagent-switchboard", TokenURL: "https://identity.example.com/api/oidc/token",
		}},
		PeerCards: samplePeerCards(),
	})
	for _, want := range []string{"kagent-switchboard", "https://identity.example.com/api/oidc/token", "oidc-secret-once"} {
		if !strings.Contains(reveal, want) {
			t.Errorf("the reveal is missing %q", want)
		}
	}
}

func TestPeerPageRendersTheStub(t *testing.T) {
	h := newTestHandler(t)
	cards := samplePeerCards()
	cards[0].AuthHeader = "X-API-Key"
	body := renderPage(t, h, "peer", view{
		Title: "Peer", Human: testHuman(), Shell: shell{Active: "peers"},
		PeerDetail: &peerDetail{Peer: cards[0], Verbs: []string{"claim", "complete"}, Transport: "a2a",
			WorkURL: "https://peer.example.com/a2a/jsonrpc", FetchedHost: "https://cards.example.com",
			FetchedURL:    "https://cards.example.com/.well-known/agent-card.json",
			SecurityNames: []string{"bearer"}},
	})
	for _, want := range []string{`data-sb-peer-detail="ep-1"`, "kagent-gateway", "sbk_peer01…", "X-API-Key",
		"https://peer.example.com/a2a/jsonrpc", "https://cards.example.com/.well-known/agent-card.json", "<code>bearer</code>", "claim", `href="/peers"`} {
		if !strings.Contains(body, want) {
			t.Errorf("peer page missing %q", want)
		}
	}
}

// A stored peer projects onto the card view: the card's name wins, hosts replace URLs (a query is
// where a token hides), and a peer with no descriptor reads as scheme none.
func TestPeerCardFromProjectsHostsAndSchemeOnly(t *testing.T) {
	raw := json.RawMessage(`{"name":"card-name","description":"d","url":"https://work.example.com/rpc?token=zzz","skills":[{"id":"s1"}]}`)
	v := peerCardFrom(store.A2APeer{AgentID: "ag", Name: "agent-name", EndpointID: "ep", Slug: "sl",
		Card: raw, SourceURL: "https://src.example.com/card?q=secret", ScopeQueues: []string{"inbox"}})
	if v.Name != "card-name" || v.WorkHost != "https://work.example.com" || v.CardHost != "https://src.example.com" {
		t.Errorf("projection = %+v, want the card's name and hosts with no path or query", v)
	}
	if v.AuthScheme != "none" || v.DetailURL != "/peers/ep" || len(v.Skills) != 1 {
		t.Errorf("projection = %+v", v)
	}
	broken := peerCardFrom(store.A2APeer{Name: "agent-name", Card: json.RawMessage(`{}`)})
	if broken.Name != "agent-name" {
		t.Errorf("a card that no longer projects degrades to the agent name, got %q", broken.Name)
	}
}

// A registrar that cannot store a descriptor (no secret encryption key on the instance) is a 503
// with the reason, not an "internal error"; any other registrar failure stays a bare 500 that
// echoes none of the form. Neither reaches the store, and neither is a refusal re-render.
func TestPeersRegisterUnavailableIsA503(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		status int
	}{
		"no key":         {ErrPeerUnavailable, http.StatusServiceUnavailable},
		"internal":       {errors.New("store: register peer agent: boom"), http.StatusInternalServerError},
		"wrapped no key": {fmt.Errorf("register: %w", ErrPeerUnavailable), http.StatusServiceUnavailable},
	} {
		h := newTestHandler(t)
		h.SetPeerRegistrar(func(context.Context, string, PeerRegistrationRequest) (PeerRegistrationResult, error) {
			return PeerRegistrationResult{}, tc.err
		})
		form := url.Values{"card_url": {"https://peer.example.com/card"}, "auth_scheme": {"bearer"}, "auth_secret": {"descriptor_secret_once"}}
		req := httptest.NewRequest(http.MethodPost, "/peers", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.RegisterPeer(rec, req)
		if rec.Code != tc.status {
			t.Errorf("%s: %d, want %d (%s)", name, rec.Code, tc.status, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "descriptor_secret_once") || strings.Contains(rec.Body.String(), "peer.example.com") {
			t.Errorf("%s: the error response echoes the form", name)
		}
	}
}

// SPEC-0040 REQ-5: the board's listing shows a peer's relay health in one line — the run of
// failures, the last relay's class or status, never a URL — and the relay's disable outranks the
// provisional reason a card that no longer projects would derive.
func TestPeerCardFromShowsRelayHealthAndItsDisableOutranksTheCards(t *testing.T) {
	at := time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC)
	status := 503
	relay := store.RelayHealth{LastRelayAt: &at, LastStatus: &status, LastError: "5xx", ConsecutiveFailures: 10,
		DisabledReason: store.PeerDisabledConsecutiveFailures, DisabledAt: &at}
	v := peerCardFrom(store.A2APeer{Name: "agent-name", EndpointID: "ep", State: "active", Card: json.RawMessage(`{}`), Relay: relay})
	if v.Enabled || v.DisabledReason != "consecutive_failures" {
		t.Fatalf("a peer the relay disabled with an unusable card = enabled %v reason %q", v.Enabled, v.DisabledReason)
	}
	if want := "last relay 2026-12-19T20:00:00Z failed (5xx, status 503), 10 in a row failed"; v.Relay != want {
		t.Fatalf("relay line = %q, want %q", v.Relay, want)
	}
	if got := peerRelayText(store.RelayHealth{LastRelayAt: &at, LastError: "timeout", ConsecutiveFailures: 3}); got != "last relay 2026-12-19T20:00:00Z failed (timeout), 3 in a row failed" {
		t.Fatalf("a network failure = %q", got)
	}
	if got := peerRelayText(store.RelayHealth{LastRelayAt: &at}); got != "last relay 2026-12-19T20:00:00Z delivered" {
		t.Fatalf("a delivered relay = %q", got)
	}
	if peerRelayText(store.RelayHealth{}) != "" {
		t.Fatal("a peer never relayed to shows a relay line")
	}
	// Without the relay's disable the card's provisional reason stands.
	v = peerCardFrom(store.A2APeer{Name: "agent-name", EndpointID: "ep", State: "active", Card: json.RawMessage(`{}`)})
	if v.Enabled || v.DisabledReason != "card has no usable work url" || v.Relay != "" {
		t.Fatalf("an unusable card alone = enabled %v reason %q relay %q", v.Enabled, v.DisabledReason, v.Relay)
	}
}
