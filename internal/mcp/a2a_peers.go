package mcp

// This file is the SPEC-0039 A2A peer verb registry served over MCP: register_a2a_peer,
// list_a2a_peers, refresh_a2a_peer and remove_a2a_peer. They are a thin MCP skin over the operator
// API's own peer paths (internal/server): registration fetches the Agent Card through the SSRF
// guard and validates it before anything is minted, a refresh re-fetches through the same guard
// and keeps the old card on failure, a removal deletes the endpoint (credential, card and auth
// descriptor with it), and a listing never carries a secret. The peer manager is handed in by the
// router, so the verbs and the API cannot disagree about what a registration, a refresh or a
// removal is.
//
// Scope: every verb acts only within the caller's owner scope (the human who vended the calling
// endpoint) and on that human's peers; the verb allowlist (scopeGuard) answers an ungranted verb
// with forbidden.
//
// Secrets: the endpoint credential and the auth descriptor's secret are revealed once, in the
// register result, and never again; a refused registration's message is fixed prose that carries
// no card URL, resolved address, response body or secret.
//
// Governing: ADR-0059, SPEC-0039 REQ "Peer Registration", REQ "Peer Auth Descriptor", REQ "Peer
// Health and Visibility", REQ "Card Cache and Refresh"; SPEC-0014 REQ "Agent Tool Surface over MCP",
// REQ "Structured Output and Stable Error Shape".
//
// @joestump 12/21/2026 - The peer verbs carry the oidc descriptor's two ends (#679) through the
//   registration, listing and refresh shapes.
//
// @joestump-agent 12/22/2026 - peerOutFrom now copies the oidc client id and token endpoint onto
//   the listing and refresh shapes, so list_a2a_peers and refresh_a2a_peer surface the descriptor's
//   two ends the register result already revealed (#679 review).

import (
	"context"
	"errors"
	"fmt"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stump-wtf/switchboard/internal/store"
)

// ErrPeerRefused is a registration or refresh the caller's own input made impossible: the card
// was refused, unreachable or malformed, the descriptor or the grants were invalid, or the peer
// named is not the owner's. The text is safe to show the caller verbatim.
var ErrPeerRefused = errors.New("mcp: peer request refused")

// ErrPeerUnavailable marks a registration refused because the deployment holds no secret
// encryption key, so no descriptor could be stored sealed.
var ErrPeerUnavailable = errors.New("mcp: peer registration unavailable")

// PeerRegistration is what register_a2a_peer asks for. It mirrors POST /api/v1/peers.
type PeerRegistration struct {
	CardURL string
	Name    string
	Queues  []string
	Verbs   []string
	Scheme  string // none | bearer | api_key | oidc
	Header  string
	Secret  string
	// ClientID and TokenURL are the oidc scheme's two ends (#679): the client id of the
	// client-credentials grant and the token endpoint it is exchanged at.
	ClientID string
	TokenURL string
}

// PeerRegistered is a committed registration. Token and AuthSecret are the two one-time reveals.
type PeerRegistered struct {
	EndpointID string
	Slug       string
	MCPURL     string
	Token      string
	Queues     []string
	Verbs      []string
	CardName   string
	CardURL    string // the card's work `url`
	AuthScheme string
	AuthSecret string
	// ClientID and TokenURL are the oidc scheme's two ends (#679), empty for the other schemes.
	ClientID string
	TokenURL string
}

// PeerRefreshOutcome is how a refresh went; Outcome is "ok" or "failed" and Error is the
// caller-safe reason on failure (the old card is kept).
type PeerRefreshOutcome struct {
	At      string
	Outcome string
	Error   string
}

