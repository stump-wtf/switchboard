package main

// A fake switchboard deployment for the CLI tests: the RFC 9728 / 8414 discovery documents, RFC
// 7591 registration, an authorize endpoint that redirects straight back with a code (the human
// said yes), a token endpoint that verifies PKCE and rotates refresh tokens, and the /api/v1
// routes the CLI drives, behind a bearer check. It records what the CLI sent so tests can assert
// the wire shape (resource = <base>/api, S256, exact redirect URI) rather than only the outcome.

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// containsString is the fake's set test for the widen route's union.
func containsString(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

type fakeDeployment struct {
	t   *testing.T
	srv *httptest.Server

	mu               sync.Mutex
	presenceCalls    []string          // "METHOD ref tail" for every presence or shift route request seen
	presenceBody     map[string]any    // the last body a presence or shift PUT carried
	presenceState    map[string]any    // the presence shape the presence routes answer with
	presenceNote     string            // the note the presence routes add to that answer
	presenceFail     int               // when non-zero, the status the presence and shift routes answer with
	deny             bool              // authorize answers access_denied
	registered       []map[string]any  // registration bodies seen
	authorizes       []url.Values      // authorize queries seen
	codes            map[string]string // code → PKCE challenge
	tokenCalls       []url.Values      // token-endpoint forms seen
	deviceForms      []url.Values      // POST /oauth/device_authorization forms seen
	deviceCodes      map[string]string // device_code → state (pending/approved/denied/expired)
	devicePolls      map[string]int    // polls seen per device_code
	devicePending    int               // polls answered authorization_pending before the request is approved
	deviceSlowDown   int               // leading polls answered slow_down before the normal script
	deviceDeny       bool              // the device request is answered access_denied
	noDeviceEndpoint bool              // the AS metadata advertises no device_authorization_endpoint
	access           string            // the currently valid access token
	refresh          string            // the currently valid refresh token
	expiresIn        int64             // expires_in advertised on issuance
	generation       int               // bumps on every issuance
	revoked          map[string]bool   // access tokens the API rejects with 401
	apiCalls         []string          // "METHOD path" for every /api/v1 request seen
	vends            []map[string]any  // POST /api/v1/endpoints bodies seen
	edits            []map[string]any  // PATCH /api/v1/endpoints/{ref} bodies seen, "ref" added
	editStatus       int               // when non-zero, the status (and APIError body) the edit route answers with
	pushes           []map[string]any  // POST /api/v1/endpoints/{ref}/todos bodies seen, "ref" added
	pushExists       bool              // the push answers created:false, as a matched key does
	revokes          []string          // endpoint refs seen on POST /api/v1/endpoints/{ref}/revoke
	revokeStatus     int               // when non-zero, the status the revoke route answers with
	widens           []map[string]any  // POST /api/v1/endpoints/{ref}/scope/widen bodies seen, "ref" added
	widenStatus      int               // when non-zero, the status the widen route answers with
	widenQueues      []string          // the webhook queues the fake endpoint currently grants
	widenHistory     []map[string]any  // the audit trail the widenings route answers with
	endpointRows     []map[string]any  // GET /api/v1/endpoints answer
	agentRows        []map[string]any  // GET /api/v1/agents answer
	webhookRows      []map[string]any  // GET /api/v1/webhooks answer
	rulesDocs        map[string]any    // GET /api/v1/webhooks/{id}/rules answers, by webhook id
	ruleSets         []map[string]any  // PUT /api/v1/webhooks/{id}/rules bodies seen, "webhook" added
	ruleTests        []map[string]any  // POST /api/v1/webhooks/{id}/rules/test bodies seen, "webhook" added
	testAnswer       map[string]any    // the rules/test answer
	routeOwners      map[string]string // webhook id → owner endpoint id; a webhook absent here is not_found
	routeRows        map[string][]map[string]any
	routeCalls       []string        // "PUT|DELETE webhook target" for every route write seen
	unroutable       map[string]bool // targets the route add answers 403 forbidden for
	// The human webhook lifecycle (SPEC-0035): what the create/rotate/delete routes saw.
	webhookCreates []map[string]any // POST /api/v1/endpoints/{ref}/webhooks bodies seen, "endpoint" added
	createdRef     string           // the endpoint ref the last create targeted
	rotateCalls    []string         // webhook ids seen on POST /api/v1/webhooks/{id}/rotate
	deleteCalls    []string         // webhook ids seen on DELETE /api/v1/webhooks/{id}
	createStatus   int              // when non-zero, the status the create route answers with
}

func newFakeDeployment(t *testing.T) *fakeDeployment {
	t.Helper()
	f := &fakeDeployment{t: t, codes: map[string]string{}, revoked: map[string]bool{}, expiresIn: 3600,
		deviceCodes: map[string]string{}, devicePolls: map[string]int{}, devicePending: 1}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeDeployment) base() string { return f.srv.URL }

// issue mints the next access/refresh pair.
func (f *fakeDeployment) issue() map[string]any {
	f.generation++
	f.access = fmt.Sprintf("at-%d", f.generation)
	f.refresh = fmt.Sprintf("rt-%d", f.generation)
	return map[string]any{
		"access_token": f.access, "refresh_token": f.refresh,
		"expires_in": f.expiresIn, "token_type": "Bearer",
	}
}

func (f *fakeDeployment) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	base := f.srv.URL
	switch {
	case r.URL.Path == "/.well-known/oauth-protected-resource/api":
		writeJSONResponse(w, 200, map[string]any{"resource": base + "/api", "authorization_servers": []string{base}})
	case r.URL.Path == "/.well-known/oauth-authorization-server":
		doc := map[string]any{
			"issuer":                 base,
			"authorization_endpoint": base + "/oauth/authorize",
			"token_endpoint":         base + "/oauth/token",
			"registration_endpoint":  base + "/oauth/register",
		}
		if !f.noDeviceEndpoint {
			doc["device_authorization_endpoint"] = base + "/oauth/device_authorization"
		}
		writeJSONResponse(w, 200, doc)
	case r.URL.Path == "/oauth/device_authorization" && r.Method == http.MethodPost:
		if err := r.ParseForm(); err != nil {
			writeJSONResponse(w, 400, map[string]any{"error": "invalid_request"})
			return
		}
		f.deviceForms = append(f.deviceForms, r.PostForm)
		if r.PostForm.Get("client_id") != "cid-test" || r.PostForm.Get("resource") != base+"/api" {
			writeJSONResponse(w, 400, map[string]any{"error": "invalid_target"})
			return
		}
		code := fmt.Sprintf("dev-%d", len(f.deviceCodes)+1)
		f.deviceCodes[code] = "pending"
		writeJSONResponse(w, 200, map[string]any{
			"device_code":               code,
			"user_code":                 "VKTR-JWPF",
			"verification_uri":          base + "/oauth/device",
			"verification_uri_complete": base + "/oauth/device?user_code=VKTR-JWPF",
			"expires_in":                600,
			"interval":                  1,
		})
	case r.URL.Path == "/oauth/register" && r.Method == http.MethodPost:
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSONResponse(w, 400, map[string]any{"error": "invalid_client_metadata"})
			return
		}
		f.registered = append(f.registered, body)
		writeJSONResponse(w, 201, map[string]any{"client_id": "cid-test", "redirect_uris": body["redirect_uris"]})
	case r.URL.Path == "/oauth/authorize":
		q := r.URL.Query()
		f.authorizes = append(f.authorizes, q)
		redirect, err := url.Parse(q.Get("redirect_uri"))
		if err != nil || q.Get("client_id") != "cid-test" || q.Get("code_challenge_method") != "S256" ||
			q.Get("resource") != base+"/api" || q.Get("code_challenge") == "" {
			http.Error(w, "bad authorize request: "+q.Encode(), 400)
			return
		}
		out := url.Values{"state": {q.Get("state")}}
		if f.deny {
			out.Set("error", "access_denied")
			out.Set("error_description", "the operator denied the request")
		} else {
			code := fmt.Sprintf("code-%d", len(f.codes)+1)
			f.codes[code] = q.Get("code_challenge")
			out.Set("code", code)
		}
		redirect.RawQuery = out.Encode()
		http.Redirect(w, r, redirect.String(), http.StatusFound)
	case r.URL.Path == "/oauth/token" && r.Method == http.MethodPost:
		if err := r.ParseForm(); err != nil {
			writeJSONResponse(w, 400, map[string]any{"error": "invalid_request"})
			return
		}
		f.tokenCalls = append(f.tokenCalls, r.PostForm)
		switch r.PostForm.Get("grant_type") {
		case "authorization_code":
			challenge, ok := f.codes[r.PostForm.Get("code")]
			sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
			if !ok || r.PostForm.Get("client_id") != "cid-test" || base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
				writeJSONResponse(w, 400, map[string]any{"error": "invalid_grant", "error_description": "code or verifier rejected"})
				return
			}
			delete(f.codes, r.PostForm.Get("code"))
			writeJSONResponse(w, 200, f.issue())
		case "refresh_token":
			if r.PostForm.Get("refresh_token") != f.refresh || r.PostForm.Get("client_id") != "cid-test" {
				writeJSONResponse(w, 400, map[string]any{"error": "invalid_grant", "error_description": "the grant is no longer valid"})
				return
			}
			writeJSONResponse(w, 200, f.issue())
		case "urn:ietf:params:oauth:grant-type:device_code":
			dc := r.PostForm.Get("device_code")
			state, ok := f.deviceCodes[dc]
			if !ok || r.PostForm.Get("client_id") != "cid-test" {
				writeJSONResponse(w, 400, map[string]any{"error": "expired_token"})
				return
			}
			f.devicePolls[dc]++
			if f.deviceSlowDown > 0 && state == "pending" {
				f.deviceSlowDown--
				writeJSONResponse(w, 400, map[string]any{"error": "slow_down"})
				return
			}
			switch {
			case f.deviceDeny:
				writeJSONResponse(w, 400, map[string]any{"error": "access_denied"})
				return
			case state == "pending" && f.devicePolls[dc] > f.devicePending:
				state = "approved"
				f.deviceCodes[dc] = state
			}
			switch state {
			case "pending":
				writeJSONResponse(w, 400, map[string]any{"error": "authorization_pending"})
			case "expired":
				writeJSONResponse(w, 400, map[string]any{"error": "expired_token"})
			case "spent":
				writeJSONResponse(w, 400, map[string]any{"error": "invalid_grant"})
			default:
				f.deviceCodes[dc] = "spent"
				writeJSONResponse(w, 200, f.issue())
			}
		default:
			writeJSONResponse(w, 400, map[string]any{"error": "unsupported_grant_type"})
		}
	case strings.HasPrefix(r.URL.Path, "/api/v1/"):
		f.apiCalls = append(f.apiCalls, r.Method+" "+r.URL.Path)
		bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if bearer == "" || bearer != f.access || f.revoked[bearer] {
			w.Header().Set("WWW-Authenticate", `Bearer realm="switchboard-api"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if f.serveWebhooks(w, r) {
			return
		}
		if f.servePresence(w, r) {
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /api/v1/endpoints":
			var in map[string]any
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, "invalid JSON body", 400)
				return
			}
			name, _ := in["name"].(string)
			if name == "" {
				http.Error(w, "name is required", 400)
				return
			}
			f.vends = append(f.vends, in)
			slug := name + "-ab12cd34"
			doc := map[string]any{
				"agent_name": in["name"], "slug": slug,
				"mcp_url": base + "/mcp/" + slug, "token": "sbk_" + strings.Repeat("x", 40),
				"queue": in["queue"], "verbs": echoedVerbs(in["verbs"]),
				"webhook": map[string]any{"webhook_id": "wh-1", "ingest_url": base + "/webhooks/w/deadbeef", "trust_mode": "token"},
				"mcp_json": map[string]any{"mcpServers": map[string]any{"switchboard": map[string]any{
					"type": "http", "url": base + "/mcp/" + slug,
					"headers": map[string]string{"Authorization": "Bearer sbk_" + strings.Repeat("x", 40)},
				}}},
				"expires_at": nil,
			}
			// The lease pair is echoed only when the vend set one, so the older reveal tests keep
			// the response shape they were written against.
			if d, ok := in["default_lease_ttl_seconds"].(float64); ok {
				doc["default_lease_ttl_seconds"], doc["effective_lease_ttl_seconds"] = int(d), int(d)
			}
			writeJSONResponse(w, 201, doc)
		case "GET /api/v1/endpoints":
			rows := f.endpointRows
			if rows == nil {
				rows = []map[string]any{}
			}
			writeJSONResponse(w, 200, rows)
		case "GET /api/v1/agents":
			rows := f.agentRows
			if rows == nil {
				rows = []map[string]any{}
			}
			writeJSONResponse(w, 200, rows)
		default:
			// POST /api/v1/endpoints/{ref}/webhooks (SPEC-0035): the reveal shape, with the minted
			// secret once, and the ceiling refusal when the test asks for it.
			if rest, ok := strings.CutPrefix(r.URL.Path, "/api/v1/endpoints/"); ok && r.Method == http.MethodPost {
				if ref, ok := strings.CutSuffix(rest, "/webhooks"); ok && ref != "" {
					var in map[string]any
					if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
						http.Error(w, "invalid JSON body", 400)
						return
					}
					in["endpoint"] = ref
					f.createdRef = ref
					f.webhookCreates = append(f.webhookCreates, in)
					if f.createStatus != 0 {
						writeJSONResponse(w, f.createStatus, map[string]any{
							"error": "the endpoint already has the webhooks its ceiling allows", "code": "ceiling_exceeded"})
						return
					}
					supplied, _ := in["signing_secret"].(string)
					secret, origin := "whsec_mintedonce", "minted"
					if supplied != "" {
						secret, origin = supplied, "supplied"
					}
					out := map[string]any{
						"webhook_id": "wh-new", "endpoint_slug": "router", "source_type": in["source_type"],
						"target_queue": in["target_queue"], "trust_mode": "signed", "secret_origin": origin,
						"secret_set": true, "signing_secret": secret, "ingest_url": base + "/webhooks/w/token123",
					}
					// A provider-origin source (stripe) reveals nothing: the producer signs with a secret
					// only it issued, so the create carries no signing_secret at all.
					if in["source_type"] == "stripe" {
						delete(out, "signing_secret")
						out["secret_origin"], out["secret_set"] = "provider", false
					}
					writeJSONResponse(w, 201, out)
					return
				}
			}
			// PATCH /api/v1/endpoints/{ref}
			if ref, ok := strings.CutPrefix(r.URL.Path, "/api/v1/endpoints/"); ok && r.Method == http.MethodPatch && ref != "" && !strings.Contains(ref, "/") {
				var in map[string]any
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					http.Error(w, "invalid JSON body", 400)
					return
				}
				in["ref"] = ref
				f.edits = append(f.edits, in)
				if f.editStatus != 0 {
					writeJSONResponse(w, f.editStatus, map[string]any{
						"error": "default_lease_ttl_seconds must be a whole number of seconds from 60 to 86400, or null for the server default (300)",
						"code":  "invalid_argument"})
					return
				}
				out := map[string]any{"id": "ep-1", "slug": ref, "agent_name": "some-agent", "state": "active",
					"default_lease_ttl_seconds": nil, "effective_lease_ttl_seconds": 300}
				if d, ok := in["default_lease_ttl_seconds"].(float64); ok {
					out["default_lease_ttl_seconds"], out["effective_lease_ttl_seconds"] = int(d), int(d)
				}
				writeJSONResponse(w, 200, out)
				return
			}
			// POST /api/v1/endpoints/{ref}/todos
			if rest, ok := strings.CutPrefix(r.URL.Path, "/api/v1/endpoints/"); ok && r.Method == http.MethodPost {
				if ref, ok := strings.CutSuffix(rest, "/todos"); ok && ref != "" {
					var in map[string]any
					if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
						http.Error(w, "invalid JSON body", 400)
						return
					}
					if in["title"] == "" {
						http.Error(w, "title is required", 400)
						return
					}
					in["ref"] = ref
					f.pushes = append(f.pushes, in)
					queue, _ := in["queue"].(string)
					if queue == "" {
						queue = "inbox"
					}
					writeJSONResponse(w, 201, map[string]any{
						"id": "td_1", "endpoint_id": "ep-1", "slug": ref, "queue": queue,
						"state": "pending", "created": !f.pushExists, "event_id": 7})
					return
				}
			}
			// POST /api/v1/endpoints/{ref}/scope/widen and GET …/scope/widenings
			if rest, ok := strings.CutPrefix(r.URL.Path, "/api/v1/endpoints/"); ok && r.Method == http.MethodPost {
				if ref, ok := strings.CutSuffix(rest, "/scope/widen"); ok && ref != "" {
					var in map[string]any
					if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
						http.Error(w, "invalid JSON body", 400)
						return
					}
					in["ref"] = ref
					f.widens = append(f.widens, in)
					if f.widenStatus != 0 {
						writeJSONResponse(w, f.widenStatus,
							map[string]any{"error": "webhook_max is a widening only", "code": "invalid_argument"})
						return
					}
					before := append([]string{}, f.widenQueues...)
					after := append([]string{}, before...)
					if added, ok := in["add_webhook_queues"].([]any); ok {
						for _, q := range added {
							if s, _ := q.(string); s != "" && !containsString(after, s) {
								after = append(after, s)
							}
						}
					}
					changed := len(after) != len(before)
					confirm, _ := in["confirm"].(bool)
					if confirm && changed {
						f.widenQueues = after
						f.widenHistory = append(f.widenHistory, map[string]any{
							"field": "webhook_queues", "before": before, "after": after,
							"created_at": "2026-10-21T12:00:00Z"})
					}
					widenings := []map[string]any{}
					if changed {
						entry := map[string]any{"field": "webhook_queues", "before": before, "after": after}
						if confirm {
							entry["created_at"] = "2026-10-21T12:00:00Z"
						}
						widenings = append(widenings, entry)
					}
					writeJSONResponse(w, 200, map[string]any{
						"endpoint_id": "ep-1", "slug": ref, "agent_name": "some-agent",
						"applied": confirm && changed, "requires_confirmation": !confirm, "changed": changed,
						"before": map[string]any{"scope_queues": []string{"lane-a"}, "scope_verbs": []string{"claim"},
							"webhook_max": 1, "webhook_source_types": []string{"generic"}, "webhook_queues": before},
						"after": map[string]any{"scope_queues": []string{"lane-a"}, "scope_verbs": []string{"claim"},
							"webhook_max": 1, "webhook_source_types": []string{"generic"}, "webhook_queues": after},
						"widenings": widenings})
					return
				}
			}
			if rest, ok := strings.CutPrefix(r.URL.Path, "/api/v1/endpoints/"); ok && r.Method == http.MethodGet {
				if ref, ok := strings.CutSuffix(rest, "/scope/widenings"); ok && ref != "" {
					history := f.widenHistory
					if history == nil {
						history = []map[string]any{}
					}
					writeJSONResponse(w, 200, map[string]any{
						"endpoint_id": "ep-1", "slug": ref, "agent_name": "some-agent", "widenings": history})
					return
				}
			}
			// POST /api/v1/endpoints/{ref}/revoke
			ref, isRevoke := strings.CutPrefix(r.URL.Path, "/api/v1/endpoints/")
			ref, alsoRevoke := strings.CutSuffix(ref, "/revoke")
			if r.Method == http.MethodPost && isRevoke && alsoRevoke && ref != "" {
				f.revokes = append(f.revokes, ref)
				if f.revokeStatus != 0 {
					writeJSONResponse(w, f.revokeStatus, map[string]any{"error": "endpoint is already revoked"})
					return
				}
				writeJSONResponse(w, 200, map[string]any{
					"id": "ep-1", "slug": ref, "agent_name": "some-agent", "state": "revoked"})
				return
			}
			http.NotFound(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

func writeJSONResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// echoedVerbs answers the vend response's grant with whatever the request named, so a test can see
// what the CLI asked the server to grant. A request naming no verbs gets the three-verb sample this
// fixture has always answered with — the narrow default lives in the server, not in this fake, so
// omitting the field and echoing a default here would let the CLI's own defaulting go untested.
func echoedVerbs(named any) []string {
	list, _ := named.([]any)
	if len(list) == 0 {
		return []string{"list_todos", "claim", "complete"}
	}
	verbs := make([]string, 0, len(list))
	for _, entry := range list {
		if verb, ok := entry.(string); ok {
			verbs = append(verbs, verb)
		}
	}
	return verbs
}

// serveWebhooks answers the human API's webhook routes the way the real handlers do: the rules
// document shape, SPEC-0035's {"error", "code"} errors, and a PUT that keeps params when the body has
// no params key. It reports whether it handled the request.
func (f *fakeDeployment) serveWebhooks(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet && r.URL.Path == "/api/v1/webhooks" {
		rows := f.webhookRows
		if rows == nil {
			rows = []map[string]any{}
		}
		writeJSONResponse(w, 200, map[string]any{"webhooks": rows})
		return true
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/v1/webhooks/")
	if !ok {
		return false
	}
	id, verb, _ := strings.Cut(rest, "/")
	if verb == "routes" || strings.HasPrefix(verb, "routes/") {
		f.serveRoutes(w, r, id, strings.TrimPrefix(strings.TrimPrefix(verb, "routes"), "/"))
		return true
	}
	notFound := func() { writeJSONResponse(w, 404, map[string]any{"error": "webhook not found", "code": "not_found"}) }
	decode := func() (map[string]any, bool) {
		var in map[string]any
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			writeJSONResponse(w, 400, map[string]any{"error": "invalid JSON body", "code": "invalid_argument"})
			return nil, false
		}
		return in, true
	}
	switch r.Method + " " + verb {
	case "POST rotate":
		f.rotateCalls = append(f.rotateCalls, id)
		writeJSONResponse(w, 200, map[string]any{
			"webhook_id": id, "endpoint_slug": "router", "source_type": "github", "target_queue": "inbox",
			"trust_mode": "signed", "secret_origin": "minted", "secret_set": true, "signing_secret": "whsec_rotated",
		})
	case "DELETE ":
		f.deleteCalls = append(f.deleteCalls, id)
		writeJSONResponse(w, 200, map[string]any{"webhook_id": id, "deleted": true})
	case "GET rules":
		doc, ok := f.rulesDocs[id]
		if !ok {
			notFound()
			return true
		}
		writeJSONResponse(w, 200, doc)
	case "PUT rules":
		prev, ok := f.rulesDocs[id].(map[string]any)
		if !ok {
			notFound()
			return true
		}
		in, ok := decode()
		if !ok {
			return true
		}
		saved := map[string]any{"webhook_id": id, "source_type": prev["source_type"], "target_queue": prev["target_queue"],
			"rules": in["rules"], "grant": prev["grant"]}
		if d, has := in["default_action"]; has && d != nil {
			saved["default_action"] = d
		}
		params, has := in["params"]
		if !has {
			params = prev["params"]
		}
		if params != nil {
			saved["params"] = params
		}
		f.rulesDocs[id] = saved
		in["webhook"] = id
		f.ruleSets = append(f.ruleSets, in)
		writeJSONResponse(w, 200, saved)
	case "POST rules/test":
		if _, ok := f.rulesDocs[id]; !ok {
			notFound()
			return true
		}
		in, ok := decode()
		if !ok {
			return true
		}
		in["webhook"] = id
		f.ruleTests = append(f.ruleTests, in)
		writeJSONResponse(w, 200, f.testAnswer)
	default:
		http.NotFound(w, r)
	}
	return true
}

// serveRoutes answers the route routes the way the real handlers do: list_webhook_routes' shape, an
// idempotent PUT, a DELETE that succeeds whether or not the route exists, 404 not_found for a webhook
// out of reach and one 403 forbidden for every refused target.
func (f *fakeDeployment) serveRoutes(w http.ResponseWriter, r *http.Request, id, target string) {
	owner, ok := f.routeOwners[id]
	if !ok {
		writeJSONResponse(w, 404, map[string]any{"error": "webhook not found", "code": "not_found"})
		return
	}
	if f.routeRows == nil {
		f.routeRows = map[string][]map[string]any{}
	}
	switch {
	case r.Method == http.MethodGet && target == "":
		rows := f.routeRows[id]
		if rows == nil {
			rows = []map[string]any{}
		}
		writeJSONResponse(w, 200, map[string]any{"webhook_id": id, "owner_endpoint_id": owner, "routes": rows})
	case r.Method == http.MethodPut && target != "":
		f.routeCalls = append(f.routeCalls, "PUT "+id+" "+target)
		if f.unroutable[target] {
			writeJSONResponse(w, 403, map[string]any{"error": "target endpoint is not routable from this endpoint", "code": "forbidden"})
			return
		}
		found := false
		for _, row := range f.routeRows[id] {
			found = found || row["target_endpoint_id"] == target
		}
		if !found {
			f.routeRows[id] = append([]map[string]any{{"target_endpoint_id": target, "granted_at": "2026-10-02T12:00:00Z"}}, f.routeRows[id]...)
		}
		writeJSONResponse(w, 200, map[string]any{"webhook_id": id, "target_endpoint_id": target, "routed": true})
	case r.Method == http.MethodDelete && target != "":
		f.routeCalls = append(f.routeCalls, "DELETE "+id+" "+target)
		var kept []map[string]any
		for _, row := range f.routeRows[id] {
			if row["target_endpoint_id"] != target {
				kept = append(kept, row)
			}
		}
		f.routeRows[id] = kept
		writeJSONResponse(w, 200, map[string]any{"webhook_id": id, "target_endpoint_id": target, "removed": true})
	default:
		http.NotFound(w, r)
	}
}
