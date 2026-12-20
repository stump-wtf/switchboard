package relay

// The clock-in backlog relay (SPEC-0040 REQ-6 "Presence"). While a peer endpoint is effectively
// `out` its relays are held (claim.go) and its todos stay `pending`. When the endpoint comes back
// `in`, ONE relay tells the peer everything that waited, instead of one relay per todo.
//
// Who sends it is not decided here. The instance that claimed the out-to-in transition — the same
// conditional presence_seen update that decides the SPEC-0022 digest (store.ClaimPresenceTransition,
// presence.Evaluate) — is the only one that calls RelayBacklog, so a transition produces one
// backlog relay per peer across all instances and after a restart, with no second detector and no
// process state. A claimant that dies between the claim and the send loses that backlog, like a
// lost digest: at-most-once, and the todos are still `pending` and claimable by pull.
//
// The relay-held claim, for a backlog: each todo is claimed on the peer's behalf BEFORE the send,
// exactly as a single relay's is, and the message is built from exactly the todos that were
// claimed. That keeps the state machine honest in both directions — the peer's frames (REQ-3)
// apply under the relay's claim as for any single relay, and no claim is ever held for a todo the
// peer was not told about, because a todo that could not be claimed is simply not in the message.
// A backlog that is not delivered (queue full, every attempt failed, abandoned at shutdown) gives
// every claim back, as a single relay gives back its one.
//
// Each item carries its own callback, so a frame for one todo of a backlog resolves to that todo
// alone through the unchanged callback route: a `failed` frame fails that todo under the retry
// backoff (its retry re-fires as a single relay, REQ-1) and leaves its siblings untouched.
//
// Governing: ADR-0060 ("Presence"), SPEC-0040 REQ-6, REQ-1; SPEC-0022 REQ "Clock-In Digest".

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/stump-wtf/switchboard/internal/lease"
	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
)

// MaxBacklogTodos is how many todos one backlog relay names: the oldest. With titles cut at 200
// characters the request stays a few tens of KiB, well inside the body bounds REQ-2 works with
// (64 KiB read of a response, 256 KiB of a callback frame). Todos past the bound are left
// `pending`, unclaimed and claimable by pull, and a warning names how many.
const MaxBacklogTodos = 50

// Backlog is the work a clock-in backlog relay carries: the transition that produced it, and the
// todos it covers — only what the peer needs to tell them apart, never a payload or work order.
type Backlog struct {
	// Reason is the digest reason of the return (presence.Reason*): clock_in, operator,
	// shift_start or override_end.
	Reason string
	// ChangedAt is the instant identifying the transition (presence.Transition.ChangedAt).
	ChangedAt time.Time
	// Items are the claimed todos, oldest first.
	Items []BacklogItem
}

// BacklogItem is one todo a backlog names. Token is that todo's own per-relay callback token
// (REQ-3): never serialized into the data part as a token, never logged; the sender renders it
// into the item's callback URL.
type BacklogItem struct {
	TodoID  string
	Queue   string
	Title   string
	Attempt int
	Token   string
}

// Todos lists every todo id the relay r holds a claim on: its own, and a backlog's items.
func Todos(r Relay) []string {
	b, ok := r.Work.(Backlog)
	if !ok {
		if r.TodoID == "" {
			return nil
		}
		return []string{r.TodoID}
	}
	ids := make([]string, 0, len(b.Items))
	for _, it := range b.Items {
		ids = append(ids, it.TodoID)
	}
	return ids
}

// BacklogStore is the store slice the backlog relay needs on top of TriggerStore. *store.Store
// satisfies it.
type BacklogStore interface {
	TriggerStore
	// RelayBacklogTodos lists the endpoint's push-eligible pending todos, oldest first.
	RelayBacklogTodos(ctx context.Context, endpointID string, limit int) ([]store.BacklogTodo, error)
}

// RelayBacklog sends the clock-in backlog relay for a return THIS instance claimed: `tr` is a
// transition with To == "in" that the caller won through store.ClaimPresenceTransition (through
// presence.Evaluate). A caller that did not win it must not call this, because the claim is what
// makes the relay single; a second call for one transition would be a second backlog relay.
//
// It does nothing, and sends nothing, for: an endpoint that is not a live peer or whose relay is
// disabled (REQ-5), a peer that ignores presence (REQ-1 already relayed it — and it never gets a
// backlog), an endpoint that is `out` again by the time this runs, and one with no push-eligible
// pending todo. An endpoint whose todos were all claimed elsewhere (pulled by a session) has no
// items and so no relay: nothing is sent for a todo that is somebody else's.
//
// The read, the claims and the hand-off are off the ingest path and bounded by ctx; only the
// Enqueue is on it, and it never blocks (REQ-4).
func (t *Trigger) RelayBacklog(ctx context.Context, tr presence.Transition) {
	if t.opts.Worker == nil || tr.EndpointID == "" || tr.To != presence.In {
		return
	}
	bs, ok := t.opts.Store.(BacklogStore)
	if !ok {
		t.log.Warn("agent relay: backlog not supported by store", "endpoint", tr.EndpointID)
		return
	}
	t.backlog(ctx, bs, tr)
}

