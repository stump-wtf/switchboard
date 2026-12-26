package ingest

// End-to-end tests for the A2A peer as a routing and delivery target (issue #645, SPEC-0039 REQ
// "Peer Is an Endpoint"): a signed gitea delivery routes through the real receiver to a webhook
// whose targets include a registered peer, a rule action names the peer's endpoint, exclusive
// delivery selects on the peer's scope queues alongside mcp endpoints, and the todos that come out
// are pinned to the peer's endpoint_id exactly like any mcp endpoint's. Rules run through
// routing.InProcess here; the out-of-process sandbox is exercised in internal/routing and
// internal/mcp. Skipped without SWITCHBOARD_TEST_DATABASE_URL.
//
// Governing: ADR-0059 (external A2A agents register by agent card), ADR-0022 (endpoint-scoped todo
// ownership), ADR-0025 (exclusive delivery), SPEC-0039 REQ "Peer Is an Endpoint" (scenarios "A peer
// is a routing target" and "Exclusive delivery selects a peer"), SPEC-0020 REQ "Exclusive Delivery".

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stump-wtf/switchboard/internal/routing"
	"github.com/stump-wtf/switchboard/internal/store"
)

const peerE2ESecret = "whsec_peer_e2e"

// quoteID wraps an endpoint id in SQL single quotes for the test-owned count queries. Endpoint ids
// are server-minted uuids, so there is nothing to escape.
func quoteID(id string) string { return "'" + id + "'" }

// newPeerWorld vends the router endpoint that owns the webhook, registers an A2A peer and an mcp
// lane endpoint under the same human, routes the webhook to both lane endpoints (mcp first, so
// target order is deterministic), and returns everything the tests assert on.
func newPeerWorld(t *testing.T) (*Ingest, *store.Store, *pgxpool.Pool, string, store.Human, store.Endpoint, store.Endpoint, store.Endpoint, store.Webhook) {
	t.Helper()
	ing, _, pool, ctx, _ := testIngestDeps(t, Config{})
	ing.SetRouter(routing.InProcess{})
	st := store.New(pool)
	h, router := seedEndpoint(t, st, ctx, "peer-e2e-router", []string{"triage"})

	peerRes, err := st.RegisterA2APeer(ctx, store.RegisterPeerParams{
		OwnerHumanID: h.ID, Name: "peer-e2e",
		Card: store.AgentCardCache{
			Card:      json.RawMessage(`{"name":"peer-e2e","description":"e2e peer","url":"https://peer-e2e.example/a2a"}`),
			SourceURL: "https://peer-e2e.example/.well-known/agent-card.json",
			FetchedAt: time.Now(),
		},
		CredHash: "peer-e2e-hash", CredPrefix: "sbk_peere2e", Slug: "peer-e2e-12345678",
		Queues: []string{"lane-m", "inbox"}, Verbs: []string{"list_todos", "claim", "complete"},
	})
	if err != nil {
		t.Fatalf("register peer: %v", err)
	}
	peer := peerRes.Endpoint
	if peer.Transport != store.TransportA2A {
		t.Fatalf("peer transport = %q, want a2a", peer.Transport)
	}
	mcp := secondEndpoint(t, ctx, st, h.ID, "peer-e2e-lane-m", []string{"lane-m"})

	wh, err := st.CreateWebhookWithTrust(ctx, router.ID, "gitea", "triage", "signed", "peer-e2e-tok", peerE2ESecret, 5, allowAllFor("gitea"))
	if err != nil {
		t.Fatalf("create webhook: %v", err)
	}
	// Route to the mcp lane endpoint first, then the peer: ResolveWebhookTargets orders by grant
	// time, so exclusive delivery's "first candidate" is deterministic.
	if err := st.AddWebhookRoute(ctx, wh.ID, mcp.ID, h.ID); err != nil {
		t.Fatalf("route to mcp lane: %v", err)
	}
	time.Sleep(time.Millisecond) // distinct granted_at, as lanes_test does
	if err := st.AddWebhookRoute(ctx, wh.ID, peer.ID, h.ID); err != nil {
		t.Fatalf("route to peer: %v", err)
	}
	return ing, st, pool, "peer-e2e-tok", h, router, peer, mcp, wh
}

