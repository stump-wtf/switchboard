package store

// A registered A2A peer is an endpoint in routing and delivery (issue #645, SPEC-0039 REQ "Peer Is
// an Endpoint"): it appears in a webhook's resolved delivery targets, its scope queues feed the
// routing grant and exclusive delivery, scope widening, the default lease and notify hooks work on
// it unchanged because it IS an endpoints row, and an endpoint vended before the transport marker
// reads mcp and keeps the Channels doorbell. Skipped without SWITCHBOARD_TEST_DATABASE_URL.
//
// Governing: ADR-0059 (external A2A agents register by agent card), ADR-0022 (endpoint-scoped todo
// ownership), SPEC-0039 REQ "Peer Is an Endpoint" (all three scenarios), SPEC-0020 REQ "Exclusive
// Delivery"; SPEC-0024 (notify hooks), SPEC-0007 (leases), ADR-0049 (scope widening).

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/routing"
)

// registerPeerFor is registerParams for a peer owned by ownerID, with a card whose `url` is the
// work intake the relay would dial, so RelayPeer resolves end to end.
func registerPeerFor(ownerID, name string) RegisterPeerParams {
	p := registerParams(ownerID, name)
	p.Card = AgentCardCache{
		Card:      json.RawMessage(`{"name":"` + name + `","description":"peer for routing tests","url":"https://` + name + `.example/a2a"}`),
		SourceURL: "https://" + name + ".example/.well-known/agent-card.json",
		FetchedAt: cardCacheTime,
	}
	p.CredHash = "peer-routing-hash-" + name
	p.CredPrefix = "sbk_peerouting"
	p.Slug = "peer-routing-" + strings.ToLower(strings.ReplaceAll(name, "_", "-"))
	return p
}

