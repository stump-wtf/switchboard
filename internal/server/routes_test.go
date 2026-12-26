// Route-table security baseline tests for the switchboard HTTP surface. These build the REAL
// router (the same newRouter Run uses) and walk its route table, so every registered route must be
// explicitly classified — session-gated, bearer-gated, or deliberately public — and a new route
// that is not classified fails the suite. Auth-by-default, enforced by test.
// Governing: SPEC-0012 REQ "Screen Set and Routes" (public GET /login and the dual-mode GET /
// landing; every data route behind RequireHuman); SPEC-0013 REQ "Information Architecture and
// Navigation" (GET / renders the Board for an authenticated operator).
package server

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/auth"
	"github.com/stump-wtf/switchboard/internal/config"
	"github.com/stump-wtf/switchboard/internal/ingest"
	mcpsrv "github.com/stump-wtf/switchboard/internal/mcp"
	"github.com/stump-wtf/switchboard/internal/oauthsrv"
	"github.com/stump-wtf/switchboard/internal/store"
	"github.com/stump-wtf/switchboard/internal/web"
)

// newTestRouter builds the production route table without a database. That is safe for anonymous
// requests: RequireHuman rejects on the missing session cookie and the bearer surfaces reject on
// the missing Authorization header, both before any store call.
func newTestRouter(t *testing.T) chi.Router {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.Config{BaseURL: "https://sb.example.com", Version: "test"}
	st := store.New(nil)
	authr, err := auth.New(context.Background(), cfg, st, log)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	webh, err := web.New(st, cfg, log)
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	hub := ingest.NewHub()
	mcph := mcpsrv.New(st, log)
	t.Cleanup(mcph.Close)
	return newRouter(routerDeps{
		st:    st,
		authr: authr,
		webh:  webh,
		ing:   ingest.New(st, hub, log, ingest.Config{}),
		mcp:   mcph,
		a2a:   a2a.New(st, log),
		oauth: oauthsrv.New(st, cfg.BaseURL, log),
		ping:  func(context.Context) error { return nil },
		cfg:   cfg,
		log:   log,
	})
}

// newTestRouterA2A is newTestRouter with the A2A capability flag enabled, for tests of the
// flag-gated advanced surface (agent card, friend intake, /a2a mount). Governing: ADR-0023.
func newTestRouterA2A(t *testing.T) chi.Router {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.Config{BaseURL: "https://sb.example.com", A2AEnabled: true}
	st := store.New(nil)
	authr, err := auth.New(context.Background(), cfg, st, log)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	webh, err := web.New(st, cfg, log)
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	hub := ingest.NewHub()
	mcph := mcpsrv.New(st, log)
	t.Cleanup(mcph.Close)
	return newRouter(routerDeps{
		cfg:   cfg,
		st:    st,
		authr: authr,
		webh:  webh,
		ing:   ingest.New(st, hub, log, ingest.Config{}),
		mcp:   mcph,
		a2a:   a2a.New(st, log),
		oauth: oauthsrv.New(st, cfg.BaseURL, log),
		ping:  func(context.Context) error { return nil },
		log:   log,
	})
}

