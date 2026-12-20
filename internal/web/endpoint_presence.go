package web

// Endpoint Presence on the operator's endpoint card
//
// Every active endpoint card shows the endpoint's effective presence (in or out), where it comes
// from (shift, agent, operator, default), and when it next changes — so an operator reads "off
// until 09:00" and not "broken" (ADR-0027, failure mode 4). The card carries plain POST forms,
// each CSRF-guarded by the session group, that write the same store rows the #468 operator routes
// write:
//
//	POST /endpoints/{id}/presence         clock in or out (presence=in|out, optional until)
//	POST /endpoints/{id}/presence/clear   clear any override, whoever set it
//	POST /endpoints/{id}/shift            set the shift (shift=EXPR) or clear it (clear_shift=1)
//
// Ownership is bound into every store write (the ForHuman calls): another human's endpoint, or an
// unknown id, is a plain 404 and changes nothing. A refused shift re-renders the card with the
// parser's reason naming the field inline (role=alert), never a dead-end page. Only an active card
// carries the controls; a revoked one is 409.
//
// Held todos are shown as a COUNT by queue only — never a title or payload. Queue names are
// operator-defined, and the count is the same figure the `presence` verb reports.
//
// Governing: ADR-0027 (Endpoint Presence); SPEC-0022 REQ-7 "Operator Presence Controls", REQ-5
// "Held Doorbells"; SPEC-0012 (CSRF on every session mutation); ADR-0018 (the board's idiom).
//
// @joestump-agent 12/20/2026 - Added (#469).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/switchboard/internal/auth"
	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
)

// tzHint mirrors the operator route's wording (internal/server/api_endpoint_presence.go).
const tzHint = "a shift with no TZ= prefix is read in UTC; write one, as in TZ=America/Los_Angeles Mon-Fri 09:00-13:00"

// shiftHelp is the sentence under the shift editor: the grammar, then the UTC default.
const shiftHelp = "weekly windows such as TZ=America/Los_Angeles Mon-Fri 09:00-13:00 · days Mon–Sun, ranges and comma lists; HH:MM-HH:MM, 24:00 only as an end · " + tzHint

// presenceCard is one endpoint's presence as the card shows it.
type presenceCard struct {
	// State is the effective presence: "in" or "out".
	State string
	// SourceLabel is where it comes from, as an operator reads it: "shift", "set by you",
	// "clocked out by the agent", or "default".
	SourceLabel string
	// Summary is the whole state in one screen-reader-friendly sentence: "out — shift, in at 09:00".
	Summary string
	// UntilISO stamps data-sb-presence-until for a client that wants the instant ("" = no end).
	UntilISO string
	// Shift is the stored shift text ("" when none); ShiftZone is the zone it is read in.
	Shift     string
	ShiftZone string
	// HasOverride is true while any override is set, so the card can offer to clear it.
	HasOverride bool
	// Held are the push-eligible pending todos waiting while the endpoint is out, by queue, and
	// HeldTotal their sum. Both are empty/zero while the endpoint is in.
	Held      []heldQueue
	HeldTotal int
	// HeldUnavailable is set when the held count could not be read: the card says so rather than
	// reporting a quiet night it cannot vouch for.
	HeldUnavailable bool
	// ShiftInput and ShiftError are the shift editor's re-rendered value and refusal.
	ShiftInput string
	ShiftError string
	// Notice is a one-line confirmation of the last presence action, shown above the controls.
	Notice string
}

// heldQueue is one queue's share of the held count.
type heldQueue struct {
	Queue string
	Count int
}

// presenceCardFrom builds the card's presence from a stored row and the held counts by queue.
func presenceCardFrom(p store.EndpointPresence, held map[string]int, heldErr error) (presenceCard, error) {
	in, err := p.Inputs()
	if err != nil {
		return presenceCard{}, err
	}
	now := time.Now()
	state, source, _ := presence.Effective(in, now)
	card := presenceCard{
		State:           state,
		SourceLabel:     presenceSourceLabel(p, source, state),
		HasOverride:     p.Override != "",
		HeldUnavailable: heldErr != nil,
	}
	if p.Shift != nil && *p.Shift != "" {
		card.Shift = *p.Shift
		card.ShiftInput = *p.Shift
		card.ShiftZone = "UTC"
		if in.Shift != nil && in.Shift.Zone != "" {
			card.ShiftZone = in.Shift.Zone
		}
	}
	if until := presence.NextChange(in, now); until != nil {
		card.Summary = fmt.Sprintf("%s — %s, %s", state, source, untilPhrase(state, *until, now))
		card.UntilISO = until.UTC().Format(time.RFC3339)
	} else {
		card.Summary = fmt.Sprintf("%s — %s, no end", state, source)
	}
	queues := make([]string, 0, len(held))
	for q := range held {
		queues = append(queues, q)
	}
	sort.Strings(queues)
	for _, q := range queues {
		card.Held = append(card.Held, heldQueue{Queue: q, Count: held[q]})
		card.HeldTotal += held[q]
	}
	return card, nil
}

