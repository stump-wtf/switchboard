package server

// Human API: an endpoint's presence and shift
//
// Four owner-only routes under the /api/v1 operator guard, the human's half of endpoint presence:
//
//	GET    /api/v1/endpoints/{ref}/presence   the `presence` verb's shape
//	PUT    /api/v1/endpoints/{ref}/presence   {"presence": "in"|"out", "until": RFC3339|null}
//	DELETE /api/v1/endpoints/{ref}/presence   clears any override, whoever set it
//	PUT    /api/v1/endpoints/{ref}/shift      {"shift": string|null}
//
// An operator override has no duration cap — unlike the agent's clock_in — and still ends at the
// first shift boundary after it was set. With no shift and no `until` it has no end and lasts
// until the operator clears it or sets presence again: an agent's clock_in or clock_out does not
// replace it (internal/mcp/presence_verbs.go refuses, with this file's wording). Setting a shift
// is not a re-vend: it touches no credential and is not part of the endpoint's scope.
//
// The routes follow SPEC-0035 the way the edit and revoke routes do: {ref} is a slug or id among
// the caller's own endpoints, and another human's endpoint is the same 404 as one that does not
// exist; a write to a revoked endpoint is 409 with the state; errors use {"error", "code"}.
// Ownership is not only the route's lookup: every store call here is the ForHuman one, with the
// owner bound into the statement.
//
// Governing: ADR-0027 (Endpoint Presence), SPEC-0022 REQ-7 "Operator Presence Controls", REQ-2
// "Shift Schedule", REQ-1 "Presence Model"; ADR-0022 (the endpoint's human is the principal).

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
)

// presenceOut is the `presence` verb's shape as the operator API returns it (SPEC-0022 REQ-7),
// plus the endpoint's slug and who set the override.
type presenceOut struct {
	// Slug names the endpoint, so a caller that addressed it by id can say which one answered.
	Slug     string `json:"slug"`
	Presence string `json:"presence"`
	Source   string `json:"source"`
	// Until is when effective presence next actually changes: an override's end, or a shift boundary.
	Until    *string `json:"until"`
	Shift    *string `json:"shift"`
	Override string  `json:"override,omitempty"`
	// OverrideUntil is the stored override's own fixed end, null when it has none or none is set.
	OverrideUntil *string `json:"override_until"`
	// OverrideBy is who set the override: "agent" or "operator:<human_id>"; empty when none is set.
	OverrideBy string `json:"override_by,omitempty"`
	Pending    int    `json:"pending"`
	// ShiftZone is the zone the shift is read in: UTC when it has no TZ= prefix.
	ShiftZone string `json:"shift_zone,omitempty"`
	Note      string `json:"note,omitempty"`
}

// setPresenceIn is PUT presence's body. Until stays raw so an absent key and an explicit null —
// "no end" — are told apart.
type setPresenceIn struct {
	Presence string          `json:"presence"`
	Until    json.RawMessage `json:"until"`
}

// setShiftIn is PUT shift's body. Shift stays raw for the same reason: null clears the shift.
type setShiftIn struct {
	Shift json.RawMessage `json:"shift"`
}

const (
	notFoundMessage = "no endpoint by that name or id belongs to you"

	// tzHint is the sentence both refusals and the shift response carry: a shift with no TZ= prefix
	// is read in UTC, not in the server's or the human's zone, so a human should write one.
	tzHint = "a shift with no TZ= prefix is read in UTC; write one, as in TZ=America/Los_Angeles Mon-Fri 09:00-13:00"
)