// sessionRoutes is the exact set of session-gated (RequireHuman) web routes — the SPEC-0012 screen
// set plus the SPEC-0013 Board landing and the SSE stream. Anonymous requests MUST be redirected
// to /login, and the set itself is asserted, so dropping a route from the RequireHuman group (or
// adding one without updating this contract) fails.
var sessionRoutes = map[string]bool{
	"GET /todos":                  true, // Todos view (SPEC-0013 durable-queue table)
	"GET /todos/{id}":             true, // Todo detail drawer (fragment / standalone)
	"GET /endpoints":              true, // Endpoints view (SPEC-0015 vended-endpoint cards)
	"GET /endpoints/quick":        true, // one-step quick vend page (ADR-0023)
	"POST /endpoints/quick":       true, // quick vend submit / mint + one-time reveal
	"GET /endpoints/vend":         true, // vend wizard start (mints server-side step state)
	"GET /endpoints/vend/persona": true, // legacy redirect to /endpoints/vend/agent
	"GET /endpoints/vend/{step}":  true, // vend wizard step pages (SPEC-0015 wizard pattern)
	"POST /endpoints/vend/{step}": true, // step submit / confirm-step mint
	// Providers view + lifecycle (SPEC-0017): the view over the runtime registry, the shared
	// confirmation modal, and the disable/enable/rotate/remove POSTs — all session-gated.
	"POST /endpoints/vend":      true, // direct single-form mint + one-time reveal
	"GET /agents":               true, // retired SPEC-0012 screen — 303-redirects to /endpoints
	"GET /agents/{id}":          true, // retired SPEC-0012 screen — 303-redirects to /endpoints
	"GET /events":               true,
	"POST /todos/{id}/claim":    true, // operator claim (Board feed + Todos view)
	"POST /todos/{id}/complete": true, // operator complete · ack (SPEC-0013)
	"POST /todos/{id}/fail":     true, // operator fail (SPEC-0013)
	"POST /todos/{id}/retry":    true, // operator retry a dead-lettered todo (SPEC-0013)
	"POST /todos/{id}/extend":   true, // operator extend lease / heartbeat (SPEC-0013)
	"POST /todos/{id}/release":  true, // operator release lease back to pending (SPEC-0013)
	// Quarantine view + actions (SPEC-0026 REQ-9): the owner's held deliveries; release, discard and
	// trust-this-actor-and-release are CSRF-gated POSTs with a 16 KiB form cap.
	"GET /quarantine":               true,
	"POST /quarantine/{id}/release": true,
	"POST /quarantine/{id}/discard": true,
	"POST /quarantine/{id}/trust":   true,
	// OAuth consent (SPEC-0016 "Authorization Code Flow With Consent"): the authorize endpoint IS
	// the flow's human gate, so both the screen and the decision POST are session-gated — an
	// anonymous authorize request must land on /login (scenario "Human absent").
	"GET /oauth/authorize":  true,
	"POST /oauth/authorize": true,
	// Device-flow consent (RFC 8628, issue #308): the same shape as the authorize screen — the page
	// and the decision POST are the flow's human gate, so both are session-gated, and an anonymous
	// hit lands on /login (the scenario "Human absent" again). Nothing about the flow can hand a
	// URL to the device, which is why it polls the token endpoint instead.
	"GET /oauth/device":           true,
	"POST /oauth/device":          true,
	"GET /endpoints/{id}/revoke":  true, // revoke confirm page (irreversible steps confirm, SPEC-0015)
	"POST /endpoints/{id}/revoke": true,
	"POST /endpoints/{id}/delete": true, // permanently delete a revoked endpoint (SPEC-0007)
	"POST /endpoints/{id}/lease":  true, // edit the default claim lease in place (ADR-0043)
	// The endpoint card's presence controls (SPEC-0022 REQ-7), owner-scoped in the store write.
	"POST /endpoints/{id}/presence":       true,
	"POST /endpoints/{id}/presence/clear": true,
	"POST /endpoints/{id}/shift":          true,
	// The endpoint card's notify-hook controls (SPEC-0024 REQ-10), owner-scoped in the store.
	"POST /endpoints/{id}/hooks/{hookID}/disable": true,
	"POST /endpoints/{id}/hooks/{hookID}/enable":  true,
	"GET /endpoints/{id}/hooks/{hookID}/delete":   true, // delete confirm page (irreversible steps confirm)
	"POST /endpoints/{id}/hooks/{hookID}/delete":  true,
	// Friends view + approval flow (SPEC-0015). All session-gated; the handlers 404 when the friending
	// capability is disabled, but auth (RequireHuman) still runs first, so anonymous → /login here too.
	// Approve/revoke GETs are the full confirm pages (irreversible steps confirm; approving is the vend).
	"GET /friends":                  true,
	"GET /friends/new":              true,
	"GET /friends/resolve":          true,
	"POST /friends":                 true,
	"GET /friends/{id}/approve":     true,
	"POST /friends/{id}/approve":    true,
	"POST /friends/{id}/decline":    true,
	"POST /friends/{id}/withdraw":   true,
	"GET /friends/{id}/revoke":      true,
	"POST /friends/{id}/revoke":     true,
	"POST /friends/{id}/unblock":    true,
	"GET /personas":                 true, // Personas view (SPEC-0015; capability-gated in the handler)
	"GET /personas/wizard":          true, // persona create wizard start (mints server-side step state)
	"GET /personas/wizard/{step}":   true, // persona wizard step pages (identity → scope → publish)
	"POST /personas/wizard/{step}":  true, // step submit / publish-step save
	"POST /personas/wizard/preview": true, // live A2A card preview from the unsaved draft (SPEC-0015)
	"GET /personas/{id}/edit":       true, // persona edit wizard start (seeded from the persona)
	"POST /personas":                true, // direct single-form create persona
	"POST /personas/{id}":           true, // update persona (incl. publish toggle)
	"POST /personas/{id}/delete":    true, // delete persona
	// A2A peers (SPEC-0039): the Peers view, the register form and the per-peer page.
	"GET /peers":  true,
	"POST /peers": true,
	// The peer page's refresh form (SPEC-0039 REQ "Card Cache and Refresh"): session + CSRF.
	"POST /peers/{id}/refresh": true,
	"GET /peers/{id}":          true,
	"POST /logout":             true,
}