// TestPeerIsARoutingTarget proves SPEC-0039's first scenario: a webhook routes to a peer's
// endpoint, the delivery resolves the peer as a target indistinguishable from an mcp endpoint's,
// and a todo minted on the peer carries its endpoint_id under the same tenant-isolation rules.
func TestPeerIsARoutingTarget(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	h := mustHuman(t, s, ctx, "pocket|peer-routing-owner", "Peer Routing Owner")

	// The owner's own mcp endpoint owns the webhook; the peer is a second, a2a endpoint under the
	// same human, registered through the real registration path.
	agM := mustAgent(t, s, ctx, h.ID, "routing-router-bot")
	epM := mustEndpoint(t, s, ctx, agM.ID, "peer-routing-hash-router")
	peerRes, err := s.RegisterA2APeer(ctx, registerPeerFor(h.ID, "routing_peer"))
	if err != nil {
		t.Fatalf("register peer: %v", err)
	}
	epP := peerRes.Endpoint
	if epP.Transport != TransportA2A {
		t.Fatalf("peer endpoint transport = %q, want a2a", epP.Transport)
	}

	wh, err := s.CreateWebhook(ctx, epM.ID, "gitea", "triage", "signed", "peer-routing-tok", "whsec_peer_routing", 5)
	if err != nil {
		t.Fatalf("create webhook: %v", err)
	}
	if _, err := s.SetWebhookTrustedActors(ctx, wh.ID, epM.ID, []byte(`{"allow_all":true}`)); err != nil {
		t.Fatalf("trust actors: %v", err)
	}
	if err := s.AddWebhookRoute(ctx, wh.ID, epP.ID, h.ID); err != nil {
		t.Fatalf("add webhook route to peer: %v", err)
	}

	// The resolved delivery targets are the owner plus the peer, owner first — the peer is a target
	// with no parallel target kind to learn.
	targets, err := s.ResolveWebhookTargets(ctx, wh.ID, epM.ID)
	if err != nil {
		t.Fatalf("resolve targets: %v", err)
	}
	if !slices.Equal(targets, []string{epM.ID, epP.ID}) {
		t.Fatalf("targets = %v, want [%s %s] (owner first, then the peer)", targets, epM.ID, epP.ID)
	}

	// The grant's queue union picks up the peer's scope queues: vending the peer's queues granted
	// them to the owner's webhook routing, exactly as with any other endpoint of the owner's.
	scopes, err := s.EndpointScopeQueues(ctx, targets)
	if err != nil {
		t.Fatalf("endpoint scope queues: %v", err)
	}
	if !slices.Equal(scopes[epP.ID], []string{"inbox", "deploys"}) {
		t.Errorf("peer scope queues = %v, want [inbox deploys]", scopes[epP.ID])
	}
	wr, err := s.WebhookRoutingByID(ctx, wh.ID)
	if err != nil {
		t.Fatalf("webhook routing: %v", err)
	}
	if wr.TargetQueue != "triage" {
		t.Errorf("target queue = %q, want triage", wr.TargetQueue)
	}
	// The union carries the owner's own queue and the peer's granted scope queues.
	for _, q := range []string{"q", "inbox", "deploys"} {
		if !slices.Contains(wr.WebhookQueues, q) {
			t.Errorf("webhook queues = %v, want it to include %q", wr.WebhookQueues, q)
		}
	}

	// One verified delivery fans out to both targets: the peer's todo is pinned to the peer's
	// endpoint_id and is row-for-row the same shape as the mcp endpoint's todo.
	trace := []byte(`{"stage":"rule","rule_id":"r-peer","action":{"queue":"triage"}}`)
	_, todos, disp, err := s.CreateIntakeEventTodos(ctx, storeEventInput("gitea", "issues", "peer-route-1", wh.ID, epM.ID, trace),
		targets, CreateTodoParams{Queue: "triage", Source: "gitea", Kind: "webhook",
			Title: "issue peer-route-1", Payload: []byte(`{"action":"opened"}`),
			IdempotencyKey: "peer-route-1", RoutingTrace: trace})
	if err != nil {
		t.Fatalf("create intake todos: %v", err)
	}
	if disp != DispositionRouted {
		t.Fatalf("disposition = %q, want routed", disp)
	}
	if len(todos) != 2 {
		t.Fatalf("todos = %d, want 2 (owner and peer)", len(todos))
	}
	byEndpoint := map[string]Todo{}
	for _, ct := range todos {
		byEndpoint[ct.Todo.EndpointID] = ct.Todo
	}
	tdM, okM := byEndpoint[epM.ID]
	tdP, okP := byEndpoint[epP.ID]
	if !okM || !okP {
		t.Fatalf("todos by endpoint = %v, want one on each of %s and %s", byEndpoint, epM.ID, epP.ID)
	}
	if tdP.Queue != "triage" || tdP.State != "pending" || tdP.Source != "gitea" {
		t.Errorf("peer todo = %+v, want a pending triage todo", tdP)
	}
	// Both todos carry the routing trace the delivery was decided on (jsonb reorders keys, so
	// compare decoded, not bytes).
	var trM, trP routing.Trace
	if err := json.Unmarshal(tdM.RoutingTrace, &trM); err != nil {
		t.Fatalf("decode mcp todo trace: %v", err)
	}
	if err := json.Unmarshal(tdP.RoutingTrace, &trP); err != nil {
		t.Fatalf("decode peer todo trace: %v", err)
	}
	if trP.RuleID != "r-peer" || trP.Stage != routing.StageRule || trP.Action.Queue != "triage" || !reflect.DeepEqual(trM, trP) {
		t.Errorf("traces differ: mcp = %+v, peer = %+v", trM, trP)
	}
	// Indistinguishable in the store: the same columns, rendered the same way, as the mcp todo.
	rowM := todoRowJSON(t, s, ctx, tdM.ID)
	rowP := todoRowJSON(t, s, ctx, tdP.ID)
	if !sameJSONKeys(t, rowM, rowP) {
		t.Errorf("peer todo row keys differ from the mcp todo's:\n mcp:  %s\n peer: %s", rowM, rowP)
	}
	// Tenant isolation: the peer sees its own todo; a stranger on the same queue sees nothing.
	stranger := seedEndpoint(t, s, ctx, "peer-routing-stranger", "triage")
	if got, err := s.ListTodos(ctx, epP.ID, []string{"triage"}, "", 50); err != nil || len(got) != 1 || got[0].ID != tdP.ID {
		t.Fatalf("peer list_todos = %+v (%v), want exactly its own todo", got, err)
	}
	if got, err := s.ListTodos(ctx, stranger, []string{"triage"}, "", 50); err != nil || len(got) != 0 {
		t.Fatalf("stranger list_todos = %+v (%v), want none", got, err)
	}
	// The wake path resolves the peer: a card with a url makes it a relay target carrying the
	// endpoint's default lease.
	rp, err := s.RelayPeer(ctx, epP.ID)
	if err != nil {
		t.Fatalf("relay peer: %v", err)
	}
	if rp.AgentID != epP.AgentID || rp.URL != "https://routing_peer.example/a2a" || rp.DefaultLeaseTTLSeconds != nil {
		t.Errorf("relay peer = %+v, want the peer's agent, card url and no default lease yet", rp)
	}
}

