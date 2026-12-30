// Package relay holds the agent-relay delivery worker (SPEC-0040): when a relay for one todo and
// one A2A peer is handed to it, it sends it with at most three attempts on a jittered backoff.
// Best effort by design. The queue is the ledger, so a dropped or failed relay costs latency, never
// work: the todo goes back to pending, claimable, and is relayed again later (defer.go).
//
//   - Queue: one bounded in-process queue per instance. Enqueue never blocks: a full queue drops
//     the relay, logs one warning and counts it.
//   - Attempts: at most 3, about 1s then about 5s apart with jitter, each under its own timeout.
//   - Retry: the classification of REQ-4 (retry.go).
//   - Persistence: none. The worker writes no table; a restart loses in-flight relays and nothing
//     else. What a finished relay means for the todo (the claim it holds, REQ-1) is its caller's
//     business, reached through OnDelivery and OnAbandon.
//
// The caller is the Trigger (trigger.go): it enqueues only a relay whose todo it claimed on the
// peer's behalf (claim.go). The Sender is the seam the message/send POST plugs into.
//
// Governing: ADR-0060, SPEC-0040 REQ-4, REQ-7, REQ-9; design.md "Delivery is best-effort and off the
// ingest path".
//
// @joestump 12/21/2026 - The Relay carries the peer card's protocol version and tenant (#679) to
//
//	the sender, which keys its wire dialect off them.
package relay

