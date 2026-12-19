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

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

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
	AuthScheme string // a2a.PeerAuthNone | a2a.PeerAuthBearer | a2a.PeerAuthAPIKey
	AuthHeader string
	AuthSecret string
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
}

// SetPeerRegistrar registers the registration path. Wire it before the handler serves traffic;
// nil leaves the form answering "unavailable" and the view listing only.
func (h *Handler) SetPeerRegistrar(fn PeerRegistrar) { h.registerPeer = fn }

// peerCardView is one peer row: the endpoint it IS, plus what its card says. No secret field by
// construction; the descriptor appears as its scheme name (SPEC-0039 REQ "Peer Auth Descriptor").
type peerCardView struct {
	ID               string // endpoint id — the page's handle
	Slug             string
	Name             string // the card's name (fallback: the agent name)
	Description      string
	State            string
	Queues           []string
	WorkHost         string // host of the card's work url — never its query
	CardHost         string // host the card was fetched from — never its query
	Skills           []string
	AuthScheme       string
	AuthHeader       string // the api_key header name (not a secret)
	CredentialPrefix string
	DetailURL        string
}

// peersView is the render model for templates/peers.html.
type peersView struct {
	// Form values, preserved on a rejected submission (never the secret).
	CardURL    string
	Name       string
	Queues     string
	AuthScheme string
	AuthHeader string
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
	Transport     string
	SecurityNames []string
}

// peerCardFrom projects a stored peer. The card is projected here (never rewritten), and a cached
// document that no longer projects degrades to the agent's name rather than failing the list.
func peerCardFrom(p store.A2APeer) peerCardView {
	v := peerCardView{
		ID: p.EndpointID, Slug: p.Slug, Name: p.Name, State: p.State, Queues: p.ScopeQueues,
		AuthScheme: p.AuthScheme, AuthHeader: p.AuthHeader, CredentialPrefix: p.CredentialPrefix,
		DetailURL: "/peers/" + p.EndpointID, CardHost: urlHost(p.SourceURL),
	}
	if v.AuthScheme == "" {
		v.AuthScheme = a2a.PeerAuthNone
	}
	if card, err := a2a.ProjectPeerCard(p.Card); err == nil {
		v.Name, v.Description, v.WorkHost = card.Name, card.Description, urlHost(card.URL)
		for _, s := range card.Skills {
			v.Skills = append(v.Skills, s.ID)
		}
	}
	return v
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
		CardURL:    strings.TrimSpace(r.FormValue("card_url")),
		Name:       strings.TrimSpace(r.FormValue("name")),
		Queues:     strings.TrimSpace(r.FormValue("queues")),
		AuthScheme: strings.TrimSpace(strings.ToLower(r.FormValue("auth_scheme"))),
		AuthHeader: strings.TrimSpace(r.FormValue("auth_header")),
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
	p, err := h.store.A2APeerForHuman(r.Context(), chi.URLParam(r, "id"), human.ID)
	if err != nil {
		h.notFoundOr(w, err)
		return
	}
	hp := &human
	d := peerDetail{Peer: peerCardFrom(p), Verbs: p.ScopeVerbs, Transport: p.Transport,
		WorkURL: peerWorkURL(p), FetchedHost: urlHost(p.SourceURL)}
	if card, err := a2a.ProjectPeerCard(p.Card); err == nil {
		for name := range card.SecuritySchemes {
			d.SecurityNames = append(d.SecurityNames, name)
		}
	}
	sh, _ := h.buildShell(r.Context(), "peers", hp)
	h.render(w, "peer", view{
		Title: "Peer · " + d.Peer.Name, Human: hp, CSRF: auth.CSRFFromContext(r.Context()),
		Shell: sh, PeerDetail: &d,
	})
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
