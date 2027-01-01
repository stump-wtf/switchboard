// A2A peer registration on the operator API (issue #643): a public, well-formed card creates one
// agent and one a2a endpoint with the descriptor sealed; a card that does not parse, a private
// target, and a rejected descriptor each fail with their class and leave no row; the descriptor's
// secret appears in the one response that stored it, in no other response, and in no log line.
// Through the real router, the real OAuth guard and PostgreSQL; skipped without
// SWITCHBOARD_TEST_DATABASE_URL. Governing: ADR-0059, SPEC-0039 REQ "Peer Registration", REQ "Peer
// Auth Descriptor".
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/store"
)

// peerHost is the public name every well-formed test card lives on, and the host a private
// registration rebinds it to.
const (
	peerHost        = "peer.example.com"
	privatePeerHost = "private.peer.example.com"
	publicPeerIP    = "93.184.216.34"
)

// peerResolver answers the public card host with a public address and the private one with a
// loopback address, so the SSRF refusal is driven without real DNS.
type peerResolver struct{}

func (peerResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	switch host {
	case peerHost:
		return []net.IPAddr{{IP: net.ParseIP(publicPeerIP)}}, nil
	case privatePeerHost:
		return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
	}
	return nil, errors.New("lookup " + host + ": no such host")
}

// peerRig is the production router over PostgreSQL with the card fetch's dial seam pointed at a
// local listener and its log captured.
type peerRig struct {
	r      chi.Router
	st     *store.Store
	ctx    context.Context
	owner  store.Human
	bearer string
	log    *bytes.Buffer
	// hits counts card GETs and records the Authorization header the fetch carried.
	hits  int
	authz string
	srv   *httptest.Server
}

// cardJSON is a well-formed card whose work url is on the same public host.
func cardJSON() string {
	return `{"name":"kagent-gateway","description":"runs turns","url":"https://` + peerHost + `/a2a/jsonrpc",` +
		`"version":"1.0","protocolVersion":"0.3","capabilities":{"streaming":true},` +
		`"skills":[{"id":"deploy","name":"Deploy","tags":["k8s"]}],` +
		`"securitySchemes":{"bearer":{"type":"http","scheme":"bearer"}}}`
}

// newPeerRig starts a local card server answering with handler and builds the router around it.
func newPeerRig(t *testing.T, mutate func(*routerDeps), handler http.HandlerFunc) *peerRig {
	t.Helper()
	g := &peerRig{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.hits++
		g.authz = r.Header.Get("Authorization")
		if handler != nil {
			handler(w, r)
			return
		}
		http.Error(w, "x", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	logBuf := &bytes.Buffer{}
	g.log, g.srv = logBuf, srv
	mutate = compose(mutate, func(d *routerDeps) {
		d.log = slog.New(slog.NewTextHandler(logBuf, nil))
		d.peerGuard = push.New(push.WithAllowHTTP(true), push.WithResolver(peerResolver{}))
		d.peerFetch = &a2a.CardFetcher{
			Validator: push.New(push.WithAllowHTTP(true), push.WithResolver(peerResolver{})),
			Connect: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var dl net.Dialer
				return dl.DialContext(ctx, network, strings.TrimPrefix(srv.URL, "http://"))
			},
		}
	})
	g.r, g.st, g.ctx, _, _ = newDBRouterFullDeps(t, mutate)
	g.owner, _ = mintSession(t, g.st, g.ctx, "test|peer-owner", "Owner", "o@example.com")
	g.bearer = mintOperatorBearer(t, g.st, g.ctx, g.owner.ID, "cid-peer-owner")
	return g
}

func compose(a, b func(*routerDeps)) func(*routerDeps) {
	if a == nil {
		return b
	}
	return func(d *routerDeps) { a(d); b(d) }
}

type peerReg struct {
	Agent struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"agent"`
	Endpoint struct {
		ID        string   `json:"id"`
		Slug      string   `json:"slug"`
		Transport string   `json:"transport"`
		Queues    []string `json:"queues"`
		Verbs     []string `json:"verbs"`
		Token     string   `json:"token"`
		State     string   `json:"state"`
	} `json:"endpoint"`
	Card struct {
		Name            string   `json:"name"`
		URL             string   `json:"url"`
		ProtocolVersion string   `json:"protocol_version"`
		Skills          []string `json:"-"`
		SecuritySchemes []string `json:"security_schemes"`
		Capabilities    struct {
			Streaming bool `json:"streaming"`
		} `json:"capabilities"`
	} `json:"card"`
	AuthScheme string `json:"auth_scheme"`
	AuthSecret string `json:"auth_secret"`
	ClientID   string `json:"client_id"`
	TokenURL   string `json:"token_url"`
	Class      string `json:"class"`
	Code       string `json:"code"`
	Error      string `json:"error"`
	// ExistingPeerID and ExistingPeerSlug ride the 409 duplicate-name answer so a rerun can
	// reconcile with the peer that already holds the name.
	ExistingPeerID   string `json:"existing_peer_id"`
	ExistingPeerSlug string `json:"existing_peer_slug"`
}

const goodCardBody = `{"card_url":"http://` + peerHost + `/.well-known/agent-card.json",` +
	`"queues":["inbox","deploys"],"auth":{"scheme":"bearer","secret":"peer-secret-token-7f3a"}}`

// Recording the card GET: status and Authorization header.
// record serves the well-formed card. The rig records the Authorization header of every fetch.
func record(w http.ResponseWriter, _ *http.Request) {
	_, _ = io.WriteString(w, cardJSON())
}

// A public, well-formed card creates exactly one agent and one endpoint with transport a2a, in the
// owner's endpoint grants, with the granted queues; the fetch carried the descriptor; the card and
// a SEALED descriptor sit on the agent.
func TestAPIRegisterPeerCreatesAgentAndEndpoint(t *testing.T) {
	g := newPeerRig(t, nil, record)
	rec := apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, goodCardBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	var got peerReg
	decodePeer(t, rec.Body.Bytes(), &got)

	agents, err := g.st.ListAgents(g.ctx, g.owner.ID)
	if err != nil || len(agents) != 1 || agents[0].ID != got.Agent.ID {
		t.Fatalf("agents = %v %v, want exactly the registered one %s", agents, err, got.Agent.ID)
	}
	if got.Agent.Name != "kagent-gateway" || got.Card.Name != "kagent-gateway" {
		t.Errorf("agent/card name = %q / %q, want the card's", got.Agent.Name, got.Card.Name)
	}
	cards, err := g.st.ListEndpointCards(g.ctx, g.owner.ID)
	if err != nil || len(cards) != 1 || cards[0].ID != got.Endpoint.ID {
		t.Fatalf("owner's endpoints = %v %v, want exactly the peer's %s", cards, err, got.Endpoint.ID)
	}
	if tr, err := g.st.EndpointTransport(g.ctx, got.Endpoint.ID); err != nil || tr != store.TransportA2A {
		t.Errorf("transport = %q %v, want a2a", tr, err)
	}
	if got.Endpoint.Transport != "a2a" || got.Endpoint.State != "active" ||
		strings.Join(got.Endpoint.Queues, ",") != "inbox,deploys" || got.Endpoint.Token == "" {
		t.Errorf("endpoint = %+v, want a2a, active, granted queues, a one-time token", got.Endpoint)
	}
	if got.Card.URL != "https://peer.example.com/a2a/jsonrpc" || !got.Card.Capabilities.Streaming ||
		strings.Join(got.Card.SecuritySchemes, ",") != "bearer" {
		t.Errorf("card projection = %+v", got.Card)
	}
	if g.hits != 1 || g.authz != "Bearer peer-secret-token-7f3a" {
		t.Errorf("card fetch ran %d time(s) with Authorization %q, want once with the descriptor", g.hits, g.authz)
	}
	cache, err := g.st.GetAgentCardCache(g.ctx, got.Agent.ID, g.owner.ID)
	if err != nil || cache.SourceURL == "" || cache.Auth == nil {
		t.Fatalf("card cache = %+v %v, want card, source url and descriptor", cache, err)
	}
	if !strings.HasPrefix(cache.Auth.Secret, "enc:v1:") {
		t.Errorf("descriptor secret is stored as %q, want sealed ciphertext", cache.Auth.Secret)
	}
	opened, err := g.st.PeerAuthForHuman(g.ctx, got.Endpoint.ID, g.owner.ID)
	if err != nil || opened.Secret != "peer-secret-token-7f3a" || opened.Scheme != "bearer" {
		t.Errorf("opened descriptor = %+v %v, want the bearer secret", opened, err)
	}
	if _, err := a2a.ProjectPeerCard(cache.Card); err != nil {
		t.Errorf("cached card does not project: %v", err)
	}
}

// TestAPIRegisterPeerWithOIDC covers the oidc scheme end to end at the API (#679): a peer whose
// card names its wire version only in supportedInterfaces registers with an oidc descriptor, the
// card fetch carries the bearer minted from the client-credentials exchange, the registration
// response reveals the scheme and both of the oidc ends, and the sealed descriptor round-trips
// through the store with its client id and token endpoint intact.
func TestAPIRegisterPeerWithOIDC(t *testing.T) {
	// The rig's single server answers both the token exchange (POST /token) and the card GET, so
	// the oidc exchange — a plain dial to the descriptor's token URL — lands here too.
	g := newPeerRig(t, nil, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			if ct := r.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
				t.Errorf("token endpoint content-type = %q", ct)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_token":"tok-oidc-1","token_type":"Bearer","expires_in":3600}`)
			return
		}
		_, _ = io.WriteString(w, `{"name":"review_qwen","description":"reviews PRs",
			"supportedInterfaces":[
				{"url":"https://`+peerHost+`/agents/kagent/review-qwen","protocolBinding":"JSONRPC","protocolVersion":"1.0","tenant":"kagent/review-qwen"},
				{"url":"https://`+peerHost+`","protocolBinding":"GRPC","protocolVersion":"1.0"}],
			"capabilities":{"streaming":true,"pushNotifications":true}}`)
	})
	body := `{"card_url":"http://` + peerHost + `/.well-known/agent-card.json","queues":["qwen"],` +
		`"auth":{"scheme":"oidc","secret":"oidc-secret-1","client_id":"kagent-switchboard","token_url":"` + g.srv.URL + `/token"}}`
	rec := apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	var got peerReg
	decodePeer(t, rec.Body.Bytes(), &got)

	if got.AuthScheme != "oidc" {
		t.Errorf("auth_scheme = %q, want oidc", got.AuthScheme)
	}
	if got.ClientID != "kagent-switchboard" {
		t.Errorf("client_id = %q, want kagent-switchboard", got.ClientID)
	}
	if got.TokenURL != g.srv.URL+"/token" {
		t.Errorf("token_url = %q, want %q", got.TokenURL, g.srv.URL+"/token")
	}
	if got.AuthSecret != "oidc-secret-1" {
		t.Errorf("auth_secret = %q, want the one-time reveal", got.AuthSecret)
	}
	// The card names its wire version only in supportedInterfaces; the projection reads it from
	// the first interface and reports it on the card.
	if got.Card.ProtocolVersion != "1.0" {
		t.Errorf("card.protocol_version = %q, want 1.0", got.Card.ProtocolVersion)
	}
	if got.Card.URL != "https://"+peerHost+"/agents/kagent/review-qwen" {
		t.Errorf("card.url = %q, want the first interface's", got.Card.URL)
	}
	// The card fetch carried the bearer minted from the client-credentials exchange.
	if g.authz != "Bearer tok-oidc-1" {
		t.Errorf("card fetch Authorization = %q, want the exchanged bearer", g.authz)
	}
	// The sealed descriptor round-trips through the store with both oidc ends intact.
	opened, err := g.st.PeerAuthForHuman(g.ctx, got.Endpoint.ID, g.owner.ID)
	if err != nil {
		t.Fatalf("open descriptor: %v", err)
	}
	if opened.Scheme != "oidc" || opened.Secret != "oidc-secret-1" ||
		opened.ClientID != "kagent-switchboard" || opened.TokenURL != g.srv.URL+"/token" {
		t.Errorf("opened descriptor = %+v", opened)
	}
}

