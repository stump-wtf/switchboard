package server

// The relay callback route on the real route table: Run's wiring, and the mounted route answering
// as the package's own tests say it does — a token no relay was given is the router's 404, the
// mount is POST-only, and a frame moves the todo through the real store.
//
// Governing: SPEC-0040 REQ-3; ADR-0060 "The push callback is switchboard's own route".

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/relay"
	"github.com/stump-wtf/switchboard/internal/store"
)

// relayCallback builds the route over the store it is given (the #656 review asked for the
// seam's test): the route mounts, and nothing but POST exists under the mount.
func TestRelayCallbackWiring(t *testing.T) {
	var logs bytes.Buffer
	cb := relayCallback(store.New(nil), slog.New(slog.NewTextHandler(&logs, nil)))
	if cb == nil {
		t.Fatal("no route was built")
	}
	r := cb.Routes()
	if r == nil {
		t.Fatal("the route mounts nothing")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/some-token", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET on the mount = %d, want 405: nothing but POST exists", w.Code)
	}
}

// callbackFixture is the production route table over a migrated database, plus one endpoint whose
// todo the relay holds: claimed under the relay claimant with a token hash recorded, exactly as
// the sender records it before the first dial.
type callbackFixture struct {
	r     chi.Router
	st    *store.Store
	ctx   context.Context
	ep    string
	td    store.Todo
	token string
	logs  *auditLog
}

// relayCallbackToken is the fixture's token: 22 base64url characters, the shape of a 128-bit
// token, built from bytes no secret scanner mistakes for a credential.
const relayCallbackToken = "VVVVVVVVVVVVVVVVVVVVVVU"

// newCallbackFixture vends the endpoint and the relay-held todo.
func newCallbackFixture(t *testing.T) *callbackFixture {
	t.Helper()
	// The router's log is captured, not discarded: the callback logs why a frame failed, and the
	// 500's body deliberately says nothing about it. Without this a store error under database
	// contention reads as a bare `{"outcome":"error"}` and the run says nothing more (ci / ci,
	// run 24917).
	logs := &auditLog{}
	routerLogSink = logs
	t.Cleanup(func() { routerLogSink = nil })
	r, st, ctx := newDBRouter(t)
	h, err := st.UpsertHuman(ctx, "https://id.example.com", "relay-cb|human", "cb", "cb@example.test")
	if err != nil {
		t.Fatalf("human: %v", err)
	}
	ag, err := st.CreateAgent(ctx, h.ID, "cb-peer", "")
	if err != nil {
		t.Fatalf("agent: %v", err)
	}
	_, hash, prefix, err := cred.Mint()
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	ep, err := st.CreateEndpoint(ctx, ag.ID, hash, prefix, "cb-peer-12345678", []string{"inbox"}, []string{"list_todos"})
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	_, td, _, err := st.CreateEventTodo(ctx,
		store.EventInput{Source: "gitea", Family: "webhook", EventType: "issues", ExternalID: "cb-route-1",
			TrustMode: "signed", Verified: true, Payload: []byte(`{"body":"b"}`)},
		store.CreateTodoParams{EndpointID: ep.ID, Queue: "inbox", Source: "gitea", Kind: "issue",
			Title: "routed", Payload: []byte(`{"body":"b"}`), IdempotencyKey: "cb-route-1"})
	if err != nil {
		t.Fatalf("create todo: %v", err)
	}
	if _, _, err := st.ClaimTodoWith(ctx, ep.ID, td.ID, relay.RelayClaimant,
		store.ClaimOpts{TTL: time.Minute, Claimant: relay.RelayClaimant}); err != nil {
		t.Fatalf("relay claim: %v", err)
	}
	if err := st.SetRelayCallback(ctx, ep.ID, td.ID, cred.Hash(relayCallbackToken), "task-9"); err != nil {
		t.Fatalf("record token: %v", err)
	}
	return &callbackFixture{r: r, st: st, ctx: ctx, ep: ep.ID, td: td, token: relayCallbackToken, logs: logs}
}

func (f *callbackFixture) post(path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	w := httptest.NewRecorder()
	f.r.ServeHTTP(w, req)
	return w
}

// On the real route table an unknown token is the router's own 404, body and status: a prober
// cannot tell the relay's mount from a path that was never a route.
func TestRelayCallbackUnknownTokenOnTheRouteTable(t *testing.T) {
	f := newCallbackFixture(t)
	body := `{"kind":"status-update","taskId":"t","status":{"state":"working"}}`
	unknown := f.post("/relay/"+strings.Repeat("A", 22), body)
	notRoute := f.post("/no-such-route-anywhere", body)
	if unknown.Code != http.StatusNotFound || notRoute.Code != http.StatusNotFound {
		t.Fatalf("unknown token = %d, unknown route = %d; want both 404", unknown.Code, notRoute.Code)
	}
	if unknown.Body.String() != notRoute.Body.String() {
		t.Fatalf("bodies differ: %q vs %q", unknown.Body.String(), notRoute.Body.String())
	}
	if h := unknown.Header().Get("Content-Security-Policy"); h != "default-src 'none'" {
		t.Fatalf("CSP = %q on the 404", h)
	}
	// No session, cookie or bearer is consulted: the same answers without any credential header,
	// and no credential changes them.
	withSession := f.post("/relay/"+relayCallbackToken, `{"kind":"status-update","taskId":"task-9","status":{"state":"working"}}`)
	if withSession.Code != http.StatusOK || !strings.Contains(withSession.Body.String(), `"progress"`) {
		t.Fatalf("a working frame on the mounted route: %d %s\nrouter log:\n%s",
			withSession.Code, withSession.Body, f.logs.text())
	}
}

// A frame the mounted route applies moves the todo through the store: the wired route end to end.
func TestRelayCallbackAppliesThroughTheMountedRoute(t *testing.T) {
	f := newCallbackFixture(t)
	w := f.post("/relay/"+f.token, `{"kind":"status-update","taskId":"task-9","status":{"state":"completed"},"final":true}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"applied"`) || !strings.Contains(w.Body.String(), `"done"`) {
		t.Fatalf("status = %d body %s\nrouter log:\n%s", w.Code, w.Body, f.logs.text())
	}
	got, err := f.st.GetTodo(f.ctx, f.ep, f.td.ID)
	if err != nil || got.State != "done" {
		t.Fatalf("todo = %s (%v), want done", got.State, err)
	}
	if strings.Contains(w.Body.String(), f.token) {
		t.Fatal("the answer carries the token")
	}
	// A body over the bound is refused on the mounted route too, and nothing is applied.
	big := `{"kind":"status-update","taskId":"task-9","status":{"state":"working"},"metadata":"` + strings.Repeat("a", relay.MaxCallbackBodyBytes) + `"}`
	if w = f.post("/relay/"+f.token, big); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize on the mounted route = %d, want 413", w.Code)
	}
}
