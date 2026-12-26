package mcp

// The presence self verbs over the real store (routeTestPool): what a session's clock_out leaves
// in the columns is what #470's audit story will assert — override_by = agent, override_set_at
// stamped — and a self verb moves no todo, no webhook and no other endpoint's presence. Skipped
// without SWITCHBOARD_TEST_DATABASE_URL.
//
// Governing: SPEC-0022 REQ "Presence Verbs", REQ "Self Verbs Are Unscoped".

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"log/slog"

	"github.com/go-chi/chi/v5"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stump-wtf/switchboard/internal/cred"
)

func TestSelfVerbsOverTheRealStoreTouchOnlyTheCallersPresence(t *testing.T) {
	pool, ctx := routeTestPool(t)
	f := newRouteFixture(t, ctx, pool)
	const slug = "presence-real-55555555"
	token, hash, prefix, err := cred.Mint()
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	ep, err := f.st.CreateEndpoint(ctx, f.agentA1, hash, prefix, slug, []string{"reviews"}, []string{"list_todos", "claim"})
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	epID := ep.ID

	h := New(f.st, slog.New(slog.NewTextHandler(discardWriter{}, nil)))
	r := chi.NewRouter()
	r.Mount("/mcp", h.Routes())
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	t.Cleanup(h.Close)
	client := sdk.NewClient(&sdk.Implementation{Name: "presence-test-client", Version: "0.0.1"}, nil)
	cs, err := client.Connect(ctx, &sdk.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp/" + slug,
		HTTPClient: &http.Client{Transport: bearerTransport{token}},
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	// What another endpoint's presence was before any self verb ran.
	before, err := f.st.EndpointPresence(ctx, f.epB)
	if err != nil {
		t.Fatalf("other endpoint presence: %v", err)
	}

	var out map[string]any
	callOK(t, ctx, cs, "clock_out", map[string]any{}, &out)
	if out["presence"] != "out" || out["source"] != "agent" || out["until"] != nil {
		t.Fatalf("clock_out = %v", out)
	}

	row, err := f.st.EndpointPresence(ctx, epID)
	if err != nil {
		t.Fatalf("read presence: %v", err)
	}
	if row.Override != "out" || row.OverrideBy != "agent" || row.OverrideUntil != nil || row.OverrideSetAt == nil {
		t.Fatalf("stored columns after clock_out = %+v, want an endless out override by the agent, stamped", row)
	}
	if d := time.Since(*row.OverrideSetAt); d < -time.Minute || d > 2*time.Minute {
		t.Fatalf("override_set_at = %v, want the database clock at the call", row.OverrideSetAt)
	}

	var pending map[string]any
	callOK(t, ctx, cs, "presence", map[string]any{}, &pending)
	if pending["pending"] != float64(0) {
		t.Fatalf("pending = %v, want 0 on an endpoint with no todos", pending["pending"])
	}

	callOK(t, ctx, cs, "clock_in", map[string]any{"for": "1h"}, &out)
	if out["presence"] != "in" || out["source"] != "default" {
		t.Fatalf("clock_in on an endpoint with no shift = %v, want the default once the override is cleared", out)
	}
	if row, err = f.st.EndpointPresence(ctx, epID); err != nil || row.Override != "" || row.OverrideSetAt != nil {
		t.Fatalf("stored columns after clock_in = %+v, %v; want no override", row, err)
	}

	// Nothing else moved.
	if after, err := f.st.EndpointPresence(ctx, f.epB); err != nil || after != before {
		t.Fatalf("another endpoint's presence changed: %+v -> %+v (%v)", before, after, err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM todos WHERE endpoint_id = $1 AND (ring_attempts > 0 OR last_ringed_at IS NOT NULL)`, epID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("todos charged by a self verb: %d, %v", n, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM endpoint_webhooks WHERE endpoint_id = $1`, epID).Scan(&n); err != nil {
		t.Fatalf("webhooks: %v", err)
	}

	// Revocation really closes the session, so the self verbs go with everything else (SPEC-0007).
	if err := f.st.RevokeEndpoint(ctx, epID, f.humanA); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	h.CloseEndpointSessions(epID)
	if _, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "presence", Arguments: map[string]any{}}); err == nil {
		t.Fatal("presence succeeded on a closed session")
	}
}
