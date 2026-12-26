package mcp

// The reconnect digest (SPEC-0022 REQ "Clock-In Digest", scenarios "Reconnect after a night off",
// "Reconnect loop", "Reconnect digest replaces individual rings"; ADR-0027; issue #467). See the
// digest.go header for how it relates to the clock-in digest.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
)

// onStreamOpen is what a freshly opened notification stream does, in this order: the reconnect
// digest, when this is the endpoint's first open stream on this instance, and then the catch-up
// ring. The order is the rule of SPEC-0022 scenario "Reconnect digest replaces individual rings":
// a digest that was sent marks its todos before the catch-up reads, so the catch-up finds them
// inside its cooldown and rings only what the digest did not summarize. In one goroutine, so the
// two never race.
func (h *Handler) onStreamOpen(s *mcpSession) {
	h.reconnectDigest(s)
	h.ringOnAttach(s)
}

// runStreamOpen is the stream-open goroutine: onStreamOpen, then any installed test hook once
// that work has finished. Tests wait on the hook's signal instead of a wall-clock delay, so a
// digest test's backlog is set only after the reconnect digest has read the empty one (#677).
func (h *Handler) runStreamOpen(s *mcpSession) {
	h.onStreamOpen(s)
	h.mu.Lock()
	hook := h.streamOpenHook
	h.mu.Unlock()
	if hook != nil {
		hook(s)
	}
}

// reconnectDigest sends the reconnect digest for the stream s just opened, and nothing else. It
// sends only when all of these hold:
//
//   - s is the endpoint's ONLY open-stream session on this instance — the first 0 → 1 here. A
//     second session of one endpoint is the same agent as a competing consumer (ADR-0008), not a
//     reconnect.
//   - the endpoint is effectively in. An endpoint that is out gets nothing and spends no gate.
//   - no reconnect digest went to this endpoint from this instance in the last
//     reconnectDigestTTL. The gate is taken only once there is something to summarize, and a
//     digest that then fails to write keeps it: a client whose stream dies under every write is
//     the loop the gate exists to stop.
//   - at least one push-eligible pending todo has not been surfaced in that same window
//     (store.PendingReconnectTodosSummary), so a clock-in digest's backlog is not repeated.
//
// A gate that suppresses leaves last_ringed_at untouched: only a written digest marks.
func (h *Handler) reconnectDigest(s *mcpSession) {
	ds, ok := h.store.(digestStore)
	if !ok {
		return
	}
	h.mu.Lock()
	now := h.clock()
	first := h.firstOpenStreamLocked(s)
	held := s.digestsClosed || h.heldLocked(s.endpointID, now)
	h.mu.Unlock()
	if !first || held {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), digestStoreTimeout)
	defer cancel()
	summary, err := ds.PendingReconnectTodosSummary(ctx, s.endpointID, now.Add(-reconnectDigestTTL))
	if err != nil {
		h.log.Warn("mcp reconnect digest dropped: backlog read failed", "slug", s.slug, "endpoint_id", s.endpointID, "err", err)
		return
	}
	if len(summary) == 0 {
		h.log.Debug("mcp reconnect digest: nothing unsummarized", "slug", s.slug, "endpoint_id", s.endpointID)
		return
	}
	at := h.clock()
	msg, err := digestNotification(presence.ReasonReconnect, summary, at)
	if err != nil {
		h.log.Error("mcp reconnect digest dropped: encode failed", "slug", s.slug, "endpoint_id", s.endpointID, "err", err)
		return
	}
	// Re-checked under the lock the registry changes under: a sibling's stream may have opened
	// while the backlog was read, which makes this session no longer the first.
	h.mu.Lock()
	allowed := !s.digestsClosed && h.firstOpenStreamLocked(s) && h.claimReconnectLocked(s.endpointID, at)
	h.mu.Unlock()
	if !allowed {
		return
	}
	h.sendDigest("reconnect", s.slug, s.endpointID, presence.ReasonReconnect, summary, msg, at)
}

// firstOpenStreamLocked reports whether s is the endpoint's only session with an open stream
// here. Callers hold h.mu. "Open stream" is mcpSession.streaming, the same test the todo doorbell
// and the clock-in digest apply, so the three cannot disagree about what streaming means.
func (h *Handler) firstOpenStreamLocked(s *mcpSession) bool {
	if !s.streaming() {
		return false
	}
	for _, o := range h.sessions {
		if o != s && o.endpointID == s.endpointID && o.streaming() {
			return false
		}
	}
	return true
}

// claimReconnectLocked is the reconnect digest's gate: it reports whether this instance has not
// sent one for the endpoint in the last reconnectDigestTTL, and records that it is about to.
// Callers hold h.mu. Expired entries are pruned on the way, so the map holds live endpoints only.
func (h *Handler) claimReconnectLocked(endpointID string, now time.Time) bool {
	for id, at := range h.reconnectRung {
		if now.Sub(at) >= reconnectDigestTTL {
			delete(h.reconnectRung, id)
		}
	}
	if at, ok := h.reconnectRung[endpointID]; ok && now.Sub(at) < reconnectDigestTTL {
		return false
	}
	h.reconnectRung[endpointID] = now
	return true
}

// reconnectDigestPrompt is the content of a reconnect digest: like the clock-in digest's, ONE line
// of counts and queue names, and nothing from a webhook body. The endpoint never left, so it does
// not say "while it was out".
func reconnectDigestPrompt(summary []store.DigestTodo, now time.Time) string {
	byQueue := digestQueues(summary)
	parts := make([]string, 0, len(byQueue))
	for _, q := range queueNames(byQueue) {
		parts = append(parts, fmt.Sprintf("%q (%d)", neutralize(q), byQueue[q]))
	}
	oldest := summary[0].CreatedAt
	if oldest.After(now) {
		oldest = now
	}
	return fmt.Sprintf(
		`switchboard: this session just (re)connected and %d todo%s waited for it: %s; the oldest has waited %s. `+
			`This is a summary, not a work item: it names no todo_id. Drain them with claim_next, `+
			`one claim per turn, until it returns none (list_todos shows them where this endpoint grants it).`,
		len(summary), plural(len(summary)), strings.Join(parts, ", "), waited(now.Sub(oldest)))
}