// The descriptor's secret is in the registration response and nowhere else: no later read of the
// peer returns it, and no log line carries it or the card URL. Neither does the endpoint's token.
func TestAPIRegisterPeerSecretIsShownOnceAndNeverLogged(t *testing.T) {
	g := newPeerRig(t, nil, record)
	rec := apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, goodCardBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	var got peerReg
	decodePeer(t, rec.Body.Bytes(), &got)
	const secret = "peer-secret-token-7f3a"
	if got.AuthSecret != secret || got.AuthScheme != "bearer" {
		t.Fatalf("registration response = auth %q %q, want the scheme and the secret revealed once", got.AuthScheme, got.AuthSecret)
	}

	for name, path := range map[string]string{
		"list": "/api/v1/peers", "detail": "/api/v1/peers/" + got.Endpoint.ID,
		"by slug": "/api/v1/peers/" + got.Endpoint.Slug, "endpoints": "/api/v1/endpoints", "agents": "/api/v1/agents",
	} {
		r := apiCall(t, g.r, http.MethodGet, path, g.bearer, "")
		if r.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", name, path, r.Code, r.Body.String())
		}
		for _, leak := range []string{secret, got.Endpoint.Token} {
			if strings.Contains(r.Body.String(), leak) {
				t.Errorf("%s response carries a secret", name)
			}
		}
		if r := apiCall(t, g.r, http.MethodGet, "/api/v1/peers", g.bearer, ""); strings.Contains(r.Body.String(), "peer-secret") {
			t.Errorf("list echoes a fragment of the secret")
		}
	}

	// The log: grepped for the secret, the endpoint token, and the card URL.
	if !strings.Contains(g.log.String(), "api peer registered") {
		t.Fatalf("registration was not logged; captured:\n%s", g.log.String())
	}
	for _, leak := range []string{secret, got.Endpoint.Token, "agent-card.json", peerHost} {
		if strings.Contains(g.log.String(), leak) {
			t.Errorf("captured log carries %q:\n%s", leak, g.log.String())
		}
	}
}