// postPeerGitea drives one signed gitea issues delivery and returns the receiver's response.
func postPeerGitea(t *testing.T, ing *Ingest, token, delivery string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"action":"opened","issue":{"number":42,"title":"peer e2e","user":{"login":"joestump"},"labels":[],"repository":{"name":"switchboard","owner":{"login":"stump.wtf"}}}}`
	hdr := map[string]string{
		"X-Gitea-Event": "issues", "X-Gitea-Event-Type": "issues",
		"X-Gitea-Delivery": delivery, "X-Hub-Signature-256": githubSig(peerE2ESecret, body),
	}
	return postSelfManaged(ing, token, body, hdr)
}

// TestPeerIsARoutingTargetEndToEnd proves SPEC-0039's first scenario through the real receiver: a
// webhook routes to a peer's endpoint, a delivery matches a rule naming that endpoint, and exactly
// one todo is minted pinned to the peer's endpoint — the owner is narrowed out by the action.
func TestPeerIsARoutingTargetEndToEnd(t *testing.T) {
	ing, st, pool, token, h, router, peer, _, wh := newPeerWorld(t)

	setRules(t, t.Context(), st, wh.ID, routing.Config{Rules: []routing.Rule{{
		ID: "to-peer", Expr: `.kind == "issues"`,
		Action: routing.Action{Queue: "lane-m", Endpoints: []string{peer.ID}, Exclusive: true},
	}}})

	// The grant carries the peer as a delivery target and the queues its scope granted.
	targets, err := st.ResolveWebhookTargets(t.Context(), wh.ID, router.ID)
	if err != nil {
		t.Fatalf("resolve targets: %v", err)
	}
	if len(targets) != 3 || targets[0] != router.ID {
		t.Fatalf("targets = %v, want the owner first plus the mcp lane and the peer", targets)
	}
	wr, err := st.WebhookRoutingByID(t.Context(), wh.ID)
	if err != nil {
		t.Fatalf("webhook routing: %v", err)
	}
	for _, q := range []string{"triage", "lane-m", "inbox"} {
		if !routing.QueueGranted(q, routing.Grant{TargetQueue: wr.TargetQueue, Queues: wr.WebhookQueues}) {
			t.Errorf("queue %q is not granted: %v", q, wr.WebhookQueues)
		}
	}

	rec := postPeerGitea(t, ing, token, "d-peer-1")
	r := routed(t, rec)
	if len(r.Todos) != 1 || r.Todos[0].EndpointID != peer.ID || r.Todos[0].Queue != "lane-m" || r.Created != 1 {
		t.Fatalf("delivery = %+v, want exactly one todo on the peer's endpoint on lane-m", r)
	}
	// The owner and the mcp lane endpoint got nothing: the action narrowed to the peer alone.
	if n := countRows(t, t.Context(), pool, fmt.Sprintf("SELECT count(*) FROM todos WHERE endpoint_id = %s", quoteID(router.ID))); n != 0 {
		t.Errorf("owner has %d todos, want 0", n)
	}
	// The peer's todo is indistinguishable from an mcp endpoint's: same columns, same pending
	// state, same source, and it carries the routing trace the rule decided on.
	td, err := st.GetTodo(t.Context(), peer.ID, r.Todos[0].ID)
	if err != nil {
		t.Fatalf("get todo: %v", err)
	}
	if td.State != "pending" || td.Source != "gitea" || td.Kind != "webhook" || td.EndpointID != peer.ID {
		t.Errorf("peer todo = %+v, want a pending gitea webhook todo pinned to the peer", td)
	}
	var tr routing.Trace
	if err := json.Unmarshal(td.RoutingTrace, &tr); err != nil {
		t.Fatalf("decode trace: %v", err)
	}
	if tr.Stage != routing.StageRule || tr.RuleID != "to-peer" || tr.Action.Queue != "lane-m" {
		t.Errorf("trace = %+v, want the to-peer rule deciding on lane-m", tr)
	}
	// Tenant isolation: the peer lists its own todo; the human's other endpoint on a different
	// queue sees nothing of it.
	got, err := st.ListTodos(t.Context(), peer.ID, []string{"lane-m"}, "", 50)
	if err != nil || len(got) != 1 || got[0].ID != td.ID {
		t.Fatalf("peer list_todos = %+v (%v), want exactly its own todo", got, err)
	}
	_ = h
}

// TestExclusiveDeliverySelectsPeerAmongMcpTargets proves SPEC-0039's second scenario: two delivery
// targets both have lane-m in scope_queues — one an mcp endpoint, one an a2a peer — and an
// exclusive rule routes to lane-m. The todo lands on the first candidate in target order whose
// scope grants the queue, whichever transport kind it is: the mcp endpoint while it is routed
// before the peer, and the peer once it is the first scoped candidate.
func TestExclusiveDeliverySelectsPeerAmongMcpTargets(t *testing.T) {
	ing, st, pool, token, _, router, peer, mcp, wh := newPeerWorld(t)
	ctx := t.Context()

	setRules(t, ctx, st, wh.ID, routing.Config{Rules: []routing.Rule{{
		ID: "lane-m", Expr: `.kind == "issues"`,
		Action: routing.Action{Queue: "lane-m", Exclusive: true},
	}}})

	// Delivery 1: candidates are the owner (triage), the mcp lane endpoint (lane-m) and the peer
	// (lane-m, inbox) in grant order. The first scoped to lane-m is the mcp endpoint — the router
	// is never the executor here because its scope does not include the queue.
	r := routed(t, postPeerGitea(t, ing, token, "d-first-mcp"))
	if len(r.Todos) != 1 || r.Todos[0].EndpointID != mcp.ID || r.Todos[0].Queue != "lane-m" {
		t.Fatalf("delivery 1 = %+v, want one todo on the mcp lane endpoint (first scoped candidate)", r)
	}

	// Delivery 2: an action naming only the peer delivers to the peer and no one else.
	setRules(t, ctx, st, wh.ID, routing.Config{Rules: []routing.Rule{{
		ID: "peer-only", Expr: `.kind == "issues"`,
		Action: routing.Action{Queue: "lane-m", Endpoints: []string{peer.ID}, Exclusive: true},
	}}})
	r = routed(t, postPeerGitea(t, ing, token, "d-peer-only"))
	if len(r.Todos) != 1 || r.Todos[0].EndpointID != peer.ID || r.Todos[0].Queue != "lane-m" {
		t.Fatalf("delivery 2 = %+v, want one todo on the peer", r)
	}

	// Delivery 3: with the mcp endpoint's route removed, the peer is the first scoped candidate —
	// exclusive delivery picks it, an a2a transport like any other.
	if err := st.RemoveWebhookRoute(ctx, wh.ID, mcp.ID); err != nil {
		t.Fatalf("remove mcp route: %v", err)
	}
	r = routed(t, postPeerGitea(t, ing, token, "d-peer-first"))
	if len(r.Todos) != 1 || r.Todos[0].EndpointID != peer.ID || r.Todos[0].Queue != "lane-m" {
		t.Fatalf("delivery 3 = %+v, want one todo on the peer as the first scoped candidate", r)
	}
	// The mcp endpoint kept its first todo and gained nothing: exclusivity moved with the route.
	got, err := st.ListTodos(ctx, mcp.ID, []string{"lane-m"}, "", 50)
	if err != nil || len(got) != 1 {
		t.Fatalf("mcp endpoint todos = %+v (%v), want just its first one", got, err)
	}
	if n := countRows(t, ctx, pool, fmt.Sprintf("SELECT count(*) FROM todos WHERE endpoint_id = %s", quoteID(router.ID))); n != 0 {
		t.Errorf("owner has %d todos, want 0: exclusive delivery picks one executor", n)
	}
}
