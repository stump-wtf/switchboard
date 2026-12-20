package relay

// The clock-in re-fire (SPEC-0040 REQ-6 "Presence"). While a peer endpoint is effectively `out`
// its relays are held (claim.go) and its todos stay `pending`. When the endpoint comes back `in`,
// each push-eligible pending todo is relayed exactly as if it had just become ready: one relay
// per todo, through the single-relay path, with its full payload, its own stable message id and
// its own callback. There is no covering message — a peer must be able to work what it is sent
// (ADR-0060: the work rides in the message), and a list of identifiers is not work.
//
// Who fires them is not decided here. The instance that claimed the out-to-in transition — the
// same conditional presence_seen update that decides the SPEC-0022 digest
// (store.ClaimPresenceTransition, presence.Evaluate) — is the only one that calls RelayBacklog,
// so a transition produces its relays once per peer across all instances and after a restart,
// with no second detector and no process state. A claimant that dies between the claim and the
// re-fire loses that pass: at-most-once, like a lost digest, and the todos are still `pending`
// and claimable by pull.
//
// What a re-fired todo meets is exactly what a freshly ready one meets, because it takes the same
// path: RelayBacklog only parks the todos on the staging queue, and prepare (claim.go) re-reads
// the peer, re-applies the presence hold at the instant it runs, claims the todo on the peer's
// behalf and hands the relay to the delivery worker. So the relay-held claim stays honest without
// a second copy of the rule: a todo that cannot be claimed is sent for by nobody, nothing is sent
// to an endpoint that is `out` again, and an undelivered relay gives its claim back.
//
// Governing: ADR-0060 ("Presence"), SPEC-0040 REQ-6, REQ-1; SPEC-0022 REQ "Clock-In Digest".

import (
	"context"
	"errors"

	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
)

// MaxBacklogTodos is how many todos one claimed transition re-fires: the oldest. It bounds the
// burst a long absence produces on the peer and on this instance's queues. The rest stay
// `pending`, unclaimed and claimable by pull; they are picked up by the endpoint's next claimed
// out-to-in transition, or by any regular relay path that reaches them (a todo pulled and
// re-queued by lease expiry or retry re-fires under REQ-1). A warning names how many were left.
const MaxBacklogTodos = 50

// BacklogStore is the store slice the re-fire needs on top of TriggerStore. *store.Store
// satisfies it.
type BacklogStore interface {
	TriggerStore
	// RelayBacklogTodos lists the endpoint's push-eligible pending todos, oldest first.
	RelayBacklogTodos(ctx context.Context, endpointID string, limit int) ([]store.Todo, error)
}

// RelayBacklog re-fires the relays held while the endpoint was out, for a return THIS instance
// claimed: `tr` is a transition with To == "in" that the caller won through
// store.ClaimPresenceTransition (through presence.Evaluate). A caller that did not win it must not
// call this, because the claim is what makes the pass single; a second call for one transition
// would be a second pass.
//
// It does nothing, and sends nothing, for: an endpoint that is not a live peer or whose relay is
// disabled (REQ-5), a peer that ignores presence (REQ-1 already relayed its todos as they came),
// and one with no push-eligible pending todo. The presence hold is not re-applied here: the
// todos take the single-relay path, which applies it when it runs.
//
// The read is off the ingest path and bounded by ctx. Parking never blocks (REQ-4): a staging
// queue with no room sheds the todo, counted as a dropped relay, and the todo is untouched.
func (t *Trigger) RelayBacklog(ctx context.Context, tr presence.Transition) {
	if t.opts.Worker == nil || tr.EndpointID == "" || tr.To != presence.In {
		return
	}
	bs, ok := t.opts.Store.(BacklogStore)
	if !ok {
		t.log.Warn("agent relay: backlog not supported by store", "endpoint", tr.EndpointID)
		return
	}
	// Is it a peer at all, and one that has not opted out? One read, so an `mcp` endpoint or a
	// return that REQ-1 already served costs nothing more.
	peer, err := bs.RelayPeer(ctx, tr.EndpointID)
	if errors.Is(err, store.ErrNotFound) {
		return // not a peer, or a peer the relay disabled
	}
	if err != nil {
		if ctx.Err() == nil {
			t.log.Error("agent relay: backlog resolve peer", "endpoint", tr.EndpointID, "err", err)
		}
		return
	}
	if peer.IgnorePresence {
		return // REQ-6: REQ-1 alone governs this peer, and it never gets a re-fire
	}
	todos, err := bs.RelayBacklogTodos(ctx, tr.EndpointID, MaxBacklogTodos+1)
	if err != nil {
		if ctx.Err() == nil {
			t.log.Error("agent relay: backlog read", "endpoint", tr.EndpointID, "err", err)
		}
		return
	}
	if len(todos) == 0 {
		return
	}
	if len(todos) > MaxBacklogTodos {
		t.log.Warn("agent relay backlog bounded", "endpoint", tr.EndpointID, "fired", MaxBacklogTodos,
			"left_pending", len(todos)-MaxBacklogTodos)
		todos = todos[:MaxBacklogTodos]
	}
	t.log.Info("agent relay backlog", "peer", peer.AgentID, "endpoint", tr.EndpointID,
		"todos", len(todos), "reason", tr.Reason)
	// Oldest first, each as a fresh `created` notice: the ready hook's own entrance, so what
	// follows is the single relay's rule book and not a variant of it.
	for _, td := range todos {
		t.OnTodoReady(td, store.ReadyCreated)
	}
}
