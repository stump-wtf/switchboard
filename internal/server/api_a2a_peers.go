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
//
// @joestump 12/21/2026 - Registration and the read surfaces carry the oidc descriptor's two ends
//   and the card's wire version (#679).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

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
	Scheme string `json:"scheme"` // none | bearer | api_key | oidc
	Header string `json:"header,omitempty"`
	Secret string `json:"secret"`
	// ClientID and TokenURL are the oidc scheme's two ends (#679): the client id of the
	// client-credentials grant and the token endpoint it is exchanged at. Empty for the other
	// schemes; required for oidc.
	ClientID string `json:"client_id,omitempty"`
	TokenURL string `json:"token_url,omitempty"`
}

// registerPeerOut is the one response that carries either secret.
type registerPeerOut struct {
	Agent    agentOut        `json:"agent"`
	Endpoint peerEndpointOut `json:"endpoint"`
	// Card is the projection of the cached card. The raw document is never rewritten.
	Card peerCardOut `json:"card"`
	// AuthScheme is the descriptor's scheme.
	AuthScheme string `json:"auth_scheme"`
	// ClientID and TokenURL are the oidc scheme's two ends (#679), empty for the other schemes.
	ClientID string `json:"client_id,omitempty"`
	TokenURL string `json:"token_url,omitempty"`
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
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	URL         string `json:"url"`
	// ProtocolVersion is the wire version the card names (#679): its top-level protocolVersion,
	// or its first supported interface's on a 1.0-era card. "" when the card names none.
	ProtocolVersion string               `json:"protocol_version,omitempty"`
	Skills          []a2a.PeerSkill      `json:"skills"`
	Capabilities    a2a.PeerCapabilities `json:"capabilities"`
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
		if refused.conflict {
			// The name is one of the caller's own LIVE peers': answer 409 and hand back the
			// existing peer's handles so a rerun can reconcile instead of guessing (SPEC-0039
			// REQ "Peer Registration": a rerun never leaves two active peers).
			extra := map[string]any{}
			if existing, ok := a.peerByName(r.Context(), human.ID, refused.name); ok {
				extra["existing_peer_id"] = existing.EndpointID
				extra["existing_peer_slug"] = existing.Slug
			}
			writeAPIError(w, http.StatusConflict, "conflict", refused.msg, extra)
			return
		}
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
// operator API's invalid_argument and the board form's error line. conflict marks the one refusal
// that is about a peer that already exists rather than bad input — the API answers 409, the board
// shows the same prose as a form error — and name is the taken name, for locating that peer.
type peerRefusal struct {
	msg      string
	class    string // the card failure's class, for a caller telling them apart
	conflict bool
	name     string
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
		auth, err = a2a.NewPeerAuth(in.Auth.Scheme, in.Auth.Header, in.Auth.Secret, in.Auth.ClientID, in.Auth.TokenURL)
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
		Card: store.AgentCardCache{Card: fetched.Raw, SourceURL: fetched.SourceURL, FetchedAt: fetched.FetchedAt},
		Auth: store.PeerAuthInput{
			Scheme: auth.Scheme, Header: auth.Header, Secret: auth.Secret,
			ClientID: auth.ClientID, TokenURL: auth.TokenURL,
		},
		CredHash: hash, CredPrefix: prefix, Slug: slug, Queues: queues, Verbs: verbs,
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrPeerNameTaken):
			return registerPeerOut{}, &peerRefusal{
				msg:      fmt.Sprintf("a peer named %q is already registered; remove it or pick another name", name),
				conflict: true, name: name,
			}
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
		ClientID: auth.ClientID, TokenURL: auth.TokenURL,
	}, nil
}

// peerManager adapts the operator API's peer paths to the MCP verb family (mcp.PeerManager), so
// register_a2a_peer, list_a2a_peers, refresh_a2a_peer and remove_a2a_peer ARE the API's behaviour
// and guards: the guarded card fetch before anything is minted, the one registration transaction,
// the guarded refresh, the owner-scoped removal, and no secret on any read.
// Governing: SPEC-0039 REQ "Peer Registration", REQ "Peer Removal".
type peerManager struct{ a *apiHandler }

// peerManagerFor is the MCP verbs' view of this handler.
func (a *apiHandler) peerManagerFor() mcp.PeerManager { return peerManager{a} }

