package mcp

// The clock-in digest (SPEC-0022 REQ "Clock-In Digest", ADR-0027, issue #466).
//
// When an endpoint's effective presence goes from out to in, one transition is claimed in the
// database (presence.Evaluate, store.ClaimPresenceTransition) and broadcast; every instance that
// claimed it or heard the broadcast sends ONE digest to ONE of its own streaming sessions for that
// endpoint, provided the endpoint has at least one push-eligible pending todo. The digest is a
// prompt to drain the backlog, not a work item: it carries how many todos wait and on which
// queues, and never a todo id, title or payload. SPEC-0022's open question is closed count-only
// for that reason — a todo id is todo-derived, and naming one would invite an agent to claim the
// digest instead of listing what waited.
//
// COUNT, THEN MARK. The backlog is counted, the digest is written, and only a successful write
// marks exactly the rows that were counted (store.MarkDigestRung): last_ringed_at moves to the
// digest time on the DATABASE clock, the one the sweep compares against, ring_attempts does not. A failed write marks nothing, so those todos keep their
// schedule and the heartbeat sweep reaches them. The mark is never recomputed from a second read,
// so a todo that arrived in between was never summarized and is not swept into it.
//
// AT-MOST-ONCE. A transition is delivered at most once per instance, not at least once: a
// hosting instance that misses the broadcast loses that digest, and nothing re-delivers it. That
// is deliberate (SPEC-0022 REQ "Clock-In Digest") — the backlog stays on the board, and the next
// doorbell or the reconnect digest (#467) surfaces it — so this code refuses to retry.
//
// THE RECONNECT DIGEST (#467). The other way an agent learns its backlog: it was in the whole
// time but had no session here. When an endpoint that is in gains its FIRST open notification
// stream on this instance (onStreamOpen), this instance sends the same digest with reason
// "reconnect", through the same count-then-mark path. It is gated to one per endpoint per
// instance per reconnectDigestTTL (Handler.reconnectRung), so a client that crashes and
// reconnects every 30 seconds is not rung repeatedly; the gate is process state, so a restart
// may send one more. A reconnect digest never repeats a clock-in digest: it counts only the todos
// nobody has surfaced in the window (store.PendingReconnectTodosSummary), which the clock-in
// digest's mark excludes. This settles #431's "ring or digest on reconnect" for the digest's own
// todos: they are summarized, and the attach catch-up that follows finds them marked and inside
// its cooldown, so it rings only what the digest did not.
//
// Governing: ADR-0027; SPEC-0022 REQ "Clock-In Digest", REQ "Presence Error Handling and Audit",
// Security Requirements (digest content); SPEC-0011 REQ "Push Notification Shape".

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
)

const (
	// digestKind is the meta.kind of a digest frame, and the one value a todo doorbell must
	// never announce as its own kind (SPEC-0011 REQ "Push Notification Shape").
	digestKind = "digest"

	// digestBuffer bounds the digest queue per session. One transition at a time per endpoint
	// is the contract, so a second queued frame means a burst of returns; a third is dropped.
	digestBuffer = 2

	// digestWriteTimeout bounds the wait for the pump to report whether the stream took the
	// digest. The pump answers at once with the transport's result; a timeout means it is not
	// reading, which is a failed write, and nothing is marked.
	digestWriteTimeout = 5 * time.Second

	// digestStoreTimeout bounds each of the two store calls a digest makes.
	digestStoreTimeout = 5 * time.Second

	// reconnectDigestTTL is how long one endpoint goes between reconnect digests on one instance.
	// A reconnect inside it gets nothing from this path: the backlog is still on the board and the
	// sweep reaches it.
	reconnectDigestTTL = 10 * time.Minute
)

// errDigestSessionClosed answers a digest queued on a session whose pump has already exited.
var errDigestSessionClosed = errors.New("mcp: digest dropped: session closed before the write")

// errDigestTimeout answers a digest the pump never reported on.
var errDigestTimeout = errors.New("mcp: digest dropped: session did not write it in time")

// digestDelivery is one digest on a session's queue: the frame, and where the pump reports the
// write's outcome. The reply is buffered, so the pump answers even after the caller has given up.
type digestDelivery struct {
	msg   *jsonrpc.Request
	reply chan error
}

// digestStore is the store slice the digest counts and marks through. Optional like the presence
// seams: a store without it sends no digest, which is the behavior before this story.
type digestStore interface {
	PendingDoorbellTodosSummary(ctx context.Context, endpointID string) ([]store.DigestTodo, error)
	MarkDigestRung(ctx context.Context, endpointID string, ids []string) (int64, error)
	PendingReconnectTodosSummary(ctx context.Context, endpointID string, since time.Time) ([]store.DigestTodo, error)
}

