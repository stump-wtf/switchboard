package server

// A2A peers on the operator API (ADR-0023 surface): register by Agent Card URL, list, and read
// one. Registration is the human act of vending (ADR-0008): the card is fetched through the SSRF
// guard and validated BEFORE anything is written, so a refused or malformed card leaves no agent
// and no endpoint; the agent and its `a2a` endpoint are then created in one transaction
// (store.RegisterA2APeer). The endpoint's credential and the auth descriptor's secret are each
// revealed exactly once, in the registration response, and never again.
//
// Nothing here logs or returns a card URL, a response body or a secret: the fetcher's errors are
// class-plus-fixed-prose, and the log line names ids and the scheme only.
//
// Governing: ADR-0059, SPEC-0039 REQ "Peer Registration", REQ "Peer Auth Descriptor", REQ "Error
// Handling Standards"; SPEC-0023 (the operator API's error shape).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/mcp"
	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/store"
)

// The registration body's bounds (SPEC-0039 "Request Body Size Limits", "Input validation").
const (
	maxPeerNameLen   = 120
	maxPeerQueues    = 50
	defaultPeerQueue = "inbox"
)

// registerPeerIn is POST /api/v1/peers. Decoded with unknown fields refused.
type registerPeerIn struct {
	// CardURL is where the peer publishes its Agent Card. Required.
	CardURL string `json:"card_url"`
	// Name overrides the agent name; absent, the card's own `name` is used.
	Name string `json:"name,omitempty"`
	// Queues are the queues the human grants the peer (its scope_queues). Defaults to ["inbox"].
	Queues []string `json:"queues,omitempty"`
	// Verbs is the endpoint's MCP verb grant for the peer if it chooses to hold the credential.
	// Absent vends the narrow default, like every other vend (ADR-0047).
	Verbs []string `json:"verbs,omitempty"`
	// Auth is the peer's auth descriptor. Absent registers the peer with none.
	Auth *registerPeerAuthIn `json:"auth,omitempty"`
}

type registerPeerAuthIn struct {
	Scheme string `json:"scheme"` // none | bearer | api_key
	Header string `json:"header,omitempty"`
	Secret string `json:"secret"`
}

// registerPeerOut is the one response that carries either secret.
type registerPeerOut struct {
	Agent    agentOut        `json:"agent"`
	Endpoint peerEndpointOut `json:"endpoint"`
	// Card is the projection of the cached card. The raw document is never rewritten.
	Card peerCardOut `json:"card"`
	// AuthScheme is the descriptor's scheme.
	AuthScheme string `json:"auth_scheme"`
	// AuthSecret is the descriptor's secret, revealed ONCE — in this response, the one that stored
	// it — and never again on any surface (SPEC-0039 REQ "Peer Auth Descriptor"). Absent when the
	// peer was registered with no descriptor.
	AuthSecret string `json:"auth_secret,omitempty"`
}

// peerEndpointOut is the peer's endpoint on the registration response: the one-time credential
// rides Token. peerOut reuses it without Token.
type peerEndpointOut struct {
	ID        string   `json:"id"`
	Slug      string   `json:"slug"`
	State     string   `json:"state"`
	Transport string   `json:"transport"`
	Queues    []string `json:"queues"`
	Verbs     []string `json:"verbs"`
	// CredentialPrefix is the non-secret display prefix of the minted credential.
	CredentialPrefix string `json:"credential_prefix"`
	// MCPURL is where the peer may call switchboard over MCP, should it hold the credential.
	MCPURL string `json:"mcp_url"`
	// Token is the endpoint's credential, revealed once, here, and never stored.
	Token string `json:"token,omitempty"`
}

type peerCardOut struct {
	Name         string               `json:"name"`
	Description  string               `json:"description,omitempty"`
	URL          string               `json:"url"`
	Skills       []a2a.PeerSkill      `json:"skills"`
	Capabilities a2a.PeerCapabilities `json:"capabilities"`
	// SecuritySchemes are the scheme NAMES the card declares, never their contents.
	SecuritySchemes []string `json:"security_schemes"`
}