func (m peerManager) RegisterPeer(ctx context.Context, humanID string, req mcp.PeerRegistration) (mcp.PeerRegistered, error) {
	in := registerPeerIn{CardURL: req.CardURL, Name: req.Name, Queues: req.Queues, Verbs: req.Verbs}
	if req.Scheme != "" && !strings.EqualFold(req.Scheme, a2a.PeerAuthNone) {
		in.Auth = &registerPeerAuthIn{
			Scheme: req.Scheme, Header: req.Header, Secret: req.Secret,
			ClientID: req.ClientID, TokenURL: req.TokenURL,
		}
	}
	out, err := m.a.registerPeer(ctx, humanID, in)
	if err != nil {
		return mcp.PeerRegistered{}, m.mapPeerErr(ctx, err)
	}
	return mcp.PeerRegistered{
		EndpointID: out.Endpoint.ID, Slug: out.Endpoint.Slug, MCPURL: out.Endpoint.MCPURL, Token: out.Endpoint.Token,
		Queues: out.Endpoint.Queues, Verbs: out.Endpoint.Verbs, CardName: out.Card.Name, CardURL: out.Card.URL,
		AuthScheme: out.AuthScheme, AuthSecret: out.AuthSecret,
	}, nil
}

func (m peerManager) ListPeers(ctx context.Context, humanID string) ([]mcp.Peer, error) {
	peers, err := m.a.st.ListA2APeers(ctx, humanID)
	if err != nil {
		return nil, err
	}
	out := make([]mcp.Peer, 0, len(peers))
	for _, p := range peers {
		out = append(out, peerFromAPI(peerOutFrom(p, m.a.base)))
	}
	return out, nil
}

func (m peerManager) RefreshPeer(ctx context.Context, humanID, ref string) (mcp.PeerRefreshed, error) {
	peer, ok := m.a.findPeer(ctx, humanID, ref)
	if !ok {
		return mcp.PeerRefreshed{}, mcp.RefusePeer("no peer by that name or id belongs to you")
	}
	if m.a.peerRefresh == nil {
		return mcp.PeerRefreshed{}, mcp.RefusePeer("peer refresh is unavailable on this instance")
	}
	res, err := m.a.peerRefresh.Refresh(ctx, peer.EndpointID, humanID)
	if err != nil {
		return mcp.PeerRefreshed{}, err
	}
	after, err := m.a.st.A2APeerForHuman(ctx, peer.EndpointID, humanID)
	if err != nil {
		return mcp.PeerRefreshed{}, err
	}
	return mcp.PeerRefreshed{Peer: peerFromAPI(peerOutFrom(after, m.a.base)), Changed: res.Changed}, nil
}

// RemovePeer is the API's removal path (removePeerForHuman); an unknown or foreign ref is
// store.ErrNotFound, which the verb maps to not_found.
func (m peerManager) RemovePeer(ctx context.Context, humanID, ref string) (mcp.PeerRemoved, error) {
	peer, err := m.a.removePeerForHuman(ctx, humanID, ref)
	if err != nil {
		return mcp.PeerRemoved{}, err
	}
	return mcp.PeerRemoved{EndpointID: peer.EndpointID, Slug: peer.Slug}, nil
}

// mapPeerErr turns the API's own errors into the verb's: a refusal or "unavailable" is the
// caller's to read, the rest is internal.
func (m peerManager) mapPeerErr(ctx context.Context, err error) error {
	var refused *peerRefusal
	switch {
	case errors.As(err, &refused):
		return mcp.RefusePeer(refused.msg)
	case errors.Is(err, errPeerUnavailable):
		return mcp.ErrPeerUnavailable
	}
	m.a.log.Error("mcp register_a2a_peer failed")
	return err
}