// A card that does not parse, a private target, and a card whose work url is private are each
// refused with their class's reason and leave no agent, endpoint or card behind.
func TestAPIRegisterPeerRefusesBadCardsAndLeavesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		status int
		handle http.HandlerFunc
		reason string
		want   string
		// noDial: the guard must refuse before any connection is opened.
		noDial bool
	}{
		"not json": {
			body:   `{"card_url":"http://` + peerHost + `/card"}`,
			status: http.StatusOK, handle: func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<html>not a card</html>") },
			reason: "document is not a JSON object", want: "invalid",
		},
		"json without name": {
			body:   `{"card_url":"http://` + peerHost + `/card"}`,
			status: http.StatusOK, handle: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"url":"https://peer.example.com/rpc"}`)
			},
			reason: "missing required name", want: "invalid",
		},
		"two json values": {
			body:   `{"card_url":"http://` + peerHost + `/card"}`,
			status: http.StatusOK, handle: func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, cardJSON()+" {}") },
			reason: "after top-level value", want: "invalid",
		},
		"oversized": {
			body:   `{"card_url":"http://` + peerHost + `/card"}`,
			status: http.StatusOK, handle: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"name":"x","url":"https://peer.example.com/","pad":"`+strings.Repeat("a", a2a.MaxCardBytes)+`"}`)
			},
			reason: "card is over 1 MiB", want: "invalid",
		},
		"private address": {
			body: `{"card_url":"http://` + privatePeerHost + `/card"}`,
			// never dialed: the guard refuses first
			reason: "resolves to a loopback address", want: "refused", noDial: true,
		},
		"private work url": {
			body:   `{"card_url":"http://` + peerHost + `/card"}`,
			status: http.StatusOK, handle: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"name":"x","url":"https://private.peer.example.com/rpc"}`)
			},
			reason: "resolves to a loopback address", want: "refused",
		},
		"unreachable": {
			body:   `{"card_url":"http://` + peerHost + `/card"}`,
			status: http.StatusNotFound, handle: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "gone", http.StatusNotFound) },
			reason: "answered status 404", want: "unreachable",
		},
		"redirect": {
			body:   `{"card_url":"http://` + peerHost + `/card"}`,
			status: http.StatusFound, handle: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "/elsewhere")
				w.WriteHeader(http.StatusFound)
			},
			reason: "answered a redirect", want: "unreachable",
		},
		"auth rejected": {
			body:   `{"card_url":"http://` + peerHost + `/card","auth":{"scheme":"api_key","header":"X-API-Key","secret":"k-9"}}`,
			status: http.StatusForbidden, handle: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", http.StatusForbidden) },
			reason: "rejected the auth descriptor", want: "auth_rejected",
		},
	} {
		t.Run(name, func(t *testing.T) {
			g := newPeerRig(t, nil, tc.handle)
			body := tc.body
			if body == "" {
				body = goodCardBody
			}
			rec := apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("register: %d %s, want 400", rec.Code, rec.Body.String())
			}
			var got peerReg
			decodePeer(t, rec.Body.Bytes(), &got)
			if got.Code != "invalid_argument" || !strings.Contains(got.Error, tc.reason) || got.Class != tc.want {
				t.Errorf("error = %q %q, want invalid_argument naming %q", got.Code, got.Error, tc.reason)
			}
			assertNoPeerRows(t, g)
			if tc.noDial && g.hits != 0 {
				t.Errorf("a refused card URL was dialed %d time(s)", g.hits)
			}
		})
	}
}

func assertNoPeerRows(t *testing.T, g *peerRig) {
	t.Helper()
	if agents, err := g.st.ListAgents(g.ctx, g.owner.ID); err != nil || len(agents) != 0 {
		t.Errorf("a refused registration left %d agent(s): %v", len(agents), err)
	}
	if cards, err := g.st.ListEndpointCards(g.ctx, g.owner.ID); err != nil || len(cards) != 0 {
		t.Errorf("a refused registration left %d endpoint(s): %v", len(cards), err)
	}
	if peers, err := g.st.ListA2APeers(g.ctx, g.owner.ID); err != nil || len(peers) != 0 {
		t.Errorf("a refused registration left %d peer(s): %v", len(peers), err)
	}
}

// The sentinels behind the classes: a caller telling the four apart gets four distinct answers.
func TestPeerCardFetchSentinels(t *testing.T) {
	cases := map[string]struct {
		url    string
		handle http.HandlerFunc
		auth   a2a.PeerAuth
		want   error
	}{
		"invalid":     {url: "http://" + peerHost + "/c", handle: func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{}`) }, want: a2a.ErrPeerCardInvalid},
		"refused":     {url: "http://" + privatePeerHost + "/c", want: a2a.ErrPeerCardRefused},
		"unreachable": {url: "http://" + peerHost + "/c", handle: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "x", http.StatusBadGateway) }, want: a2a.ErrPeerCardUnreachable},
		"auth": {
			url: "http://" + peerHost + "/c", want: a2a.ErrPeerAuthRejected,
			auth:   a2a.PeerAuth{Scheme: a2a.PeerAuthBearer, Secret: "tok-secret-1"},
			handle: func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "x", http.StatusUnauthorized) },
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			g := newPeerRig(t, nil, tc.handle)
			f := &a2a.CardFetcher{Validator: push.New(push.WithAllowHTTP(true), push.WithResolver(peerResolver{}))}
			// reuse the rig's dial seam
			f.Connect = func(ctx context.Context, network, _ string) (net.Conn, error) {
				var dl net.Dialer
				return dl.DialContext(ctx, network, strings.TrimPrefix(g.srv.URL, "http://"))
			}
			_, err := f.Fetch(g.ctx, tc.url, tc.auth)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Fetch error = %v, want the sentinel %v", err, tc.want)
			}
			for _, other := range []error{a2a.ErrPeerCardInvalid, a2a.ErrPeerCardRefused, a2a.ErrPeerCardUnreachable, a2a.ErrPeerAuthRejected} {
				if other != tc.want && errors.Is(err, other) {
					t.Errorf("error also matches %v", other)
				}
			}
			if strings.Contains(err.Error(), peerHost) || strings.Contains(err.Error(), tc.auth.Secret) && tc.auth.Secret != "" {
				t.Errorf("error text leaks the host or the secret: %v", err)
			}
		})
	}
}

// Input validation on the register route: unknown fields, a bad descriptor and a body over the
// cap are refused before any fetch or write.
func TestAPIRegisterPeerInputValidation(t *testing.T) {
	g := newPeerRig(t, nil, record)
	for name, body := range map[string]string{
		"unknown field":  `{"card_url":"x","nope":1}`,
		"no card url":    `{}`,
		"bad scheme":     `{"card_url":"http://` + peerHost + `/c","auth":{"scheme":"basic","secret":"s"}}`,
		"empty secret":   `{"card_url":"http://` + peerHost + `/c","auth":{"scheme":"bearer"}}`,
		"none w/ secret": `{"card_url":"http://` + peerHost + `/c","auth":{"scheme":"none","secret":"s"}}`,
		"crlf secret":    `{"card_url":"http://` + peerHost + `/c","auth":{"scheme":"bearer","secret":"a\r\nb"}}`,
		"bad api header": `{"card_url":"http://` + peerHost + `/c","auth":{"scheme":"api_key","header":"X: Y","secret":"s"}}`,
	} {
		rec := apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, rec.Code, rec.Body.String())
		}
	}
	big := `{"card_url":"http://` + peerHost + `/c","name":"` + strings.Repeat("n", 70<<10) + `"}`
	rec := apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, big)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: %d, want 413", rec.Code)
	}
	if g.hits != 0 {
		t.Errorf("a refused body reached the card server %d time(s)", g.hits)
	}
	assertNoPeerRows(t, g)
	// Anonymous: the operator guard.
	if rec := apiCall(t, g.r, http.MethodPost, "/api/v1/peers", "", goodCardBody); rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous register: %d, want 401", rec.Code)
	}
}

