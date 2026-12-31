package relay

// The relay trigger (SPEC-0040 REQ-1): the branch at the store's ready hook that decides whether a
// todo's transition into `pending` becomes a relay. It is the peer-transport twin of the channel
// doorbell — same committed-transition seam (store.TodoReadyHook, SPEC-0024 REQ-6), same SPEC-0011
// sender gate, since the store applies both before it fires the hook — branched on the todo's
// endpoint transport marker: `mcp` rings the doorbell and produces nothing here, `a2a` is relayed
// — unless the peer is clocked out, when the relay is held until the claimed clock-in transition re-fires it
// (SPEC-0040 REQ-6, backlog.go).
//
// It fires for `created` and `requeued` only. A doorbell heartbeat re-ring never reaches the ready
// hook, `stalled` and `resumed` are not transitions, and a deduped redelivery or a todo leaving
// `pending` never fires the hook at all. One transition yields at most one relay per peer
// endpoint across instances because the hook fires once, on the instance whose statement performed
// the transition, and the claim (claim.go) is what serializes two instances that both get there.
//
// The hook must never block, so OnTodoReady only parks the todo on a bounded staging queue; the
// transport read, the claim and the hand-off to the delivery worker happen on a staging worker.
//
// Governing: ADR-0060, SPEC-0040 REQ-1 "Trigger and Sender Gate", REQ-4, REQ-6; SPEC-0039 REQ "Transport
// Marker"; SPEC-0024 REQ-6.

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/store"
)

// Staging defaults: how many ready todos may wait for their transport read and claim, and how many
// are resolved at once. Smaller than the delivery queue on purpose: a staged todo is one DB read
// away from being known to need no relay at all.
const (
	DefaultStageSize   = 256
	DefaultStageWorker = 2
)

// WorkItem is the work the relay carries for one todo transition: what SPEC-0040 REQ-2's data part
// is built from (its text part is derived from Title). Attempt is the todo's attempt count as of the claim that precedes the relay, so a
// re-queued todo relays with attempt >= 1 and the peer can tell a re-run from a first run.
type WorkItem struct {
	TodoID       string
	Queue        string
	Kind         string
	Source       string
	Title        string
	RoutingTrace []byte
	WorkOrder    []byte
	Payload      []byte
	Attempt      int
}

// TriggerOptions configure a Trigger. Store and Worker are required; the rest default.
type TriggerOptions struct {
	Store  TriggerStore
	Worker *Worker
	Log    *slog.Logger
	// Metrics receives the REQ-7 counters; nil counts nothing.
	Metrics Metrics
	// StageSize is the staging queue's capacity.
	StageSize int
	// StageWorkers is how many staged todos are resolved at once.
	StageWorkers int
	// DueInterval is how often undelivered relays that are due are sent again.
	DueInterval time.Duration
	// ClaimTTL is the lease the relay's claim takes; 0 is the endpoint's default lease, else the
	// server default, exactly as a worker's claim without a lease_ttl_seconds would get.
	ClaimTTL time.Duration
	// CardRefresher checks the peer's card TTL before a relay dials it. Nil skips the check.
	CardRefresher CardRefresher
	// Now is the clock the presence hold is decided at. Nil is time.Now.
	Now func() time.Time
}

// CardRefresher refreshes a peer's cached card when it is past its TTL, before the relay dials
// it (SPEC-0039 REQ "Card Cache and Refresh", "Stale card is re-fetched on use"). *a2a.Refresher
// satisfies it: a failed refresh is not an error there, it keeps the old card.
type CardRefresher interface {
	EnsureFresh(ctx context.Context, endpointID, ownerHumanID string) (a2a.RefreshResult, bool)
}

// Trigger is the ready-hook branch that turns push-eligible transitions into claimed relays.
type Trigger struct {
	opts     TriggerOptions
	log      *slog.Logger
	stage    chan notice
	drops    atomic.Int64
	prepared atomic.Int64
	started  atomic.Bool
	stop     chan struct{}
	running  chan struct{}
}

// notice is one ready todo waiting for its transport read and claim.
type notice struct {
	todo   store.Todo
	reason string
}