// peerFromAPI is the listing's shape, minus what only the JSON API shows.
func peerFromAPI(o peerOut) mcp.Peer {
	p := mcp.Peer{
		EndpointID: o.Endpoint.ID, Slug: o.Endpoint.Slug, Name: o.Card.Name, Enabled: o.Enabled,
		CardURL: o.CardURL, Queues: o.Endpoint.Queues, Verbs: o.Endpoint.Verbs, AuthScheme: o.AuthScheme,
		ClientID: o.ClientID, TokenURL: o.TokenURL,
	}
	if o.Agent.Name != "" {
		p.Name = o.Agent.Name
	}
	if o.DisabledReason != nil {
		p.DisabledReason = *o.DisabledReason
	}
	if o.Card != nil {
		p.CardWorkURL = o.Card.URL
	}
	if o.FetchedAt != nil {
		p.FetchedAt = *o.FetchedAt
	}
	if o.LastRefresh != nil {
		p.LastRefresh = &mcp.PeerRefreshOutcome{At: o.LastRefresh.At, Outcome: o.LastRefresh.Outcome, Error: o.LastRefresh.Error}
	}
	p.Relay = mcp.PeerRelayHealth{
		LastRelayAt: o.Relay.LastRelayAt, LastStatus: o.Relay.LastStatus, LastError: o.Relay.LastError,
		ConsecutiveFailures: o.Relay.ConsecutiveFailures, DisabledAt: o.Relay.DisabledAt,
	}
	return p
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
		out = append(out, peerOutFrom(a.ensurePeerFresh(r, human.ID, p), a.base))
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
	// ClientID and TokenURL are the oidc scheme's two ends (#679), empty for the other schemes.
	ClientID string `json:"client_id,omitempty"`
	TokenURL string `json:"token_url,omitempty"`
	// Enabled: the peer can take delivery — its endpoint is active, its card projects a work
	// url, and the relay has not disabled it. DisabledReason says why not (SPEC-0039 REQ "Peer
	// Health and Visibility", SPEC-0040 REQ-5): null when enabled, else "consecutive_failures"
	// (ten relays failed in a row; a successful refresh re-enables), which outranks the
	// provisional "revoked" (the endpoint was revoked), "card_missing" or "card_invalid".
	Enabled        bool    `json:"enabled"`
	DisabledReason *string `json:"disabled_reason"`
	// Relay is the peer's relay health (SPEC-0040 REQ-5): all zero on a peer never relayed to.
	Relay peerRelayHealthOut `json:"relay"`
	// CardURL is where the card document was fetched from (no userinfo: the guard refuses it).
	CardURL string `json:"card_url"`
	// FetchedAt is when the stored card was fetched; null on a row with no cached card.
	FetchedAt *string `json:"fetched_at"`
	// LastRefresh is how the last refresh went; null when the peer was never refreshed.
	LastRefresh *peerRefreshOut `json:"last_refresh,omitempty"`
	// Refreshed is set only by POST /peers/{ref}/refresh: true when that call replaced the card,
	// false when it failed and the old card was kept.
	Refreshed bool `json:"refreshed,omitempty"`
}

// peerRelayHealthOut is a peer's relay health (SPEC-0040 REQ-5). LastStatus is null when the
// last relay failed before a response; LastError is a classified word, never a body or a URL;
// LastRelayAt is null on a peer never relayed to.
type peerRelayHealthOut struct {
	LastRelayAt         *string `json:"last_relay_at"`
	LastStatus          *int    `json:"last_status"`
	LastError           string  `json:"last_error,omitempty"`
	ConsecutiveFailures int     `json:"consecutive_failures"`
	DisabledAt          *string `json:"disabled_at,omitempty"`
}

// peerRefreshOut is a refresh outcome: "ok" replaced the card, "failed" kept it.
type peerRefreshOut struct {
	At      string `json:"at"` // RFC 3339
	Outcome string `json:"outcome"`
	Error   string `json:"error,omitempty"`
}

// The provisional disabled reasons a listing derives from the endpoint and the card. The relay's
// own disable, store.PeerDisabledConsecutiveFailures, outranks them all (SPEC-0040 REQ-5).
const (
	peerDisabledRevoked     = "revoked"
	peerDisabledCardMissing = "card_missing"
	peerDisabledCardInvalid = "card_invalid"
)

