package mcp

// The SPEC-0022 presence self verbs: clock_out, clock_in, presence. Each one acts only on the
// calling endpoint's own presence row and returns the same shape, so an agent can say "I am
// stopping", "I am back, for a while", and "am I taking doorbells, and until when".
//
// They are UNSCOPED at the boundary: registerPresenceTools registers them for every authenticated
// session and scopeGuard exempts them (verbs.go SelfVerbs), because nothing they take could address
// another endpoint, queue, todo or webhook. That exemption is the whole risk of the category, so
// it is held shut twice: the boundary middleware refuses any argument a self verb's input type does
// not declare, with the stable invalid_argument code (checkSelfVerbArgs, scopeGuard), and a guard
// test fails if a self verb ever declares an argument that could name something
// (TestSelfVerbsDeclareNoIdentifier).
//
// The store seam is optional on purpose, like the paused-queue and blockers seams in list_todos:
// ToolStore predates presence and fakes need not carry it. A store without it answers the stable
// internal error rather than a fabricated presence.
//
// An operator's override outlives them: while one is live, clock_in and clock_out neither replace
// nor clear it. A verb that would overturn it refuses with the conflict code and a reason; one that
// agrees with it is a no-op (issue #468, the precedence the operator route states in its response).
//
// Governing: ADR-0027, SPEC-0022 REQ "Presence Verbs", REQ "Self Verbs Are Unscoped", REQ-7
// "Operator Presence Controls".

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
)

// Clock-in's `for` bounds (SPEC-0022 REQ "Presence Verbs", scenario "Clock-in cap").
const (
	defaultClockInFor = time.Hour

	// MaxClockInFor is the FIXED ceiling on an agent-set `in` override. It is what stops a prompt
	// injection holding an endpoint awake against its human's shift: no single call keeps the
	// endpoint in past a shift boundary, and none can run longer than a working day. It is
	// deliberately not configurable per endpoint (the question SPEC-0022 left open): if that is
	// ever wanted it is an off-by-default knob and a separate story.
	MaxClockInFor = 8 * time.Hour
)

// presenceStore is the slice of the store the self verbs read and write: the caller's own presence
// row, an override set in place, and an override cleared. Always called with the authenticated
// endpoint's id — no self verb takes an id.
type presenceStore interface {
	EndpointPresence(ctx context.Context, endpointID string) (store.EndpointPresence, error)
	SetEndpointOverride(ctx context.Context, endpointID string, o store.Override) (store.EndpointPresence, error)
	// ClearEndpointOverride takes who cleared it, so the transition is recorded against them.
	ClearEndpointOverride(ctx context.Context, endpointID string, by ...string) (store.EndpointPresence, error)
}

// pendingCounter counts the caller's push-eligible pending todos (store.CountPendingDoorbellTodos).
type pendingCounter interface {
	CountPendingDoorbellTodos(ctx context.Context, endpointID string) (int, error)
}

// --- shapes ---

// clockOutIn and presenceIn declare no argument at all. They are types rather than the SDK's
// no-input form so that checkSelfVerbArgs has a declared set to compare a call against.
type clockOutIn struct{}

type presenceIn struct{}

// clockInIn is clock_in's only argument. It is a duration, never an identifier.
type clockInIn struct {
	For string `json:"for,omitempty" jsonschema:"how long to stay in, as a duration such as \"90m\" or \"2h\"; default 1h, at most 8h. Outside a shift you are in until the earlier of this and the shift's next start; inside one it is unused"`
}

