package a2a

// Tests for the agent/getExtendedCard handler (SPEC-0018 #63). The fake stands in for
// *store.Store across both interfaces the surface uses — the endpoint-credential resolution the
// auth middleware needs and the persona lookup the handler rides — so the full HTTP handshake runs
// everywhere, including CI runners without a database.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/store"
)

// extendedFake implements a2a.EndpointStore and ExtendedCardStore in one type: the credential maps
// the auth middleware resolves, and the persona ledger the handler reads.
type extendedFake struct {
	byHash      map[string]store.AuthEndpoint
	byOAuthHash map[string]store.AuthEndpoint
	personas    map[string]store.Persona
	personaErr  error
}

func newExtendedFake() *extendedFake {
	return &extendedFake{
		byHash:      map[string]store.AuthEndpoint{},
		byOAuthHash: map[string]store.AuthEndpoint{},
		personas:    map[string]store.Persona{},
	}
}

func (f *extendedFake) EndpointByCredHash(_ context.Context, hash string) (store.AuthEndpoint, error) {
	ep, ok := f.byHash[hash]
	if !ok {
		return store.AuthEndpoint{}, store.ErrNotFound
	}
	return ep, nil
}

func (f *extendedFake) EndpointByOAuthToken(_ context.Context, hash string) (store.AuthEndpoint, error) {
	ep, ok := f.byOAuthHash[hash]
	if !ok {
		return store.AuthEndpoint{}, store.ErrNotFound
	}
	return ep, nil
}

func (f *extendedFake) TouchEndpoint(_ context.Context, _ string) error { return nil }

func (f *extendedFake) GetPersona(_ context.Context, id, _ string) (store.Persona, error) {
	if f.personaErr != nil {
		return store.Persona{}, f.personaErr
	}
	p, ok := f.personas[id]
	if !ok {
		return store.Persona{}, store.ErrNotFound
	}
	return p, nil
}

// vendExtended mints a static sbk_ credential bound to the given endpoint row.
func vendExtended(t *testing.T, f *extendedFake, ep store.AuthEndpoint) (token string) {
	t.Helper()
	token, hash, _, err := cred.Mint()
	if err != nil {
		t.Fatalf("mint credential: %v", err)
	}
	f.byHash[hash] = ep
	return token
}

func newExtendedCardServer(t *testing.T, f *extendedFake, baseURL string) *httptest.Server {
	t.Helper()
	h := New(f, slog.New(slog.NewTextHandler(io.Discard, nil)))
	h.Register(MethodGetExtendedCard, NewGetExtendedCardHandler(f, baseURL))
	r := chi.NewRouter()
	r.Mount("/a2a", h.Routes())
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	return ts
}

// callExtended posts agent/getExtendedCard and decodes the result into the wire card.
func callExtended(t *testing.T, url, token string, params any) extendedCard {
	t.Helper()
	status, resp := rpcCall(t, url, token, MethodGetExtendedCard, params)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (envelope: %+v)", status, resp)
	}
	if resp.Error != nil {
		t.Fatalf("rpc error: %+v", resp.Error)
	}
	raw, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var card extendedCard
	if err := json.Unmarshal(raw, &card); err != nil {
		t.Fatalf("decode card: %v (raw: %s)", err, raw)
	}
	return card
}

func hasCardSkill(t *testing.T, card extendedCard, id string) bool {
	t.Helper()
	for _, s := range card.Skills {
		if s.ID == id {
			return true
		}
	}
	return false
}