// GetEndpointPresence is GET /api/v1/endpoints/{ref}/presence: the `presence` verb's shape.
func (a *apiHandler) GetEndpointPresence(w http.ResponseWriter, r *http.Request) {
	human, _ := operatorFromContext(r.Context())
	found, ok := a.ownedEndpoint(w, r, "get endpoint presence")
	if !ok {
		return
	}
	p, err := a.st.EndpointPresenceForHuman(r.Context(), found.ID, human.ID)
	if errors.Is(err, store.ErrNotFound) {
		writeAPIError(w, http.StatusNotFound, "not_found", notFoundMessage, nil)
		return
	}
	if err != nil {
		a.fail(w, "get endpoint presence", err)
		return
	}
	out, err := a.presenceView(r, found, p, "")
	if err != nil {
		a.fail(w, "get endpoint presence", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// SetEndpointPresence is PUT /api/v1/endpoints/{ref}/presence with {"presence": "in"|"out",
// "until": RFC3339|null}. It sets an override by operator:<human_id> with no duration cap, in
// place of any override already set, and answers the new state.
func (a *apiHandler) SetEndpointPresence(w http.ResponseWriter, r *http.Request) {
	human, _ := operatorFromContext(r.Context())
	found, ok := a.ownedEndpoint(w, r, "set endpoint presence")
	if !ok {
		return
	}
	if !a.activeEndpoint(w, found) {
		return
	}
	var in setPresenceIn
	if !a.decodePresenceBody(w, r, "presence takes presence (in or out) and until", &in) {
		return
	}
	switch in.Presence {
	case presence.In, presence.Out:
	case "":
		writeAPIError(w, http.StatusBadRequest, "invalid_argument", "presence is required: in or out", nil)
		return
	default:
		writeAPIError(w, http.StatusBadRequest, "invalid_argument",
			fmt.Sprintf("presence must be in or out, got %q", in.Presence), nil)
		return
	}
	until, ok := a.parseUntil(w, in.Until)
	if !ok {
		return
	}

	before, err := a.st.EndpointPresenceForHuman(r.Context(), found.ID, human.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		a.fail(w, "set endpoint presence", err)
		return
	}
	p, err := a.st.SetEndpointOverrideForHuman(r.Context(), found.ID, human.ID,
		store.Override{Presence: in.Presence, By: store.PresenceByOperator + ":" + human.ID, Until: until})
	if !a.writePresenceResult(w, r, "set endpoint presence", found, err) {
		return
	}
	a.logPresenceChange(found, before, p, human.ID)
	note := presenceOverrideNote(p.Shift != nil, until, in.Presence)
	out, err := a.presenceView(r, found, p, note)
	if err != nil {
		a.fail(w, "set endpoint presence", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// ClearEndpointPresence is DELETE /api/v1/endpoints/{ref}/presence: it clears any override,
// whoever set it, so the shift or the default decides again.
func (a *apiHandler) ClearEndpointPresence(w http.ResponseWriter, r *http.Request) {
	human, _ := operatorFromContext(r.Context())
	found, ok := a.ownedEndpoint(w, r, "clear endpoint presence")
	if !ok {
		return
	}
	if !a.activeEndpoint(w, found) {
		return
	}
	before, err := a.st.EndpointPresenceForHuman(r.Context(), found.ID, human.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		a.fail(w, "clear endpoint presence", err)
		return
	}
	p, err := a.st.ClearEndpointOverrideForHuman(r.Context(), found.ID, human.ID)
	if !a.writePresenceResult(w, r, "clear endpoint presence", found, err) {
		return
	}
	a.logPresenceChange(found, before, p, human.ID)
	note := ""
	if before.Override != "" {
		note = "override cleared by you: the shift decides while one is set, and the default (in) otherwise"
	}
	out, err := a.presenceView(r, found, p, note)
	if err != nil {
		a.fail(w, "clear endpoint presence", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// SetEndpointShift is PUT /api/v1/endpoints/{ref}/shift with {"shift": string|null}. Only the
// owner reaches it. An invalid expression is invalid_argument naming shift and leaves the stored
// value unchanged; the endpoint's credential and scope are untouched either way.
func (a *apiHandler) SetEndpointShift(w http.ResponseWriter, r *http.Request) {
	human, _ := operatorFromContext(r.Context())
	found, ok := a.ownedEndpoint(w, r, "set endpoint shift")
	if !ok {
		return
	}
	if !a.activeEndpoint(w, found) {
		return
	}
	var in setShiftIn
	if !a.decodePresenceBody(w, r, "shift takes shift (the expression) or null to clear it", &in) {
		return
	}
	raw := bytes.TrimSpace(in.Shift)
	if len(raw) == 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_argument",
			"shift is required: the shift expression, or null to clear it. "+tzHint, nil)
		return
	}
	var shift *string
	if !bytes.Equal(raw, []byte("null")) {
		var v string
		if err := json.Unmarshal(raw, &v); err != nil || strings.TrimSpace(v) == "" {
			writeAPIError(w, http.StatusBadRequest, "invalid_argument",
				"shift must be the shift expression as a string, or null to clear it. "+tzHint, nil)
			return
		}
		shift = &v
	}
	before, err := a.st.EndpointPresenceForHuman(r.Context(), found.ID, human.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		a.fail(w, "set endpoint shift", err)
		return
	}
	p, err := a.st.SetEndpointShiftForHuman(r.Context(), found.ID, human.ID, shift)
	if errors.Is(err, presence.ErrInvalidShift) {
		// Refused before the write, so the stored shift is whatever it was.
		writeAPIError(w, http.StatusBadRequest, "invalid_argument",
			"shift: "+shiftErrorText(err)+". "+tzHint, nil)
		return
	}
	if !a.writePresenceResult(w, r, "set endpoint shift", found, err) {
		return
	}
	a.log.Info("api endpoint shift set", "human", human.ID, "slug", found.Slug, "endpoint", found.ID,
		"old", presenceText(before.Shift), "shift", presenceText(p.Shift))
	note := ""
	if shift == nil {
		note = "shift cleared by you"
	} else if !strings.HasPrefix(strings.TrimSpace(*shift), "TZ=") && !strings.HasPrefix(strings.TrimSpace(*shift), "CRON_TZ=") {
		note = "shift set by you; " + tzHint
	}
	out, err := a.presenceView(r, found, p, note)
	if err != nil {
		a.fail(w, "set endpoint shift", err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// presenceOverrideNote is what the operator is told about an override just set, in the words the
// board's endpoint card (#469) reuses. It states the precedence decided in #468: an operator's
// override outlives the agent's self verbs, which refuse while it is live (internal/mcp).
func presenceOverrideNote(shiftSet bool, until *time.Time, p string) string {
	other := map[string]string{presence.Out: "in", presence.In: "out"}[p]
	hold := fmt.Sprintf("the agent's clock_%s cannot end it", other)
	switch {
	case shiftSet && until != nil:
		return "set by you; it ends at the earlier of until and the first shift boundary after it was set, and " + hold
	case shiftSet:
		return "set by you; it ends at the first shift boundary after it was set, and " + hold
	case until != nil:
		return "set by you; it ends at until, and " + hold
	}
	return "set by you with no end: it lasts until you clear it or set presence again, and " + hold
}

// --- shared steps ---

// activeEndpoint answers the 409 every write to a revoked endpoint gets, with the state.
func (a *apiHandler) activeEndpoint(w http.ResponseWriter, found store.EndpointCard) bool {
	if found.State == "active" {
		return true
	}
	writeAPIError(w, http.StatusConflict, "conflict", "endpoint is "+found.State+"; its presence and shift can no longer change",
		map[string]any{"state": found.State, "slug": found.Slug})
	return false
}

// decodePresenceBody decodes one of the two bodies, refusing an unknown key and an oversized one.
func (a *apiHandler) decodePresenceBody(w http.ResponseWriter, r *http.Request, shape string, in any) bool {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(in); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "invalid_argument", "request body is too large", nil)
			return false
		}
		writeAPIError(w, http.StatusBadRequest, "invalid_argument", "invalid JSON body: "+err.Error()+" ("+shape+")", nil)
		return false
	}
	return true
}

// parseUntil resolves `until`: absent or null is no end; anything else is an RFC 3339 time in the
// future. An end already past would set an override that is dead on arrival.
func (a *apiHandler) parseUntil(w http.ResponseWriter, raw json.RawMessage) (*time.Time, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_argument", "until must be an RFC 3339 time, or null for no end", nil)
		return nil, false
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_argument",
			"until must be an RFC 3339 time such as 2026-03-09T13:00:00Z, or null for no end", nil)
		return nil, false
	}
	if !t.After(time.Now()) {
		writeAPIError(w, http.StatusBadRequest, "invalid_argument", "until must be in the future, or null for no end", nil)
		return nil, false
	}
	return &t, true
}

// writePresenceResult answers the store's not-found and conflict for a human, and reports whether
// the caller may go on to write the new state.
func (a *apiHandler) writePresenceResult(w http.ResponseWriter, r *http.Request, what string, found store.EndpointCard, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, store.ErrConflict):
		writeAPIError(w, http.StatusConflict, "conflict", "endpoint is revoked; its presence and shift can no longer change",
			map[string]any{"state": "revoked", "slug": found.Slug})
		return false
	case errors.Is(err, store.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", notFoundMessage, nil)
		return false
	}
	a.fail(w, what, err)
	return false
}

// shiftErrorText is the parser's reason without the store's wrapping.
func shiftErrorText(err error) string {
	text := err.Error()
	if i := strings.Index(text, ": "); i >= 0 && i+2 < len(text) {
		text = text[i+2:]
	}
	return strings.TrimSuffix(text, ".")
}

// presenceText renders an optional shift for a log record.
func presenceText(s *string) any {
	if s == nil {
		return "none"
	}
	return *s
}

// logPresenceChange records an operator's presence change: the endpoint, the old and new effective
// presence, the source and until. No credential is ever in these fields.
// Governing: SPEC-0022 REQ "Presence Error Handling and Audit".
func (a *apiHandler) logPresenceChange(found store.EndpointCard, before, after store.EndpointPresence, humanID string) {
	now := time.Now()
	oldP, _, _, _ := before.Effective(now)
	newP, source, until, _ := after.Effective(now)
	a.log.Info("api endpoint presence set", "human", humanID, "slug", found.Slug, "endpoint", found.ID,
		"old", oldP, "new", newP, "source", source, "override_by", after.OverrideBy, "until", timeText(until))
}

// timeText renders an optional instant for a log record.
func timeText(t *time.Time) any {
	if t == nil {
		return "none"
	}
	return t.UTC().Format(time.RFC3339)
}

// presenceView renders a stored row as the `presence` verb's shape, with an optional note.
func (a *apiHandler) presenceView(r *http.Request, found store.EndpointCard, p store.EndpointPresence, note string) (presenceOut, error) {
	in, err := p.Inputs()
	if err != nil {
		return presenceOut{}, err
	}
	now := time.Now()
	str, source, _ := presence.Effective(in, now)
	out := presenceOut{
		Slug:     found.Slug,
		Presence: str, Source: source, Shift: p.Shift, Override: p.Override, OverrideBy: p.OverrideBy,
		Note: note,
	}
	out.Until = timeString(presence.NextChange(in, now))
	out.OverrideUntil = timeString(p.OverrideUntil)
	if in.Shift != nil {
		out.ShiftZone = "UTC"
		if in.Shift.Zone != "" {
			out.ShiftZone = in.Shift.Zone
		}
	}
	// A failed count is an error here, not a silent zero: the operator is reading the backlog.
	if out.Pending, err = a.st.CountPendingDoorbellTodos(r.Context(), found.ID); err != nil {
		return presenceOut{}, fmt.Errorf("count pending doorbell todos: %w", err)
	}
	return out, nil
}

// timeString is an optional instant's field form: RFC 3339 in UTC, or nil for null.
func timeString(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}