// Peer is one peer on a read surface: no secret, by construction.
type Peer struct {
	EndpointID     string
	Slug           string
	Name           string
	Enabled        bool
	DisabledReason string
	CardURL        string // where the card document was fetched from
	CardWorkURL    string // the card's `url`
	FetchedAt      string
	LastRefresh    *PeerRefreshOutcome
	// Relay is the peer's relay health (SPEC-0040 REQ-5); the zero value on a peer never relayed to.
	Relay      PeerRelayHealth
	AuthScheme string
	// ClientID and TokenURL are the oidc scheme's two ends (#679), empty for the other schemes.
	ClientID string
	TokenURL string
	Queues   []string
	Verbs    []string
}

// PeerRelayHealth is a peer's relay health as the read surfaces carry it. LastStatus is nil when
// the last relay failed before a response; LastError is a classified word, never a body or a URL.
type PeerRelayHealth struct {
	LastRelayAt         *string
	LastStatus          *int
	LastError           string
	ConsecutiveFailures int
	DisabledAt          *string
}

// PeerRefreshed is a refresh's answer: the peer as it stands afterwards.
type PeerRefreshed struct {
	Peer
	// Changed: the refresh replaced the card. False after a failure, with LastRefresh saying why.
	Changed bool
}

// PeerRemoved is a committed removal: the peer that was deleted.
type PeerRemoved struct {
	EndpointID string
	Slug       string
}

// PeerManager is the operator API's peer surface, scoped to a human. Every error that is the
// caller's to read wraps ErrPeerRefused (safe text) or is ErrPeerUnavailable; anything else is
// internal and the verbs answer a generic message.
type PeerManager interface {
	RegisterPeer(ctx context.Context, humanID string, req PeerRegistration) (PeerRegistered, error)
	ListPeers(ctx context.Context, humanID string) ([]Peer, error)
	// RefreshPeer re-fetches one peer's card, by endpoint id or slug. A failed fetch is not an
	// error here: it comes back as Changed = false with the outcome.
	RefreshPeer(ctx context.Context, humanID, ref string) (PeerRefreshed, error)
	// RemovePeer deletes one peer outright, by endpoint id or slug: its endpoint, stored
	// credential, cached card and auth descriptor. A peer that is not the caller's, or is already
	// gone, is store.ErrNotFound (codeNotFound on the wire).
	RemovePeer(ctx context.Context, humanID, ref string) (PeerRemoved, error)
}

// SetPeerManager installs the peer manager. Until it is called, a granted peer verb answers
// unavailable. Safe to call concurrently with live sessions.
func (h *Handler) SetPeerManager(pm PeerManager) { h.peerManager.Store(&pm) }

func (h *Handler) peerManagerOrDefault() (PeerManager, error) {
	if p := h.peerManager.Load(); p != nil && *p != nil {
		return *p, nil
	}
	return nil, &toolError{codeUnavailable, "a2a peers are not enabled on this instance"}
}

// peerErr maps a manager error to the tool's stable shape.
func peerErr(err error) error {
	switch {
	case errors.Is(err, ErrPeerRefused), errors.Is(err, ErrPeerUnavailable):
		return &toolError{codeInvalidArgument, err.Error()}
	case errors.Is(err, store.ErrNotFound):
		return &toolError{codeNotFound, "no peer by that name or id belongs to you"}
	}
	return &toolError{codeInternal, "internal error"}
}

// --- tool shapes ---

type registerA2APeerIn struct {
	CardURL string      `json:"card_url" jsonschema:"the https URL where the peer publishes its A2A Agent Card"`
	Name    string      `json:"name,omitempty" jsonschema:"optional: name the peer; defaults to the card's name"`
	Queues  []string    `json:"queues,omitempty" jsonschema:"optional: queues the peer may work; defaults to inbox"`
	Verbs   []string    `json:"verbs,omitempty" jsonschema:"optional: MCP verbs the peer's credential grants if it holds it; defaults to the narrow default"`
	Auth    *peerAuthIn `json:"auth,omitempty" jsonschema:"optional: how Switchboard authenticates to the peer; absent registers with none"`
}