// presenceOut is the one shape all three verbs return (SPEC-0022 REQ "Presence Verbs").
type presenceOut struct {
	Presence string  `json:"presence" jsonschema:"in or out: whether this endpoint is taking doorbells now"`
	Source   string  `json:"source" jsonschema:"what decided it: shift, agent, operator, or default (no shift and no override)"`
	Until    *string `json:"until" jsonschema:"RFC 3339 time this answer stops holding: on clock_in and clock_out, the end of the rule now deciding (the override just set, or the shift's boundary when a clock_in cleared one); on presence, when effective presence next actually changes. Null when the stored state never changes it, such as a clock-out on an endpoint with no shift"`
	Shift    *string `json:"shift" jsonschema:"this endpoint's weekly shift as its human set it; null when it has none"`
	// Override and OverrideUntil are the stored override itself, when one is set: what an agent or
	// the operator last decided, and when it ends. They differ from `until` on purpose — a clock-out
	// made at 10:00 inside a 09:00-13:00 shift ends at 13:00, and the endpoint is still out afterwards
	// because the shift says so, so `until` names the shift's next start.
	Override      string  `json:"override,omitempty" jsonschema:"the override set on this endpoint (in or out); absent when none is set"`
	OverrideUntil *string `json:"override_until" jsonschema:"RFC 3339 time the override ends; null when it has no end or none is set"`
	Pending       int     `json:"pending" jsonschema:"this endpoint's push-eligible pending todos: what a doorbell would ring for now"`
	// ShiftZone says which zone the shift is read in. It is a field of its own because a shift with
	// no TZ= prefix is read in UTC, not the server's or the agent's zone, and an agent comparing
	// its own clock against the shift has to know that.
	ShiftZone string `json:"shift_zone" jsonschema:"the zone the shift is read in; UTC when the shift has no TZ= prefix; empty when there is no shift"`
	Note      string `json:"note,omitempty" jsonschema:"an explanation attached to this answer, when one is needed"`
}

// selfVerbInputs is each self verb's input type, by verb: what registration builds the handler
// from and what the guard test inspects, so the two cannot disagree.
var selfVerbInputs = map[string]any{
	"clock_out": clockOutIn{},
	"clock_in":  clockInIn{},
	"presence":  presenceIn{},
}

// --- registration ---

// registerPresenceTools installs the self verbs on every session, whatever the grant holds.
// Governing: SPEC-0022 REQ "Self Verbs Are Unscoped".
func (h *Handler) registerPresenceTools(srv *sdk.Server, ep store.AuthEndpoint) {
	sdk.AddTool(srv, &sdk.Tool{
		Name: "clock_out",
		Description: "Clock this endpoint out before you stop. With a shift you are out until its next " +
			"boundary; without one you stay out until you clock in. If your operator has clocked this " +
			"endpoint in, this refuses and they must clear it. Takes no argument and acts only on this " +
			"endpoint.",
	}, h.clockOutTool(ep))
	sdk.AddTool(srv, &sdk.Tool{
		Name: "clock_in",
		Description: "Clock this endpoint back in. Outside a shift you are in for `for` (default 1h, at " +
			"most 8h) or until the shift starts, whichever is earlier; inside a shift this only clears an " +
			"earlier clock-out. If your operator has clocked this endpoint out, this refuses and they " +
			"must clear it. Acts only on this endpoint.",
	}, h.clockInTool(ep))
	sdk.AddTool(srv, &sdk.Tool{
		Name: "presence",
		Description: "Report whether this endpoint is in or out, what decided it, when that next " +
			"changes, its shift, and how many todos are waiting for a doorbell. Changes nothing.",
	}, h.presenceTool(ep))
}

func (h *Handler) clockOutTool(ep store.AuthEndpoint) sdk.ToolHandlerFor[clockOutIn, presenceOut] {
	return func(ctx context.Context, _ *sdk.CallToolRequest, _ clockOutIn) (*sdk.CallToolResult, presenceOut, error) {
		out, err := h.selfVerb(ctx, ep, "clock_out", h.clockOut)
		return nil, out, err
	}
}

func (h *Handler) clockInTool(ep store.AuthEndpoint) sdk.ToolHandlerFor[clockInIn, presenceOut] {
	return func(ctx context.Context, _ *sdk.CallToolRequest, in clockInIn) (*sdk.CallToolResult, presenceOut, error) {
		forD, err := parseClockInFor(in.For)
		if err != nil {
			return nil, presenceOut{}, err
		}
		out, err := h.selfVerb(ctx, ep, "clock_in", func(ctx context.Context, ps presenceStore, endpointID string, row store.EndpointPresence, now time.Time) (store.EndpointPresence, error) {
			return h.clockIn(ctx, ps, ep.ID, row, now, forD)
		})
		return nil, out, err
	}
}

