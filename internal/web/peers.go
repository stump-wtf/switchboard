package web

// The board's Peers view (SPEC-0039): the registered external A2A agents, a form that registers
// one by its Agent Card URL, and the per-peer page the later peer stories (refresh, health,
// removal) fill in.
//
// The view renders and dispatches; registration itself is ONE path shared with the operator API
// (internal/server.apiHandler.registerPeer), handed in by the router as a function so the board
// form and the API can never disagree about what a registration is: the card is fetched through
// the SSRF guard and validated before anything is written, and agent + endpoint are created in
// one transaction. This layer adds no peer rules of its own.
//
// Secrets: the form's descriptor secret goes to the registrar and is dropped — a rejected
// submission re-renders every OTHER field, never it. The endpoint credential and the descriptor's
// secret come back once, in the POST's own response, and are never logged and never rendered
// again. Nothing from a peer (card name, description, work url) reaches the page unescaped.
//
// Governing: ADR-0059, SPEC-0039 REQ "Peer Registration", REQ "Peer Auth Descriptor"; SPEC-0013
// REQ "Value-Preserving Re-Render"; SPEC-0039 "CSRF Protection" (the POST sits in the session +
// CSRF group).
//
// @joestump 12/21/2026 - The register form and reveal carry the oidc descriptor's two ends (#679).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/auth"
	"github.com/stump-wtf/switchboard/internal/store"
)

// PeerRegistrar performs one registration for the signed-in human. It is the operator API's
// registration path. A *PeerRefusal is the human's own input refused (safe to render); any other
// error is internal.
type PeerRegistrar func(ctx context.Context, humanID string, req PeerRegistrationRequest) (PeerRegistrationResult, error)

// PeerRefusal is a registration the human's input made impossible: the message is fixed prose
// naming the condition and never carries a URL, a resolved address, a body or a secret.
type PeerRefusal struct{ Msg string }

func (e *PeerRefusal) Error() string { return e.Msg }

// ErrPeerUnavailable marks a registration refused because the instance holds no secret encryption
// key, so a descriptor cannot be stored sealed. The board answers 503 with the reason.
var ErrPeerUnavailable = errors.New("peer registration unavailable: no secret encryption key configured")

// PeerRegistrationRequest is what the board form submits.
type PeerRegistrationRequest struct {
	Name       string
	CardURL    string
	Queues     []string
	AuthScheme string // a2a.PeerAuthNone | a2a.PeerAuthBearer | a2a.PeerAuthAPIKey | a2a.PeerAuthOIDC
	AuthHeader string
	AuthSecret string
	// AuthClientID and AuthTokenURL are the oidc scheme's two ends (#679): the client id of the
	// client-credentials grant and the token endpoint it is exchanged at.
	AuthClientID string
	AuthTokenURL string
}

// PeerRegistrationResult is a registration that committed. Token and AuthSecret are the two
// one-time reveals: they exist in the POST's response and nowhere else.
type PeerRegistrationResult struct {
	EndpointID  string
	Slug        string
	State       string
	Transport   string
	MCPURL      string
	Token       string
	Queues      []string
	Verbs       []string
	AgentName   string
	CardName    string
	CardDesc    string
	CardWorkURL string
	AuthScheme  string
	AuthHeader  string
	AuthSecret  string // "" when the peer was registered with no descriptor
	// ClientID and TokenURL are the oidc scheme's two ends (#679), empty for the other schemes.
	ClientID string
	TokenURL string
}

// SetPeerRegistrar registers the registration path. Wire it before the handler serves traffic;
// nil leaves the form answering "unavailable" and the view listing only.
func (h *Handler) SetPeerRegistrar(fn PeerRegistrar) { h.registerPeer = fn }