type peerAuthIn struct {
	Scheme string `json:"scheme" jsonschema:"none | bearer | api_key | oidc"`
	Header string `json:"header,omitempty" jsonschema:"the api_key header name; defaults to X-API-Key"`
	Secret string `json:"secret,omitempty" jsonschema:"the secret, sent to the peer on every call; shown once in the result and never again"`
	// ClientID and TokenURL are the oidc scheme's two ends (#679): required for oidc, ignored by
	// the other schemes.
	ClientID string `json:"client_id,omitempty" jsonschema:"the oidc scheme's client id of the client-credentials grant"`
	TokenURL string `json:"token_url,omitempty" jsonschema:"the oidc scheme's token endpoint the client credentials are exchanged at"`
}

type peerCardOut struct {
	Name string `json:"name" jsonschema:"the card's name"`
	URL  string `json:"url" jsonschema:"the card's url: where Switchboard sends the peer's work"`
}

type registerA2APeerOut struct {
	EndpointID string      `json:"endpoint_id" jsonschema:"the new peer's endpoint id"`
	Slug       string      `json:"slug" jsonschema:"the new peer's slug"`
	MCPURL     string      `json:"mcp_url" jsonschema:"where the peer may call Switchboard over MCP, should it hold the credential"`
	Token      string      `json:"token" jsonschema:"the peer's Switchboard credential, revealed once: configure the peer with it; Switchboard will not show it again"`
	Queues     []string    `json:"queues" jsonschema:"queues the peer may work"`
	Verbs      []string    `json:"verbs" jsonschema:"verbs the peer's credential grants"`
	Card       peerCardOut `json:"card" jsonschema:"the fetched card's projection"`
	AuthScheme string      `json:"auth_scheme" jsonschema:"the descriptor's scheme: none, bearer, api_key or oidc"`
	AuthSecret string      `json:"auth_secret,omitempty" jsonschema:"the descriptor's secret, revealed once and never again"`
	// ClientID and TokenURL are the oidc scheme's two ends (#679): absent for the other schemes.
	ClientID string `json:"client_id,omitempty" jsonschema:"the oidc scheme's client id, when the peer was registered with oidc"`
	TokenURL string `json:"token_url,omitempty" jsonschema:"the oidc scheme's token endpoint, when the peer was registered with oidc"`
}

type listA2APeersIn struct{}

type peerRefreshOut struct {
	At      string `json:"at" jsonschema:"RFC 3339 time the refresh finished"`
	Outcome string `json:"outcome" jsonschema:"ok: the card was replaced; failed: the old card was kept"`
	Error   string `json:"error,omitempty" jsonschema:"why the refresh failed, when it did; never a URL or a body"`
}

type a2aPeerOut struct {
	EndpointID     string          `json:"endpoint_id" jsonschema:"the peer's endpoint id"`
	Slug           string          `json:"slug" jsonschema:"the peer's slug"`
	Name           string          `json:"name" jsonschema:"the peer's name"`
	Enabled        bool            `json:"enabled" jsonschema:"whether the peer can take delivery"`
	DisabledReason string          `json:"disabled_reason,omitempty" jsonschema:"why the peer is disabled: consecutive_failures (ten relays failed in a row; a successful refresh_a2a_peer re-enables it), revoked, card_missing or card_invalid; empty when enabled"`
	CardURL        string          `json:"card_url" jsonschema:"where the card document was fetched from"`
	CardWorkURL    string          `json:"card_work_url,omitempty" jsonschema:"the card's url: where Switchboard sends the peer's work"`
	FetchedAt      string          `json:"fetched_at,omitempty" jsonschema:"RFC 3339 time the stored card was fetched"`
	LastRefresh    *peerRefreshOut `json:"last_refresh,omitempty" jsonschema:"how the last refresh went; absent when never refreshed"`
	Relay          peerRelayOut    `json:"relay" jsonschema:"the peer's relay health"`
	AuthScheme     string          `json:"auth_scheme" jsonschema:"the descriptor's scheme; the secret is never shown"`
	// ClientID and TokenURL are the oidc scheme's two ends (#679), absent for the other schemes.
	ClientID string   `json:"client_id,omitempty" jsonschema:"the oidc scheme's client id, when the peer uses oidc"`
	TokenURL string   `json:"token_url,omitempty" jsonschema:"the oidc scheme's token endpoint, when the peer uses oidc"`
	Queues   []string `json:"queues" jsonschema:"queues the peer may work"`
	Verbs    []string `json:"verbs" jsonschema:"verbs the peer's credential grants"`
}