// decodePeerBody decodes one JSON value, refusing unknown fields, into v.
func decodePeerBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "request body exceeds 64 KiB", http.StatusRequestEntityTooLarge)
			return false
		}
		writeAPIError(w, http.StatusBadRequest, "invalid_argument", "body must be one JSON object with known fields only", nil)
		return false
	}
	return true
}

// RegisterPeer is POST /api/v1/peers: fetch and validate the card, then create the agent and its
// a2a endpoint together. A refused card, an unreachable host, a malformed card, a rejected
// descriptor or an out-of-range grant fails with invalid_argument naming the condition, and each
// of those is checked before the transaction opens, so nothing is left behind.
func (a *apiHandler) RegisterPeer(w http.ResponseWriter, r *http.Request) {
	human, _ := operatorFromContext(r.Context())
	var in registerPeerIn
	if !decodePeerBody(w, r, &in) {
		return
	}
	out, err := a.registerPeer(r.Context(), human.ID, in)
	var refused *peerRefusal
	if errors.As(err, &refused) {
		extra := map[string]any{}
		if refused.class != "" {
			extra["class"] = refused.class
		}
		writeAPIError(w, http.StatusBadRequest, "invalid_argument", refused.msg, extra)
		return
	}
	if err != nil {
		if errors.Is(err, errPeerUnavailable) {
			http.Error(w, "peer registration unavailable: no secret encryption key configured", http.StatusServiceUnavailable)
			return
		}
		a.fail(w, "register peer", err)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}

// peerRefusal is a registration the caller's own input made impossible (a refused card, a bad
// descriptor, an out-of-range grant): safe to show them verbatim, nothing written. It is the
// operator API's invalid_argument and the board form's error line.
type peerRefusal struct {
	msg   string
	class string // the card failure's class, for a caller telling them apart
}

func (e *peerRefusal) Error() string { return e.msg }

// errPeerUnavailable marks a registration refused because the deployment holds no secret
// encryption key, so no descriptor could be stored sealed.
var errPeerUnavailable = errors.New("peer registration unavailable: no secret encryption key")

// registerPeer is the one registration path the operator API and the board form share: validate
// the input, fetch and validate the card, then create agent + endpoint in one transaction. Every
// refusal is returned BEFORE anything is written. A *peerRefusal is the caller's to read; any
// other error is internal and carries no secret (the store never puts one in an error).
func (a *apiHandler) registerPeer(ctx context.Context, humanID string, in registerPeerIn) (registerPeerOut, error) {
	in.Name, in.CardURL = strings.TrimSpace(in.Name), strings.TrimSpace(in.CardURL)
	if len([]rune(in.Name)) > maxPeerNameLen {
		return registerPeerOut{}, &peerRefusal{msg: fmt.Sprintf("name is over %d characters", maxPeerNameLen)}
	}
	if len(in.Queues) > maxPeerQueues {
		return registerPeerOut{}, &peerRefusal{msg: fmt.Sprintf("at most %d queues", maxPeerQueues)}
	}
	queues := make([]string, 0, len(in.Queues))
	for _, q := range in.Queues {
		q = strings.TrimSpace(q)
		if q != "" && !slices.Contains(queues, q) {
			queues = append(queues, q)
		}
	}
	if len(queues) == 0 {
		queues = []string{defaultPeerQueue}
	}
	verbs, err := mcp.VendVerbGrant(in.Verbs)
	if err != nil {
		return registerPeerOut{}, &peerRefusal{msg: "verbs: " + err.Error()}
	}

	auth := a2a.PeerAuth{Scheme: a2a.PeerAuthNone}
	if in.Auth != nil {
		auth, err = a2a.NewPeerAuth(in.Auth.Scheme, in.Auth.Header, in.Auth.Secret)
		if err != nil {
			return registerPeerOut{}, &peerRefusal{msg: err.Error()}
		}
	}

	// The card: guarded, fetched and validated before anything is minted.
	fetched, err := a.peerFetcher().Fetch(ctx, in.CardURL, auth)
	if err != nil {
		return registerPeerOut{}, a.refusePeerCard(ctx, err)
	}
	// The card's work url is a relay target switchboard will POST to; refuse one the guard would
	// never let it dial, at registration, rather than on the first relay.
	if err := a.peerGuard.Validate(ctx, fetched.Card.URL); err != nil {
		return registerPeerOut{}, &peerRefusal{class: "refused", msg: "the card's url " + peerTargetReason(err)}
	}
	name := in.Name
	if name == "" {
		name = fetched.Card.Name
	}
	if name == "" || len([]rune(name)) > maxPeerNameLen {
		return registerPeerOut{}, &peerRefusal{msg: "the card's name is empty or over the limit; supply a name"}
	}

	token, hash, prefix, err := cred.Mint()
	if err != nil {
		return registerPeerOut{}, fmt.Errorf("mint credential: %w", err)
	}
	slug, err := store.MintSlug(name)
	if err != nil {
		return registerPeerOut{}, fmt.Errorf("mint slug: %w", err)
	}
	res, err := a.st.RegisterA2APeer(ctx, store.RegisterPeerParams{
		OwnerHumanID: humanID, Name: name, Description: fetched.Card.Description,
		Card:     store.AgentCardCache{Card: fetched.Raw, SourceURL: fetched.SourceURL, FetchedAt: fetched.FetchedAt},
		Auth:     store.PeerAuthInput{Scheme: auth.Scheme, Header: auth.Header, Secret: auth.Secret},
		CredHash: hash, CredPrefix: prefix, Slug: slug, Queues: queues, Verbs: verbs,
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrInvalidCardCache), errors.Is(err, store.ErrInvalidPeerAuthDescriptor),
			errors.Is(err, store.ErrReservedQueue):
			return registerPeerOut{}, &peerRefusal{msg: err.Error()}
		case errors.Is(err, store.ErrSecretCipherRequired):
			// Logged by reason only; never with the descriptor anywhere near the line.
			a.log.Error("api register peer", "reason", "no secret encryption key configured")
			return registerPeerOut{}, errPeerUnavailable
		}
		return registerPeerOut{}, err
	}
	ep := res.Endpoint
	// Ids and the scheme only: never the card URL, never a secret.
	a.log.Info("api peer registered", "human", humanID, "endpoint_id", ep.ID, "transport", ep.Transport,
		"auth_scheme", auth.SchemeName())
	return registerPeerOut{
		Agent:      agentOut{ID: ep.AgentID, Name: name, Description: fetched.Card.Description},
		Endpoint:   peerEndpointFrom(ep, mcp.EndpointURL(a.base, ep.Slug)).withToken(token),
		Card:       peerCardOutFrom(fetched.Card),
		AuthScheme: auth.SchemeName(), AuthSecret: auth.Secret,
	}, nil
}