// publicRoutes are the routes deliberately reachable without a session or bearer credential, each
// with its justification (SPEC-0012 security checklist: "public routes explicitly justified").
var publicRoutes = map[string]bool{
	// GET / is a dual-mode surface, mounted under auth.LoadHuman (injects the human when a live
	// session is present but never redirects): an authenticated operator gets the Board, a logged-out
	// visitor gets the public marketing Home page — the homepage, not a bounce to /login. It is
	// deliberately public and exposes nothing sensitive: the Home page is static, and the Board branch
	// still relies on the human LoadHuman injected. Anon-safety (200 landing, no operator shell) is
	// asserted by TestRootPublicLandingWhenAnonymous. Governing: SPEC-0012 REQ "Authentication
	// Boundary" (a public landing face on / opens no data route).
	"GET /":                true, // dual-mode: public landing (anon) / Board (authed) via LoadHuman
	"GET /login":           true, // the login screen itself (SPEC-0012: public GET /login)
	"GET /auth/login":      true, // OIDC initiation — must be reachable to authenticate
	"GET /auth/callback":   true, // OIDC redirect target — verified by state/nonce, not session
	"POST /auth/dev-login": true, // 404s unless SWITCHBOARD_DEV_LOGIN=1 (tested below)
	"GET /healthz":         true, // liveness probe
	"POST /dev/todos":      true, // 404s unless SWITCHBOARD_DEV_LOGIN=1 (dev loop helper)
	// NOTE (ADR-0023): the A2A Agent Card and friend-intake routes are ADVANCED, flag-gated
	// surface — registered only when SWITCHBOARD_A2A=1, so they are deliberately ABSENT from this
	// default table. TestA2AAdvancedRoutesRegisterWhenEnabled asserts the flag-on table.

	// The self-managed webhook receiver is the ONLY ingestion route (ADR-0012; the instance-wide
	// /webhooks/{github,gitea,stripe,slack,generic/*} receivers were removed in #181). The
	// unguessable path token both routes and authenticates (SPEC-0006), and the delivery is then
	// verified per-provider (HMAC/token; SPEC-0001); an unknown token 404s, so it is deliberately
	// session-free.
	"POST /webhooks/w/{token}": true,
	// The agent relay's callback (ADR-0060; SPEC-0040 REQ-3): the peer's task-state frames close
	// a relayed todo here. The unguessable 128-bit per-relay token in the path both routes and
	// authenticates, the same pattern as the webhook above; an unknown token is the router's own
	// 404, bodies are bounded at 256 KiB with unknown members refused, and each token is throttled.
	"POST /relay/{token}": true,
	// OAuth AS surface (ADR-0019; SPEC-0016): discovery documents are how an unauthenticated MCP
	// client learns to authorize at all, and RFC 7591 dynamic registration is anonymous by design
	// (public clients + PKCE) — the flow's human gate is the session-guarded consent screen, not
	// registration. Every field of a registration is validated (exact redirect-URI rules) and the
	// body is bounded; the metadata GETs read nothing from the store.
	"GET /.well-known/oauth-authorization-server":              true,
	"GET /.well-known/oauth-protected-resource/mcp/{endpoint}": true,
	"GET /.well-known/oauth-protected-resource/api":            true, // operator API discovery (ADR-0023); static JSON, no store read
	"POST /oauth/register":                                     true,
	// The token endpoint is public like the rest of the AS surface: clients are public (no client
	// secret), so the proof is PKCE possession on the code grant and the rotating refresh token on
	// the refresh grant (SPEC-0016 REQ "Token Issuance And Refresh") — never a session.
	"POST /oauth/token": true,
	// The device-authorization endpoint (RFC 8628, issue #308) is public like the rest of the AS
	// surface: it mints only a PENDING request bound to a registered client — no principal, no
	// grant — and the human gate is the session-guarded consent screen above, never here. Unknown
	// clients and off-target resource indicators are refused, and the body is bounded like a token
	// request.
	"POST /oauth/device_authorization": true,
	// A2A friend-request intake authenticates by the requesting human's OIDC-signed provenance
	// carried IN-BAND (ADR-0010/0011; SPEC-0010), not via a session cookie or bearer header —
	// missing/invalid provenance → 401 with no pending edge. Not "ungoverned public": it is
	// authenticated, just by signed provenance instead of a session.
}