// backlog is RelayBacklog once the store is known to list backlog todos.
func (t *Trigger) backlog(ctx context.Context, bs BacklogStore, tr presence.Transition) {
	peer, err := bs.RelayPeer(ctx, tr.EndpointID)
	if errors.Is(err, store.ErrNotFound) {
		return // not a peer, or a peer the relay disabled: no relay, so no backlog
	}
	if err != nil {
		if ctx.Err() == nil {
			t.log.Error("agent relay: backlog resolve peer", "endpoint", tr.EndpointID, "err", err)
		}
		return
	}
	if peer.IgnorePresence {
		return // REQ-1 alone governs this peer: its todos were relayed as they came (REQ-6)
	}
	// The transition was claimed, but the endpoint may have gone `out` again before this ran (an
	// override, a shift end). Its todos wait for the next return; nothing is sent to a peer that
	// is out. Undecidable holds too, as the single relay's hold does.
	if held, herr := peer.Held(t.now()); held || herr != nil {
		t.log.Warn("agent relay: backlog skipped", "endpoint", tr.EndpointID, "held", held, "err", herr)
		return
	}
	todos, err := bs.RelayBacklogTodos(ctx, tr.EndpointID, MaxBacklogTodos)
	if err != nil {
		if ctx.Err() == nil {
			t.log.Error("agent relay: backlog read", "endpoint", tr.EndpointID, "err", err)
		}
		return
	}
	ttl := t.opts.ClaimTTL
	if ttl <= 0 {
		ttl = lease.TTL(0, peer.DefaultLeaseTTLSeconds)
	}
	b := Backlog{Reason: tr.Reason, ChangedAt: tr.ChangedAt}
	for _, td := range todos {
		claimed, _, cerr := bs.ClaimTodoWith(ctx, tr.EndpointID, td.ID, RelayClaimant,
			store.ClaimOpts{TTL: ttl, Claimant: RelayClaimant})
		if cerr != nil {
			// ErrConflict (claimed by a session, terminal, interrupt) or ErrNotFound: not this
			// relay's to tell the peer about. Left out of the message, and no claim is held.
			if ctx.Err() == nil && !errors.Is(cerr, store.ErrConflict) && !errors.Is(cerr, store.ErrNotFound) {
				t.log.Error("agent relay: backlog claim", "endpoint", tr.EndpointID, "todo", td.ID, "err", cerr)
			}
			continue
		}
		b.Items = append(b.Items, BacklogItem{
			TodoID: td.ID, Queue: td.Queue, Title: td.Title, Attempt: claimed.Attempt, Token: newRelayToken(),
		})
	}
	if len(b.Items) == 0 {
		return
	}
	if len(todos) == MaxBacklogTodos {
		t.log.Warn("agent relay backlog bounded", "endpoint", tr.EndpointID, "limit", MaxBacklogTodos)
	}
	r := Relay{PeerID: peer.AgentID, EndpointID: tr.EndpointID, TodoID: b.Items[0].TodoID,
		Queue: b.Items[0].Queue, URL: peer.URL, Work: b}
	t.log.Info("agent relay backlog", "peer", peer.AgentID, "endpoint", tr.EndpointID,
		"todos", len(b.Items), "reason", tr.Reason)
	if !t.opts.Worker.Enqueue(r) {
		reason := "queue_full"
		if t.opts.Worker.Stopped() {
			reason = "shutdown"
		}
		t.releaseAll(r, reason)
	}
}

// releaseAll gives back the claim of every todo relay r holds.
func (t *Trigger) releaseAll(r Relay, reason string) {
	for _, id := range Todos(r) {
		t.release(Relay{PeerID: r.PeerID, EndpointID: r.EndpointID, TodoID: id}, reason)
	}
}

// Text is the text part of a backlog relay: one line, count first, naming the queues.
func (b Backlog) Text() string {
	return fmt.Sprintf("%d todo(s) pending since this endpoint was clocked out: %s", len(b.Items), strings.Join(b.Queues(), ", "))
}

// Queues lists the backlog's queues once each, in first-seen order.
func (b Backlog) Queues() []string {
	var out []string
	seen := map[string]bool{}
	for _, it := range b.Items {
		if !seen[it.Queue] {
			seen[it.Queue] = true
			out = append(out, it.Queue)
		}
	}
	return out
}