// presenceSourceLabel states who decided the effective presence. An override's origin is more
// precise than the effective source alone: an operator's clock-in over an off-shift is still
// "set by you".
func presenceSourceLabel(p store.EndpointPresence, source, state string) string {
	if p.Override != "" {
		switch {
		case strings.HasPrefix(p.OverrideBy, store.PresenceByOperator+":"):
			return "set by you"
		case p.OverrideBy == store.PresenceByAgent:
			return "clocked " + state + " by the agent"
		}
		return "set by " + p.OverrideBy
	}
	if source == "shift" {
		return "shift"
	}
	return "default"
}

// untilPhrase is when presence next changes: the opposite state at a wall-clock time, in the
// server's zone ("in at 09:00"), with the day named when it is not today.
func untilPhrase(state string, until, now time.Time) string {
	next := presence.In
	if state == presence.In {
		next = presence.Out
	}
	if sameDay(now, until) {
		return next + " at " + until.Format("15:04")
	}
	return next + " " + until.Format("Mon") + " at " + until.Format("15:04")
}

// sameDay compares wall-clock dates.
func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

// loadPresence reads one endpoint's presence and held counts for the card. A failed read yields
// ok=false: the card then says presence is unavailable rather than inventing a state.
func (h *Handler) loadPresence(ctx context.Context, endpointID, humanID string) (presenceCard, bool) {
	p, err := h.store.EndpointPresenceForHuman(ctx, endpointID, humanID)
	if err != nil {
		h.log.Warn("endpoint presence read", "endpoint", endpointID, "err", err)
		return presenceCard{}, false
	}
	held, heldErr := h.store.HeldTodosByQueue(ctx, endpointID)
	card, err := presenceCardFrom(p, held, heldErr)
	if err != nil {
		h.log.Warn("endpoint presence card", "endpoint", endpointID, "err", err)
		return presenceCard{}, false
	}
	return card, true
}

// --- handlers ---

// setPresenceIn reads the clock in/out form.
type setPresenceIn struct {
	Presence string
	Until    string
}

// parseSetPresence reads the form: presence must be in or out; until is optional (blank = no end)
// and must be an RFC 3339 time in the future.
func parseSetPresence(r *http.Request) (setPresenceIn, string) {
	in := setPresenceIn{Presence: r.FormValue("presence"), Until: strings.TrimSpace(r.FormValue("until"))}
	switch in.Presence {
	case presence.In, presence.Out:
	case "":
		return in, "presence is required: clock in or clock out"
	default:
		return in, "presence must be in or out"
	}
	if in.Until != "" {
		t, err := time.Parse(time.RFC3339, in.Until)
		if err != nil {
			return in, "until must be an RFC 3339 time such as 2026-03-09T13:00:00Z, or left blank for no end"
		}
		if !t.After(time.Now()) {
			return in, "until must be in the future, or left blank for no end"
		}
	}
	return in, ""
}

// ClockEndpoint is POST /endpoints/{id}/presence: the card's clock in/out form. It sets an override
// by operator:<human_id>, exactly as PUT /api/v1/endpoints/{ref}/presence does.
func (h *Handler) ClockEndpoint(w http.ResponseWriter, r *http.Request) {
	human, _ := auth.FromContext(r.Context())
	id := chi.URLParam(r, "id")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	in, msg := parseSetPresence(r)
	if msg != "" {
		h.renderPresenceError(w, r, &human, id, msg)
		return
	}
	var until *time.Time
	if in.Until != "" {
		t, _ := time.Parse(time.RFC3339, in.Until)
		until = &t
	}
	_, err := h.store.SetEndpointOverrideForHuman(r.Context(), id, human.ID,
		store.Override{Presence: in.Presence, By: store.PresenceByOperator + ":" + human.ID, Until: until})
	if err != nil {
		h.answerPresenceWrite(w, r, err)
		return
	}
	h.log.Info("web endpoint presence set", "human", human.ID, "endpoint", id, "presence", in.Presence, "until", in.Until)
	http.Redirect(w, r, "/endpoints#sb-ep-"+id, http.StatusSeeOther)
}