// The register route draws from the per-human write bucket: a frozen clock makes the burst
// deterministic — exactly the burst passes, every later call is a 429 with Retry-After.
func TestAPIRegisterPeerIsRateLimitedPerHuman(t *testing.T) {
	const burst = 3
	frozen := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rl := newRateLimiter(5, burst)
	rl.SetClock(func() time.Time { return frozen })
	g := newPeerRig(t, func(d *routerDeps) { d.writeRL = rl }, record)
	for i := 0; i < burst+2; i++ {
		// A distinct name per call: the same name twice in one human's live peers is a 409 by
		// design (SPEC-0039 REQ "Peer Registration"), which would mask the 429 being tested.
		body := fmt.Sprintf(`{"name":"rl-peer-%d",`, i) + strings.TrimPrefix(goodCardBody, "{")
		rec := apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, body)
		if i < burst {
			if rec.Code != http.StatusCreated {
				t.Fatalf("register %d: %d %s", i, rec.Code, rec.Body.String())
			}
			continue
		}
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("register %d: %d %v, want 429 with Retry-After", i, rec.Code, rec.Header())
		}
	}
}

// Another operator's peer is not found, on the API and in the store.
func TestAPIPeersAreScopedToTheirOwner(t *testing.T) {
	g := newPeerRig(t, nil, record)
	rec := apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, goodCardBody)
	var got peerReg
	decodePeer(t, rec.Body.Bytes(), &got)
	other, _ := mintSession(t, g.st, g.ctx, "test|peer-other", "Other", "o@example.com")
	otherBearer := mintOperatorBearer(t, g.st, g.ctx, other.ID, "cid-peer-other")
	if r := apiCall(t, g.r, http.MethodGet, "/api/v1/peers", otherBearer, ""); strings.Contains(r.Body.String(), got.Endpoint.ID) {
		t.Errorf("another operator lists the peer: %s", r.Body.String())
	}
	if r := apiCall(t, g.r, http.MethodGet, "/api/v1/peers/"+got.Endpoint.ID, otherBearer, ""); r.Code != http.StatusNotFound {
		t.Errorf("another operator reads the peer: %d", r.Code)
	}
	if _, err := g.st.PeerAuthForHuman(g.ctx, got.Endpoint.ID, other.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("another operator opens the descriptor: %v", err)
	}
	// Removal is owner-scoped the same way, and leaves the peer untouched for its owner.
	if r := apiCall(t, g.r, http.MethodDelete, "/api/v1/peers/"+got.Endpoint.ID, otherBearer, ""); r.Code != http.StatusNotFound {
		t.Errorf("another operator removes the peer: %d", r.Code)
	}
	if peers, err := g.st.ListA2APeers(g.ctx, g.owner.ID); err != nil || len(peers) != 1 {
		t.Errorf("the failed removal touched the owner's peer: %+v, %v", peers, err)
	}
}

// DELETE /api/v1/peers/{ref}: the credential, descriptor and card go with the row, the todo and
// webhook route cascades leave nothing for the relay or routing rules to reach, a rerun is 404,
// the rate limit is the write bucket's, and no log line ever carries a card URL or a secret.
// Governing: SPEC-0039 REQ "Peer Removal".
func TestAPIRemovePeerDeletesThePeerAndEverythingKeyedToIt(t *testing.T) {
	g := newPeerRig(t, nil, record)
	rec := apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, goodCardBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register: %d %s", rec.Code, rec.Body.String())
	}
	var got peerReg
	decodePeer(t, rec.Body.Bytes(), &got)

	// One todo pinned to the peer's endpoint: removal erases it (ADR-0022).
	if _, _, err := g.st.CreateTodo(g.ctx, store.CreateTodoParams{
		EndpointID: got.Endpoint.ID, Queue: "inbox", Source: "operator", Kind: "manual",
		Title: "in-flight", Payload: []byte(`{}`), IdempotencyKey: "remove-api-1",
	}); err != nil {
		t.Fatalf("create todo on the peer: %v", err)
	}

	rec = apiCall(t, g.r, http.MethodDelete, "/api/v1/peers/"+got.Endpoint.ID, g.bearer, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body.String())
	}
	var removed struct {
		EndpointID string `json:"endpoint_id"`
		Slug       string `json:"slug"`
		Removed    bool   `json:"removed"`
	}
	decodePeer(t, rec.Body.Bytes(), &removed)
	if !removed.Removed || removed.EndpointID != got.Endpoint.ID || removed.Slug != got.Endpoint.Slug {
		t.Fatalf("remove = %+v", removed)
	}

	if peers, err := g.st.ListA2APeers(g.ctx, g.owner.ID); err != nil || len(peers) != 0 {
		t.Errorf("after removal, peers = %+v, %v", peers, err)
	}
	if _, err := g.st.EndpointByCredHash(g.ctx, cred.Hash(got.Endpoint.Token)); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the removed peer's credential still resolves: %v", err)
	}
	if _, err := g.st.PeerAuthForHuman(g.ctx, got.Endpoint.ID, g.owner.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the removed peer's descriptor still opens: %v", err)
	}
	if todos, err := g.st.ListTodos(g.ctx, got.Endpoint.ID, []string{"inbox"}, "", 10); err != nil || len(todos) != 0 {
		t.Errorf("todos after removal = %+v, %v", todos, err)
	}
	// By slug too, and a rerun (unknown to the owner now) is the same 404 as a foreign peer.
	if r := apiCall(t, g.r, http.MethodDelete, "/api/v1/peers/"+got.Endpoint.Slug, g.bearer, ""); r.Code != http.StatusNotFound {
		t.Errorf("removing the removed peer: %d %s, want 404", r.Code, r.Body.String())
	}
	if r := apiCall(t, g.r, http.MethodDelete, "/api/v1/peers/whatever", g.bearer, ""); r.Code != http.StatusNotFound ||
		!strings.Contains(r.Body.String(), "no peer by that name or id belongs to you") {
		t.Errorf("removing an unknown ref: %d %s", r.Code, r.Body.String())
	}
	if r := apiCall(t, g.r, http.MethodDelete, "/api/v1/peers/"+got.Endpoint.ID, "", ""); r.Code != http.StatusUnauthorized {
		t.Errorf("anonymous remove: %d, want 401", r.Code)
	}

	// The write bucket: removal draws from the same per-human bucket the other writes do.
	rl := newRateLimiter(5, 1)
	rl.SetClock(func() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) })
	g2 := newPeerRig(t, func(d *routerDeps) { d.writeRL = rl }, record)
	regRec := apiCall(t, g2.r, http.MethodPost, "/api/v1/peers", g2.bearer, goodCardBody)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register (rate limit rig): %d %s", regRec.Code, regRec.Body.String())
	}
	var again peerReg
	decodePeer(t, regRec.Body.Bytes(), &again)
	r := apiCall(t, g2.r, http.MethodDelete, "/api/v1/peers/"+again.Endpoint.ID, g2.bearer, "")
	if r.Code != http.StatusTooManyRequests || r.Header().Get("Retry-After") == "" {
		t.Errorf("a write-bucket removal: %d %v, want 429 with Retry-After", r.Code, r.Header())
	}

	// Ids only, on every line: never the card URL, never a secret.
	if log := g.log.String(); strings.Contains(log, peerHost) || strings.Contains(log, "/.well-known") ||
		strings.Contains(log, "peer-secret-token-7f3a") || strings.Contains(log, got.Endpoint.Token) {
		t.Errorf("the removal logged a URL or a secret:\n%s", log)
	}
}