// peerTargetReason is the caller-safe reason a relay target the guard refused: the refusal's
// class, or "could not be resolved" for a resolver outage (never the address or the URL).
func peerTargetReason(err error) string {
	if errors.Is(err, push.ErrResolve) {
		return "host could not be resolved"
	}
	return push.PublicReason(err)
}

// peerFetcher is the card fetcher: the test seam when one is installed, else the shared guard's.
func (a *apiHandler) peerFetcher() *a2a.CardFetcher {
	if a.peerFetch != nil {
		return a.peerFetch
	}
	return &a2a.CardFetcher{Validator: a.peerGuard}
}

// refusePeerCard turns a card-fetch failure into the caller's refusal, and logs the class — not
// the fetcher's underlying detail, which can name a resolved address.
func (a *apiHandler) refusePeerCard(ctx context.Context, err error) error {
	class := "unreachable"
	switch {
	case errors.Is(err, a2a.ErrPeerCardRefused):
		class = "refused"
	case errors.Is(err, a2a.ErrPeerCardInvalid):
		class = "invalid"
	case errors.Is(err, a2a.ErrPeerAuthRejected):
		class = "auth_rejected"
	}
	a.log.Warn("api peer card fetch refused", "class", class)
	return &peerRefusal{class: class, msg: "card: " + a2a.PublicReason(err)}
}