// DeliverDigest sends the clock-in digest for a transition to one streaming session of the
// endpoint on THIS instance, then marks the todos it counted. It is called by the instance that
// claimed the transition and by every instance that received its broadcast, and nowhere else: no
// verb, route or tool can ask for a digest, so nothing can use it to read another endpoint's
// counts.
//
// It sends nothing, and marks nothing, when the transition is not a return, was already delivered
// here, has no push-eligible pending todo to summarize, has no session with an open stream here,
// or when the write fails. Each of those is recorded and final for this instance.
func (h *Handler) DeliverDigest(t presence.Transition) {
	if t.To != presence.In {
		return
	}
	ds, ok := h.store.(digestStore)
	if !ok {
		return
	}
	if !h.markDigestSeen(t) {
		h.log.Debug("mcp clock-in digest already delivered here", "slug", t.Slug, "endpoint_id", t.EndpointID, "reason", t.Reason)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), digestStoreTimeout)
	defer cancel()
	summary, err := ds.PendingDoorbellTodosSummary(ctx, t.EndpointID)
	if err != nil {
		h.log.Warn("mcp clock-in digest dropped: backlog read failed", "slug", t.Slug, "endpoint_id", t.EndpointID,
			"reason", t.Reason, "err", err)
		return
	}
	if len(summary) == 0 {
		h.log.Info("mcp clock-in digest: nothing waiting", "slug", t.Slug, "endpoint_id", t.EndpointID, "reason", t.Reason)
		return
	}
	at := h.clock()
	msg, err := digestNotification(t.Reason, summary, at)
	if err != nil {
		h.log.Error("mcp clock-in digest dropped: encode failed", "slug", t.Slug, "endpoint_id", t.EndpointID, "reason", t.Reason, "err", err)
		return
	}
	h.sendDigest("clock-in", t.Slug, t.EndpointID, t.Reason, summary, msg, at)
}

// sendDigest is the half both digests share: write ONE frame to one streaming session of the
// endpoint on this instance, and only a successful write marks exactly the counted rows
// (store.MarkDigestRung). It reports whether the digest was written, so a caller that gates on
// delivery can tell a sent digest from a dropped one. label names the digest in the log
// ("clock-in" or "reconnect"); slug and endpointID name the endpoint on every line, so the
// outcome of each digest is one structured record with the endpoint and the reason (SPEC-0022
// REQ "Presence Error Handling and Audit"); summary is what was counted and msg the frame built
// from it, at the time `at`. Nothing logged here is derived from a credential.
func (h *Handler) sendDigest(label, slug, endpointID, reason string, summary []store.DigestTodo, msg *jsonrpc.Request, at time.Time) bool {
	s, reply, queued := h.queueDigest(endpointID, msg)
	if !queued {
		h.log.Info("mcp "+label+" digest dropped: no session with an open stream on this instance",
			"slug", slug, "endpoint_id", endpointID, "reason", reason, "pending", len(summary))
		return false
	}
	// Only a digest actually written to a session marks its todos. The pump answers with the
	// transport's result, or not at all if the session ended underneath the write. A digest dropped
	// here is final for this instance (at-most-once) and is logged below; its todos stay unmarked,
	// so the heartbeat sweep reaches them on their own backoff — that is the retry.
	var err error
	select {
	case err = <-reply:
	case <-time.After(digestWriteTimeout):
		err = errDigestTimeout
	}
	if err != nil {
		h.log.Warn("mcp "+label+" digest write failed; dropped, nothing marked",
			"slug", s.slug, "session", s.id, "endpoint_id", endpointID, "reason", reason, "pending", len(summary), "err", err)
		return false
	}
	ids := make([]string, 0, len(summary))
	for _, d := range summary {
		ids = append(ids, d.ID)
	}
	mctx, mcancel := context.WithTimeout(context.Background(), digestStoreTimeout)
	defer mcancel()
	marked, err := h.store.(digestStore).MarkDigestRung(mctx, endpointID, ids)
	if err != nil {
		// Delivered but unmarked: the sweep reaches those todos on their own backoff, so this
		// costs an early re-ring, never a lost one. It is not retried — the digest went out.
		h.log.Warn("mcp "+label+" digest delivered but mark failed; the sweep re-rings those todos",
			"slug", s.slug, "session", s.id, "endpoint_id", endpointID, "reason", reason, "pending", len(summary), "err", err)
		return true
	}
	h.log.Info("mcp "+label+" digest delivered", "slug", s.slug, "session", s.id,
		"endpoint_id", endpointID, "reason", reason, "pending", len(summary), "marked", marked)
	return true
}

// markDigestSeen records that this instance has taken this transition, and reports whether it is
// the first call to do so. The claimant delivers on claiming and then hears its own broadcast;
// without this, both paths would send. One entry per endpoint: a transition is identified by the
// claim's own instant on the row, and an endpoint cannot return twice without leaving in between.
func (h *Handler) markDigestSeen(t presence.Transition) bool {
	key := t.EndpointID + "\x00" + strconv.FormatInt(t.ChangedAt.UnixNano(), 10)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.digestSeen[t.EndpointID] == key {
		return false
	}
	h.digestSeen[t.EndpointID] = key
	return true
}

