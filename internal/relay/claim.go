package relay

// The relay-held claim (SPEC-0040 REQ-1, the amendment). Before its first attempt the relay claims
// the todo in the peer endpoint's scope under a relay claimant identity, so the peer's work runs
// against a `claimed` todo like any worker's and the callback frames (REQ-3) can close it through
// the store's existing transitions. A todo the relay cannot claim is somebody else's — a session
// that pulled it with the peer's credential, or a terminal or interrupt state — and is sent for by
// nobody. Every path by which a relay ends without being delivered gives the claim back, so the
// todo is `pending` and claimable by pull and by the next wake: all attempts failed, the delivery
// queue was full, or the worker was stopped before it could attempt.
//
// The claim is held in the store, not in process memory: it is the todo's owner column, so a
// callback on another instance or after a restart finds it by the todo alone. It carries no lease
// token; the claimant identity is the fence.
//
// Governing: ADR-0060 ("The relay holds the claim", "Presence"), SPEC-0040 REQ-1, REQ-4, REQ-6.
//
// @joestump 12/21/2026 - Copies the peer card's protocol version and tenant onto the Relay (#679).

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/stump-wtf/switchboard/internal/lease"
	"github.com/stump-wtf/switchboard/internal/store"
)

// RelayClaimant is the owner the relay claims under: the claimant identity of every relay-held
// claim, whatever instance or peer endpoint it is for. It is a fixed label rather than a per-relay
// one because a callback resolves its claim through the store and must be able to name it.
const RelayClaimant = "relay"

// releaseTimeout bounds the store write that gives a failed relay's claim back. It runs on a fresh
// context, since the one the relay ran on is usually cancelled by then.
const releaseTimeout = 5 * time.Second

// TriggerStore is the slice of the store the trigger needs. *store.Store satisfies it.
type TriggerStore interface {
	// RelayPeer resolves the peer behind an endpoint: ErrNotFound unless it is a live `a2a`
	// endpoint with a cached card `url`.
	RelayPeer(ctx context.Context, endpointID string) (store.RelayPeer, error)
	ClaimTodoWith(ctx context.Context, endpointID, id, owner string, o store.ClaimOpts) (store.Todo, store.ClaimedAttempt, error)
	// DeferRelay gives the claim back and stamps when the todo is relayed again (SPEC-0040 REQ-4).
	DeferRelay(ctx context.Context, endpointID, id, owner string, r store.Report, backoff bool) (store.Todo, error)
	// DueRelays hands out the todos whose re-send is due.
	DueRelays(ctx context.Context, limit int) ([]store.Todo, error)
	// PeerTrials hands out one todo per disabled peer whose trial is due, RelayPeerForTrial resolves
	// such a peer, and ReenableA2APeerRelay enables one that answered (SPEC-0040 REQ-5).
	PeerTrials(ctx context.Context) ([]store.Todo, error)
	RelayPeerForTrial(ctx context.Context, endpointID string) (store.RelayPeer, error)
	ReenableA2APeerRelay(ctx context.Context, endpointID string) error
	FailTodoWith(ctx context.Context, endpointID, id, owner string, r store.Report) (store.Todo, error)
	HeartbeatTodoWith(ctx context.Context, endpointID, id, owner string, ttl time.Duration, tokenHash []byte) (store.Todo, error)
	// RecordRelayOutcome writes one finished relay's outcome to its peer's relay health
	// (SPEC-0040 REQ-5), in one statement. *store.Store satisfies it.
	RecordRelayOutcome(ctx context.Context, o store.RelayOutcome) (store.RelayHealth, bool, error)
}