// RefreshPeer is POST /api/v1/peers/{ref}/refresh: re-fetch the card through the guarded fetch.
// The answer is the peer as it stands afterwards: a refresh that failed still answers 200 with
// last_refresh.outcome = "failed" and the OLD card, because the peer keeps serving on it.
func (a *apiHandler) RefreshPeer(w http.ResponseWriter, r *http.Request) {
	human, _ := operatorFromContext(r.Context())
	if a.peerRefresh == nil {
		http.Error(w, "peer refresh unavailable", http.StatusServiceUnavailable)
		return
	}
	ref := chi.URLParam(r, "ref")
	peer, ok := a.findPeer(r.Context(), human.ID, ref)
	if !ok {
		writePeerNotFound(w)
		return
	}
	res, err := a.peerRefresh.Refresh(r.Context(), peer.EndpointID, human.ID)
	if errors.Is(err, a2a.ErrPeerNotRefreshable) {
		writePeerNotFound(w)
		return
	}
	if err != nil {
		a.fail(w, "refresh peer", err)
		return
	}
	after, err := a.st.A2APeerForHuman(r.Context(), peer.EndpointID, human.ID)
	if err != nil {
		a.fail(w, "refresh peer", err)
		return
	}
	// The row as it stands: after a successful refresh that is the new card, after a failed one
	// the old one (the write never touched it).
	out := peerOutFrom(after, a.base)
	out.Refreshed = res.Changed
	writeJSON(w, http.StatusOK, out)
}

// RemovePeer is DELETE /api/v1/peers/{ref}: remove one of the caller's peers outright. The
// endpoint goes, and with it the stored credential, the sealed auth descriptor and the cached
// card (store.RemoveA2APeer) — a removed peer cannot authenticate, receive relays or be listed
// again, and its name is free to register again. The answer is 200 with the removed peer's
// handles; unknown, foreign and already-removed refs are the same 404 as GET, so removal doubles
// as a non-disclosure surface like the other peer routes. There is no state=revoked intermediate
// to undo: see store.RemoveA2APeer for what cascades and what the routing rules do.
//
// Governing: SPEC-0039 REQ "Peer Removal"; SPEC-0023 (the operator API's error shape).
func (a *apiHandler) RemovePeer(w http.ResponseWriter, r *http.Request) {
	human, _ := operatorFromContext(r.Context())
	peer, err := a.removePeerForHuman(r.Context(), human.ID, chi.URLParam(r, "ref"))
	switch {
	case errors.Is(err, store.ErrNotFound):
		writePeerNotFound(w)
		return
	case err != nil:
		a.fail(w, "remove peer", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"endpoint_id": peer.EndpointID, "slug": peer.Slug, "removed": true})
}

// removePeerForHuman is the one removal path the API and the remove_a2a_peer verb share: resolve
// the ref among the human's own peers, delete it, then give the router its chance to tear down
// live sessions on the endpoint. A missing ref, another human's peer, and a removal that lost a
// race are all store.ErrNotFound — never a distinguishable answer.
func (a *apiHandler) removePeerForHuman(ctx context.Context, humanID, ref string) (store.A2APeer, error) {
	peers, err := a.st.ListA2APeers(ctx, humanID)
	if err != nil {
		return store.A2APeer{}, err
	}
	var peer store.A2APeer
	found := false
	for _, p := range peers {
		if p.EndpointID == ref || p.Slug == ref {
			peer, found = p, true
			break
		}
	}
	if !found {
		return store.A2APeer{}, store.ErrNotFound
	}
	if _, err := a.st.RemoveA2APeer(ctx, peer.EndpointID, humanID); err != nil {
		return store.A2APeer{}, err // store.ErrNotFound when a concurrent removal got there first
	}
	if a.endpointRevoked != nil {
		a.endpointRevoked(peer.EndpointID)
	}
	// Ids only: never the card URL, never a secret — both are gone with the row.
	a.log.Info("api peer removed", "human", humanID, "endpoint_id", peer.EndpointID)
	return peer, nil
}

// peerByName resolves the caller's peer carrying name, case-insensitively — the row that made a
// re-registration of the same name a 409. Every listed peer holds its name until removed.
func (a *apiHandler) peerByName(ctx context.Context, humanID, name string) (store.A2APeer, bool) {
	peers, err := a.st.ListA2APeers(ctx, humanID)
	if err != nil {
		return store.A2APeer{}, false
	}
	for _, p := range peers {
		if strings.EqualFold(p.Name, name) {
			return p, true
		}
	}
	return store.A2APeer{}, false
}

// findPeer resolves a peer by endpoint id or slug among the caller's own.
func (a *apiHandler) findPeer(ctx context.Context, humanID, ref string) (store.A2APeer, bool) {
	peers, err := a.st.ListA2APeers(ctx, humanID)
	if err != nil {
		return store.A2APeer{}, false
	}
	for _, p := range peers {
		if p.EndpointID == ref || p.Slug == ref {
			return p, true
		}
	}
	return store.A2APeer{}, false
}