// TestPeerScopeWideningAndDefaultLease proves the endpoint substrate works on a peer unchanged:
// an add-only widen moves the peer's webhook-queue ceiling (and so the owner's routing grant), the
// default lease is settable by the owning human, and the relay's claim takes it like any worker's.
func TestPeerScopeWideningAndDefaultLease(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	h := mustHuman(t, s, ctx, "pocket|peer-widen-owner", "Peer Widen Owner")
	agM := mustAgent(t, s, ctx, h.ID, "widen-router-bot")
	epM := mustEndpoint(t, s, ctx, agM.ID, "peer-widen-hash-router")
	peerRes, err := s.RegisterA2APeer(ctx, registerPeerFor(h.ID, "widen_peer"))
	if err != nil {
		t.Fatalf("register peer: %v", err)
	}
	epP := peerRes.Endpoint

	// Before the widen the peer has no webhook-queue ceiling, so the owner's grant does not carry
	// "merge" yet.
	wh, err := s.CreateWebhook(ctx, epM.ID, "generic", "lane-a", "token", "peer-widen-tok", "", 5)
	if err != nil {
		t.Fatalf("create webhook: %v", err)
	}
	granted := func(queue string) bool {
		wr, err := s.WebhookRoutingForEndpoint(ctx, wh.ID, epM.ID)
		if err != nil {
			t.Fatalf("read routing: %v", err)
		}
		return routing.QueueGranted(queue, routing.Grant{TargetQueue: wr.TargetQueue, Queues: wr.WebhookQueues})
	}
	if granted("merge") {
		t.Fatal("merge is granted before the peer's widen; the test cannot show the widen moving it")
	}

	res, err := s.WidenEndpointScopeForHuman(ctx, epP.ID, h.ID, ScopeAdditions{WebhookQueues: []string{"merge"}})
	if err != nil {
		t.Fatalf("widen peer scope: %v", err)
	}
	if !slices.Contains(res.After.WebhookQueues, "merge") {
		t.Fatalf("scope after widen = %v, want merge added", res.After.WebhookQueues)
	}
	if !granted("merge") {
		t.Fatal("after widening the PEER's ceiling the owner's grant still refuses merge: the widen did not move routing")
	}

	// The default lease: set by the owning human, read back, and carried by the relay's view.
	secs := 120
	stored, err := s.SetEndpointDefaultLeaseForHuman(ctx, epP.ID, h.ID, &secs)
	if err != nil {
		t.Fatalf("set default lease: %v", err)
	}
	if stored == nil || *stored != secs {
		t.Fatalf("stored default lease = %v, want %d", stored, secs)
	}
	rp, err := s.RelayPeer(ctx, epP.ID)
	if err != nil {
		t.Fatalf("relay peer: %v", err)
	}
	if rp.DefaultLeaseTTLSeconds == nil || *rp.DefaultLeaseTTLSeconds != secs {
		t.Errorf("relay peer default lease = %v, want %d", rp.DefaultLeaseTTLSeconds, secs)
	}
	// A claim on the peer's todo takes the endpoint's default lease like any worker's would.
	_, cts, _, err := s.CreateIntakeEventTodos(ctx, storeEventInput("gitea", "issues", "peer-widen-lease", "", "", nil),
		[]string{epP.ID}, CreateTodoParams{Queue: "inbox", Source: "gitea", Kind: "webhook",
			Title: "issue peer-widen-lease", Payload: []byte(`{}`), IdempotencyKey: "peer-widen-lease"})
	if err != nil {
		t.Fatalf("create todo: %v", err)
	}
	if len(cts) != 1 {
		t.Fatalf("todos = %d, want 1", len(cts))
	}
	claimed, err := s.ClaimTodo(ctx, epP.ID, cts[0].Todo.ID, "agent:peer", time.Minute)
	if err != nil {
		t.Fatalf("claim todo: %v", err)
	}
	// The lease is now+60s; the assertion re-reads the clock, so the tolerance absorbs a
	// scheduler or DB stall between the claim and the check (CI runs the DB-heavy suites in
	// parallel, where such a stall is normal) without weakening the "a minute out" pin.
	if claimed.LeaseExpiresAt == nil || !claimed.LeaseExpiresAt.After(time.Now().Add(50*time.Second)) {
		t.Errorf("claim lease expiry = %v, want roughly a minute out", claimed.LeaseExpiresAt)
	}
}