func (h *Handler) presenceTool(ep store.AuthEndpoint) sdk.ToolHandlerFor[presenceIn, presenceOut] {
	return func(ctx context.Context, _ *sdk.CallToolRequest, _ presenceIn) (*sdk.CallToolResult, presenceOut, error) {
		out, err := h.selfVerb(ctx, ep, "presence", readPresence)
		return nil, out, err
	}
}

// parseClockInFor resolves clock_in's `for`: blank is the default, anything else is a duration over
// zero and at most MaxClockInFor. Every refusal is invalid_argument and happens before the row is
// read, so presence is unchanged (scenario "Clock-in cap").
func parseClockInFor(forStr string) (time.Duration, error) {
	if strings.TrimSpace(forStr) == "" {
		return defaultClockInFor, nil
	}
	d, err := time.ParseDuration(forStr)
	if err != nil || d <= 0 || d > MaxClockInFor {
		return 0, &toolError{codeInvalidArgument, fmt.Sprintf(
			"for must be a duration over zero and at most %s (for example \"90m\"), got %q", MaxClockInFor, forStr)}
	}
	return d, nil
}

// --- the verbs, as steps over the caller's own row ---

type presenceStep func(ctx context.Context, ps presenceStore, endpointID string, row store.EndpointPresence, now time.Time) (store.EndpointPresence, error)

// An operator's override outlives the agent's self verbs (SPEC-0022 REQ-7: with no shift and no
// `until` it "lasts until the operator clears it or sets presence again"). While one is live, a
// verb that would replace it with the opposite answers codeConflict and writes nothing, and one
// that agrees with it is a no-op. Decided in #468: presence.Effective keeps the single precedence
// rule of REQ-1 unchanged, and the refusal lives here, at the verb.
func operatorHolds(row store.EndpointPresence, in presence.Inputs, now time.Time) (string, bool) {
	p, source, _ := presence.Effective(in, now)
	return p, source == presence.SourceOperator
}

// operatorHoldUntil is when the live operator override ends: its fixed end, or the shift boundary
// that ends it. Nil when it has none.
func operatorHoldUntil(row store.EndpointPresence, in presence.Inputs, now time.Time) *time.Time {
	if row.OverrideUntil != nil {
		return row.OverrideUntil
	}
	if in.Shift != nil {
		if end, ok := in.Shift.NextChange(now); ok {
			return &end
		}
	}
	return nil
}

// operatorHoldsMessage is the refusal's reason. It is the same wording the operator route's note
// and the board use, so an agent repeating it to its human is understood.
func operatorHoldsMessage(row store.EndpointPresence, in presence.Inputs, now time.Time, verb string) string {
	// verb is the call that cannot end the operator's decision.
	msg := verb + " cannot end it: your operator set this endpoint's presence; ask them to clear it"
	if until := operatorHoldUntil(row, in, now); until != nil {
		return fmt.Sprintf("your operator has clocked this endpoint %s until %s; %s", presenceWord(row.Override), until.UTC().Format(time.RFC3339), msg)
	}
	return fmt.Sprintf("your operator has clocked this endpoint %s with no end; %s", presenceWord(row.Override), msg)
}

// presenceWord is "in" or "out" for the operator's stored override.
func presenceWord(override string) string {
	if override == presence.In {
		return "in"
	}
	return "out"
}