func writePeerNotFound(w http.ResponseWriter) {
	writeJSON(w, http.StatusNotFound, map[string]any{
		"error": "no peer by that name or id belongs to you", "code": "not_found"})
}

// ensurePeerFresh re-fetches the peer's card when it is staler than the TTL, at this use. It
// never fails the use; the row is re-read only when a refresh replaced the card.
func (a *apiHandler) ensurePeerFresh(r *http.Request, humanID string, p store.A2APeer) store.A2APeer {
	if a.peerRefresh == nil || p.FetchedAt == nil {
		return p
	}
	res, ok := a.peerRefresh.EnsureFresh(r.Context(), p.EndpointID, humanID)
	if !ok || !res.Changed {
		return p
	}
	if after, err := a.st.A2APeerForHuman(r.Context(), p.EndpointID, humanID); err == nil {
		return after
	}
	return p
}

// GetPeer returns one peer of the caller's own, by endpoint id or slug. Another operator's peer
// and an unknown id are the same 404.
func (a *apiHandler) GetPeer(w http.ResponseWriter, r *http.Request) {
	human, _ := operatorFromContext(r.Context())
	ref := chi.URLParam(r, "ref")
	p, ok := a.findPeer(r.Context(), human.ID, ref)
	if !ok {
		writePeerNotFound(w)
		return
	}
	writeJSON(w, http.StatusOK, peerOutFrom(a.ensurePeerFresh(r, human.ID, p), a.base))
}

// peerOutFrom projects a stored peer into the API shape. A cached card that no longer projects is
// omitted rather than failing the listing: the row is still the human's endpoint.
func peerOutFrom(p store.A2APeer, base string) peerOut {
	out := peerOut{
		Agent:      agentOut{ID: p.AgentID},
		Endpoint:   peerListedEndpointFrom(p, mcp.EndpointURL(base, p.Slug)),
		AuthScheme: p.AuthScheme,
		ClientID:   p.AuthClientID,
		TokenURL:   p.AuthTokenURL,
	}
	if out.AuthScheme == "" {
		out.AuthScheme = a2a.PeerAuthNone
	}
	out.CardURL = p.SourceURL
	if p.FetchedAt != nil {
		at := p.FetchedAt.UTC().Format(time.RFC3339)
		out.FetchedAt = &at
	}
	if p.Refresh != nil {
		out.LastRefresh = &peerRefreshOut{
			At: p.Refresh.At.UTC().Format(time.RFC3339), Outcome: p.Refresh.Outcome, Error: p.Refresh.Error,
		}
	}
	switch card, err := a2a.ProjectPeerCard(p.Card); {
	case err != nil && len(bytes.TrimSpace(p.Card)) == 0:
		out.DisabledReason = reasonPtr(peerDisabledCardMissing)
	case err != nil:
		out.DisabledReason = reasonPtr(peerDisabledCardInvalid)
	default:
		c := peerCardOutFrom(card)
		out.Card = &c
		out.Agent.Name = card.Name
		out.Agent.Description = card.Description
	}
	if p.State != "active" {
		out.DisabledReason = reasonPtr(peerDisabledRevoked)
	}
	// The relay's own disable outranks the provisional reasons above (SPEC-0040 REQ-5).
	if reason := p.DisabledReason(derefReason(out.DisabledReason)); reason != "" {
		out.DisabledReason = reasonPtr(reason)
	}
	out.Relay = peerRelayHealthFrom(p.Relay)
	out.Enabled = out.DisabledReason == nil
	return out
}

// peerRelayHealthFrom projects a stored relay health into the API shape.
func peerRelayHealthFrom(h store.RelayHealth) peerRelayHealthOut {
	out := peerRelayHealthOut{
		LastError: h.LastError, ConsecutiveFailures: h.ConsecutiveFailures,
		LastStatus: h.LastStatus,
	}
	if h.LastRelayAt != nil {
		at := h.LastRelayAt.UTC().Format(time.RFC3339)
		out.LastRelayAt = &at
	}
	if h.DisabledAt != nil {
		at := h.DisabledAt.UTC().Format(time.RFC3339)
		out.DisabledAt = &at
	}
	return out
}

func derefReason(r *string) string {
	if r == nil {
		return ""
	}
	return *r
}

func reasonPtr(s string) *string { return &s }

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
		Name: c.Name, Description: c.Description, URL: c.URL, ProtocolVersion: c.ProtocolVersion,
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
