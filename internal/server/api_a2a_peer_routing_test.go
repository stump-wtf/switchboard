package server

// The human API's peer-as-routing-target story (issue #645, SPEC-0039 REQ "Peer Is an Endpoint"):
// a peer registered through POST /api/v1/peers is a delivery target like any endpoint — a rule save
// naming it is refused until `route add` puts it in grant.endpoints, the same save passes after,
// and a signed delivery through the real receiver mints its todo pinned to the peer's endpoint.
// Exclusive delivery selects the peer alongside the owner's mcp endpoint. Through the real router,
// the real OAuth guard and PostgreSQL; skipped without SWITCHBOARD_TEST_DATABASE_URL.
//
// Governing: ADR-0059, ADR-0022, SPEC-0039 REQ "Peer Is an Endpoint" (scenarios "A peer is a
// routing target" and "Exclusive delivery selects a peer"), SPEC-0035 REQ "Rule Management",
// SPEC-0020 REQ "Exclusive Delivery".

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/ingest"
	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/routing"
	"github.com/stump-wtf/switchboard/internal/store"
)

const (
	peerRouteIngestToken = "peer-route-ingest-tok"
	peerRouteSecret      = "whsec_peer_route"
)

// newPeerRouteRig builds the production router with the card fetch's dial seam pointed at a local
// listener, and swaps the intake receiver's rule router for in-process evaluation so a delivery
// with rules does not depend on the sandbox's child processes (the MCP suites cover the sandbox).
func newPeerRouteRig(t *testing.T) (chi.Router, *store.Store, context.Context, *ingest.Ingest, store.Human, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, cardJSON())
	}))
	t.Cleanup(srv.Close)
	mutate := func(d *routerDeps) {
		d.peerGuard = push.New(push.WithAllowHTTP(true), push.WithResolver(peerResolver{}))
		d.peerFetch = &a2a.CardFetcher{
			Validator: push.New(push.WithAllowHTTP(true), push.WithResolver(peerResolver{})),
			Connect: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var dl net.Dialer
				return dl.DialContext(ctx, network, strings.TrimPrefix(srv.URL, "http://"))
			},
		}
	}
	r, st, ctx, _, ing := newDBRouterFullDeps(t, mutate)
	ing.SetRouter(routing.InProcess{})
	owner, _ := mintSession(t, st, ctx, "test|peer-route", "Peer Route Owner", "o@example.com")
	bearer := mintOperatorBearer(t, st, ctx, owner.ID, "cid-peer-route")
	return r, st, ctx, ing, owner, bearer
}