// prepare resolves one staged todo: is its endpoint a peer, is it in, and can the relay hold the
// todo? Only then is a relay handed to the delivery worker. Every other outcome is quiet by design — the todo
// is `pending` and the queue loses nothing (REQ-1's lossless contract).
func (t *Trigger) prepare(ctx context.Context, n notice) {
	todo := n.todo
	// The transport branch (ADR-0060 "Transport selection"): an `mcp` endpoint, or one that is gone,
	// is not a relay target. The doorbell has already been rung for it by the same commit.
	resolve := t.opts.Store.RelayPeer
	if n.reason == reasonTrial {
		resolve = t.opts.Store.RelayPeerForTrial
	}
	peer, err := resolve(ctx, todo.EndpointID)
	if errors.Is(err, store.ErrNotFound) {
		return
	}
	if err != nil {
		if ctx.Err() == nil {
			t.log.Error("agent relay: resolve peer", "endpoint", todo.EndpointID, "todo", todo.ID, "err", err)
		}
		return
	}
	// ErrNotFound above is also a peer the relay disabled (REQ-5): nothing is sent for it and
	// the claim below is never taken, so the todo stays pending and claimable until a trial finds
	// the peer back and makes it due.
	// A card past its TTL is re-fetched before the dial, so the relay does not POST to a work
	// url the peer moved since. A failed refresh keeps the old card and the relay goes ahead on
	// it: the refresher never fails the use. Only a replaced card re-reads the peer.
	if t.opts.CardRefresher != nil && ctx.Err() == nil {
		if res, _ := t.opts.CardRefresher.EnsureFresh(ctx, todo.EndpointID, ""); res.Changed {
			fresh, ferr := resolve(ctx, todo.EndpointID)
			switch {
			case ferr == nil:
				peer = fresh
			case errors.Is(ferr, store.ErrNotFound):
				return // the refreshed card has no work url to dial
			default:
				t.log.Warn("agent relay: re-read peer after card refresh", "endpoint", todo.EndpointID, "todo", todo.ID)
			}
		}
	}
	// The presence hold (SPEC-0040 REQ-6): a peer that is effectively `out` is not relayed to. The
	// todo is untouched — pending, unclaimed — and the claimed clock-in transition re-fires
	// it (backlog.go) when the endpoint is back. Read off the row just resolved, decided
	// by presence.Effective at this instant; an endpoint that ignores presence is never held. A
	// presence that cannot be decided (a shift that no longer parses) holds too: relaying an
	// endpoint that may be out is the one side this must not fail on.
	if held, herr := peer.Held(t.now()); held || herr != nil {
		if herr != nil {
			t.log.Warn("agent relay held: presence undecidable", "endpoint", todo.EndpointID, "todo", todo.ID, "err", herr)
		} else {
			t.log.Debug("agent relay held: endpoint is out", "peer", peer.AgentID, "endpoint", todo.EndpointID, "todo", todo.ID)
		}
		return
	}
	ttl := t.opts.ClaimTTL
	if ttl <= 0 {
		ttl = lease.TTL(0, peer.DefaultLeaseTTLSeconds)
	}
	claimed, _, err := t.opts.Store.ClaimTodoWith(ctx, todo.EndpointID, todo.ID, RelayClaimant,
		store.ClaimOpts{TTL: ttl, Claimant: RelayClaimant})
	if err != nil {
		// ErrConflict: claimed by another owner (a session that pulled it first), terminal, or
		// interrupt. ErrNotFound: gone. Either way it is not the relay's to send for.
		if ctx.Err() == nil && !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrNotFound) {
			t.log.Error("agent relay: claim", "peer", peer.AgentID, "endpoint", todo.EndpointID, "todo", todo.ID, "err", err)
		}
		return
	}
	r := Relay{
		PeerID: peer.AgentID, EndpointID: todo.EndpointID, TodoID: todo.ID, Queue: todo.Queue, URL: peer.URL,
		ProtocolVersion: peer.ProtocolVersion, Tenant: peer.Tenant,
		Work: WorkItem{
			TodoID: todo.ID, Queue: todo.Queue, Kind: todo.Kind, Source: todo.Source, Title: todo.Title,
			RoutingTrace: todo.RoutingTrace, WorkOrder: todo.WorkOrder, Payload: todo.Payload,
			Attempt: claimed.Attempt,
		},
	}
	// REQ-4: the hand-off never blocks. A full delivery queue sheds the relay, and a shed relay
	// must not keep its claim: the todo goes straight back to pending.
	if !t.opts.Worker.Enqueue(r) {
		reason := "queue_full"
		if t.opts.Worker.Stopped() {
			reason = "shutdown"
		}
		t.giveBack(r, reason, false)
	}
}