// A persona-scoped endpoint resolves its persona through the owning human and projects the card
// over the persona's own verb subset, with the endpoint's facts riding alongside.
func TestGetExtendedCardPersonaScoped(t *testing.T) {
	t.Parallel()
	f := newExtendedFake()
	f.personas["33333333-3333-3333-3333-333333333333"] = store.Persona{
		ID:           "33333333-3333-3333-3333-333333333333",
		OwnerHumanID: "h-1",
		AgentID:      "ag-1",
		Name:         "Reviewer",
		Slug:         "reviewer",
		SystemPrompt: "You review pull requests.\nsecond line",
		VerbSubset:   []string{"list_todos", "claim", "complete", "create_for"},
		Queues:       []string{"reviews"},
		Description:  "Reviews pull requests.",
	}
	ep := store.AuthEndpoint{
		ID: "ep-reviewer", AgentID: "ag-1", AgentName: "test-agent", OwnerHumanID: "h-1",
		Slug: "agent-a-11111111", ScopeQueues: []string{"reviews", "lane-m"},
		ScopeVerbs: []string{"list_todos", "claim", "complete", "create_for"},
		PersonaID:  "33333333-3333-3333-3333-333333333333",
		WebhookMax: 3, WebhookSourceTypes: []string{"github"}, WebhookQueues: []string{"reviews"},
	}
	lease := 900
	ep.DefaultLeaseTTLSeconds = &lease
	token := vendExtended(t, f, ep)
	ts := newExtendedCardServer(t, f, "https://sb.example.com")

	card := callExtended(t, ts.URL+"/a2a/agent-a-11111111", token, nil)

	if card.ProtocolVersion != "0.3.0" || card.Version != "1.0.0" {
		t.Errorf("protocolVersion/version = %q/%q, want 0.3.0/1.0.0", card.ProtocolVersion, card.Version)
	}
	if card.Name != "Reviewer" {
		t.Errorf("name = %q, want the persona name", card.Name)
	}
	if card.Description != "Reviews pull requests." {
		t.Errorf("description = %q, want the persona description", card.Description)
	}
	if card.URL != "https://sb.example.com/a/33333333-3333-3333-3333-333333333333/" {
		t.Errorf("url = %q, want the persona discovery base path", card.URL)
	}
	if card.Provider.Organization != "test-agent" || card.Provider.URL != "https://sb.example.com" {
		t.Errorf("provider = %+v, want the agent name and the base URL", card.Provider)
	}
	if !card.Capabilities.Streaming {
		t.Errorf("capabilities.streaming = false, want true (the SSE surface is real)")
	}
	if card.Capabilities.PushNotifications || card.Capabilities.StateTransitionHistory {
		t.Errorf("push/state-transition flags = %+v, want both false", card.Capabilities)
	}
	if !hasCardSkill(t, card, "process-work") || !hasCardSkill(t, card, "delegate-work") {
		t.Errorf("skills = %+v, want the persona's derived skills", card.Skills)
	}
	if card.Endpoint.ID != "ep-reviewer" || card.Endpoint.Slug != "agent-a-11111111" ||
		card.Endpoint.URL != "https://sb.example.com/a2a/agent-a-11111111/" {
		t.Errorf("endpoint = %+v, want the vended endpoint's facts", card.Endpoint)
	}
	if strings.Join(card.Queues, ",") != "reviews,lane-m" {
		t.Errorf("queues = %v, want the endpoint's scope", card.Queues)
	}
	if card.WebhookMax != 3 || strings.Join(card.WebhookSourceTypes, ",") != "github" {
		t.Errorf("webhook ceiling = %+v, want max 3 over github", card.WebhookMax)
	}
	if card.DefaultLeaseTTLSeconds == nil || *card.DefaultLeaseTTLSeconds != 900 {
		t.Errorf("defaultLeaseTTLSeconds = %v, want 900", card.DefaultLeaseTTLSeconds)
	}
}

// An agent-level endpoint (no persona binding) projects over the verbs it vends itself — the
// closest thing to a card it has.
func TestGetExtendedCardAgentLevel(t *testing.T) {
	t.Parallel()
	f := newExtendedFake()
	ep := store.AuthEndpoint{
		ID: "ep-agent", AgentID: "ag-1", AgentName: "solo-agent", OwnerHumanID: "h-1",
		Slug: "agent-b-22222222", ScopeQueues: []string{"lane-m"},
		ScopeVerbs: []string{"list_todos", "claim", "complete"},
	}
	token := vendExtended(t, f, ep)
	ts := newExtendedCardServer(t, f, "https://sb.example.com")

	card := callExtended(t, ts.URL+"/a2a/agent-b-22222222", token, map[string]any{})

	if card.Name != "solo-agent" {
		t.Errorf("name = %q, want the agent name", card.Name)
	}
	if card.URL != "https://sb.example.com/a2a/agent-b-22222222/" {
		t.Errorf("url = %q, want the A2A surface base path", card.URL)
	}
	if !hasCardSkill(t, card, "process-work") {
		t.Errorf("skills = %+v, want the skill the vended verbs derive", card.Skills)
	}
	if !card.Capabilities.Streaming {
		t.Errorf("capabilities.streaming = false, want true")
	}
}