// ListPeers returns the operator's peers — machine twin of the board's Peers view, without any
// secret: the descriptor appears as its scheme name only.
func (a *apiHandler) ListPeers(w http.ResponseWriter, r *http.Request) {
	human, _ := operatorFromContext(r.Context())
	peers, err := a.st.ListA2APeers(r.Context(), human.ID)
	if err != nil {
		a.fail(w, "list peers", err)
		return
	}
	out := make([]peerOut, 0, len(peers))
	for _, p := range peers {
		out = append(out, peerOutFrom(p, a.base))
	}
	writeJSON(w, http.StatusOK, out)
}

// peerOut is a peer on every read surface: never a secret, never the source URL's query.
type peerOut struct {
	Agent    agentOut        `json:"agent"`
	Endpoint peerEndpointOut `json:"endpoint"`
	Card     *peerCardOut    `json:"card,omitempty"`
	// AuthScheme is the descriptor's scheme ("none" when the peer has none).
	AuthScheme string `json:"auth_scheme"`
}

// GetPeer returns one peer of the caller's own, by endpoint id or slug. Another operator's peer
// and an unknown id are the same 404.
func (a *apiHandler) GetPeer(w http.ResponseWriter, r *http.Request) {
	human, _ := operatorFromContext(r.Context())
	peers, err := a.st.ListA2APeers(r.Context(), human.ID)
	if err != nil {
		a.fail(w, "get peer", err)
		return
	}
	ref := chi.URLParam(r, "ref")
	for _, p := range peers {
		if p.EndpointID == ref || p.Slug == ref {
			writeJSON(w, http.StatusOK, peerOutFrom(p, a.base))
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]any{
		"error": "no peer by that name or id belongs to you", "code": "not_found"})
}

// peerOutFrom projects a stored peer into the API shape. A cached card that no longer projects is
// omitted rather than failing the listing: the row is still the human's endpoint.
func peerOutFrom(p store.A2APeer, base string) peerOut {
	out := peerOut{
		Agent:      agentOut{ID: p.AgentID},
		Endpoint:   peerListedEndpointFrom(p, mcp.EndpointURL(base, p.Slug)),
		AuthScheme: p.AuthScheme,
	}
	if out.AuthScheme == "" {
		out.AuthScheme = a2a.PeerAuthNone
	}
	if card, err := a2a.ProjectPeerCard(p.Card); err == nil {
		c := peerCardOutFrom(card)
		out.Card = &c
		out.Agent.Name = card.Name
		out.Agent.Description = card.Description
	}
	return out
}

func peerEndpointFrom(e store.Endpoint, mcpURL string) peerEndpointOut {
	return peerEndpointOut{
		ID: e.ID, Slug: e.Slug, State: e.State, Transport: e.Transport,
		Queues: nonNilStrings(e.ScopeQueues), Verbs: nonNilStrings(e.ScopeVerbs),
		CredentialPrefix: e.CredentialPrefix, MCPURL: mcpURL,
	}
}

// peerListedEndpointFrom is peerEndpointFrom for a stored peer row.
func peerListedEndpointFrom(p store.A2APeer, mcpURL string) peerEndpointOut {
	return peerEndpointOut{
		ID: p.EndpointID, Slug: p.Slug, State: p.State, Transport: p.Transport,
		Queues: nonNilStrings(p.ScopeQueues), Verbs: nonNilStrings(p.ScopeVerbs),
		CredentialPrefix: p.CredentialPrefix, MCPURL: mcpURL,
	}
}

func (e peerEndpointOut) withToken(token string) peerEndpointOut {
	e.Token = token
	return e
}

func peerCardOutFrom(c a2a.PeerCard) peerCardOut {
	out := peerCardOut{
		Name: c.Name, Description: c.Description, URL: c.URL,
		Skills: c.Skills, Capabilities: c.Capabilities,
	}
	for name := range c.SecuritySchemes {
		out.SecuritySchemes = append(out.SecuritySchemes, name)
	}
	slices.Sort(out.SecuritySchemes)
	if out.Skills == nil {
		out.Skills = []a2a.PeerSkill{}
	}
	if out.SecuritySchemes == nil {
		out.SecuritySchemes = []string{}
	}
	return out
}
