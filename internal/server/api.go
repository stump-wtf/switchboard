package server

// The ADR-0023 operator API: registration vends the whole happy path in one call, over the SAME
// OAuth model as everything else.
//
// POST /api/v1/endpoints creates the agent, the vended endpoint (bearer credential + /mcp/{slug}
// URL), a scoped default queue, and a self-managed ingestion webhook bound to that queue — and
// returns every credential the operator needs in one response. The mint path reuses exactly the
// pieces the web vend wizard and the MCP create_webhook verb use (cred.Mint,
// store.VendAgentEndpoint, store.CreateWebhook), so the API is the same product surface without
// the session-gated UI.
//
// Auth is OAuth, full stop (ADR-0019/ADR-0023): every request presents an OAuth access token minted
// by an OPERATOR grant — the same authorization-code + PKCE flow the MCP surface uses, with
// resource = <base>/api — resolved to the signed-in human via store.HumanByOAuthToken. There is no
// static shared token: the CLI (cmd/switchboard) performs the flow gh-style and vends its own
// credentials, so the API's principal is always a real, accountable human.
//
// Governing: ADR-0023 REQ "Registration Vends the Whole Happy Path"; SPEC-0007 (credential hash at
// rest, one-time reveal, accountable principal); SPEC-0006 REQ "Switchboard Owns Secrets,
// Verification, and Idempotency"; ADR-0022 (endpoint-scoped ownership).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/lease"
	"github.com/stump-wtf/switchboard/internal/manage"
	"github.com/stump-wtf/switchboard/internal/mcp"
	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/store"
	"github.com/stump-wtf/switchboard/internal/vend"
)

// apiHandler serves the /api/v1 operator surface.
type apiHandler struct {
	st   *store.Store
	base string // cfg.BaseURL, no trailing slash
	log  *slog.Logger
	// endpointRevoked tears down a revoked endpoint's live MCP sessions. It is the SAME hook the
	// web UI's revoke and the expiry reaper ring: revoking over the API must not leave an agent
	// holding an open stream on a credential that no longer exists. Nil is tolerated (tests that
	// build the API without an MCP handler) and simply skips the teardown.
	endpointRevoked func(endpointID string)
	// replayGuard validates the replay targets a vend names (api_replay_targets.go): the shared SSRF
	// guard's defaults, the same rules replay_webhook_event applies. Governing: SPEC-0033 REQ "Owned
	// Replay Targets".
	replayGuard *push.Validator
	// peerGuard is the SSRF guard every peer card fetch and the card's work url go through
	// (api_a2a_peers.go): the operator's scheme opt-in, CIDR allowlist and listen addresses. Nil
	// is the guard's https-only defaults.
	peerGuard *push.Validator
	// peerFetch overrides the card fetcher's dial step, so a DB suite can reach a local listener
	// after the guard has approved a public address. Nil is the production fetcher.
	peerFetch *a2a.CardFetcher
	// peerRefresh re-fetches a peer's cached card: on request, when staler than the TTL at next use,
	// and after a delivery failure (api_a2a_peers.go). Nil leaves refresh answering unavailable and
	// the TTL check off.
	peerRefresh *a2a.Refresher
	// rules is the rule-management code the MCP rule verbs also run (internal/manage), driven here by
	// the calling human (api_webhooks.go). Its Router is the MCP handler's sandbox when one is wired
	// (newRouter), and unavailable otherwise. Governing: SPEC-0035 REQ "Shared Implementation With MCP".
	rules manage.Rules
	// routes is the route management the MCP routing verbs also run (internal/manage), driven here by
	// the calling human. Governing: SPEC-0035 REQ "Shared Implementation With MCP", REQ "Route
	// Management".
	routes manage.Routes
	// webhooks is the webhook lifecycle (create one, rotate its secret and URL, delete it) that the
	// create_webhook, rotate_webhook and delete_webhook verbs also run (internal/manage), driven here by
	// the calling human against the ceiling on the caller's own endpoint. Governing: SPEC-0035 REQ
	// "Webhook Management", REQ "Shared Implementation With MCP".
	webhooks manage.Webhooks
	// readRL and writeRL are the per-human buckets on the webhook routes and the endpoint edit route
	// (SPEC-0035 "Rate Limiting").
	readRL, writeRL *rateLimiter
	// endpointLeaseChanged re-registers the lease-bound MCP tools on the endpoint's live sessions
	// after an edit, so their descriptions state the new default (mcp.Handler.RefreshEndpointLease).
	// Nil is tolerated, like endpointRevoked: the lease verbs read the live default regardless.
	// Governing: ADR-0043.
	endpointLeaseChanged func(endpointID string, defaultLease *int)
	// providerReadOrigins is the operator's origin allowlist confining a webhook's provider read address
	// (SWITCHBOARD_PROVIDER_READ_ALLOWED_ORIGINS), resolved once from config at startup
	// (config.Config.ProviderReadOrigins). Empty — the default, and what a test-built handler
	// has — admits any valid https address. Governing: stump.wtf/switchboard#614.
	providerReadOrigins []string
}