// TestPeerNotifyHookDispatchFacts proves notify hooks hang off a peer unchanged: the hook is
// created on the peer's endpoint, the dispatch facts resolve for it, and a verified todo on the
// peer matches the hook's queue at fire time.
func TestPeerNotifyHookDispatchFacts(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	h := mustHuman(t, s, ctx, "pocket|peer-hook-owner", "Peer Hook Owner")
	peerRes, err := s.RegisterA2APeer(ctx, registerPeerFor(h.ID, "hook_peer"))
	if err != nil {
		t.Fatalf("register peer: %v", err)
	}
	epP := peerRes.Endpoint

	hook, err := s.CreateNotifyHook(ctx, epP.ID, "https://peer-hook.example/sb", nil, false, "whsec_peer_hook_1", 5)
	if err != nil {
		t.Fatalf("create notify hook: %v", err)
	}
	hooks, err := s.ListNotifyHooks(ctx, epP.ID)
	if err != nil || len(hooks) != 1 || hooks[0].ID != hook.ID || !hooks[0].Enabled {
		t.Fatalf("list hooks = %+v (%v), want exactly the created hook", hooks, err)
	}
	ep, err := s.NotifyEndpointForDispatch(ctx, epP.ID)
	if err != nil {
		t.Fatalf("notify endpoint for dispatch: %v", err)
	}
	if ep.Slug != epP.Slug || !slices.Equal(ep.ScopeQueues, []string{"inbox", "deploys"}) {
		t.Errorf("dispatch endpoint = %+v, want the peer's slug and scope", ep)
	}

	// A verified todo on the peer is dispatch-eligible: the queue is in the endpoint's scope, so
	// the dispatcher's fire-time match (scope contains queue) passes for it.
	_, cts, _, err := s.CreateIntakeEventTodos(ctx, storeEventInput("gitea", "issues", "peer-hook-1", "", "", nil),
		[]string{epP.ID}, CreateTodoParams{Queue: "inbox", Source: "gitea", Kind: "webhook",
			Title: "issue peer-hook-1", Payload: []byte(`{}`), IdempotencyKey: "peer-hook-1"})
	if err != nil {
		t.Fatalf("create todo: %v", err)
	}
	if len(cts) != 1 {
		t.Fatalf("todos = %d, want 1", len(cts))
	}
	if !slices.Contains(ep.ScopeQueues, cts[0].Todo.Queue) {
		t.Fatalf("todo queue %q is not in the peer's scope %v: the hook would never fire", cts[0].Todo.Queue, ep.ScopeQueues)
	}
}