// PeerRefresher re-fetches a peer's cached card (internal/a2a.Refresher): on the human's request,
// and when the card is staler than the TTL at this view. It is the operator API's refresh path,
// handed in by the router so the board and the API cannot disagree.
type PeerRefresher interface {
	Refresh(ctx context.Context, endpointID, ownerHumanID string) (a2a.RefreshResult, error)
	EnsureFresh(ctx context.Context, endpointID, ownerHumanID string) (a2a.RefreshResult, bool)
}

// SetPeerRefresher installs the card refresh path. Before it is called the board lists only and
// the refresh form answers unavailable.
func (h *Handler) SetPeerRefresher(fn PeerRefresher) { h.peerRefresh = fn }

// peerRefreshText is the caller-safe line a listing shows for the last refresh: "" when the peer
// was never refreshed.
func peerRefreshText(r *store.CardRefresh) string {
	if r == nil {
		return ""
	}
	at := r.At.UTC().Format(time.RFC3339)
	if r.Outcome == store.CardRefreshOK {
		return "refreshed " + at
	}
	if r.Error == "" {
		return "refresh failed " + at
	}
	return "refresh failed " + at + " · " + r.Error
}

// peerCardView is one peer row: the endpoint it IS, plus what its card says. No secret field by
// construction; the descriptor appears as its scheme name (SPEC-0039 REQ "Peer Auth Descriptor").
type peerCardView struct {
	ID          string // endpoint id — the page's handle
	Slug        string
	Name        string // the card's name (fallback: the agent name)
	Description string
	State       string
	Queues      []string
	WorkHost    string // host of the card's work url — never its query
	CardHost    string // host the card was fetched from — never its query
	Skills      []string
	AuthScheme  string
	AuthHeader  string // the api_key header name (not a secret)
	// AuthClientID and AuthTokenURL are the oidc scheme's two ends (#679), empty for the other
	// schemes (not secrets).
	AuthClientID     string
	AuthTokenURL     string
	CredentialPrefix string
	DetailURL        string
	// Enabled and DisabledReason mirror the listing's health (SPEC-0039 REQ "Peer Health and
	// Visibility"): the endpoint is active and the card projects a work url.
	Enabled        bool
	DisabledReason string // "" when enabled
	// FetchedAt is when the stored card was fetched (RFC 3339; "" on a row with no card).
	FetchedAt string
	// LastRefresh is how the last refresh went ("" when never refreshed).
	LastRefresh string
	// Relay is the peer's relay health in one caller-safe line (SPEC-0040 REQ-5): "" on a peer
	// never relayed to.
	Relay string
}

// peersView is the render model for templates/peers.html.
type peersView struct {
	// Form values, preserved on a rejected submission (never the secret).
	CardURL    string
	Name       string
	Queues     string
	AuthScheme string
	AuthHeader string
	// AuthClientID and AuthTokenURL are the oidc scheme's two ends (#679), preserved like the rest.
	AuthClientID string
	AuthTokenURL string
	// Error is the refusal, rendered inline.
	Error string
	// Reveal is set on the POST that registered a peer: the one-time credential and descriptor
	// secret, rendered once and never stored.
	Reveal *PeerRegistrationResult
	// Unavailable: no registrar wired (a bare handler), so the form explains rather than failing.
	Unavailable bool
}

// peerDetail is the render model for templates/peer.html — the per-peer page stub.
type peerDetail struct {
	Peer          peerCardView
	Verbs         []string
	WorkURL       string // the card's url, shown to its owner
	FetchedHost   string
	FetchedURL    string // the card URL: scheme, host and path — never its query
	Transport     string
	SecurityNames []string
	// Notice is the line the refresh form's POST answers with (fixed prose, no secret).
	Notice        string
	NoticeIsError bool
	// RefreshUnavailable: no refresher wired (a bare handler), so the form explains rather than fails.
	RefreshUnavailable bool
}