// routePath turns a chi route pattern into a concrete request path.
func routePath(route string) string {
	return strings.NewReplacer(
		"{id}", "00000000-0000-0000-0000-000000000000",
		"{persona_id}", "00000000-0000-0000-0000-000000000000",
		"{name}", "x", "{endpoint}", "x", "{step}", "agent", "*", "x",
	).Replace(route)
}

func anonRequest(t *testing.T, r chi.Router, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

// TestEveryRouteClassifiedAndAnonymousRejected walks the full route table and enforces the
// authentication boundary route by route:
//   - session routes (RequireHuman group) redirect anonymous requests to /login;
//   - the vended MCP surface (/mcp) rejects anonymous requests with 401;
//   - static assets stay public;
//   - anything else must appear in publicRoutes, or the test fails (auth-by-default).
func TestEveryRouteClassifiedAndAnonymousRejected(t *testing.T) {
	r := newTestRouter(t)
	walked := map[string]bool{}
	err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		key := method + " " + route
		walked[key] = true
		switch {
		case sessionRoutes[key]:
			rec := anonRequest(t, r, method, routePath(route))
			reqPath := (&url.URL{Path: routePath(route)}).EscapedPath()
			wantBounce := "/login?return_to=" + url.QueryEscape(reqPath)
			if rec.Code != http.StatusFound || rec.Header().Get("Location") != wantBounce {
				t.Errorf("%s: anonymous got %d → %q, want 302 → %q", key, rec.Code, rec.Header().Get("Location"), wantBounce)
			}
		case strings.HasPrefix(route, "/mcp/"):
			// Vended MCP surface (ADR-0017; SPEC-0014): bearer-credential auth, no Authorization header → 401.
			rec := anonRequest(t, r, method, routePath(route))
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s: anonymous got %d, want 401", key, rec.Code)
			}
		case strings.HasPrefix(route, "/api/v1"):
			// Operator API (ADR-0023): OAuth bearer auth (operator grants) with no Authorization header → 401,
			// the same anonymous shape as the MCP surface.
			rec := anonRequest(t, r, method, routePath(route))
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s: anonymous got %d, want 401", key, rec.Code)
			}
		case strings.HasPrefix(route, "/a2a/{endpoint}"):
			// Native A2A task surface (ADR-0021; SPEC-0018): the SAME vended-endpoint bearer credential
			// the MCP surface uses gates it, so an anonymous request (no Authorization header) is
			// rejected with 401 — identically to the MCP surface and to an unauthenticated create_for.
			rec := anonRequest(t, r, method, routePath(route))
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s: anonymous got %d, want 401", key, rec.Code)
			}
		case key == "GET /metrics":
			// Prometheus scrape endpoint (ADR-0028; SPEC-0023 REQ-1): its own scrape-token bearer,
			// outside every session and endpoint group. Anonymous → 401 with an empty body, so an
			// unauthenticated prober learns no metric or queue names.
			rec := anonRequest(t, r, method, routePath(route))
			if rec.Code != http.StatusUnauthorized || rec.Body.Len() != 0 {
				t.Errorf("%s: anonymous got %d with %d body bytes, want 401 with an empty body", key, rec.Code, rec.Body.Len())
			}
		case strings.HasPrefix(route, "/static/"):
			// Embedded assets are public by design (SPEC-0012 "Static assets served from embed").
		case publicRoutes[key]:
			// Deliberately public; justified in the map above.
		default:
			t.Errorf("%s: unclassified route — new routes must be session-gated, bearer-gated, or "+
				"explicitly justified as public in this test (auth-by-default)", key)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	// The screen set itself: every SPEC-0012/0013 route must actually be registered (and gated —
	// asserted above). Catches the Board landing being dropped or moved out of RequireHuman.
	for key := range sessionRoutes {
		if !walked[key] {
			t.Errorf("%s: required session-gated route missing from the router table", key)
		}
	}
	for key := range publicRoutes {
		if !walked[key] {
			t.Errorf("%s: expected public route missing from the router table", key)
		}
	}
}