// Registering a name one of the caller's peers already holds is a 409 that names the existing
// peer, not a second peer; the same card URL under another name is still a distinct registration.
// Governing: SPEC-0039 REQ "Peer Registration".
func TestAPIRegisterPeerRefusesADuplicateName(t *testing.T) {
	g := newPeerRig(t, nil, record)
	rec := apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, goodCardBody)
	var first peerReg
	decodePeer(t, rec.Body.Bytes(), &first)

	// The card names kagent-gateway; goodCardBody carries no name, so the same body re-registered
	// resolves to the same name — the rerun-safety case the issue is about.
	rec = apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, goodCardBody)
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate-name register: %d %s, want 409", rec.Code, rec.Body.String())
	}
	var got peerReg
	decodePeer(t, rec.Body.Bytes(), &got)
	if got.Code != "conflict" || !strings.Contains(got.Error, "already registered") ||
		got.ExistingPeerID != first.Endpoint.ID || got.ExistingPeerSlug != first.Endpoint.Slug {
		t.Fatalf("conflict = %+v, want the existing peer's handles", got)
	}
	if peers, err := g.st.ListA2APeers(g.ctx, g.owner.ID); err != nil || len(peers) != 1 {
		t.Fatalf("after the refusal, peers = %+v, %v; want only the first", peers, err)
	}

	// Case-insensitive, and named explicitly.
	rec = apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer,
		`{"name":"KAGENT-GATEWAY",`+strings.TrimPrefix(goodCardBody, "{"))
	if rec.Code != http.StatusConflict {
		t.Fatalf("case-variant duplicate: %d %s, want 409", rec.Code, rec.Body.String())
	}

	// The same card URL under a different name is a distinct peer, not a duplicate.
	rec = apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer,
		`{"name":"same-card-other-name",`+strings.TrimPrefix(goodCardBody, "{"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("same card URL, different name: %d %s, want 201", rec.Code, rec.Body.String())
	}
	var second peerReg
	decodePeer(t, rec.Body.Bytes(), &second)
	if second.Endpoint.ID == first.Endpoint.ID {
		t.Errorf("the same card URL under another name reused the first peer's endpoint")
	}
	if peers, err := g.st.ListA2APeers(g.ctx, g.owner.ID); err != nil || len(peers) != 2 {
		t.Errorf("peers = %+v, %v; want 2 distinct registrations", peers, err)
	}

	// Removing the first peer frees its name; the rerun then succeeds as a fresh registration.
	if r := apiCall(t, g.r, http.MethodDelete, "/api/v1/peers/"+first.Endpoint.ID, g.bearer, ""); r.Code != http.StatusOK {
		t.Fatalf("remove: %d %s", r.Code, r.Body.String())
	}
	if r := apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, goodCardBody); r.Code != http.StatusCreated {
		t.Errorf("register after removal freed the name: %d %s", r.Code, r.Body.String())
	}
}

func decodePeer(t *testing.T, body []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(body, v); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
}

// peerForm posts the register form as a session, with or without a CSRF token.
func peerForm(r chi.Router, as string, form url.Values, withCSRF bool) *httptest.ResponseRecorder {
	if !withCSRF {
		form.Del("csrf_token")
	}
	req := httptest.NewRequest(http.MethodPost, "/peers", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: as})
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}

// The board's Peers view: the register form mints through the same path and renders the one-time
// reveal (both secrets, once); a reload of the view and the peer's page carry neither; a refused
// card re-renders the form with its message and preserves the non-secret values; another
// operator's session sees none of it; the POST needs the CSRF token and caps the body at 64 KiB.
func TestPeersViewRegistersRevealsOnceAndIsOwnerScoped(t *testing.T) {
	g := newPeerRig(t, nil, record)
	aliceHuman, alice := mintSession(t, g.st, g.ctx, "test|peers-alice", "Alice", "a@example.com")
	_, bob := mintSession(t, g.st, g.ctx, "test|peers-bob", "Bob", "b@example.com")
	const secret = "peer-secret-token-7f3a"

	page := getAs(t, g.r, alice, "/peers")
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `action="/peers"`) {
		t.Fatalf("GET /peers: %d", page.Code)
	}
	csrf := scrapeCSRF(t, page.Body.String())
	good := url.Values{"csrf_token": {csrf}, "card_url": {"http://" + peerHost + "/card"}, "queues": {"inbox, deploys"},
		"auth_scheme": {"bearer"}, "auth_secret": {secret}}
	res := peerForm(g.r, alice, good, true)
	if res.Code != http.StatusCreated {
		t.Fatalf("POST /peers: %d %s", res.Code, res.Body.String())
	}
	if body := res.Body.String(); !strings.Contains(body, secret) || !strings.Contains(body, "data-sb-peer-reveal") ||
		!strings.Contains(body, "kagent-gateway") {
		t.Errorf("the registering response does not render the one-time reveal: %.400s", body)
	}

	peers, err := g.st.ListA2APeers(g.ctx, aliceHuman.ID)
	if err != nil || len(peers) != 1 {
		t.Fatalf("the form did not register exactly one peer for the session human: %v %v", peers, err)
	}
	id := peers[0].EndpointID

	for name, rec := range map[string]*httptest.ResponseRecorder{
		"view after": getAs(t, g.r, alice, "/peers"),
		"peer page":  getAs(t, g.r, alice, "/peers/"+id),
		"bob's view": getAs(t, g.r, bob, "/peers"),
		"bob's page": getAs(t, g.r, bob, "/peers/"+id),
	} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Errorf("%s carries the descriptor secret", name)
		}
	}
	if rec := getAs(t, g.r, alice, "/peers/"+id); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "kagent-gateway") {
		t.Errorf("the owner's peer page: %d", rec.Code)
	}
	if rec := getAs(t, g.r, bob, "/peers"); strings.Contains(rec.Body.String(), "kagent-gateway") {
		t.Errorf("another operator's Peers view lists the peer")
	}
	if rec := getAs(t, g.r, bob, "/peers/"+id); rec.Code != http.StatusNotFound {
		t.Errorf("another operator's peer page: %d, want 404", rec.Code)
	}
	if strings.Contains(g.log.String(), secret) || strings.Contains(g.log.String(), "/card") {
		t.Errorf("the captured log carries a secret or a URL:\n%s", g.log.String())
	}

	// A refused card re-renders the form with the message and the entered non-secret values.
	bad := url.Values{"csrf_token": {csrf}, "card_url": {"http://" + privatePeerHost + "/card"}, "name": {"kept-name"},
		"auth_scheme": {"bearer"}, "auth_secret": {secret}}
	rec := peerForm(g.r, alice, bad, true)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "resolves to a loopback address") {
		t.Fatalf("refused form: %d %.300s", rec.Code, rec.Body.String())
	}
	for _, kept := range []string{`value="kept-name"`, "private.peer.example.com/card", `value="bearer" checked`} {
		if !strings.Contains(rec.Body.String(), kept) {
			t.Errorf("refused form lost %s", kept)
		}
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Errorf("refused form echoes the secret")
	}

	// Without the CSRF token the group refuses before the form is read; over the cap it is 413.
	if rec := peerForm(g.r, alice, good, false); rec.Code < 400 {
		t.Errorf("a POST without the CSRF token was accepted: %d", rec.Code)
	}
	big := url.Values{"csrf_token": {csrf}, "card_url": {"http://" + peerHost + "/card"}, "name": {strings.Repeat("n", 70<<10)}}
	if rec := peerForm(g.r, alice, big, true); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized form: %d, want 413", rec.Code)
	}
}