// onDelivery gives back the claim of a relay the worker finished without delivering — every
// attempt failed, or a status REQ-4 does not retry. A delivered relay keeps its claim: the peer's
// frames heartbeat it and close it (REQ-3), and a peer that never calls back is recovered by the
// lease reaper, which re-queues the todo and re-fires the relay with the next attempt.
//
// Every finished relay is first reported to its peer's health (REQ-5), on its own context: the
// relay's is usually cancelled by the time one fails at shutdown.
func (t *Trigger) onDelivery(d Delivery) {
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	// A busy peer is a live one: it neither adds to the run of failures nor resets it (REQ-5).
	// Being up is also all a disabled peer's trial asks, so "no room" enables it.
	if !d.Busy {
		t.recordOutcome(ctx, d)
	} else if err := t.opts.Store.ReenableA2APeerRelay(ctx, d.EndpointID); err != nil && !errors.Is(err, store.ErrNotFound) {
		t.log.Warn("agent relay: enable a busy peer", "endpoint", d.EndpointID, "err", err)
	}
	if d.Delivered {
		return
	}
	r := Relay{PeerID: d.PeerID, EndpointID: d.EndpointID, TodoID: d.TodoID}
	reason := d.Result
	var rpc *RPCError
	if errors.As(d.Err, &rpc) {
		reason = fmt.Sprintf("%s (%d)", d.Result, rpc.Code)
	}
	if errors.Is(d.Err, ErrRPCRefused) {
		t.refused(ctx, r, reason)
		return
	}
	t.giveBack(r, reason, true)
}

// recordOutcome reports a finished relay to its peer's health (SPEC-0040 REQ-5): a delivered one
// resets the run of failures, a failed one adds to it, and the write that takes the run to the limit
// disables the peer and logs one warning. Only a finished relay counts. One abandoned at shutdown
// has no outcome — the peer was not asked, or was cut off by OUR stop — so onAbandon reports
// nothing and the counters stay a fact about the peer. The store write is bounded and its own
// failure is logged, never propagated: the claim release must still run.
func (t *Trigger) recordOutcome(ctx context.Context, d Delivery) {
	if d.EndpointID == "" || d.Attempts == 0 {
		return
	}
	health, justDisabled, err := t.opts.Store.RecordRelayOutcome(ctx, store.RelayOutcome{
		EndpointID: d.EndpointID, Delivered: d.Delivered, Status: deliveryStatus(d), ErrorClass: d.Result,
	})
	if errors.Is(err, store.ErrNotFound) {
		return // the endpoint stopped being a peer; nothing to record for
	}
	if err != nil {
		t.log.Warn("agent relay: record peer health", "endpoint", d.EndpointID, "todo", d.TodoID, "err", err)
		return
	}
	if health.Reenabled {
		t.log.Info("a2a peer enabled: a relay was delivered", "endpoint", d.EndpointID, "peer", d.PeerID)
	}
	if justDisabled {
		t.log.Warn("a2a peer disabled: consecutive relay failures",
			"endpoint", d.EndpointID, "peer", d.PeerID, "consecutive_failures", health.ConsecutiveFailures,
			"last_error", health.LastError, "reason", store.PeerDisabledConsecutiveFailures)
	}
}

// deliveryStatus is the final attempt's HTTP status, 0 when there was no response.
func deliveryStatus(d Delivery) int {
	if d.Status == nil {
		return 0
	}
	return *d.Status
}

// onAbandon gives back the claim of a relay the worker dropped without an outcome at shutdown.
func (t *Trigger) onAbandon(r Relay) {
	t.giveBack(r, "shutdown", false)
}

