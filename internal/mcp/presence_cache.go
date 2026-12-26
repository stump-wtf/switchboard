package mcp

// The Handler's endpoint presence cache.
//
// While an endpoint is out, none of its sessions is rung: PublishTodoReady drops the doorbell and
// the heartbeat sweep's receiver list leaves the endpoint out, so its todos keep their whole re-ring
// budget for the agent's return. Pull is untouched — the queue stays the ledger (ADR-0013).
//
// The cache holds each attached endpoint's presence INPUTS (shift, override), not an answer: an
// override that ends, or a shift that starts, is then observed with no write at all, because the
// answer is computed at the instant it is asked. What the cache cannot know on its own is a CHANGE
// to those inputs, which is what the two refresh paths are for (SPEC-0022 REQ-5 "Held Doorbells"):
//
//   - a LISTEN endpoint_presence notification, sent by every presence write, refreshes that one
//     endpoint — the 5-second cross-instance bound;
//   - a periodic re-read of every attached endpoint is the fallback for a dropped notification —
//     the 30-second bound.
//
// Both land in RefreshPresence; neither touches the hot path, which is one map lookup and one
// presence.IsIn per todo, under the same mutex as the session registry so a refresh and a fan-out
// are strictly ordered.
//
// A store that cannot answer leaves the cache as it was, and an endpoint with no entry yet reads as
// IN: the default presence, and the side that keeps the queue drainable. Presence is a courtesy to
// the agent, never a lock, so a broken presence read must not silence a present one.
//
// Governing: ADR-0027 (Endpoint Presence), SPEC-0022 REQ-5 "Held Doorbells"; ADR-0022 (the
// endpoint's human is the authorization principal).

import (
	"context"
	"sort"
	"time"

	"github.com/stump-wtf/switchboard/internal/presence"
)

// presenceInputSource is the store slice the cache reads through. It is deliberately NOT part of
// ToolStore: a store without it simply keeps every endpoint in, which was the behavior before
// presence existed.
type presenceInputSource interface {
	EndpointPresenceInputs(ctx context.Context, endpointIDs []string) (map[string]presence.Inputs, error)
}

// presenceRefreshTimeout bounds one cache refresh's read.
const presenceRefreshTimeout = 3 * time.Second

// RefreshPresence re-reads the presence inputs of the named endpoints and replaces the cache's
// entries for them. With no ids it re-reads every endpoint that has a session on this instance —
// the periodic fallback. A notification names one endpoint; the periodic path names all of them, in
// one query. Ids this instance holds no session for are not kept: there is nothing here they could
// hold. An error is logged and the previous entries stand.
func (h *Handler) RefreshPresence(ctx context.Context, endpointIDs ...string) {
	ps, ok := h.store.(presenceInputSource)
	if !ok {
		return
	}
	if len(endpointIDs) == 0 {
		h.mu.Lock()
		endpointIDs = h.attachedEndpointsLocked()
		h.mu.Unlock()
	}
	if len(endpointIDs) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, presenceRefreshTimeout)
	defer cancel()
	inputs, err := ps.EndpointPresenceInputs(ctx, endpointIDs)
	if err != nil {
		if ctx.Err() == nil {
			h.log.Warn("mcp presence refresh", "endpoints", len(endpointIDs), "err", err)
		}
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	live := h.attachedSetLocked()
	// Only endpoints still holding a session are kept: a session that left between the read and
	// this write takes its entry with it, so the cache tracks live endpoints and nothing else.
	for id, in := range inputs {
		if _, ok := live[id]; ok {
			h.presence[id] = in
		}
	}
}

// attachedSetLocked is every endpoint with a session in the registry, as a set. Callers hold h.mu.
func (h *Handler) attachedSetLocked() map[string]struct{} {
	live := make(map[string]struct{}, len(h.sessions))
	for _, s := range h.sessions {
		if s.endpointID != "" {
			live[s.endpointID] = struct{}{}
		}
	}
	return live
}

// attachedEndpointsLocked is attachedSetLocked, sorted. Callers hold h.mu.
func (h *Handler) attachedEndpointsLocked() []string {
	live := h.attachedSetLocked()
	out := make([]string, 0, len(live))
	for id := range live {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// loadPresence fills the cache for one endpoint that is about to get its first session. It runs
// BEFORE the session is registered, so no doorbell can reach that session ahead of its presence:
// an endpoint that is out is held from its first todo. An endpoint already cached is left alone —
// the notification and periodic refreshes own changes — and a store without the read, or one that
// fails, leaves no entry, which reads as in.
func (h *Handler) loadPresence(ctx context.Context, endpointID string) {
	ps, ok := h.store.(presenceInputSource)
	if !ok {
		return
	}
	h.mu.Lock()
	_, cached := h.presence[endpointID]
	h.mu.Unlock()
	if cached {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, presenceRefreshTimeout)
	defer cancel()
	inputs, err := ps.EndpointPresenceInputs(ctx, []string{endpointID})
	if err != nil || len(inputs) == 0 {
		return // reads as in until a refresh fills it in
	}
	h.mu.Lock()
	h.presence[endpointID] = inputs[endpointID]
	h.mu.Unlock()
}

// heldLocked reports whether the endpoint is out: its doorbells are held. Callers hold h.mu. An
// endpoint with no cached entry is not held.
func (h *Handler) heldLocked(endpointID string, now time.Time) bool {
	in, ok := h.presence[endpointID]
	return ok && !presence.IsIn(in, now)
}

// heldEndpoint is heldLocked for a caller that does not hold h.mu: is this endpoint's doorbell
// held right now?
func (h *Handler) heldEndpoint(endpointID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.heldLocked(endpointID, time.Now())
}

// Receivers lists the endpoints that can take a ring from this instance RIGHT NOW: at least one
// session attached here, and effectively in. The heartbeat sweep asks for it and charges only rows
// on one of them (store.RingUnclaimed).
//
// "Attached" is a session whether or not its notification stream is open — the same bar
// PublishTodoReady delivers on, which falls back to a streamless session. An endpoint whose only
// session is momentarily streamless is still rung, so leaving it out would mean no sweep ever counts
// its todo and its backoff silently becomes no ring at all: the lost-ring failure this exists to
// remove. Presence is evaluated per endpoint, once per call, never once per todo.
//
// Governing: SPEC-0011 REQ "Doorbell Heartbeat" (a ring is only counted for an endpoint that could
// receive it); SPEC-0022 REQ-5 "Held Doorbells"; ADR-0027.
func (h *Handler) Receivers() []string {
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	live := h.attachedSetLocked()
	out := make([]string, 0, len(live))
	for id := range live {
		if !h.heldLocked(id, now) {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}