// clockOut sets an `out` override by the agent. With a shift it ends at the shift's next boundary
// after now, whether that is a start or an end; without one it has no end. An endpoint that is
// already out by exactly this override is left alone, so a repeated call writes nothing: there is
// no state change for the clock-in digest story of #462 to observe (scenario "Repeated clock-out").
func (h *Handler) clockOut(ctx context.Context, ps presenceStore, endpointID string, row store.EndpointPresence, now time.Time) (store.EndpointPresence, error) {
	in, err := row.Inputs()
	if err != nil {
		return row, err
	}
	if p, holds := operatorHolds(row, in, now); holds {
		// The operator has decided: out already, so nothing to do; in, so this verb cannot act.
		if p == presence.Out {
			return row, nil
		}
		return row, &toolError{codeConflict, operatorHoldsMessage(row, in, now, "clock_out")}
	}
	p, source, _ := presence.Effective(in, now)
	if p == presence.Out && source == presence.SourceAgent && row.Override == presence.Out && row.OverrideBy == store.PresenceByAgent {
		return row, nil
	}
	var until *time.Time
	if in.Shift != nil {
		if end, ok := in.Shift.NextChange(now); ok {
			until = &end
		}
	}
	return ps.SetEndpointOverride(ctx, endpointID, store.Override{Presence: presence.Out, By: store.PresenceByAgent, Until: until})
}

// clockIn yields to the shift when the shift would keep the endpoint in — there, clocking in is
// only the clearing of an override — and otherwise sets an `in` override ending at the earlier of
// now plus `for` and the next shift start (scenarios "Late clock-in outside a shift", "Clock-in
// crossing a shift start", "Clock-in inside a shift only clears a clock-out").
func (h *Handler) clockIn(ctx context.Context, ps presenceStore, endpointID string, row store.EndpointPresence, now time.Time, forD time.Duration) (store.EndpointPresence, error) {
	in, err := row.Inputs()
	if err != nil {
		return row, err
	}
	if p, holds := operatorHolds(row, in, now); holds {
		// The operator has decided: in already, so nothing to do; out, so this verb cannot act.
		if p == presence.In {
			return row, nil
		}
		return row, &toolError{codeConflict, operatorHoldsMessage(row, in, now, "clock_in")}
	}
	var until *time.Time
	if in.Shift != nil {
		if shiftIn, _, _ := in.Shift.In(now); !shiftIn {
			end := now.Add(forD)
			if start, ok := in.Shift.NextChange(now); ok && start.Before(end) {
				end = start
			}
			until = &end
		}
	}
	if until == nil {
		if row.Override == "" {
			return row, nil
		}
		return ps.ClearEndpointOverride(ctx, endpointID, store.PresenceByAgent) // attributed to the agent
	}
	// Already in by the agent's own clock-in: a repeat changes nothing further (REQ "Presence
	// Verbs": the verbs are idempotent), so it neither extends nor shortens the running one.
	if p, source, _ := presence.Effective(in, now); p == presence.In && source == presence.SourceAgent && row.Override == presence.In {
		return row, nil
	}
	return ps.SetEndpointOverride(ctx, endpointID, store.Override{Presence: presence.In, By: store.PresenceByAgent, Until: until})
}

// readPresence is `presence`: the row, unchanged.
func readPresence(_ context.Context, _ presenceStore, _ string, row store.EndpointPresence, _ time.Time) (store.EndpointPresence, error) {
	return row, nil
}

// --- the shared handler body ---

// selfVerb is what every self verb's typed handler does: the argument check, the read of the
// caller's own row, the verb's step, and the view of the resulting state.
func (h *Handler) selfVerb(ctx context.Context, ep store.AuthEndpoint, verb string, step presenceStep) (presenceOut, error) {
	ps, ok := h.store.(presenceStore)
	if !ok {
		return presenceOut{}, h.presenceFailure(ep, verb, errors.New("store has no presence support"))
	}
	now := h.clock()
	row, err := ps.EndpointPresence(ctx, ep.ID)
	if err != nil {
		return presenceOut{}, h.presenceFailure(ep, verb, err)
	}
	if row, err = step(ctx, ps, ep.ID, row, now); err != nil {
		var te *toolError
		if errors.As(err, &te) {
			return presenceOut{}, err
		}
		return presenceOut{}, h.presenceFailure(ep, verb, err)
	}
	out, err := h.presenceView(ctx, ep, row, now, verb == "presence")
	if err != nil {
		return presenceOut{}, h.presenceFailure(ep, verb, err)
	}
	return out, nil
}