// ClearEndpointPresence is POST /endpoints/{id}/presence/clear: clear any override, whoever set it.
func (h *Handler) ClearEndpointPresence(w http.ResponseWriter, r *http.Request) {
	human, _ := auth.FromContext(r.Context())
	id := chi.URLParam(r, "id")
	_, err := h.store.ClearEndpointOverrideForHuman(r.Context(), id, human.ID)
	if err != nil {
		h.answerPresenceWrite(w, r, err)
		return
	}
	h.log.Info("web endpoint presence cleared", "human", human.ID, "endpoint", id)
	http.Redirect(w, r, "/endpoints#sb-ep-"+id, http.StatusSeeOther)
}

// SetEndpointShift is POST /endpoints/{id}/shift: set or clear the shift. A refused expression
// re-renders the card with the parser's reason naming the field.
func (h *Handler) SetEndpointShift(w http.ResponseWriter, r *http.Request) {
	human, _ := auth.FromContext(r.Context())
	id := chi.URLParam(r, "id")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	expr := r.FormValue("shift")
	var shift *string
	switch {
	case r.FormValue("clear_shift") != "":
	case strings.TrimSpace(expr) == "":
		h.renderPresenceError(w, r, &human, id, "shift is required: the shift expression. "+tzHint)
		return
	default:
		shift = &expr
	}
	if _, err := h.store.SetEndpointShiftForHuman(r.Context(), id, human.ID, shift); err != nil {
		if errors.Is(err, presence.ErrInvalidShift) {
			h.renderPresenceError(w, r, &human, id, "shift: "+shiftErrorText(err)+". "+tzHint)
			return
		}
		h.answerPresenceWrite(w, r, err) // 404, 409 or a logged 500
		return
	}
	h.log.Info("web endpoint shift set", "human", human.ID, "endpoint", id, "cleared", shift == nil)
	http.Redirect(w, r, "/endpoints#sb-ep-"+id, http.StatusSeeOther)
}

// answerPresenceWrite answers the store's not-found and conflict for a browser: another human's
// endpoint is the same plain 404 as an unknown id, and a revoked one is 409.
func (h *Handler) answerPresenceWrite(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		http.NotFound(w, r)
	case errors.Is(err, store.ErrConflict):
		http.Error(w, "endpoint is revoked; its presence and shift can no longer change", http.StatusConflict)
	default:
		h.fail(w, err)
	}
}

// renderPresenceError re-renders the Endpoints view with 400 and the refusal on the edited card's
// presence section. An id that is not one of the human's active cards is a plain 404, so a refused
// write cannot be used to probe for other humans' endpoints.
func (h *Handler) renderPresenceError(w http.ResponseWriter, r *http.Request, human *store.Human, id, msg string) {
	sh, _ := h.buildShell(r.Context(), "endpoints", human)
	cards := h.endpointCards(r, human)
	found := false
	for i := range cards {
		if cards[i].ID == id && cards[i].State == "active" {
			cards[i].Presence.ShiftError = msg
			if expr := r.FormValue("shift"); expr != "" && cards[i].Presence.Shift != "" {
				// Keep what was typed so a typo is a one-character fix, not a retyping.
				cards[i].Presence.ShiftInput = expr
			}
			found = true
		}
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	h.renderStatus(w, http.StatusBadRequest, "endpoints", view{
		Title: "Endpoints", Human: human, CSRF: auth.CSRFFromContext(r.Context()),
		Shell: sh, EndpointCards: cards, PersonasEnabled: h.personasEnabled,
	})
}

// shiftErrorText is the parser's reason without the store's wrapping.
func shiftErrorText(err error) string {
	text := err.Error()
	if i := strings.Index(text, ": "); i >= 0 && i+2 < len(text) {
		text = text[i+2:]
	}
	return strings.TrimSuffix(text, ".")
}