// TestAPIPeerIsARoutingTarget walks the whole story through the human API: register a peer, own an
// mcp endpoint with a signed github webhook, name the peer in a rule before the route exists (403),
// add the route, save the same rules (200, the peer is in grant.endpoints), and drive signed
// deliveries that land on the peer and on the mcp endpoint by exclusive selection.
func TestAPIPeerIsARoutingTarget(t *testing.T) {
	r, st, ctx, _, owner, bearer := newPeerRouteRig(t)

	// 1. Register the peer through the operator API: queues inbox + deploys, transport a2a.
	rec := apiCall(t, r, http.MethodPost, "/api/v1/peers", bearer, goodCardBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register peer: %d %s", rec.Code, rec.Body.String())
	}
	var got peerReg
	decodePeer(t, rec.Body.Bytes(), &got)
	peer := got.Endpoint.ID
	if got.Endpoint.Transport != "a2a" || !slices.Equal(got.Endpoint.Queues, []string{"inbox", "deploys"}) {
		t.Fatalf("peer endpoint = %+v, want a2a with queues inbox,deploys", got.Endpoint)
	}

	// 2. The owner's own mcp endpoint, scoped github + deploys, owning a signed github webhook.
	ag, err := st.CreateAgent(ctx, owner.ID, "peer-route-router", "")
	if err != nil {
		t.Fatalf("create agent: %v", err)
	}
	epM, err := st.CreateEndpoint(ctx, ag.ID, "peer-route-hash-router", "sbk_peeroute", "peer-route-router",
		[]string{"github", "deploys"}, []string{"list_todos", "claim", "complete"})
	if err != nil {
		t.Fatalf("vend mcp endpoint: %v", err)
	}
	wh, err := st.CreateWebhook(ctx, epM.ID, "github", "github", "signed", peerRouteIngestToken, peerRouteSecret, 10)
	if err != nil {
		t.Fatalf("create webhook: %v", err)
	}
	// allow_all, the shape migration 0023 gave pre-existing webhooks: this test is about routing,
	// not the SPEC-0026 trust gate, whose empty default would hold the delivery.
	if _, err := st.SetWebhookTrustedActors(ctx, wh.ID, epM.ID, []byte(`{"allow_all":true}`)); err != nil {
		t.Fatalf("trust actors: %v", err)
	}

	// 3. A rule naming the peer before the route exists is refused: the peer is not yet a delivery
	// target of this webhook.
	body := map[string]any{"rules": []any{map[string]any{"id": "to-peer", "expr": "true",
		"action": map[string]any{"queue": "inbox", "endpoints": []any{peer}, "exclusive": true}}}}
	code, doc, raw := ruleAPICall(t, r, bearer, http.MethodPut, rulesPath(wh.ID), body)
	if code != http.StatusForbidden || doc["code"] != "forbidden" {
		t.Fatalf("rules naming an unrouted peer: %d %s, want 403 forbidden", code, raw)
	}

	// 4. `route add` puts the peer in the grant; the same save now passes, and GET rules shows the
	// peer among grant.endpoints with its queues in grant.queues.
	if code, _, raw := ruleAPICall(t, r, bearer, http.MethodPut, webhookRoutePath(wh.ID, peer), nil); code != http.StatusOK {
		t.Fatalf("route add: %d %s", code, raw)
	}
	_, gotRules, _ := ruleAPICall(t, r, bearer, http.MethodGet, rulesPath(wh.ID), nil)
	grant, _ := gotRules["grant"].(map[string]any)
	endpoints, _ := grant["endpoints"].([]any)
	if !slices.Contains(endpoints, any(epM.ID)) || !slices.Contains(endpoints, any(peer)) {
		t.Fatalf("grant.endpoints = %v, want both the owner %s and the peer %s", grant["endpoints"], epM.ID, peer)
	}
	queues, _ := grant["queues"].([]any)
	for _, q := range []string{"github", "inbox", "deploys"} {
		if !slices.Contains(queues, any(q)) {
			t.Errorf("grant.queues = %v, want it to include %q", grant["queues"], q)
		}
	}
	if code, _, raw := ruleAPICall(t, r, bearer, http.MethodPut, rulesPath(wh.ID), body); code != http.StatusOK {
		t.Fatalf("the same rules after route add: %d %s, want saved", code, raw)
	}

	// 5. A signed github delivery: the exclusive action names only the peer, so exactly one todo is
	// minted, pinned to the peer's endpoint, on the peer's inbox queue.
	sig := func(body string) string {
		mac := hmac.New(sha256.New, []byte(peerRouteSecret))
		mac.Write([]byte(body))
		return "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}
	delivery := func(id, body string) []map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/webhooks/w/"+peerRouteIngestToken, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-GitHub-Event", "push")
		req.Header.Set("X-GitHub-Delivery", id)
		req.Header.Set("X-Hub-Signature-256", sig(body))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("delivery %s: %d %s", id, rec.Code, rec.Body.String())
		}
		var resp struct {
			Todos []map[string]any `json:"todos"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode 202: %v (%s)", err, rec.Body.String())
		}
		return resp.Todos
	}

	todos := delivery("d-peer-1", `{"ref":"refs/heads/main"}`)
	if len(todos) != 1 {
		t.Fatalf("delivery 1 todos = %v, want exactly one", todos)
	}
	if todos[0]["endpoint_id"] != peer || todos[0]["queue"] != "inbox" || todos[0]["created"] != true {
		t.Errorf("delivery 1 todo = %v, want a new inbox todo on the peer %s", todos[0], peer)
	}
	// The owner got nothing: the action narrowed to the peer alone.
	if n := countEndpointTodos(t, st, ctx, epM.ID, []string{"github", "deploys"}); n != 0 {
		t.Errorf("owner has %d todos, want 0", n)
	}

	// 6. Replace the rules: an exclusive action on deploys with no endpoint narrowing. The owner's
	// scope includes deploys and the owner is first in target order, so the mcp endpoint executes —
	// exclusive delivery picks whichever transport kind is first scoped to the queue.
	body2 := map[string]any{"rules": []any{map[string]any{"id": "deploys", "expr": "true",
		"action": map[string]any{"queue": "deploys", "exclusive": true}}}}
	if code, _, raw := ruleAPICall(t, r, bearer, http.MethodPut, rulesPath(wh.ID), body2); code != http.StatusOK {
		t.Fatalf("replace rules: %d %s", code, raw)
	}
	todos = delivery("d-peer-2", `{"ref":"refs/heads/main"}`)
	if len(todos) != 1 {
		t.Fatalf("delivery 2 todos = %v, want exactly one", todos)
	}
	if todos[0]["endpoint_id"] != epM.ID || todos[0]["queue"] != "deploys" {
		t.Errorf("delivery 2 todo = %v, want a deploys todo on the mcp owner %s (first scoped candidate)", todos[0], epM.ID)
	}
	if n := countEndpointTodos(t, st, ctx, peer, []string{"inbox", "deploys"}); n != 1 {
		t.Errorf("peer has %d todos, want just its first one", n)
	}
}

// countEndpointTodos counts the todos pinned to one endpoint across the given queues.
func countEndpointTodos(t *testing.T, st *store.Store, ctx context.Context, endpointID string, queues []string) int {
	t.Helper()
	got, err := st.ListTodos(ctx, endpointID, queues, "", 200)
	if err != nil {
		t.Fatalf("list todos for %s: %v", endpointID, err)
	}
	return len(got)
}