// NewTrigger builds a Trigger; Run starts it. The worker's outcome hooks are wired here, before
// either has run: a relay that failed every attempt, or that the worker abandoned at shutdown,
// gives its claim back through them (claim.go).
func NewTrigger(o TriggerOptions) *Trigger {
	if o.StageSize <= 0 {
		o.StageSize = DefaultStageSize
	}
	if o.StageWorkers <= 0 {
		o.StageWorkers = DefaultStageWorker
	}
	if o.DueInterval <= 0 {
		o.DueInterval = DefaultDueInterval
	}
	if o.Metrics == nil {
		o.Metrics = nopMetrics{}
	}
	log := o.Log
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	t := &Trigger{opts: o, log: log, stage: make(chan notice, o.StageSize), stop: make(chan struct{}), running: make(chan struct{})}
	if o.Worker != nil {
		// The trigger reports every outcome (the claim, REQ-1; the peer's health, REQ-5) and
		// then hands the finished relay to the hook the caller wired, if any: the server's
		// post-failure card refresh rides there and must not be replaced.
		if prev := o.Worker.opts.OnDelivery; prev != nil {
			o.Worker.opts.OnDelivery = func(d Delivery) { t.onDelivery(d); prev(d) }
		} else {
			o.Worker.opts.OnDelivery = t.onDelivery
		}
		// OnAbandon the same way: the caller's hook, if any, still sees every relay handed back.
		if prev := o.Worker.opts.OnAbandon; prev != nil {
			o.Worker.opts.OnAbandon = func(r Relay) { t.onAbandon(r); prev(r) }
		} else {
			o.Worker.opts.OnAbandon = t.onAbandon
		}
	}
	return t
}

// Worker returns the delivery worker the trigger hands claimed relays to.
func (t *Trigger) Worker() *Worker { return t.opts.Worker }

// Dropped reports how many ready todos were shed from the staging queue.
func (t *Trigger) Dropped() int64 { return t.drops.Load() }

// Prepared reports how many staged todos a staging worker has resolved, whether or not a relay
// came of it: the seam a test waits on to know the staging queue has drained before the test moves
// the endpoint's presence.
func (t *Trigger) Prepared() int64 { return t.prepared.Load() }

// OnTodoReady is the store.TodoReadyHook. Only `created` and `requeued` relay (REQ-1); every other
// reason is a wake for a todo that never moved. It never blocks: a full staging queue sheds the
// todo, counted as a dropped relay, and the todo is untouched — still pending, still claimable.
func (t *Trigger) OnTodoReady(todo store.Todo, reason string) {
	if t.opts.Worker == nil || (reason != store.ReadyCreated && reason != store.ReadyRequeued) || todo.EndpointID == "" {
		return
	}
	select {
	case t.stage <- notice{todo: todo, reason: reason}:
	default:
		t.drops.Add(1)
		t.opts.Metrics.RelayRelay(OutcomeDropped)
		t.log.Warn("agent relay dropped", "reason", "stage_full", "endpoint", todo.EndpointID, "todo", todo.ID)
	}
}

// Run resolves staged todos until Stop is called or ctx is done, then stops the delivery worker
// and returns once the worker has: no attempt is in flight and no relay is held when it does.
// Run may be called once.
func (t *Trigger) Run(ctx context.Context) {
	defer close(t.running)
	if !t.started.CompareAndSwap(false, true) {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-ctx.Done():
		case <-t.stop:
		}
		cancel()
	}()
	if t.opts.Worker != nil {
		go t.opts.Worker.Run(ctx)
	}
	var wg sync.WaitGroup
	if t.opts.Worker != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t.runDue(ctx)
		}()
	}
	for i := 0; i < t.opts.StageWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case n := <-t.stage:
					t.prepare(ctx, n)
					t.prepared.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	// Nothing stages any more, so the worker's queue can only shrink from here: its Stop drains it.
	if t.opts.Worker != nil {
		t.opts.Worker.Stop()
	}
}

// Stop ends Run and blocks until it has returned: staging workers, the in-flight attempt and the
// worker's queue are all settled, so every claim the trigger holds has been given back or belongs
// to a relay that was delivered.
func (t *Trigger) Stop() {
	if !t.started.Load() {
		return
	}
	select {
	case <-t.stop:
	default:
		close(t.stop)
	}
	<-t.running
}