// A card whose name and description carry markup, and a typed name carrying markup, render
// escaped on the reveal, the view and the peer's page.
func TestPeersViewEscapesPeerSuppliedText(t *testing.T) {
	g := newPeerRig(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"name":"<script>alert(1)</script>","description":"<img src=x onerror=alert(2)>","url":"https://`+peerHost+`/rpc"}`)
	})
	aliceHuman, alice := mintSession(t, g.st, g.ctx, "test|peers-esc", "Alice", "a@example.com")
	csrf := scrapeCSRF(t, getAs(t, g.r, alice, "/peers").Body.String())
	form := url.Values{"csrf_token": {csrf}, "card_url": {"http://" + peerHost + "/card"}, "name": {"<b>peer</b>"}}
	res := peerForm(g.r, alice, form, true)
	peers, err := g.st.ListA2APeers(g.ctx, aliceHuman.ID)
	if err != nil || len(peers) != 1 {
		t.Fatalf("register: %d %s %v", res.Code, res.Body.String(), err)
	}
	pages := map[string]string{"reveal": res.Body.String()}
	for name, r := range map[string]*httptest.ResponseRecorder{
		"view": getAs(t, g.r, alice, "/peers"),
		"page": getAs(t, g.r, alice, "/peers/"+peers[0].EndpointID),
	} {
		pages[name] = r.Body.String()
	}
	for name, body := range pages {
		for _, raw := range []string{"<script>alert(1)", "<img src=x", "<b>peer</b>"} {
			if strings.Contains(body, raw) {
				t.Errorf("%s renders peer-supplied markup unescaped: %s", name, raw)
			}
		}
	}
}

// peerListed is the listing's health and card-provenance fields.
type peerListed struct {
	EndpointID     string  `json:"endpoint_id"`
	Enabled        bool    `json:"enabled"`
	DisabledReason *string `json:"disabled_reason"`
	CardURL        string  `json:"card_url"`
	FetchedAt      *string `json:"fetched_at"`
	LastRefresh    *struct {
		At      string `json:"at"`
		Outcome string `json:"outcome"`
		Error   string `json:"error"`
	} `json:"last_refresh"`
	Card struct {
		URL string `json:"url"`
	} `json:"card"`
	AuthSecret any `json:"auth_secret"`
}

// SPEC-0039 REQ "Card Cache and Refresh": refresh_a2a_peer's API twin re-fetches the card through
// the guarded fetch, so a moved work url is picked up; the listing shows the fetch time and the
// outcome; a failed refresh answers with the OLD card and the recorded failure; nothing secret.
func TestAPIRefreshPeerPicksUpAMovedCardAndRecordsFailures(t *testing.T) {
	moved := false
	failing := false
	g := newPeerRig(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		switch {
		case failing:
			http.Error(w, "x", http.StatusServiceUnavailable)
		case moved:
			_, _ = io.WriteString(w, strings.ReplaceAll(cardJSON(), peerHost+"/a2a/jsonrpc", peerHost+"/moved/jsonrpc"))
		default:
			record(w, nil)
		}
	})
	var got peerReg
	decodePeer(t, apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, goodCardBody).Body.Bytes(), &got)
	ep := got.Endpoint.ID

	listed := func() peerListed {
		var out []peerListed
		decodePeer(t, apiCall(t, g.r, http.MethodGet, "/api/v1/peers", g.bearer, "").Body.Bytes(), &out)
		if len(out) != 1 {
			t.Fatalf("listed %d peers, want 1", len(out))
		}
		return out[0]
	}
	before := listed()
	if !before.Enabled || before.DisabledReason != nil || before.CardURL == "" || before.FetchedAt == nil || before.LastRefresh != nil {
		t.Fatalf("a fresh peer lists as %+v", before)
	}

	// Refresh: the card's url moved upstream and is picked up.
	moved = true
	var refreshed peerListed
	decodePeer(t, apiCall(t, g.r, http.MethodPost, "/api/v1/peers/"+ep+"/refresh", g.bearer, "").Body.Bytes(), &refreshed)
	if refreshed.Card.URL != "https://"+peerHost+"/moved/jsonrpc" || refreshed.LastRefresh == nil || refreshed.LastRefresh.Outcome != "ok" {
		t.Fatalf("refresh = %+v", refreshed)
	}
	// By slug too, like GET.
	if r := apiCall(t, g.r, http.MethodPost, "/api/v1/peers/"+got.Endpoint.Slug+"/refresh", g.bearer, ""); r.Code != http.StatusOK {
		t.Errorf("refresh by slug %q: %d %s", got.Endpoint.Slug, r.Code, r.Body.String())
	}
	// The write bucket refills at 5/s: give the test's own POSTs room, like a human would have.
	time.Sleep(time.Second)

	// A failed refresh keeps the old card and records the failure; the peer keeps serving.
	failing = true
	var failed peerListed
	rec := apiCall(t, g.r, http.MethodPost, "/api/v1/peers/"+ep+"/refresh", g.bearer, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("failed-refresh POST: %d %s\nlog: %s", rec.Code, rec.Body.String(), g.log.String())
	}
	decodePeer(t, rec.Body.Bytes(), &failed)
	if rec.Code != http.StatusOK || failed.Card.URL != "https://"+peerHost+"/moved/jsonrpc" || !failed.Enabled {
		t.Errorf("a failed refresh: %d %+v", rec.Code, failed)
	}
	if failed.LastRefresh == nil || failed.LastRefresh.Outcome != "failed" || !strings.Contains(failed.LastRefresh.Error, "503") {
		t.Errorf("the failure was not recorded: %+v", failed.LastRefresh)
	}
	if after := listed(); after.LastRefresh.Outcome != "failed" || after.Card.URL != "https://"+peerHost+"/moved/jsonrpc" {
		t.Errorf("the listing after a failed refresh = %+v", after)
	}

	// No secret anywhere on a read surface, and the fetch's refusal text never carries the URL.
	for _, body := range []string{rec.Body.String()} {
		if strings.Contains(body, "peer-secret-token-7f3a") || strings.Contains(body, got.Endpoint.Token) {
			t.Errorf("a read surface carries a secret: %s", body)
		}
	}

	// Another operator's refresh is the same 404 as an unknown peer.
	other, _ := mintSession(t, g.st, g.ctx, "test|peer-other", "Other", "o@example.com")
	otherBearer := mintOperatorBearer(t, g.st, g.ctx, other.ID, "cid-peer-other")
	if r := apiCall(t, g.r, http.MethodPost, "/api/v1/peers/"+ep+"/refresh", otherBearer, ""); r.Code != http.StatusNotFound {
		t.Errorf("another operator refreshes the peer: %d", r.Code)
	}
	if g.hits < 2 {
		t.Errorf("the card server saw %d fetches; the refreshes never went through the guard", g.hits)
	}
	// The refresh dials with the stored descriptor: the secret reaches the card server (the rig
	// records the Authorization header of every fetch) and no log line.
	if !strings.Contains(g.authz, "peer-secret-token-7f3a") {
		t.Errorf("the refresh did not carry the stored descriptor: %q", g.authz)
	}
	if log := g.log.String(); strings.Contains(log, "peer-secret-token-7f3a") || strings.Contains(log, got.Endpoint.Token) ||
		strings.Contains(log, "/card") {
		t.Errorf("the log carries a secret or a card URL across register and refresh:\n%s", log)
	}
}

// SPEC-0039 REQ "Peer Health and Visibility": a peer whose cached card no longer projects lists
// enabled = false with a reason, and the secret is never on the listing.
func TestAPIListPeersShowsDisabledReasonAndNoSecret(t *testing.T) {
	g := newPeerRig(t, nil, record)
	var got peerReg
	decodePeer(t, apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, goodCardBody).Body.Bytes(), &got)
	// A card with no work url cannot be relayed to: it is still the human's endpoint, but disabled.
	if err := g.st.StoreA2APeerCard(g.ctx, got.Endpoint.ID, store.AgentCardCache{
		Card: json.RawMessage(`{"name":"kagent-gateway"}`), SourceURL: "http://" + peerHost + "/card",
		FetchedAt: time.Now().Add(time.Hour).UTC(),
	}); err != nil {
		t.Fatalf("store a card without a url: %v", err)
	}
	body := apiCall(t, g.r, http.MethodGet, "/api/v1/peers", g.bearer, "").Body.String()
	var out []peerListed
	decodePeer(t, []byte(body), &out)
	if len(out) != 1 || out[0].Enabled || out[0].DisabledReason == nil || *out[0].DisabledReason != "card_invalid" {
		t.Fatalf("a peer with an unusable card lists as %s", body)
	}
	if strings.Contains(body, "peer-secret-token-7f3a") || strings.Contains(body, got.Endpoint.Token) {
		t.Errorf("the listing carries a secret: %s", body)
	}
	one := apiCall(t, g.r, http.MethodGet, "/api/v1/peers/"+got.Endpoint.ID, g.bearer, "").Body.String()
	if !strings.Contains(one, `"enabled":false`) || !strings.Contains(one, `"card_invalid"`) {
		t.Errorf("GET one peer = %s", one)
	}
}

// The TTL trigger at next use: a card staler than the TTL is re-fetched when the human lists
// their peers, and a fresh one is not.
func TestAPIListPeersRefreshesAStaleCardAtNextUse(t *testing.T) {
	// The refresher's fetcher has its own "peer", so the refresh is told apart from registration.
	hits, skew := 0, true
	cardSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = io.WriteString(w, strings.ReplaceAll(cardJSON(), peerHost+"/a2a/jsonrpc", peerHost+"/moved/jsonrpc"))
	}))
	t.Cleanup(cardSrv.Close)
	// The card URL registration stores is the rig's host; the refresh dials the refresher's seam.
	g := newPeerRig(t, func(d *routerDeps) {
		d.peerRefresh = &a2a.Refresher{
			Store: d.st, WorkGuard: d.peerGuard, TTL: time.Hour,
			// The clock starts two TTLs ahead (the card is stale), then returns to real time.
			Now: func() time.Time {
				if skew {
					return time.Now().Add(2 * time.Hour)
				}
				return time.Now()
			},
			Fetcher: &a2a.CardFetcher{
				Validator: push.New(push.WithAllowHTTP(true), push.WithResolver(peerResolver{})),
				Connect: func(ctx context.Context, network, _ string) (net.Conn, error) {
					var dl net.Dialer
					return dl.DialContext(ctx, network, strings.TrimPrefix(cardSrv.URL, "http://"))
				},
			},
		}
	}, record)
	var got peerReg
	decodePeer(t, apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, goodCardBody).Body.Bytes(), &got)
	if got.Card.URL != "https://"+peerHost+"/a2a/jsonrpc" || hits != 0 {
		t.Fatalf("registration: card %q, refresh hits %d", got.Card.URL, hits)
	}
	// The clock is two TTLs ahead, so the card is stale: listing the peers is the "next use".
	var out []peerListed
	decodePeer(t, apiCall(t, g.r, http.MethodGet, "/api/v1/peers", g.bearer, "").Body.Bytes(), &out)
	if len(out) != 1 || out[0].Card.URL != "https://"+peerHost+"/moved/jsonrpc" {
		t.Fatalf("a stale card was not refreshed at next use: %+v", out)
	}
	if out[0].LastRefresh == nil || out[0].LastRefresh.Outcome != "ok" || hits != 1 {
		t.Errorf("refresh = %+v hits %d", out[0].LastRefresh, hits)
	}
	// Back on real time the refreshed card (fetched "now") is fresh: no further fetch.
	skew = false
	apiCall(t, g.r, http.MethodGet, "/api/v1/peers/"+got.Endpoint.ID, g.bearer, "")
	if hits != 1 {
		t.Errorf("a fresh card was re-fetched at the next use (%d hits)", hits)
	}
}

// The board's peer page: it shows the card URL, the fetch time, the health and the last refresh,
// and its form re-fetches the card through the API's one refresh path. A failed refresh re-renders
// the page with the reason and the OLD card; neither carries a secret. Governing: SPEC-0039 REQ
// "Card Cache and Refresh", REQ "Peer Health and Visibility".
func TestPeersViewRefreshesTheCardAndShowsWhyWhenItFails(t *testing.T) {
	moved, failing := false, false
	g := newPeerRig(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		switch {
		case failing:
			http.Error(w, "x", http.StatusServiceUnavailable)
		case moved:
			_, _ = io.WriteString(w, strings.ReplaceAll(cardJSON(), peerHost+"/a2a/jsonrpc", peerHost+"/moved/jsonrpc"))
		default:
			record(w, nil)
		}
	})
	aliceHuman, alice := mintSession(t, g.st, g.ctx, "test|peers-refresh", "Alice", "a@example.com")
	page := getAs(t, g.r, alice, "/peers")
	csrf := scrapeCSRF(t, page.Body.String())
	res := peerForm(g.r, alice, url.Values{"csrf_token": {csrf}, "card_url": {"http://" + peerHost + "/card"}}, true)
	if res.Code != http.StatusCreated {
		t.Fatalf("POST /peers: %d %s", res.Code, res.Body.String())
	}
	peers, _ := g.st.ListA2APeers(g.ctx, aliceHuman.ID)
	id := peers[0].EndpointID
	if body := getAs(t, g.r, alice, "/peers/"+id).Body.String(); !strings.Contains(body, `action="/peers/`+id+`/refresh"`) ||
		!strings.Contains(body, `data-sb-peer-health="enabled"`) || !strings.Contains(body, "never refreshed") ||
		!strings.Contains(body, peerHost+"/card") {
		t.Errorf("the peer page lacks the card's provenance or the refresh form: %.600s", body)
	}

	refresh := func() string {
		req := httptest.NewRequest(http.MethodPost, "/peers/"+id+"/refresh", strings.NewReader(url.Values{"csrf_token": {csrf}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: alice})
		rec := httptest.NewRecorder()
		g.r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST refresh: %d %s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	// No CSRF: refused.
	if rec := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/peers/"+id+"/refresh", strings.NewReader(""))
		req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: alice})
		rec := httptest.NewRecorder()
		g.r.ServeHTTP(rec, req)
		return rec
	}(); rec.Code < 400 {
		t.Errorf("a refresh without a CSRF token: %d", rec.Code)
	}

	moved = true
	if body := refresh(); !strings.Contains(body, peerHost+"/moved/jsonrpc") || !strings.Contains(body, "card refreshed") {
		t.Errorf("a successful refresh's page: %.600s", body)
	}
	failing = true
	body := refresh()
	if !strings.Contains(body, "could not be refreshed") || !strings.Contains(body, "status 503") ||
		!strings.Contains(body, peerHost+"/moved/jsonrpc") || !strings.Contains(body, `data-sb-peer-health="enabled"`) {
		t.Errorf("a failed refresh's page does not keep the card and name the reason: %.600s", body)
	}
	// The listing shows the outcome too, and no page carries a secret.
	if body := getAs(t, g.r, alice, "/peers").Body.String(); !strings.Contains(body, "refresh failed") {
		t.Errorf("the Peers view lacks the refresh outcome: %.600s", body)
	}
	_, bob := mintSession(t, g.st, g.ctx, "test|peers-refresh-bob", "Bob", "b@example.com")
	req := httptest.NewRequest(http.MethodPost, "/peers/"+id+"/refresh", strings.NewReader(url.Values{"csrf_token": {scrapeCSRF(t, getAs(t, g.r, bob, "/peers").Body.String())}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: bob})
	if rec := httptest.NewRecorder(); func() bool { g.r.ServeHTTP(rec, req); return rec.Code != http.StatusNotFound }() {
		t.Errorf("another operator refreshes the peer: %d", rec.Code)
	}
}

// peerRelayListed is the relay health on a listing.
type peerRelayListed struct {
	LastRelayAt         *string `json:"last_relay_at"`
	LastStatus          *int    `json:"last_status"`
	LastError           string  `json:"last_error"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
	DisabledAt          *string `json:"disabled_at"`
}