// clock returns the handler's clock: the injected one in tests, the real one otherwise.
func (h *Handler) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// presenceFailure logs the wrapped chain and answers the stable internal code.
func (h *Handler) presenceFailure(ep store.AuthEndpoint, verb string, err error) error {
	h.log.Error("mcp presence verb store failure", "slug", ep.Slug, "tool", verb,
		"err", fmt.Errorf("tools/call %s: %w", verb, err))
	return &toolError{codeInternal, "internal error"}
}

// presenceView renders a row as the shape every self verb returns. `until` is when effective
// presence next ACTUALLY changes (presence.NextChange), not merely where the deciding rule's own
// boundary falls: a clock-out at 10:00 inside a 09:00-13:00 shift is out past 13:00, so `presence`
// names Tuesday's start. clock_in and clock_out instead report the end of the override they
// just set — the spec's scenario answers ("in until 09:00") — and `override_until` is the same
// instant on every verb.
func (h *Handler) presenceView(ctx context.Context, ep store.AuthEndpoint, row store.EndpointPresence, now time.Time, actualChange bool) (presenceOut, error) {
	in, err := row.Inputs()
	if err != nil {
		return presenceOut{}, err
	}
	p, source, _ := presence.Effective(in, now)
	out := presenceOut{Presence: p, Source: source, Shift: row.Shift}
	_, _, until := presence.Effective(in, now)
	if actualChange {
		until = presence.NextChange(in, now)
	}
	if until != nil {
		out.Until = untilPtr(until.UTC().Format(time.RFC3339))
	}
	out.Override = row.Override
	if row.OverrideUntil != nil {
		out.OverrideUntil = untilPtr(row.OverrideUntil.UTC().Format(time.RFC3339))
	}
	if in.Shift != nil {
		out.ShiftZone = "UTC"
		if in.Shift.Zone != "" {
			out.ShiftZone = in.Shift.Zone
		} else {
			out.Note = "this shift has no TZ= prefix and is read in UTC"
		}
	}
	// The count is context, not the answer: a failed read must not fail the verb.
	if c, ok := h.store.(pendingCounter); ok {
		if n, err := c.CountPendingDoorbellTodos(ctx, ep.ID); err == nil {
			out.Pending = n
		} else {
			h.log.Warn("mcp presence pending count failed", "slug", ep.Slug, "err", err)
		}
	}
	return out, nil
}

// untilPtr is the `until` field's string form: RFC 3339, or nil for null.
func untilPtr(s string) *string { return &s }

// --- the argument guard ---

// selfVerbArgs returns the JSON argument names a verb's input type declares, by reflection on its
// json tags. The handler compares a call's arguments against this, and the guard test inspects it,
// so both read one declaration.
func selfVerbArgs(in any) []string {
	t := reflect.TypeOf(in)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil || t.Kind() != reflect.Struct {
		return nil
	}
	var names []string
	for i := 0; i < t.NumField(); i++ {
		name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		if name != "" && name != "-" {
			names = append(names, name)
		}
	}
	return names
}

// checkSelfVerbArgs refuses any argument the verb does not declare, with invalid_argument. The SDK
// would refuse an unknown property too, but as an unstable schema-validation message; this answers
// the stable code, from the boundary middleware and before the tool handler or any store read.
// Governing: SPEC-0022 REQ "Self Verbs Are Unscoped", scenario "Self verb cannot target another
// endpoint".
func checkSelfVerbArgs(verb string, raw json.RawMessage) error {
	in, ok := selfVerbInputs[verb]
	if !ok {
		return &toolError{codeInternal, "internal error"}
	}
	if len(raw) == 0 {
		return nil
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal(raw, &args); err != nil {
		return &toolError{codeInvalidArgument, verb + " arguments must be a JSON object"}
	}
	declared := map[string]bool{}
	for _, n := range selfVerbArgs(in) {
		declared[n] = true
	}
	var extra []string
	for k := range args {
		if !declared[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	if len(extra) > 0 {
		return &toolError{codeInvalidArgument, fmt.Sprintf(
			"%s takes no %s argument: it acts only on this endpoint and cannot address another one", verb, strings.Join(extra, ", "))}
	}
	return nil
}