// TestRootPublicLandingWhenAnonymous: GET / for a logged-out visitor renders the public marketing
// Home page (200), not a redirect to /login and not the authenticated operator shell. This is the
// anon-safety half of the dual-mode / route: the landing exposes only static marketing content, so
// none of the session-gated navigation (the primary rail, the SSE sink, the live pill) may appear.
// The authenticated half (GET / → Board) is covered by the web package's board render tests and the
// DB-gated ownership tests. Governing: SPEC-0012 REQ "Authentication Boundary", ADR-0018.
func TestRootPublicLandingWhenAnonymous(t *testing.T) {
	r := newTestRouter(t)
	rec := anonRequest(t, r, http.MethodGet, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / anonymous: got %d, want 200 (public landing, not a /login bounce)", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`class="sb-landing"`,      // the full-bleed landing wrapper rendered
		"and patches it through.", // hero headline copy
		`href="/login"`,           // the "open the board" CTA routes an anon visitor to login
	} {
		if !strings.Contains(body, want) {
			t.Errorf("anonymous landing missing %q", want)
		}
	}
	// The authenticated shell must NOT render for an anonymous visitor.
	for _, forbidden := range []string{
		`aria-label="Primary"`,  // the session-gated navigation rail
		`sse-connect="/events"`, // the authenticated live stream
		`class="sb-sse-sink"`,   // the SSE OOB sink
	} {
		if strings.Contains(body, forbidden) {
			t.Errorf("anonymous landing leaked authenticated shell markup %q", forbidden)
		}
	}
}

// TestLoginPagePublic: the login screen renders for anonymous users — the one public web page
// (SPEC-0012 scenario "Login is public").
func TestLoginPagePublic(t *testing.T) {
	r := newTestRouter(t)
	rec := anonRequest(t, r, http.MethodGet, "/login")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /login anonymous: got %d, want 200", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, "Log in") {
		t.Fatalf("login page should render the login screen, got: %.200s", body)
	}
}

// TestDevLoginDisabledIs404: without SWITCHBOARD_DEV_LOGIN the dev-login route exists but denies
// (404), so the public classification above never opens an unauthenticated login path in prod.
func TestDevLoginDisabledIs404(t *testing.T) {
	r := newTestRouter(t)
	if rec := anonRequest(t, r, http.MethodPost, "/auth/dev-login"); rec.Code != http.StatusNotFound {
		t.Fatalf("POST /auth/dev-login with dev mode off: got %d, want 404", rec.Code)
	}
	if rec := anonRequest(t, r, http.MethodPost, "/dev/todos"); rec.Code != http.StatusNotFound {
		t.Fatalf("POST /dev/todos with dev mode off: got %d, want 404", rec.Code)
	}
}