func newAPIHandler(st *store.Store, baseURL string, log *slog.Logger, onEndpointRevoked func(string), deciders []string) *apiHandler {
	return &apiHandler{st: st, base: strings.TrimRight(baseURL, "/"), log: log, endpointRevoked: onEndpointRevoked,
		replayGuard: push.New(),
		rules:       manage.Rules{Store: st, Humans: st, Deciders: deciders},
		routes:      manage.Routes{Store: st, Humans: st},
		webhooks:    manage.Webhooks{Store: st, Humans: st},
		readRL:      newRateLimiter(20, 40),
		writeRL:     newRateLimiter(5, 20),
	}
}

// operatorKey is the API context key carrying the resolved operator principal.
type operatorKey struct{}

// operatorFromContext returns the authenticated operator human, if any.
func operatorFromContext(ctx context.Context) (store.Human, bool) {
	h, ok := ctx.Value(operatorKey{}).(store.Human)
	return h, ok
}

// oauthGuard resolves the presented OAuth access token to its human principal (an operator grant,
// minted with resource = <base>/api). Endpoint-bound tokens and static sbk_ bearers do not resolve
// here: the operator API is a human surface, never an agent one. Every failure is a plain 401 with
// no distinction between a missing, unknown, expired, or wrong-shape credential.
func (a *apiHandler) oauthGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, raw, _ := strings.Cut(strings.TrimSpace(r.Header.Get("Authorization")), " ")
		raw = strings.TrimSpace(raw)
		if !strings.EqualFold(scheme, "Bearer") || raw == "" || strings.HasPrefix(raw, "sbk_") {
			w.Header().Set("WWW-Authenticate", `Bearer realm="switchboard-api"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		human, err := a.st.HumanByOAuthToken(r.Context(), cred.Hash(raw))
		if err != nil {
			// Unknown, expired, revoked, or wrong-shape credential — and a store failure fails
			// closed as the same plain 401 rather than an authenticated-by-accident 500. Only the
			// store failure is an operator-visible error; a rejected bearer is routine traffic.
			if errors.Is(err, store.ErrNotFound) {
				a.log.Debug("api bearer rejected")
			} else {
				a.log.Error("api bearer resolve", "err", err)
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="switchboard-api"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), operatorKey{}, human)))
	})
}

// Routes mounts the operator API. Every route requires a live operator OAuth bearer. Body caps are
// per group because a cap can only narrow: the rule routes need more than the usual 64 KiB.
func (a *apiHandler) Routes() chi.Router {
	r := chi.NewRouter()
	r.Use(a.oauthGuard)
	r.Group(func(r chi.Router) {
		r.Use(maxBytes(64 << 10))
		r.Post("/endpoints", a.VendEndpoint)
		r.Get("/endpoints", a.ListEndpoints)
		r.Post("/endpoints/{ref}/revoke", a.RevokeEndpoint)
		r.Get("/endpoints/{ref}/scope/widenings", a.ListEndpointScopeWidenings)
		// An endpoint's presence and shift are owner-only reads: ownedEndpoint answers 404 for
		// another human's endpoint. Governing: SPEC-0022 REQ-7 "Operator Presence Controls".
		r.Get("/endpoints/{ref}/presence", a.GetEndpointPresence)
		r.Post("/endpoints/{ref}/todos", a.PushTodo)
		r.Get("/agents", a.ListAgents)
		r.Get("/queues", a.ListQueues) // ADR-0048
		r.Get("/peers", a.ListPeers)
		r.Get("/peers/{ref}", a.GetPeer)
	})
	// Editing an endpoint's settings draws from the per-human write bucket, like the other SPEC-0035
	// writes. Governing: ADR-0043, SPEC-0035 "Rate Limiting".
	r.Group(func(r chi.Router) {
		r.Use(maxBytes(64<<10), a.perHuman(a.writeRL))
		r.Patch("/endpoints/{ref}", a.EditEndpoint)
		// Clocking an endpoint in or out and setting its shift are operator writes on an endpoint
		// the caller owns: the edit route's bucket, the same ownership check and 409 on a revoked
		// endpoint. Governing: SPEC-0022 REQ-7, REQ-2 "Shift Schedule".
		r.Put("/endpoints/{ref}/presence", a.SetEndpointPresence)
		r.Delete("/endpoints/{ref}/presence", a.ClearEndpointPresence)
		r.Put("/endpoints/{ref}/shift", a.SetEndpointShift)
		// A widen changes an endpoint's grant, so it shares the edit route's write bucket.
		// Governing: ADR-0049 (proposed).
		r.Post("/endpoints/{ref}/scope/widen", a.WidenEndpointScope)
		// Pausing a queue is an operator write (ADR-0048): same bucket as the others.
		r.Post("/queues/{queue}/pause", a.PauseQueue)
		r.Post("/queues/{queue}/resume", a.ResumeQueue)
		// Registering a peer is an operator write that makes switchboard an outbound HTTP client:
		// same write bucket, same 64 KiB cap (SPEC-0039 "Rate Limiting", "Request Body Size Limits").
		r.Post("/peers", a.RegisterPeer)
		r.Post("/peers/{ref}/refresh", a.RefreshPeer)
	})
	a.webhookRoutes(r)
	return r
}

// --- request/response shapes ---

type vendEndpointIn struct {
	// Name is the agent name; the endpoint slug derives from it.
	Name string `json:"name"`
	// Queue is the single scoped queue the endpoint drains and the webhook routes to.
	// Defaults to "inbox".
	Queue string `json:"queue,omitempty"`
	// ReplayTargets are the replay destinations the endpoint owns (first = default for a replay that
	// names none). Optional; each must pass the SSRF guard. Governing: SPEC-0033 REQ "Owned Replay
	// Targets".
	ReplayTargets []string `json:"replay_targets,omitempty"`
	// Verbs is the endpoint's MCP verb grant: verb names and/or preset names (todo, webhook-admin,
	// all), expanded and de-duplicated server-side. Absent or empty vends the narrow default — the
	// eight todo verbs — so a scripted vend no longer hands a worker lane the webhook-admin surface.
	// Unknown names are refused before anything is minted. Governing: ADR-0047.
	Verbs []string `json:"verbs,omitempty"`
	// DefaultLeaseTTLSeconds is the endpoint's default claim lease, 60 to 86400 seconds. Absent or
	// null vends with the server default (300). Out of range is refused before anything is minted.
	// Governing: ADR-0043, SPEC-0007 REQ "Endpoint Default Lease".
	DefaultLeaseTTLSeconds *int `json:"default_lease_ttl_seconds,omitempty"`
	// SourceTypes, AllowedQueues and WebhookMax name the endpoint's webhook ceiling instead of
	// taking the basics ceiling a plain vend grants. Sending any of them switches the request from
	// "basics" to "named": the fields left out keep the basics defaults (max 1, generic source
	// type, the vended queue), and every value is checked by the same rules the web wizard applies
	// before it mints. WebhookMax 0 means this endpoint gets no webhook at all, not even the vend's
	// own ingestion webhook. Governing: SPEC-0006 REQ "Webhook Self-Management Within a Vended
	// Ceiling", ADR-0012, ADR-0023.
	SourceTypes   []string `json:"source_types,omitempty"`
	AllowedQueues []string `json:"allowed_queues,omitempty"`
	WebhookMax    *int     `json:"webhook_max,omitempty"`
	// TTL is the credential lifetime, in the wizard's vocabulary (90m, 24h, 7d, 4w). Absent or empty
	// means valid until revoked. A lifetime that cannot be read is refused before anything is minted.
	// Governing: SPEC-0016 REQ "Credential Lifetime".
	TTL string `json:"ttl,omitempty"`
}

type vendWebhookOut struct {
	WebhookID string `json:"webhook_id,omitempty"`
	IngestURL string `json:"ingest_url,omitempty"`
	// TrustMode is always "token" for the vended webhook: the unguessable ingest URL is the
	// credential. It is empty only on an endpoint vended with webhook_max 0, which gets no webhook at
	// all, so the stanza stays empty rather than claiming a trust mode nothing uses. Governing: ADR-0003
	// (per-source trust model).
	TrustMode string `json:"trust_mode,omitempty"`
}

type vendEndpointOut struct {
	AgentName     string         `json:"agent_name"`
	Slug          string         `json:"slug"`
	MCPURL        string         `json:"mcp_url"`
	Token         string         `json:"token"`
	Queue         string         `json:"queue"`
	Verbs         []string       `json:"verbs"`
	ReplayTargets []string       `json:"replay_targets"`
	Webhook       vendWebhookOut `json:"webhook"`
	// MCPJSON is the ready-to-paste .mcp.json stanza wiring an MCP client to the endpoint with the
	// credential embedded — byte-identical to the web reveal's wiring (internal/mcp).
	MCPJSON   json.RawMessage `json:"mcp_json,omitempty"`
	ExpiresAt *string         `json:"expires_at,omitempty"`
	endpointLeaseOut
}

// endpointLeaseOut is the default-lease pair every endpoint shape carries, under the same names on
// every surface (MCP get_default_lease included): the endpoint's own setting, null when it uses the
// server default, and the lease a claim with no lease_ttl_seconds actually gets.
// Governing: ADR-0043, SPEC-0007 REQ "Endpoint Default Lease".
type endpointLeaseOut struct {
	DefaultLeaseTTLSeconds   *int `json:"default_lease_ttl_seconds"`
	EffectiveLeaseTTLSeconds int  `json:"effective_lease_ttl_seconds"`
}

func leaseOut(def *int) endpointLeaseOut {
	return endpointLeaseOut{DefaultLeaseTTLSeconds: def, EffectiveLeaseTTLSeconds: lease.EffectiveSeconds(def)}
}

type agentOut struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type endpointOut struct {
	// ID is the endpoint's stable identifier. Slug is the friendly handle an operator reads and
	// types; ID is what the web UI's own routes use. Both address an endpoint on the revoke route.
	ID        string   `json:"id"`
	Slug      string   `json:"slug"`
	AgentName string   `json:"agent_name"`
	State     string   `json:"state"`
	Queues    []string `json:"queues"`
	Verbs     []string `json:"verbs"`
	// ReplayTargets are the endpoint's owned replay destinations, shown only to its owner.
	ReplayTargets []string `json:"replay_targets"`
	ExpiresAt     *string  `json:"expires_at,omitempty"`
	endpointLeaseOut
}

// endpointOutFrom projects an owner-scoped card into the API shape. It never carries a credential.
func endpointOutFrom(c store.EndpointCard) endpointOut {
	e := endpointOut{
		ID: c.ID, Slug: c.Slug, AgentName: c.AgentName, State: c.State,
		Queues: c.ScopeQueues, Verbs: c.ScopeVerbs, ReplayTargets: nonNilStrings(c.ReplayTargets),
		endpointLeaseOut: leaseOut(c.DefaultLeaseTTLSeconds),
	}
	if c.ExpiresAt != nil {
		s := c.ExpiresAt.UTC().Format(time.RFC3339)
		e.ExpiresAt = &s
	}
	return e
}

// VendEndpoint is the one-call mint: agent + endpoint + queue + webhook. Every default is chosen so
// an operator POSTs a name and gets a working webhook→todo→doorbell loop back. Any failure after
// the endpoint mint but before the webhook mint leaves a working MCP-only endpoint (the operator
// can create the webhook over MCP), so the error is reported honestly rather than pretending the
// whole mint failed.
func (a *apiHandler) VendEndpoint(w http.ResponseWriter, r *http.Request) {
	human, _ := operatorFromContext(r.Context())
	var in vendEndpointIn
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	in.Queue = strings.TrimSpace(in.Queue)
	if in.Name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}
	if in.Queue == "" {
		in.Queue = "inbox"
	}
	// Owned replay targets are checked by the SSRF guard BEFORE anything is minted, so a refused
	// target leaves no agent and no endpoint. Governing: SPEC-0033 REQ "Owned Replay Targets".
	replayTargets, err := normalizeReplayTargets(r.Context(), a.replayGuard, in.ReplayTargets)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// The default lease is refused out of range BEFORE anything is minted, in SPEC-0035's error
	// shape. Governing: ADR-0043.
	if in.DefaultLeaseTTLSeconds != nil {
		if err := lease.ValidateDefault(*in.DefaultLeaseTTLSeconds); err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_argument", leaseRangeMessage(), nil)
			return
		}
	}

	// The verb grant: what the spec names, or the narrow default when it names nothing (ADR-0047), so
	// an operator POSTing just a name gets a working todo-drain endpoint and nothing more. A name that
	// is neither a verb nor a preset is refused here, BEFORE anything is minted, in SPEC-0035's error
	// shape — a typo that silently granted less than the operator meant is the failure mode to avoid.
	verbs, err := mcp.VendVerbGrant(in.Verbs)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_argument", "verbs: "+err.Error(), nil)
		return
	}

	// The webhook ceiling and the credential lifetime are validated here, BEFORE anything is minted,
	// by the same rules the web wizard applies (internal/vend): an endpoint vended by a script with a
	// scope the wizard would have refused is a permanent artifact carrying the looser rule, and the
	// only repair is to revoke it. Governing: SPEC-0007 (scope is immutable), SPEC-0006, SPEC-0016.
	ceiling, err := resolveVendCeiling(in, verbs, in.Queue)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_argument", err.Error(), nil)
		return
	}
	var expiresAt *time.Time
	if ttl := strings.TrimSpace(in.TTL); ttl != "" {
		d, err := vend.ParseLifetime(ttl)
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, "invalid_argument", "ttl: "+err.Error(), nil)
			return
		}
		exp := time.Now().Add(d).UTC()
		expiresAt = &exp
	}

	token, hash, prefix, err := cred.Mint()
	if err != nil {
		a.fail(w, "mint credential", err)
		return
	}
	slug, err := store.MintSlug(in.Name)
	if err != nil {
		a.fail(w, "mint slug", err)
		return
	}

	// The ceiling this endpoint is vended with, resolved (and validated) above. Governing: ADR-0023,
	// SPEC-0006.
	res, err := a.st.VendAgentEndpoint(r.Context(), store.VendParams{
		OwnerHumanID: human.ID, Name: in.Name,
		CredHash: hash, CredPrefix: prefix, Slug: slug,
		Queues: []string{in.Queue}, Verbs: verbs,
		ExpiresAt:              expiresAt,
		WebhookMax:             ceiling.Max,
		WebhookSourceTypes:     ceiling.SourceTypes,
		WebhookQueues:          ceiling.Queues,
		ReplayTargets:          replayTargets,
		DefaultLeaseTTLSeconds: in.DefaultLeaseTTLSeconds,
	})
	if err != nil {
		a.fail(w, "vend endpoint", err)
		return
	}
	ep := res.Endpoint

	// The vend's own ingestion webhook, minted through the same store path the MCP create_webhook verb
	// uses. Generic source type → token trust mode → no signing secret; the unguessable URL is the
	// credential. An operator who names webhook_max 0 has asked for an MCP-only endpoint, so nothing
	// is minted and the response carries no webhook. Governing: SPEC-0006, ADR-0012.
	out := vendEndpointOut{
		AgentName: res.AgentName, Slug: ep.Slug,
		MCPURL: mcp.EndpointURL(a.base, ep.Slug),
		Token:  token, Queue: in.Queue, Verbs: ep.ScopeVerbs, ReplayTargets: replayTargets,
		MCPJSON:          json.RawMessage(mcp.ClientConfigJSON(a.base, ep.Slug, token)),
		endpointLeaseOut: leaseOut(ep.DefaultLeaseTTLSeconds),
	}
	if ep.ExpiresAt != nil {
		s := ep.ExpiresAt.UTC().Format(time.RFC3339)
		out.ExpiresAt = &s
	}
	if !ceiling.AutoWebhook {
		writeJSON(w, http.StatusCreated, out)
		return
	}
	ingestToken, err := mintAPIIngestToken()
	if err != nil {
		a.fail(w, "mint ingest token", err)
		return
	}
	webhook, err := a.st.CreateWebhook(r.Context(), ep.ID, "generic", in.Queue, "token", ingestToken, "", 1)
	if err != nil {
		// The endpoint exists and works over MCP; say so instead of a bare 500.
		a.log.Error("api vend webhook mint", "slug", ep.Slug, "err", err)
		writeJSON(w, http.StatusCreated, out)
		return
	}
	out.Webhook = vendWebhookOut{
		WebhookID: webhook.ID, IngestURL: a.base + "/webhooks/w/" + ingestToken, TrustMode: "token",
	}
	writeJSON(w, http.StatusCreated, out)
}

// ListEndpoints returns the authenticated operator's vended endpoints — the machine twin of the
// Endpoints view, WITHOUT credentials: tokens are revealed exactly once at mint (SPEC-0007).
func (a *apiHandler) ListEndpoints(w http.ResponseWriter, r *http.Request) {
	human, _ := operatorFromContext(r.Context())
	cards, err := a.st.ListEndpointCards(r.Context(), human.ID)
	if err != nil {
		a.fail(w, "list endpoints", err)
		return
	}
	out := make([]endpointOut, 0, len(cards))
	for _, c := range cards {
		out = append(out, endpointOutFrom(c))
	}
	writeJSON(w, http.StatusOK, out)
}

// ListAgents returns the authenticated operator's registered agents.
func (a *apiHandler) ListAgents(w http.ResponseWriter, r *http.Request) {
	human, _ := operatorFromContext(r.Context())
	agents, err := a.st.ListAgents(r.Context(), human.ID)
	if err != nil {
		a.fail(w, "list agents", err)
		return
	}
	out := make([]agentOut, 0, len(agents))
	for _, ag := range agents {
		out = append(out, agentOut{ID: ag.ID, Name: ag.Name, Description: ag.Description})
	}
	writeJSON(w, http.StatusOK, out)
}

// RevokeEndpoint kills one endpoint: its stored credential stops authenticating and its live MCP
// sessions are torn down immediately. {ref} is the slug an operator reads off `endpoint list`, or
// the endpoint id — both are accepted because the web UI addresses endpoints by id and a human
// addresses them by name, and making the caller convert between the two is a papercut with no
// security value (the lookup is scoped to the operator's own endpoints either way).
//
// Revocation is terminal and there is no un-revoke: SPEC-0007 says a changed scope means a new
// endpoint, not an edited one. Re-revoking an already-revoked endpoint is therefore reported as a
// conflict rather than a success, so a script cannot mistake "it was already dead" for "I killed
// it just now" — the two mean different things when you are rotating a leaked credential.
//
// Governing: SPEC-0007 REQ "Revoke = Kill the Endpoint"; ADR-0008.
func (a *apiHandler) RevokeEndpoint(w http.ResponseWriter, r *http.Request) {
	human, _ := operatorFromContext(r.Context())
	found, ok := a.ownedEndpoint(w, r, "revoke endpoint")
	if !ok {
		return
	}
	if found.State != "active" {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "endpoint is already " + found.State, "slug": found.Slug, "state": found.State})
		return
	}
	if err := a.st.RevokeEndpoint(r.Context(), found.ID, human.ID); err != nil {
		a.fail(w, "revoke endpoint", err)
		return
	}
	if a.endpointRevoked != nil {
		a.endpointRevoked(found.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": found.ID, "slug": found.Slug, "agent_name": found.AgentName, "state": "revoked"})
}

// ownedEndpoint resolves {ref} — the slug an operator reads, or the id — among the caller's OWN
// endpoints. Unknown and another operator's endpoints are the same answer, already written to w:
// the caller learns nothing about endpoints that are not theirs. Governing: ADR-0022, SPEC-0007
// REQ "Human as Accountable Principal".
func (a *apiHandler) ownedEndpoint(w http.ResponseWriter, r *http.Request, what string) (store.EndpointCard, bool) {
	human, _ := operatorFromContext(r.Context())
	ref := chi.URLParam(r, "ref")
	cards, err := a.st.ListEndpointCards(r.Context(), human.ID)
	if err != nil {
		a.fail(w, what, err)
		return store.EndpointCard{}, false
	}
	for _, c := range cards {
		if c.Slug == ref || c.ID == ref {
			return c, true
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]any{
		"error": "no endpoint by that name or id belongs to you", "code": "not_found"})
	return store.EndpointCard{}, false
}

// --- operator hand-off (ADR-0040) ---

const (
	// pushSource is the source, family and trust mode of an operator hand-off's delivery event.
	pushSource = "operator"
	// maxPushTitle bounds a hand-off's title: it is the doorbell's one line, and a paragraph there
	// is a payload, not a title.
	maxPushTitle = 200
	// maxPushKey bounds the operator-supplied idempotency key — the ceiling the generic receivers
	// put on a sender-supplied delivery id.
	maxPushKey = 256
)

type pushTodoIn struct {
	// Queue must be one of the endpoint's vended queues; an endpoint that drains exactly one
	// needs none.
	Queue string `json:"queue,omitempty"`
	Title string `json:"title"`
	// Kind is what list_todos reports; defaults to "operator".
	Kind string `json:"kind,omitempty"`
	// Payload is optional JSON handed to the agent verbatim. The body decoder has already
	// validated it as JSON by the time it lands here.
	Payload json.RawMessage `json:"payload,omitempty"`
	// Key makes the push idempotent within the endpoint: the same key returns the existing live
	// todo instead of minting another.
	Key string `json:"key,omitempty"`
}

type pushTodoOut struct {
	ID         string `json:"id"`
	EndpointID string `json:"endpoint_id"`
	Slug       string `json:"slug"`
	Queue      string `json:"queue"`
	State      string `json:"state"`
	// Created is false when Key matched a live todo: nothing was minted and nothing was rung.
	Created bool  `json:"created"`
	EventID int64 `json:"event_id"`
}

// PushTodo is the operator's hand: POST /api/v1/endpoints/{ref}/todos mints one todo on an
// endpoint the caller owns and rings its doorbell. It records the hand-off as a delivery event —
// source, family and trust mode "operator", verified, verify_detail naming the human — and fans it
// out through the same CreateEventTodos path an ingest receiver uses, so nothing downstream is
// special-cased: the store's doorbell hook fires because the event is verified (SPEC-0011 sender
// gate), the heartbeat sweep and the pull path apply their existing predicates, the board shows an
// operator badge, and history shows who handed the work over. The title and payload are the
// agent's untrusted input like any todo's. Governing: ADR-0040; SPEC-0011 scenario
// "Operator-authored todo is pushed"; ADR-0022 (owner-only, queue inside the vended scope).
//
// @justinabrahms 09/13/2026 - Added: the only way for a human to hand their own agent a todo was
// to impersonate a producer on its ingest URL, which recorded the hand-off as anonymous and
// unverified — exactly what the trust model exists to flag.
func (a *apiHandler) PushTodo(w http.ResponseWriter, r *http.Request) {
	human, _ := operatorFromContext(r.Context())
	found, ok := a.ownedEndpoint(w, r, "push todo")
	if !ok {
		return
	}
	var in pushTodoIn
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		// The route's maxBytes(64 KiB) wraps the body, so a read past the cap surfaces as a
		// *http.MaxBytesError — a 413, told apart from a mistyped body's 400 the way the
		// friend-intake route splits them. Governing: SPEC-0012 REQ "Request Body Size Limits".
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "request body exceeds 64 KiB; put the detail in a smaller payload", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	in.Title, in.Queue = strings.TrimSpace(in.Title), strings.TrimSpace(in.Queue)
	in.Kind, in.Key = strings.TrimSpace(in.Kind), strings.TrimSpace(in.Key)
	switch {
	case in.Title == "":
		http.Error(w, "title is required", http.StatusBadRequest)
		return
	case len(in.Title) > maxPushTitle:
		http.Error(w, fmt.Sprintf("title is over %d bytes; put the detail in payload", maxPushTitle), http.StatusBadRequest)
		return
	case len(in.Key) > maxPushKey:
		http.Error(w, fmt.Sprintf("key is over %d bytes", maxPushKey), http.StatusBadRequest)
		return
	}
	if in.Queue == "" {
		if len(found.ScopeQueues) != 1 {
			http.Error(w, "queue is required: the endpoint drains "+strings.Join(found.ScopeQueues, ", "), http.StatusBadRequest)
			return
		}
		in.Queue = found.ScopeQueues[0]
	}
	if !slices.Contains(found.ScopeQueues, in.Queue) {
		http.Error(w, fmt.Sprintf("queue %q is outside the endpoint's scope (%s)", in.Queue, strings.Join(found.ScopeQueues, ", ")), http.StatusBadRequest)
		return
	}
	if found.State != "active" {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "endpoint is " + found.State, "slug": found.Slug, "state": found.State})
		return
	}
	if in.Kind == "" {
		in.Kind = pushSource
	}
	payload := []byte(in.Payload)
	if len(payload) == 0 {
		payload = []byte(`{}`)
	}
	// Without a key every push is new work. With one, the key is scoped to the endpoint so two
	// operators' keys — or one operator's keys on two endpoints — never collide (ADR-0022).
	key := in.Key
	if key == "" {
		key = rand.Text()
	}
	key = found.ID + ":" + key

	eventID, out, err := a.st.CreateEventTodos(r.Context(), store.EventInput{
		Source: pushSource, Family: pushSource, EventType: in.Kind, ExternalID: key,
		TrustMode: pushSource, Verified: true,
		VerifyDetail: "operator-authored over /api/v1 by " + operatorName(human) + " (" + human.ID + ")",
		ContentType:  "application/json", Headers: []byte(`{}`), Payload: payload, SourceIP: remoteIP(r),
		EndpointID: found.ID,
	}, []string{found.ID}, store.CreateTodoParams{
		Queue: in.Queue, Source: pushSource, Kind: in.Kind, Title: in.Title,
		Payload: payload, IdempotencyKey: key,
	})
	if err != nil {
		a.fail(w, "push todo", err)
		return
	}
	if len(out) != 1 {
		a.fail(w, "push todo", fmt.Errorf("fan-out minted %d todos for one target", len(out)))
		return
	}
	td := out[0]
	a.log.Info("api todo pushed", "human", human.ID, "slug", found.Slug, "todo_id", td.Todo.ID,
		"queue", td.Todo.Queue, "created", td.New)
	writeJSON(w, http.StatusCreated, pushTodoOut{
		ID: td.Todo.ID, EndpointID: found.ID, Slug: found.Slug, Queue: td.Todo.Queue,
		State: td.Todo.State, Created: td.New, EventID: eventID,
	})
}

// remoteIP is the caller's address without the port, the way the ingest receivers record it:
// events.source_ip is inet, and "host:port" is not an inet.
func remoteIP(r *http.Request) string {
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	return strings.Trim(host, "[]")
}

// operatorName is the readable half of a hand-off's attribution: display name, else email, else
// the human's `<issuer>|<subject>` (the SPEC-0033 operator form; a subject alone no longer names a
// human once two issuers can issue the same one). The human id follows it in verify_detail, so the
// name is a courtesy, not the key.
func operatorName(h store.Human) string {
	subject := h.OIDCSubject
	if h.Issuer != "" {
		subject = h.Issuer + "|" + h.OIDCSubject
	}
	for _, s := range []string{h.DisplayName, h.Email, subject} {
		if s != "" {
			return s
		}
	}
	return pushSource
}

func (a *apiHandler) fail(w http.ResponseWriter, what string, err error) {
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "not found", http.StatusBadRequest)
		return
	}
	if errors.Is(err, store.ErrReservedQueue) {
		// SPEC-0026 REQ-6: the quarantine queue is not a queue to vend or push onto.
		http.Error(w, `the queue name "quarantine" is reserved`, http.StatusBadRequest)
		return
	}
	a.log.Error("api "+what, "err", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// mintAPIIngestToken mirrors the MCP verb's ingest-token mint: 128 bits of CSPRNG hex, non-secret
// routing token for a token-trust webhook.
func mintAPIIngestToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("api: mint ingest token: %w", err)
	}
	return hex.EncodeToString(b), nil
}