type peerRelayOut struct {
	LastRelayAt         *string `json:"last_relay_at" jsonschema:"RFC 3339 time the last relay finished; absent when the peer was never relayed to"`
	LastStatus          *int    `json:"last_status" jsonschema:"the HTTP status the last relay's final attempt answered; null when it failed before a response"`
	LastError           string  `json:"last_error,omitempty" jsonschema:"the last relay's failure class: timeout, tls, rejected_ssrf, network, 4xx or 5xx; never a response body"`
	ConsecutiveFailures int     `json:"consecutive_failures" jsonschema:"relays failed in a row; a delivered relay resets it, ten disable the peer"`
	DisabledAt          *string `json:"disabled_at,omitempty" jsonschema:"RFC 3339 time the relay disabled the peer"`
}

type listA2APeersOut struct {
	Peers []a2aPeerOut `json:"peers" jsonschema:"the owner's registered A2A peers; never any secret"`
}

type refreshA2APeerIn struct {
	Ref string `json:"ref" jsonschema:"the peer's endpoint id or slug"`
}

type refreshA2APeerOut struct {
	EndpointID     string          `json:"endpoint_id" jsonschema:"the peer's endpoint id"`
	Changed        bool            `json:"changed" jsonschema:"true when the card was replaced; false when the refresh failed and the old card was kept"`
	CardWorkURL    string          `json:"card_work_url,omitempty" jsonschema:"the card's url now stored"`
	Enabled        bool            `json:"enabled" jsonschema:"whether the peer can take delivery"`
	DisabledReason string          `json:"disabled_reason,omitempty" jsonschema:"why the peer is disabled; empty when enabled"`
	LastRefresh    *peerRefreshOut `json:"last_refresh,omitempty" jsonschema:"how this refresh went; absent when no outcome was recorded (another write replaced the card first)"`
	// ClientID and TokenURL are the oidc scheme's two ends (#679), absent for the other schemes.
	ClientID string `json:"client_id,omitempty" jsonschema:"the oidc scheme's client id, when the peer uses oidc"`
	TokenURL string `json:"token_url,omitempty" jsonschema:"the oidc scheme's token endpoint, when the peer uses oidc"`
}

type removeA2APeerIn struct {
	Ref string `json:"ref" jsonschema:"the peer's endpoint id or slug"`
}

type removeA2APeerOut struct {
	EndpointID string `json:"endpoint_id" jsonschema:"the removed peer's endpoint id"`
	Slug       string `json:"slug" jsonschema:"the removed peer's slug"`
	Removed    bool   `json:"removed" jsonschema:"true: the peer, its credential and its grants are gone"`
}