// queueDigest puts one digest on a streaming session of the endpoint, chosen by session id so
// which session of the endpoint is woken is stable, and returns that session and the reply the
// pump answers on; queued is false when no session here has an open stream or its queue is full.
// "Open stream" is mcpSession.streaming, the doorbell's own test — not inflight > 0, which an
// in-flight POST also satisfies while giving the digest's write no stream to land on. The send is under h.mu against the live registry: a session is looked up and
// queued in one critical section, so the frame lands on a session that is registered, and a full
// queue drops rather than blocks. Like every push here, only one session is woken: several
// sessions on one endpoint are the same agent as competing consumers (ADR-0008).
func (h *Handler) queueDigest(endpointID string, msg *jsonrpc.Request) (s *mcpSession, reply chan error, queued bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var chosen *mcpSession
	for _, s := range h.sessions {
		if s.endpointID != endpointID || !s.streaming() || s.digests == nil || s.digestsClosed {
			continue
		}
		if chosen == nil || s.id < chosen.id {
			chosen = s
		}
	}
	if chosen == nil {
		return nil, nil, false
	}
	d := digestDelivery{msg: msg, reply: make(chan error, 1)}
	select {
	case chosen.digests <- d:
	default: // the queue is full: dropped, not blocked, like every push here
		return nil, nil, false
	}
	return chosen, d.reply, true
}

// digestPrompt renders the digest's content: ONE line, and nothing on it but counts, queue
// names and an age. There is deliberately no todo id — the digest is a prompt to list and drain,
// and naming the oldest todo would make it a work item instead (SPEC-0022, open question closed
// count-only).
func digestPrompt(reason string, summary []store.DigestTodo, now time.Time) string {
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
		`switchboard: this endpoint is back in (%s) and %d todo%s waited while it was out: %s; the oldest has waited %s. `+
			`This is a summary, not a work item: it names no todo_id. Drain them with claim_next, `+
			`one claim per turn, until it returns none (list_todos shows them where this endpoint grants it).`,
		reason, len(summary), plural(len(summary)), strings.Join(parts, ", "), waited(now.Sub(oldest)))
}

// digestQueues groups the counted todos by queue. A nil queue column reads as the empty name.
func digestQueues(summary []store.DigestTodo) map[string]int {
	byQueue := make(map[string]int)
	for _, d := range summary {
		byQueue[d.Queue]++
	}
	return byQueue
}

// queueNames is the map's keys, sorted: meta.queues is "comma-joined, sorted", and a sorted
// content keeps two digests of one backlog byte-identical.
func queueNames(byQueue map[string]int) []string {
	names := make([]string, 0, len(byQueue))
	for q := range byQueue {
		names = append(names, q)
	}
	sort.Strings(names)
	return names
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// waited is an age in whole minutes and hours, or "under a minute". It is a duration, so it
// carries nothing about any todo but when the oldest was created.
func waited(d time.Duration) string {
	if d < time.Minute {
		return "under a minute"
	}
	return d.Round(time.Minute).String()
}

// digestNotification builds the digest's JSON-RPC notification: the same method as a todo
// doorbell, on the same stream, with `meta` = kind=digest, pending, queues (comma-joined, sorted)
// and reason, all snake_case, and no todo_id. content is one line (digestPrompt, or
// reconnectDigestPrompt for the reconnect digest).
//
// Queue names are operator-supplied, but they still go through the neutralize the todo doorbell
// applies to meta.todo_id (SPEC-0022 Security): a name with a newline or a `</channel>` sequence
// would otherwise break the frame it is quoted in. Only the reason and the counts besides, so
// nothing derived from a webhook body can reach this frame.
func digestNotification(reason string, summary []store.DigestTodo, now time.Time) (*jsonrpc.Request, error) {
	if reason == "" || len(summary) == 0 {
		return nil, fmt.Errorf("mcp: digest needs a reason and at least one todo")
	}
	meta := map[string]string{
		"kind":    digestKind,
		"pending": strconv.Itoa(len(summary)),
		"queues":  joinNeutralized(queueNames(digestQueues(summary))),
		"reason":  neutralize(reason),
	}
	content := digestPrompt(reason, summary, now)
	if reason == presence.ReasonReconnect {
		content = reconnectDigestPrompt(summary, now) // the endpoint never left
	}
	params, err := json.Marshal(map[string]any{"content": content, "meta": meta})
	if err != nil {
		return nil, fmt.Errorf("mcp: marshal digest notification: %w", err)
	}
	return &jsonrpc.Request{Method: notificationChannel, Params: params}, nil
}

// joinNeutralized neutralizes each name and then joins them with the comma meta.queues is
// defined by.
func joinNeutralized(names []string) string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = neutralize(n)
	}
	return strings.Join(out, ",")
}