// A persona deleted after the endpoint was vended falls back to the agent-level projection instead
// of failing the call: the endpoint still authenticates, and its scope is still enforced.
func TestGetExtendedCardPersonaGoneFallsBack(t *testing.T) {
	t.Parallel()
	f := newExtendedFake() // no personas registered: GetPersona answers ErrNotFound
	ep := store.AuthEndpoint{
		ID: "ep-orphan", AgentID: "ag-1", AgentName: "orphan-agent", OwnerHumanID: "h-1",
		Slug: "agent-c-33333333", ScopeQueues: []string{"reviews"},
		ScopeVerbs: []string{"list_todos", "claim", "complete", "create_for"},
		PersonaID:  "44444444-4444-4444-4444-444444444444",
	}
	token := vendExtended(t, f, ep)
	ts := newExtendedCardServer(t, f, "https://sb.example.com")

	card := callExtended(t, ts.URL+"/a2a/agent-c-33333333", token, nil)

	if card.Name != "orphan-agent" {
		t.Errorf("name = %q, want the agent-level fallback", card.Name)
	}
	if card.URL != "https://sb.example.com/a2a/agent-c-33333333/" {
		t.Errorf("url = %q, want the A2A surface base path", card.URL)
	}
}

// The auth boundary is the credential gate: an unauthenticated caller is rejected with 401 before
// dispatch, so no card field rides the response.
func TestGetExtendedCardUnauthenticatedRejected(t *testing.T) {
	t.Parallel()
	f := newExtendedFake()
	ep := store.AuthEndpoint{
		ID: "ep-auth", AgentID: "ag-1", AgentName: "test-agent", OwnerHumanID: "h-1",
		Slug: "agent-d-44444444", ScopeQueues: []string{"reviews"}, ScopeVerbs: []string{"list_todos"},
	}
	vendExtended(t, f, ep)
	ts := newExtendedCardServer(t, f, "https://sb.example.com")

	status, resp := rpcCall(t, ts.URL+"/a2a/agent-d-44444444", "", MethodGetExtendedCard, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401 (envelope: %+v)", status, resp)
	}
	if resp.Result != nil {
		t.Errorf("unauthenticated call carried a result: %+v", resp.Result)
	}
}

// Params carry nothing required, but when present they must be a JSON object — the shape every
// other method on the surface decodes them under.
func TestGetExtendedCardParamsMustBeObject(t *testing.T) {
	t.Parallel()
	f := newExtendedFake()
	ep := store.AuthEndpoint{
		ID: "ep-params", AgentID: "ag-1", AgentName: "test-agent", OwnerHumanID: "h-1",
		Slug: "agent-e-55555555", ScopeQueues: []string{"reviews"}, ScopeVerbs: []string{"list_todos"},
	}
	token := vendExtended(t, f, ep)
	ts := newExtendedCardServer(t, f, "https://sb.example.com")

	// A JSON string is not an object: invalid params.
	status, resp := rpcCall(t, ts.URL+"/a2a/agent-e-55555555", token, MethodGetExtendedCard, json.RawMessage(`"foo"`))
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 with a JSON-RPC error (envelope: %+v)", status, resp)
	}
	if resp.Error == nil || resp.Error.Code != CodeInvalidParams {
		t.Fatalf("error = %+v, want invalid params (%d)", resp.Error, CodeInvalidParams)
	}

	// An empty object and no params at all both answer with the card.
	if card := callExtended(t, ts.URL+"/a2a/agent-e-55555555", token, map[string]any{}); card.Name != "test-agent" {
		t.Errorf("empty-params card name = %q, want the agent name", card.Name)
	}
	if card := callExtended(t, ts.URL+"/a2a/agent-e-55555555", token, nil); card.Name != "test-agent" {
		t.Errorf("no-params card name = %q, want the agent name", card.Name)
	}
}

// A store failure that is not "persona gone" is wrapped with context at the handler boundary and
// surfaces as an internal error, never swallowed.
func TestGetExtendedCardStoreErrorWrapped(t *testing.T) {
	t.Parallel()
	f := newExtendedFake()
	f.personaErr = errors.New("connection reset")
	ep := store.AuthEndpoint{
		ID: "ep-err", AgentID: "ag-1", AgentName: "test-agent", OwnerHumanID: "h-1",
		Slug: "agent-f-66666666", ScopeQueues: []string{"reviews"}, ScopeVerbs: []string{"list_todos"},
		PersonaID: "55555555-5555-5555-5555-555555555555",
	}
	token := vendExtended(t, f, ep)
	ts := newExtendedCardServer(t, f, "https://sb.example.com")

	status, resp := rpcCall(t, ts.URL+"/a2a/agent-f-66666666", token, MethodGetExtendedCard, nil)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 with a JSON-RPC error (envelope: %+v)", status, resp)
	}
	if resp.Error == nil || resp.Error.Code != CodeInternalError {
		t.Fatalf("error = %+v, want internal error (%d)", resp.Error, CodeInternalError)
	}
}