// peerCardFrom projects a stored peer. The card is projected here (never rewritten), and a cached
// document that no longer projects degrades to the agent's name rather than failing the list.
func peerCardFrom(p store.A2APeer) peerCardView {
	v := peerCardView{
		ID: p.EndpointID, Slug: p.Slug, Name: p.Name, State: p.State, Queues: p.ScopeQueues,
		AuthScheme: p.AuthScheme, AuthHeader: p.AuthHeader, CredentialPrefix: p.CredentialPrefix,
		AuthClientID: p.AuthClientID, AuthTokenURL: p.AuthTokenURL,
		DetailURL: "/peers/" + p.EndpointID, CardHost: urlHost(p.SourceURL), Enabled: true,
	}
	if p.FetchedAt != nil {
		v.FetchedAt = p.FetchedAt.UTC().Format(time.RFC3339)
	}
	v.LastRefresh = peerRefreshText(p.Refresh)
	if p.State != "active" {
		v.DisabledReason = "revoked"
	}
	// The relay's own disable outranks the reasons derived above (SPEC-0040 REQ-5).
	v.DisabledReason = p.DisabledReason(v.DisabledReason)
	if v.AuthScheme == "" {
		v.AuthScheme = a2a.PeerAuthNone
	}
	if card, err := a2a.ProjectPeerCard(p.Card); err == nil {
		v.Name, v.Description, v.WorkHost = card.Name, card.Description, urlHost(card.URL)
		for _, s := range card.Skills {
			v.Skills = append(v.Skills, s.ID)
		}
	} else if v.DisabledReason == "" {
		v.DisabledReason = "card has no usable work url"
	}
	v.Enabled = v.DisabledReason == ""
	v.Relay = peerRelayText(p.Relay)
	return v
}

// peerRelayText is the caller-safe line a listing shows for a peer's relay health: the run of
// failures, the last relay's class or status, and when it finished. Never a URL or a body.
func peerRelayText(h store.RelayHealth) string {
	if h.LastRelayAt == nil {
		return ""
	}
	line := fmt.Sprintf("last relay %s", h.LastRelayAt.UTC().Format(time.RFC3339))
	switch {
	case h.LastError != "" && h.LastStatus != nil:
		line += fmt.Sprintf(" failed (%s, status %d)", h.LastError, *h.LastStatus)
	case h.LastError != "":
		line += fmt.Sprintf(" failed (%s)", h.LastError)
	default:
		line += " delivered"
	}
	if h.ConsecutiveFailures > 0 {
		line += fmt.Sprintf(", %d in a row failed", h.ConsecutiveFailures)
	}
	if h.NextTrialAt != nil {
		line += fmt.Sprintf(", next tried %s", h.NextTrialAt.UTC().Format(time.RFC3339))
	}
	return line
}

// urlHost is the caller-safe part of a URL — scheme and host — for display: a card or source
// URL's path and query are where a peer may put a token, so neither is ever rendered.
func urlHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "(unparseable url)"
	}
	return u.Scheme + "://" + u.Host
}

// Peers renders the Peers view: the registered peers and the register form. Requires human.
func (h *Handler) Peers(w http.ResponseWriter, r *http.Request) {
	human, _ := auth.FromContext(r.Context())
	h.renderPeers(w, r, &human, peersView{}, http.StatusOK)
}