// registerA2APeerTools installs the endpoint's allowlisted peer verbs; tools/list advertises
// exactly the allowlist.
func (h *Handler) registerA2APeerTools(srv *sdk.Server, ep store.AuthEndpoint) {
	if hasScope(ep.ScopeVerbs, "register_a2a_peer") {
		sdk.AddTool(srv, &sdk.Tool{
			Name: "register_a2a_peer",
			Description: "Register an external A2A agent as a peer of your owner: Switchboard fetches the Agent Card at the given https URL " +
				"(private addresses refused), vends the peer an endpoint, and reveals its credential and your auth secret exactly once. " +
				"Nothing is created if the card is refused, unreachable or malformed.",
		}, h.registerA2APeerTool(ep))
	}
	if hasScope(ep.ScopeVerbs, "list_a2a_peers") {
		sdk.AddTool(srv, &sdk.Tool{
			Name:        "list_a2a_peers",
			Description: "List your owner's registered A2A peers: enabled state and reason, card URL, card fetch time and the last refresh outcome. Never returns a secret.",
		}, h.listA2APeersTool(ep))
	}
	if hasScope(ep.ScopeVerbs, "refresh_a2a_peer") {
		sdk.AddTool(srv, &sdk.Tool{
			Name:        "refresh_a2a_peer",
			Description: "Re-fetch a peer's Agent Card from its URL. If the fetch fails the old card is kept and the outcome says why.",
		}, h.refreshA2APeerTool(ep))
	}
	if hasScope(ep.ScopeVerbs, "remove_a2a_peer") {
		sdk.AddTool(srv, &sdk.Tool{
			Name: "remove_a2a_peer",
			Description: "Remove a peer outright by endpoint id or slug: its endpoint, stored credential, cached card and auth descriptor are deleted. " +
				"Todos pinned to it are erased with it; routing rules that named it match nothing afterwards. Removing an already-removed peer is not found.",
		}, h.removeA2APeerTool(ep))
	}
}

func (h *Handler) registerA2APeerTool(ep store.AuthEndpoint) sdk.ToolHandlerFor[registerA2APeerIn, registerA2APeerOut] {
	return func(ctx context.Context, _ *sdk.CallToolRequest, in registerA2APeerIn) (*sdk.CallToolResult, registerA2APeerOut, error) {
		pm, err := h.peerManagerOrDefault()
		if err != nil {
			return nil, registerA2APeerOut{}, err
		}
		req := PeerRegistration{CardURL: strings.TrimSpace(in.CardURL), Name: strings.TrimSpace(in.Name), Queues: in.Queues, Verbs: in.Verbs}
		if in.Auth != nil {
			req.Scheme, req.Header, req.Secret = in.Auth.Scheme, in.Auth.Header, in.Auth.Secret
			req.ClientID, req.TokenURL = in.Auth.ClientID, in.Auth.TokenURL
		}
		res, err := pm.RegisterPeer(ctx, ep.OwnerHumanID, req)
		if err != nil {
			// Logged by the manager's own layer with ids only; the secret is never near a log line.
			if peerErr(err).(*toolError).code == codeInternal {
				h.log.Error("mcp register_a2a_peer failed", "slug", ep.Slug)
			}
			return nil, registerA2APeerOut{}, peerErr(err)
		}
		return nil, registerA2APeerOut{
			EndpointID: res.EndpointID, Slug: res.Slug, MCPURL: res.MCPURL, Token: res.Token,
			Queues: nonNil(res.Queues), Verbs: nonNil(res.Verbs),
			Card: peerCardOut{Name: res.CardName, URL: res.CardURL}, AuthScheme: res.AuthScheme, AuthSecret: res.AuthSecret,
			ClientID: res.ClientID, TokenURL: res.TokenURL,
		}, nil
	}
}

func (h *Handler) listA2APeersTool(ep store.AuthEndpoint) sdk.ToolHandlerFor[listA2APeersIn, listA2APeersOut] {
	return func(ctx context.Context, _ *sdk.CallToolRequest, _ listA2APeersIn) (*sdk.CallToolResult, listA2APeersOut, error) {
		pm, err := h.peerManagerOrDefault()
		if err != nil {
			return nil, listA2APeersOut{}, err
		}
		peers, err := pm.ListPeers(ctx, ep.OwnerHumanID)
		if err != nil {
			return nil, listA2APeersOut{}, peerErr(err)
		}
		out := listA2APeersOut{Peers: []a2aPeerOut{}}
		for _, p := range peers {
			out.Peers = append(out.Peers, peerOutFrom(p))
		}
		return nil, out, nil
	}
}