import (
	"context"
	crand "crypto/rand"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"math/rand/v2"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Fixed delivery constants (SPEC-0040 REQ-2, REQ-4). The queue size, worker count, attempt budget
// and attempt timeout are overridable through Options; the backoff schedule is the spec's.
const (
	// DefaultQueueSize is the per-instance relay queue's capacity.
	DefaultQueueSize = 1024
	// DefaultWorkers is how many relays one instance delivers at once.
	DefaultWorkers = 8
	// DefaultAttemptTimeout bounds one attempt: connection, TLS and response headers.
	DefaultAttemptTimeout = 5 * time.Second
	// DefaultDrainTimeout bounds the whole shutdown drain: how long Run may spend handing the
	// relays still queued back through OnAbandon after the workers have stopped. Each hand-back is
	// a store write bounded at 5 s, so a full queue draining while the store is down would else
	// outlast the shutdown grace period. Whatever the bound leaves undrained is recovered by the
	// lease reaper, like any relay lost to a restart.
	DefaultDrainTimeout = 5 * time.Second
	// MaxAttempts is the most attempts one relay may have.
	MaxAttempts = 3
	// MaxAttemptsCeiling is the most an operator may configure.
	MaxAttemptsCeiling = 3
)

// DefaultBackoff is the wait before the second and third attempts; each is jittered ±20%.
var DefaultBackoff = []time.Duration{time.Second, 5 * time.Second}

// Sender performs one attempt of a relay: one outbound request to the peer. ctx already carries
// the per-attempt deadline, and Send must return when it is done. attempt is 1-based.
//
// On success Send returns the peer's status and a nil error. On failure it returns a zero status
// and an error wrapping the sentinel that says what went wrong: ErrRejectedSSRF when the peer's
// address failed the SSRF guard (nothing dialled), ErrTimeout, or ErrTLS. Any other error is a
// network error, which REQ-4 retries.
type Sender interface {
	Send(ctx context.Context, r Relay, attempt int) (status int, err error)
}

// Relay is one logical delivery: one message/send for one todo transition to one peer. MessageID
// is stable across all attempts so the peer can dedup. URL is the peer's card url; it is given to
// the Sender and never logged. Work is the work item the message carries, passed to the Sender
// untouched. Token is the per-relay callback token (SPEC-0040 REQ-3): minted with MessageID, stable
// across the attempts, and never logged. The sender puts it in the callback URL it gives the peer.
type Relay struct {
	PeerID     string
	EndpointID string
	TodoID     string
	Queue      string
	URL        string
	MessageID  string
	Work       any
	Token      string
	// ProtocolVersion is the wire version the peer's card names (#679): the sender speaks A2A 1.0
	// to a peer whose card names any "1.x", and v0.3 to every other. Tenant is the 1.0-era
	// routing tenant of the interface the send goes to, empty when the card names none.
	ProtocolVersion string
	Tenant          string
}

// Delivery is the outcome of one relay, after all its attempts.
type Delivery struct {
	PeerID     string
	EndpointID string // the peer endpoint the relay is for; with TodoID it names the claim it held
	TodoID     string
	MessageID  string
	Delivered  bool
	Attempts   int
	Status     *int   // the last HTTP status, nil when the attempt failed before a response
	Result     string // the last attempt's result (Result*)
	Err        error  // the last attempt's classified error; nil when delivered
	Busy       bool   // the peer is up and had no room: not a failure of the peer
}

// Metrics is the SPEC-0040 REQ-7 counter seam; *metrics.Metrics satisfies it and is nil-safe.
type Metrics interface {
	RelayRelay(outcome string)
	RelayAttempt(result string)
}

type nopMetrics struct{}

func (nopMetrics) RelayRelay(string)   {}
func (nopMetrics) RelayAttempt(string) {}

// Outcome label values of switchboard_relay_relays_total.
const (
	OutcomeDelivered = "delivered"
	OutcomeFailed    = "failed"
	OutcomeDropped   = "dropped"
	OutcomeBusy      = "busy" // the peer had no room; sent again later
)

// Options configure a Worker. Sender is required; the rest default to the spec's values and exist
// so tests can run fast.
type Options struct {
	Sender Sender
	Log    *slog.Logger
	// QueueSize is the per-instance queue capacity.
	QueueSize int
	// Workers is how many relays are delivered at once.
	Workers int
	// AttemptTimeout bounds one attempt.
	AttemptTimeout time.Duration
	// MaxAttempts is the attempt budget: at most MaxAttemptsCeiling.
	MaxAttempts int
	// Backoff lists the wait before each retry after the first.
	Backoff []time.Duration
	// DrainTimeout bounds the shutdown drain; 0 is DefaultDrainTimeout, and a negative value skips
	// the drain entirely.
	DrainTimeout time.Duration
	// Metrics receives the REQ-7 counters; nil counts nothing.
	Metrics Metrics
	// OnDelivery observes every finished relay. It must not block.
	OnDelivery func(Delivery)
	// OnDrop observes a relay dropped before any attempt.
	OnDrop func()
	// OnAbandon observes a relay that leaves the worker with no outcome because it was stopped:
	// one still queued at shutdown, or one a worker picked up and could not attempt. It is how a
	// caller that held something on the relay's behalf (the claim, SPEC-0040 REQ-1) gives it back.
	OnAbandon func(Relay)
}

// Worker owns the bounded queue and its delivery goroutines.
type Worker struct {
	opts    Options
	log     *slog.Logger
	queue   chan Relay
	dropped atomic.Int64
	started atomic.Bool
	// stop cancels Run's delivery goroutines and running ends when they have all returned, so
	// Stop can wait for an in-flight attempt. Both exist once Run has been called.
	stop    chan struct{}
	running chan struct{}
	// exited is set, under enqueueMu, once Run has returned; Enqueue holds the read side so a
	// relay can never land in a queue nobody will drain.
	enqueueMu sync.RWMutex
	exited    bool
	// clock is the clock the shutdown drain's bound is read from; nil is time.Now. It is a seam,
	// not an option: the bound itself is a duration (DrainTimeout).
	clock func() time.Time
}

// New builds a worker; Run starts it.
func New(o Options) *Worker {
	if o.QueueSize <= 0 {
		o.QueueSize = DefaultQueueSize
	}
	if o.Workers <= 0 {
		o.Workers = DefaultWorkers
	}
	if o.AttemptTimeout <= 0 {
		o.AttemptTimeout = DefaultAttemptTimeout
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = MaxAttempts
	}
	o.MaxAttempts = min(o.MaxAttempts, MaxAttemptsCeiling)
	if len(o.Backoff) == 0 {
		o.Backoff = DefaultBackoff
	}
	if o.DrainTimeout == 0 {
		o.DrainTimeout = DefaultDrainTimeout
	}
	if o.Metrics == nil {
		o.Metrics = nopMetrics{}
	}
	log := o.Log
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Worker{opts: o, log: log, queue: make(chan Relay, o.QueueSize), stop: make(chan struct{}), running: make(chan struct{})}
}

// Dropped reports how many relays were dropped before any attempt.
func (w *Worker) Dropped() int64 { return w.dropped.Load() }

// Enqueue hands a relay to the workers. It never blocks and never fails the caller: it runs on the
// ingest path (REQ-4). A full queue — or a worker that has stopped — drops the relay: counted, and
// logged with the peer and todo ids only, never the URL. It returns whether the relay was queued;
// a caller holding something on the relay's behalf gives it back when it was not.
func (w *Worker) Enqueue(r Relay) bool {
	w.enqueueMu.RLock()
	defer w.enqueueMu.RUnlock()
	if w.exited {
		w.drop(r, "stopped")
		return false
	}
	select {
	case w.queue <- r:
		return true
	default:
		w.drop(r, "queue_full")
		return false
	}
}

// Stopped reports whether Run has returned, so nothing Enqueue accepts would be delivered.
func (w *Worker) Stopped() bool {
	w.enqueueMu.RLock()
	defer w.enqueueMu.RUnlock()
	return w.exited
}

// drop counts a relay shed before any attempt.
func (w *Worker) drop(r Relay, reason string) {
	w.dropped.Add(1)
	w.opts.Metrics.RelayRelay(OutcomeDropped)
	if w.opts.OnDrop != nil {
		w.opts.OnDrop()
	}
	w.log.Warn("agent relay dropped", "reason", reason, "peer", r.PeerID, "todo", r.TodoID)
}

// Run starts the delivery goroutines and blocks until Stop is called (or ctx is done) and every
// one has returned, then refuses further Enqueue. A worker that is mid-relay finishes what it can: cancelling aborts in-flight
// attempts through their context and ends any pending backoff wait, so shutdown is bounded by one
// attempt's teardown. Nothing is persisted, so an abandoned relay is simply lost — reported
// through OnAbandon, with every relay still queued. Run may be called once.
func (w *Worker) Run(ctx context.Context) {
	defer close(w.running)
	if !w.started.CompareAndSwap(false, true) {
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-ctx.Done():
		case <-w.stop:
		}
		cancel()
	}()
	var wg sync.WaitGroup
	for i := 0; i < w.opts.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case r := <-w.queue:
					w.deliver(ctx, r)
				}
			}
		}()
	}
	wg.Wait()
	// Nothing is delivering any more, so whatever is left in the queue will never be attempted.
	// Under the write side of enqueueMu, so no relay can slip in behind the drain. The drain has a
	// total bound: each hand-back is a store write, and a store that is down would hold shutdown
	// past its grace period one relay at a time. Past the bound the rest are left where they are,
	// counted here, and the lease reaper recovers their todos.
	w.enqueueMu.Lock()
	defer w.enqueueMu.Unlock()
	w.exited = true
	// The bound is read off the clock, not a context deadline: a hand-back that outlasts it is
	// never interrupted (it is a store write that must finish), so what matters is only that the
	// NEXT relay is not picked up once the bound has passed.
	bound := max(w.opts.DrainTimeout, 0)
	start := w.clockNow()
	undrained := 0
	for {
		select {
		case r := <-w.queue:
			if w.clockNow().Sub(start) >= bound {
				undrained++
				continue
			}
			w.abandon(r)
		default:
			if undrained > 0 {
				w.log.Warn("agent relay drain bounded", "undrained", undrained, "timeout_ms", w.opts.DrainTimeout.Milliseconds())
			}
			return
		}
	}
}