// SPEC-0040 REQ-5: ten relays failed in a row disable the peer; the listing shows enabled = false
// with "consecutive_failures" and the relay health, the reason outranks the provisional ones a
// missing card would derive, nothing re-enables it on its own, and a successful refresh does.
func TestAPIListPeersShowsRelayHealthAndAutoDisable(t *testing.T) {
	failing := false
	g := newPeerRig(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		if failing {
			http.Error(w, "x", http.StatusServiceUnavailable)
		} else {
			record(w, nil)
		}
	})
	var got peerReg
	decodePeer(t, apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, goodCardBody).Body.Bytes(), &got)
	ep := got.Endpoint.ID

	listed := func() (peerListed, peerRelayListed) {
		t.Helper()
		var out []struct {
			peerListed
			Relay peerRelayListed `json:"relay"`
		}
		decodePeer(t, apiCall(t, g.r, http.MethodGet, "/api/v1/peers", g.bearer, "").Body.Bytes(), &out)
		if len(out) != 1 {
			t.Fatalf("listed %d peers, want 1", len(out))
		}
		return out[0].peerListed, out[0].Relay
	}
	// Nine failures: the peer is still enabled, and its run shows on the listing.
	for i := 0; i < 9; i++ {
		if _, just, err := g.st.RecordRelayOutcome(g.ctx, store.RelayOutcome{EndpointID: ep, ErrorClass: "network"}); err != nil || just {
			t.Fatalf("failure %d: just %v err %v", i, just, err)
		}
	}
	if p, h := listed(); !p.Enabled || p.DisabledReason != nil || h.ConsecutiveFailures != 9 || h.LastError != "network" ||
		h.LastStatus != nil || h.LastRelayAt == nil {
		t.Fatalf("after nine failures: peer %+v relay %+v", p, h)
	}
	// The tenth disables, and the listing says so with the relay health.
	if _, just, err := g.st.RecordRelayOutcome(g.ctx, store.RelayOutcome{EndpointID: ep, ErrorClass: "5xx", Status: 503}); err != nil || !just {
		t.Fatalf("the tenth failure did not disable: just %v err %v", just, err)
	}
	p, h := listed()
	if p.Enabled || p.DisabledReason == nil || *p.DisabledReason != "consecutive_failures" ||
		h.ConsecutiveFailures != 10 || h.LastError != "5xx" || h.LastStatus == nil || *h.LastStatus != 503 || h.DisabledAt == nil {
		t.Fatalf("a disabled peer lists as %+v relay %+v", p, h)
	}
	if _, err := g.st.RelayPeer(g.ctx, ep); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a disabled peer is still a relay target: %v", err)
	}
	// A failed manual refresh is not the successful action REQ-5 asks for: still disabled.
	failing = true
	var refreshed peerListed
	rec := apiCall(t, g.r, http.MethodPost, "/api/v1/peers/"+ep+"/refresh", g.bearer, "")
	decodePeer(t, rec.Body.Bytes(), &refreshed)
	if refreshed.Enabled || refreshed.DisabledReason == nil || *refreshed.DisabledReason != "consecutive_failures" {
		t.Fatalf("a failed refresh re-enabled the peer: %+v", refreshed)
	}
	if p, _ = listed(); p.Enabled {
		t.Fatal("a failed refresh re-enabled the peer on the listing")
	}
	// A successful one does; the reason, the run and the disable time are all cleared.
	time.Sleep(time.Second) // the refresh bucket refills at 5/s
	failing = false
	rec = apiCall(t, g.r, http.MethodPost, "/api/v1/peers/"+ep+"/refresh", g.bearer, "")
	decodePeer(t, rec.Body.Bytes(), &refreshed)
	if !refreshed.Enabled || refreshed.DisabledReason != nil {
		t.Fatalf("a successful refresh did not re-enable the peer: %d %s", rec.Code, rec.Body.String())
	}
	if p, h := listed(); !p.Enabled || p.DisabledReason != nil || h.ConsecutiveFailures != 0 || h.DisabledAt != nil {
		t.Fatalf("after the successful refresh: peer %+v relay %+v", p, h)
	}
	if _, err := g.st.RelayPeer(g.ctx, ep); err != nil {
		t.Fatalf("a re-enabled peer is not a relay target: %v", err)
	}
	// The relay's reason outranks the provisional ones: disabled again, with a card that no
	// longer projects, the listing still says consecutive_failures.
	for i := 0; i < store.PeerRelayFailureThreshold; i++ {
		if _, _, err := g.st.RecordRelayOutcome(g.ctx, store.RelayOutcome{EndpointID: ep, ErrorClass: "timeout"}); err != nil {
			t.Fatalf("failure %d: %v", i, err)
		}
	}
	if err := g.st.StoreA2APeerCard(g.ctx, ep, store.AgentCardCache{
		Card: json.RawMessage(`{"name":"kagent-gateway"}`), SourceURL: "http://" + peerHost + "/card",
		FetchedAt: time.Now().Add(time.Minute).UTC(),
	}); err != nil {
		t.Fatalf("store a card without a url: %v", err)
	}
	if p, _ := listed(); p.Enabled || p.DisabledReason == nil || *p.DisabledReason != "consecutive_failures" || p.Card.URL != "" {
		t.Fatalf("the relay's reason did not outrank the card's: %+v", p)
	}
}