func (h *Handler) refreshA2APeerTool(ep store.AuthEndpoint) sdk.ToolHandlerFor[refreshA2APeerIn, refreshA2APeerOut] {
	return func(ctx context.Context, _ *sdk.CallToolRequest, in refreshA2APeerIn) (*sdk.CallToolResult, refreshA2APeerOut, error) {
		pm, err := h.peerManagerOrDefault()
		if err != nil {
			return nil, refreshA2APeerOut{}, err
		}
		if strings.TrimSpace(in.Ref) == "" {
			return nil, refreshA2APeerOut{}, &toolError{codeInvalidArgument, "ref must name a peer by endpoint id or slug"}
		}
		res, err := pm.RefreshPeer(ctx, ep.OwnerHumanID, strings.TrimSpace(in.Ref))
		if err != nil {
			return nil, refreshA2APeerOut{}, peerErr(err)
		}
		// The row can carry no outcome: when this refresh's write lost to a newer one (a concurrent
		// registration replaced the card) the outcome is whatever that write left, which may be none.
		// A nil here must not take the session down.
		out := peerOutFrom(res.Peer)
		return nil, refreshA2APeerOut{
			EndpointID: out.EndpointID, Changed: res.Changed, CardWorkURL: out.CardWorkURL,
			Enabled: out.Enabled, DisabledReason: out.DisabledReason, LastRefresh: out.LastRefresh,
			ClientID: out.ClientID, TokenURL: out.TokenURL,
		}, nil
	}
}

func (h *Handler) removeA2APeerTool(ep store.AuthEndpoint) sdk.ToolHandlerFor[removeA2APeerIn, removeA2APeerOut] {
	return func(ctx context.Context, _ *sdk.CallToolRequest, in removeA2APeerIn) (*sdk.CallToolResult, removeA2APeerOut, error) {
		pm, err := h.peerManagerOrDefault()
		if err != nil {
			return nil, removeA2APeerOut{}, err
		}
		ref := strings.TrimSpace(in.Ref)
		if ref == "" {
			return nil, removeA2APeerOut{}, &toolError{codeInvalidArgument, "ref must name a peer by endpoint id or slug"}
		}
		res, err := pm.RemovePeer(ctx, ep.OwnerHumanID, ref)
		if err != nil {
			if peerErr(err).(*toolError).code == codeInternal {
				h.log.Error("mcp remove_a2a_peer failed", "slug", ep.Slug)
			}
			return nil, removeA2APeerOut{}, peerErr(err)
		}
		return nil, removeA2APeerOut{EndpointID: res.EndpointID, Slug: res.Slug, Removed: true}, nil
	}
}

func peerOutFrom(p Peer) a2aPeerOut {
	out := a2aPeerOut{
		EndpointID: p.EndpointID, Slug: p.Slug, Name: p.Name, Enabled: p.Enabled,
		DisabledReason: p.DisabledReason, CardURL: p.CardURL, CardWorkURL: p.CardWorkURL,
		FetchedAt: p.FetchedAt, AuthScheme: p.AuthScheme,
		ClientID: p.ClientID, TokenURL: p.TokenURL,
		Queues: nonNil(p.Queues), Verbs: nonNil(p.Verbs),
	}
	if p.LastRefresh != nil {
		out.LastRefresh = &peerRefreshOut{At: p.LastRefresh.At, Outcome: p.LastRefresh.Outcome, Error: p.LastRefresh.Error}
	}
	out.Relay = peerRelayOut{
		LastRelayAt: p.Relay.LastRelayAt, LastStatus: p.Relay.LastStatus, LastError: p.Relay.LastError,
		ConsecutiveFailures: p.Relay.ConsecutiveFailures, DisabledAt: p.Relay.DisabledAt,
	}
	return out
}

// RefusePeer wraps a caller-safe refusal message as ErrPeerRefused.
func RefusePeer(msg string) error { return fmt.Errorf("%w: %s", ErrPeerRefused, msg) }

// InternalPeerError marks a peer manager failure that is not the caller's: the verb answers the
// generic internal message and never the underlying text.
func InternalPeerError(err error) error { return fmt.Errorf("mcp: peer manager: %w", err) }