// Stop ends Run and blocks until it has returned: no attempt is in flight and no relay is left
// queued when it does. It is safe to call more than once and from any goroutine, and it returns
// at once when Run was never called. Nothing may Enqueue after Stop, or the relay is queued for
// a worker that has stopped; the trigger that owns the worker sequences the two.
// clockNow is the worker's clock; nil is time.Now.
func (w *Worker) clockNow() time.Time {
	if w.clock != nil {
		return w.clock()
	}
	return time.Now()
}

func (w *Worker) Stop() {
	if !w.started.Load() {
		return // never ran, so nothing is in flight
	}
	select {
	case <-w.stop:
	default:
		close(w.stop)
	}
	<-w.running
}

// abandon reports a relay that leaves the worker without an outcome.
func (w *Worker) abandon(r Relay) {
	if w.opts.OnAbandon != nil {
		w.opts.OnAbandon(r)
	}
}

// Deliver runs one relay's attempts synchronously and returns its outcome. It is what a worker
// goroutine calls; a nil Sender delivers nothing, so a relay is failed without an attempt count
// being invented for it.
func (w *Worker) Deliver(ctx context.Context, r Relay) Delivery {
	return w.deliver(ctx, r)
}

// deliver runs one relay's attempts. A shutdown mid-relay abandons it: no attempt is sent after ctx
// is done, and an abandoned relay has no outcome to count (nothing is persisted, REQ-4). Every
// abandoned relay — never attempted, caught between attempts (in its backoff or just past it), or
// cut off mid-attempt — is reported through OnAbandon, never as a failed relay: that report is the only way a caller holding something on its behalf (the
// relay-held claim, REQ-1) learns it has no outcome.
func (w *Worker) deliver(ctx context.Context, r Relay) Delivery {
	if r.MessageID == "" {
		r.MessageID = newMessageID()
	}
	if r.Token == "" {
		r.Token = newRelayToken()
	}
	out := Delivery{PeerID: r.PeerID, EndpointID: r.EndpointID, TodoID: r.TodoID, MessageID: r.MessageID}
	// betweenAttempts is set when an attempt failed with a retry pending: the relay has NOT
	// failed, it was about to try again.
	betweenAttempts := false
	for attempt := 1; attempt <= w.opts.MaxAttempts && ctx.Err() == nil; attempt++ {
		betweenAttempts = false
		if attempt > 1 && !sleepCtx(ctx, jitter(w.opts.Backoff[min(attempt-2, len(w.opts.Backoff)-1)])) {
			w.abandon(r) // an attempt was sent, but the shutdown ended the relay with no outcome
			return out
		}
		start := time.Now()
		attemptCtx, cancel := context.WithTimeout(ctx, w.opts.AttemptTimeout)
		status, err := send(attemptCtx, w.opts.Sender, r, attempt)
		cancel()
		if err != nil && ctx.Err() != nil {
			w.abandon(r) // cut off with no answer from the peer: reported, so what the relay held goes back
			return out   // shutdown cut the attempt short: not a peer failure, nothing to count
		}
		// An attempt the sender finished is counted for what it was, even at shutdown: the peer
		// has the relay, and a caller holding its claim must hear that it was delivered.
		result, classed, retry := classify(ctx, status, err)
		out.Attempts, out.Result, out.Err = attempt, result, classed
		out.Status = nil
		if status != 0 {
			out.Status = &status
		}
		w.opts.Metrics.RelayAttempt(result)
		// One line per attempt (REQ-7): ids, attempt number, outcome and the attempt's duration. The
		// error text is left
		// out on purpose: transport errors quote the request URL.
		attrs := []any{"peer", r.PeerID, "todo", r.TodoID, "message", r.MessageID, "attempt", attempt,
			"result", result, "duration_ms", time.Since(start).Milliseconds()}
		var rpc *RPCError
		if errors.As(err, &rpc) {
			attrs = append(attrs, "rpc_code", rpc.Code)
		}
		if err == nil && result == Result2xx {
			out.Delivered = true
			w.log.Info("agent relay attempt", attrs...)
			break
		}
		w.log.Warn("agent relay attempt", attrs...)
		betweenAttempts = retry
		if !retry {
			break
		}
	}
	if out.Attempts == 0 {
		w.abandon(r) // stopped before anything was sent: no attempt, so no outcome
		return out
	}
	// A shutdown that lands between two attempts ends the relay with no outcome, whatever the
	// loop condition saw: the last attempt failed with a retry pending, and the retry is the
	// relay's. Counting the attempt as the relay's failure would charge the peer for a relay
	// switchboard itself called off (SPEC-0040 REQ-5 keeps the peer's counters true).
	if betweenAttempts && ctx.Err() != nil {
		w.abandon(r)
		return out
	}
	// 429 is the same answer in HTTP's own words, once the relay's attempts are used up.
	out.Busy = out.Result == ResultBusy || (out.Status != nil && *out.Status == http.StatusTooManyRequests)
	switch {
	case out.Delivered:
		w.opts.Metrics.RelayRelay(OutcomeDelivered)
	case out.Busy:
		w.opts.Metrics.RelayRelay(OutcomeBusy)
	default:
		w.opts.Metrics.RelayRelay(OutcomeFailed)
		w.log.Warn("agent relay failed", "peer", r.PeerID, "todo", r.TodoID, "message", r.MessageID,
			"attempts", out.Attempts, "result", out.Result)
	}
	if w.opts.OnDelivery != nil {
		w.opts.OnDelivery(out)
	}
	return out
}

// send runs one attempt. A missing sender fails the attempt as a network error rather than
// reporting a delivery that never happened.
func send(ctx context.Context, s Sender, r Relay, attempt int) (int, error) {
	if s == nil {
		return 0, ErrRetryable
	}
	return s.Send(ctx, r, attempt)
}

// newMessageID mints the relay's message id: "msg_" and a 26-character ULID, stable across the
// relay's attempts so a peer can dedup.
func newMessageID() string {
	var b [16]byte
	ms := uint64(time.Now().UnixMilli())
	for i := 0; i < 6; i++ {
		b[i] = byte(ms >> (8 * (5 - i)))
	}
	if _, err := crand.Read(b[6:]); err != nil {
		return ""
	}
	n := new(big.Int).SetBytes(b[:])
	out := make([]byte, 26)
	mask := big.NewInt(31)
	for i := 25; i >= 0; i-- {
		out[i] = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"[new(big.Int).And(n, mask).Int64()]
		n.Rsh(n, 5)
	}
	return "msg_" + string(out)
}

// jitter spreads a backoff wait ±20%.
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
}

// sleepCtx waits d or until ctx is done, reporting whether the full wait elapsed.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