// RegisterPeer handles the register form (POST /peers). It validates the form, hands it to the
// shared registration path, and on success renders the one-time reveal inline; a refusal
// re-renders the form with the message and every non-secret value preserved. Requires human +
// CSRF (the router's group). Governing: SPEC-0039 REQ "Peer Registration".
func (h *Handler) RegisterPeer(w http.ResponseWriter, r *http.Request) {
	human, _ := auth.FromContext(r.Context())
	if err := r.ParseForm(); err != nil {
		// The route's 64 KiB cap surfaces as *http.MaxBytesError: a 413, told apart from a
		// malformed form's 400 (SPEC-0039 "Request Body Size Limits").
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "form exceeds 64 KiB", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	v := peersView{
		CardURL:      strings.TrimSpace(r.FormValue("card_url")),
		Name:         strings.TrimSpace(r.FormValue("name")),
		Queues:       strings.TrimSpace(r.FormValue("queues")),
		AuthScheme:   strings.TrimSpace(strings.ToLower(r.FormValue("auth_scheme"))),
		AuthHeader:   strings.TrimSpace(r.FormValue("auth_header")),
		AuthClientID: strings.TrimSpace(r.FormValue("auth_client_id")),
		AuthTokenURL: strings.TrimSpace(r.FormValue("auth_token_url")),
	}
	if v.AuthScheme == "" {
		v.AuthScheme = a2a.PeerAuthNone
	}
	fail := func(msg string) {
		v.Error = msg
		h.renderPeers(w, r, &human, v, http.StatusBadRequest)
	}
	if v.CardURL == "" {
		fail("an agent card URL is required")
		return
	}
	// The secret is read once, here, and travels only to the registrar.
	secret := r.FormValue("auth_secret")
	if v.AuthScheme != a2a.PeerAuthNone && secret == "" {
		fail("that auth scheme needs a secret")
		return
	}
	if h.registerPeer == nil {
		fail("peer registration is unavailable on this instance")
		return
	}
	res, err := h.registerPeer(r.Context(), human.ID, PeerRegistrationRequest{
		Name: v.Name, CardURL: v.CardURL, Queues: splitCSV(v.Queues),
		AuthScheme: v.AuthScheme, AuthHeader: v.AuthHeader, AuthSecret: secret,
		AuthClientID: v.AuthClientID, AuthTokenURL: v.AuthTokenURL,
	})
	if err != nil {
		var refused *PeerRefusal
		if errors.As(err, &refused) {
			fail(refused.Msg)
			return
		}
		if errors.Is(err, ErrPeerUnavailable) {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		// Logged by the registrar's own layer with ids only; the form values stay out of here.
		h.log.Error("peer registration failed")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	v.Reveal = &res
	v.Error = ""
	h.renderPeers(w, r, &human, v, http.StatusCreated)
}

// renderPeers lists the human's peers (a list failure degrades to an empty view, like Friends)
// and renders the page.
func (h *Handler) renderPeers(w http.ResponseWriter, r *http.Request, human *store.Human, v peersView, status int) {
	var cards []peerCardView
	sh, _ := h.buildShell(r.Context(), "peers", human)
	if sh.DBConnected {
		peers, err := h.store.ListA2APeers(r.Context(), human.ID)
		if err != nil {
			h.log.Warn("peers list", "err", err)
		}
		for _, p := range peers {
			// A card staler than the TTL is re-fetched at this use; the view never fails on it.
			if h.peerRefresh != nil {
				h.peerRefresh.EnsureFresh(r.Context(), p.EndpointID, human.ID)
				if after, err := h.store.A2APeerForHuman(r.Context(), p.EndpointID, human.ID); err == nil {
					p = after
				}
			}
			cards = append(cards, peerCardFrom(p))
		}
	}
	v.Unavailable = h.registerPeer == nil
	h.renderStatus(w, status, "peers", view{
		Title: "Peers", Human: human, CSRF: auth.CSRFFromContext(r.Context()), Shell: sh,
		PeersPage: &v, PeerCards: cards,
	})
}

// PeerPage renders the per-peer page (GET /peers/{id}) — today the peer's identity, card and
// scope; refresh, health and removal land on it in the following stories. Anything the
// signed-in human does not own is a 404 that says nothing about why. Requires human.
func (h *Handler) PeerPage(w http.ResponseWriter, r *http.Request) {
	human, _ := auth.FromContext(r.Context())
	p, err := h.peerPageFresh(r, human.ID, chi.URLParam(r, "id"))
	if err != nil {
		h.notFoundOr(w, err)
		return
	}
	hp := &human
	h.renderPeerPage(w, r, hp, p, a2a.RefreshResult{})
}

// renderPeerPage draws the per-peer page. res is the refresh the POST just ran, if any: a failed
// one is the page's error line, a successful one its notice naming what changed.
func (h *Handler) renderPeerPage(w http.ResponseWriter, r *http.Request, human *store.Human, p store.A2APeer, res a2a.RefreshResult) {
	d := peerDetail{Peer: peerCardFrom(p), Verbs: p.ScopeVerbs, Transport: p.Transport,
		WorkURL: peerWorkURL(p), FetchedHost: urlHost(p.SourceURL), FetchedURL: peerCardURL(p),
		RefreshUnavailable: h.peerRefresh == nil}
	if card, err := a2a.ProjectPeerCard(p.Card); err == nil {
		for name := range card.SecuritySchemes {
			d.SecurityNames = append(d.SecurityNames, name)
		}
	}
	switch {
	case res.Refresh.Outcome == store.CardRefreshFailed:
		d.Notice, d.NoticeIsError = "the card could not be refreshed; the cached card is kept · "+res.Refresh.Error, true
	case res.Changed:
		d.Notice = "card refreshed " + res.Refresh.At.UTC().Format(time.RFC3339)
	}
	sh, _ := h.buildShell(r.Context(), "peers", human)
	h.render(w, "peer", view{
		Title: "Peer · " + d.Peer.Name, Human: human, CSRF: auth.CSRFFromContext(r.Context()),
		Shell: sh, PeerDetail: &d,
	})
}

// peerPageFresh reads the peer for its page, re-fetching its card first when it is staler than
// the TTL (SPEC-0039 REQ "Card Cache and Refresh": the page is a use). A refresh that fails keeps
// the old card, so the page still renders.
func (h *Handler) peerPageFresh(r *http.Request, humanID, id string) (store.A2APeer, error) {
	p, err := h.store.A2APeerForHuman(r.Context(), id, humanID)
	if err != nil || h.peerRefresh == nil {
		return p, err
	}
	if res, ok := h.peerRefresh.EnsureFresh(r.Context(), p.EndpointID, humanID); !ok || !res.Changed {
		return p, nil
	}
	if after, aerr := h.store.A2APeerForHuman(r.Context(), p.EndpointID, humanID); aerr == nil {
		return after, nil
	}
	return p, nil
}

// RefreshPeer handles the peer page's refresh form (POST /peers/{id}): one guarded re-fetch of the
// card, then the page with the outcome inline. A failed refresh is NOT an error page — the old
// card is kept and the page says so. Requires human + CSRF (the router's group).
// Governing: SPEC-0039 REQ "Card Cache and Refresh".
func (h *Handler) RefreshPeer(w http.ResponseWriter, r *http.Request) {
	human, _ := auth.FromContext(r.Context())
	id := chi.URLParam(r, "id")
	p, err := h.store.A2APeerForHuman(r.Context(), id, human.ID)
	if err != nil {
		h.notFoundOr(w, err)
		return
	}
	if h.peerRefresh == nil {
		http.Error(w, "peer refresh is unavailable on this instance", http.StatusServiceUnavailable)
		return
	}
	res, err := h.peerRefresh.Refresh(r.Context(), p.EndpointID, human.ID)
	if err != nil {
		// The refresher logs ids and the class only; the reason never reaches a log line here.
		h.log.Error("peer refresh failed", "endpoint_id", p.EndpointID)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if p, err = h.store.A2APeerForHuman(r.Context(), p.EndpointID, human.ID); err != nil {
		h.notFoundOr(w, err)
		return
	}
	h.renderPeerPage(w, r, &human, p, res)
}

// peerCardURL is the card URL for the owner's peer page: scheme, host and path — a query is
// where a peer may put a token, so it is never rendered.
func peerCardURL(p store.A2APeer) string {
	u, err := url.Parse(p.SourceURL)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host + u.Path
}

// peerWorkURL is the card's work url for the owner's peer page: scheme, host and path.
func peerWorkURL(p store.A2APeer) string {
	card, err := a2a.ProjectPeerCard(p.Card)
	if err != nil {
		return ""
	}
	u, err := url.Parse(card.URL)
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host + u.Path
}