// TestA2AAdvancedRoutesRegisterWhenEnabled pins the ADR-0023 feature-flag contract for the A2A
// advanced surface: with the flag OFF (the default router above) the Agent Card and friend-intake
// routes are ABSENT — 404, never a broken or half-open endpoint — and with SWITCHBOARD_A2A=1 the
// same routes are registered. Governing: ADR-0023 REQ "Feature Flags Hide Advanced Surfaces".
func TestA2AAdvancedRoutesRegisterWhenEnabled(t *testing.T) {
	advanced := map[string]bool{
		"GET /a/{persona_id}/.well-known/agent-card.json": true,
		"POST /a2a/friend-requests":                       true,
	}

	absent := func(r chi.Router, key string) {
		t.Helper()
		method, path, _ := strings.Cut(key, " ")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s with flag off: got %d, want 404 (route must not exist)", key, rec.Code)
		}
	}
	for key := range advanced {
		absent(newTestRouter(t), key)
	}

	present := func(r chi.Router, key string) {
		t.Helper()
		found := false
		err := chi.Walk(r, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
			if method+" "+route == key {
				found = true
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk: %v", err)
		}
		if !found {
			t.Errorf("%s with flag on: route missing from the router table", key)
		}
	}
	for key := range advanced {
		present(newTestRouterA2A(t), key)
	}
}

// TestMachineAPIOAuthGuard pins the ADR-0023 operator-API auth contract: the /api/v1 tree is
// always mounted, but only an OPERATOR OAuth bearer (a human-bound OAuth grant, ADR-0023) passes
// the guard — missing, wrong, and static sbk_-shaped bearers are all 401 before any store access.
// The vend happy path itself is covered DB-backed in mvp_e2e_test.go.
func TestMachineAPIOAuthGuard(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := config.Config{BaseURL: "https://sb.example.com"}
	st := store.New(nil)
	authr, err := auth.New(context.Background(), cfg, st, log)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	webh, err := web.New(st, cfg, log)
	if err != nil {
		t.Fatalf("web.New: %v", err)
	}
	hub := ingest.NewHub()
	mcph := mcpsrv.New(st, log)
	t.Cleanup(mcph.Close)
	r := newRouter(routerDeps{
		cfg:   cfg,
		st:    st,
		authr: authr,
		webh:  webh,
		ing:   ingest.New(st, hub, log, ingest.Config{}),
		mcp:   mcph,
		a2a:   a2a.New(st, log),
		oauth: oauthsrv.New(st, cfg.BaseURL, log),
		ping:  func(context.Context) error { return nil },
		log:   log,
	})

	post := func(auth string) int {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/endpoints", strings.NewReader(`{"name":"x"}`))
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		r.ServeHTTP(rec, req)
		return rec.Code
	}
	if got := post(""); got != http.StatusUnauthorized {
		t.Errorf("missing bearer: got %d, want 401", got)
	}
	if got := post("wrong-token"); got != http.StatusUnauthorized {
		t.Errorf("wrong bearer: got %d, want 401", got)
	}
	if got := post("sbk_definitely-not-an-operator-grant"); got != http.StatusUnauthorized {
		t.Errorf("static sbk_ bearer: got %d, want 401", got)
	}
}

// (The valid-operator-grant happy path is covered DB-backed by TestMVPRegistrationToDoorbell; a
// nil store here cannot serve it.)

// TestHealthzReportsBuildVersion: /healthz carries the build version as the X-Switchboard-Version
// response header (issue #25) so the Upgrading guide's "confirm the build actually took" step is
// checkable over HTTP, without a shell in the container. The body stays bare "ok" — existing
// probes match on it — and an empty Version (unstamped/test harness) omits the header rather
// than sending an empty one.
func TestHealthzReportsBuildVersion(t *testing.T) {
	r := newTestRouter(t)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz: got %d, want 200", rec.Code)
	}
	if got := rec.Body.String(); got != "ok\n" {
		t.Fatalf("GET /healthz body: got %q, want %q", got, "ok\n")
	}
	if got := rec.Header().Get("X-Switchboard-Version"); got != "test" {
		t.Fatalf("X-Switchboard-Version: got %q, want %q", got, "test")
	}
}