// TestPreMarkerEndpointReadsMCPAndRingsDoorbell proves SPEC-0039's third scenario at the store
// level: an endpoint vended through the ordinary CreateEndpoint path — the INSERT that predates the
// transport marker and never names it — reads mcp, and a verified todo created on it rings the
// Channels doorbell. The migration itself is proven by TestA2APeersMigration in internal/db.
func TestPreMarkerEndpointReadsMCPAndRingsDoorbell(t *testing.T) {
	s, ctx := testStore(t)
	h := mustHuman(t, s, ctx, "pocket|peer-premarker", "Pre Marker")
	ag := mustAgent(t, s, ctx, h.ID, "premarker-bot")
	ep := mustEndpoint(t, s, ctx, ag.ID, "peer-premarker-hash")

	if ep.Transport != TransportMCP {
		t.Fatalf("vended endpoint transport = %q, want mcp", ep.Transport)
	}
	live, err := s.EndpointTransport(ctx, ep.ID)
	if err != nil || live != TransportMCP {
		t.Fatalf("EndpointTransport = %q (%v), want mcp", live, err)
	}

	var rings atomic.Int64
	s.SetTodoDoorbellHook(func(Todo) { rings.Add(1) })
	defer s.SetTodoDoorbellHook(nil)

	_, td, created, err := s.CreateEventTodo(ctx, EventInput{
		Source: "gitea", Family: "webhook", EventType: "issues", ExternalID: "peer-premarker-1",
		TrustMode: "signed", Verified: true, Payload: []byte(`{"action":"opened"}`),
	}, CreateTodoParams{EndpointID: ep.ID, Queue: "q", Source: "gitea", Kind: "webhook",
		Title: "issue peer-premarker-1", Payload: []byte(`{"action":"opened"}`), IdempotencyKey: "peer-premarker-1"})
	if err != nil || !created {
		t.Fatalf("create event todo: created=%v err=%v", created, err)
	}
	if td.EndpointID != ep.ID {
		t.Errorf("todo endpoint = %q, want %q", td.EndpointID, ep.ID)
	}
	if got := rings.Load(); got != 1 {
		t.Fatalf("doorbell rings = %d, want 1 for a verified todo on a pre-marker mcp endpoint", got)
	}
	// And the relay does not claim it: an mcp endpoint is not a relay target, so its wake is the
	// doorbell alone.
	if _, err := s.RelayPeer(ctx, ep.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("relay peer for an mcp endpoint: err = %v, want ErrNotFound", err)
	}
}

// storeEventInput is the EventInput the self-managed receiver builds for a verified signed
// delivery, for tests that drive intake directly.
func storeEventInput(source, kind, externalID, webhookID, endpointID string, trace []byte) EventInput {
	return EventInput{
		Source: source, Family: "webhook", EventType: kind, ExternalID: externalID,
		TrustMode: "signed", Verified: true, Headers: []byte(`{}`),
		Payload:      []byte(`{"action":"opened"}`),
		WebhookID:    webhookID,
		RoutingTrace: trace,
		EndpointID:   endpointID,
	}
}

// sameJSONKeys reports whether two row_to_json renderings carry the same key set, so two todos of
// different transports are provably the same shape in the store.
func sameJSONKeys(t *testing.T, a, b string) bool {
	t.Helper()
	var ma, mb map[string]any
	if err := json.Unmarshal([]byte(a), &ma); err != nil {
		t.Fatalf("decode row a: %v", err)
	}
	if err := json.Unmarshal([]byte(b), &mb); err != nil {
		t.Fatalf("decode row b: %v", err)
	}
	ka := make([]string, 0, len(ma))
	for k := range ma {
		ka = append(ka, k)
	}
	slices.Sort(ka)
	kb := make([]string, 0, len(mb))
	for k := range mb {
		kb = append(kb, k)
	}
	slices.Sort(kb)
	return slices.Equal(ka, kb)
}