// refused fails a todo whose message the peer can never accept. That spends one of its attempts, so
// a message no version of the peer will take ends as a dead letter its human sees and not as a
// relay repeated for ever; the scheduled retry between is there for a peer that is fixed meanwhile.
func (t *Trigger) refused(ctx context.Context, r Relay, reason string) {
	if _, err := t.opts.Store.FailTodoWith(ctx, r.EndpointID, r.TodoID, RelayClaimant, store.Report{Summary: "relay refused: " + reason}); err != nil {
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
			return
		}
		t.log.Warn("agent relay: fail refused todo", "peer", r.PeerID, "endpoint", r.EndpointID, "todo", r.TodoID, "err", err)
		return
	}
	t.log.Warn("agent relay refused by its peer", "peer", r.PeerID, "endpoint", r.EndpointID, "todo", r.TodoID, "reason", reason)
}

// giveBack returns a relay-held claim to pending, recording why on the attempt it opened, and has
// the todo relayed again: after a growing wait with backoff, at the next sweep without. A give-back
// that finds the todo no longer claimed by the relay (the reaper re-queued it, or a frame closed
// it) is ErrConflict and changes nothing, which is the right outcome.
func (t *Trigger) giveBack(r Relay, reason string, backoff bool) {
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	summary := fmt.Sprintf("relay not delivered: %s", reason)
	if _, err := t.opts.Store.DeferRelay(ctx, r.EndpointID, r.TodoID, RelayClaimant, store.Report{Summary: summary}, backoff); err != nil {
		if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
			return
		}
		t.log.Warn("agent relay: release claim", "peer", r.PeerID, "endpoint", r.EndpointID, "todo", r.TodoID, "err", err)
		return
	}
	t.log.Info("agent relay released its claim", "peer", r.PeerID, "endpoint", r.EndpointID, "todo", r.TodoID, "reason", reason)
}

// HeartbeatClaim extends the lease of the claim the relay holds on todoID for endpointID, for the
// callback's `working`, `submitted` and artifact frames (REQ-1, REQ-3). It resolves the claim
// through the store, so it works on any instance; a todo the relay does not hold is ErrConflict
// and a frame that cannot satisfy the claim is answered 409 and leaves the todo alone. The lease
// is extended by the same TTL the claim took.
func (t *Trigger) HeartbeatClaim(ctx context.Context, endpointID, todoID string) (store.Todo, error) {
	return t.opts.Store.HeartbeatTodoWith(ctx, endpointID, todoID, RelayClaimant, t.claimTTL(ctx, endpointID), nil)
}

// claimTTL is the lease a claim or heartbeat of the relay takes for endpointID.
func (t *Trigger) claimTTL(ctx context.Context, endpointID string) time.Duration {
	return claimTTLFor(ctx, t.opts.Store, endpointID, t.opts.ClaimTTL)
}

// peerReader is the slice of the store the lease helper reads: the trigger's store and the
// callback's both satisfy it.
type peerReader interface {
	RelayPeer(ctx context.Context, endpointID string) (store.RelayPeer, error)
}

// claimTTLFor is the lease the relay's claim takes for endpointID: override when positive, else the
// endpoint's default lease, else the server default when the peer cannot be read. The trigger's
// claims and the callback's heartbeats share it, so a frame extends a claim by exactly what the
// claim took.
func claimTTLFor(ctx context.Context, st peerReader, endpointID string, override time.Duration) time.Duration {
	if override > 0 {
		return override
	}
	peer, err := st.RelayPeer(ctx, endpointID)
	if err != nil {
		return lease.DefaultTTL
	}
	return lease.TTL(0, peer.DefaultLeaseTTLSeconds)
}

// now is the trigger's clock; nil is time.Now. It is a seam, not an option: the hold (REQ-6) and
// the single-relay path a re-fired todo takes (backlog.go) read the same instant a test decides.
func (t *Trigger) now() time.Time {
	if t.opts.Now != nil {
		return t.opts.Now()
	}
	return time.Now()
}
