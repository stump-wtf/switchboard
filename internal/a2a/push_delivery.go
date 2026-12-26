// Governing: ADR-0021 (A2A task-delegation transport), SPEC-0019 REQ "Authenticated, Retried
// Delivery", REQ "Delivery Deduplication", REQ "Error Handling Standards", REQ "Concurrency
// Safety".
//
// The outbound delivery engine: on every committed todo transition for a task with an active
// PushNotificationConfig, POST the A2A StreamResponse-shaped projection of the task to the
// config's url — applying the configured authentication, echoing the caller's token — from an
// async worker pool distinct from the commit path, so a slow receiver never stalls a transition.
//
//   - Trigger: the store's committed-transition hook (store.SetTodoTransitionHook — the single
//     slot the web SSE hub rides), composed at the wiring point so one fire feeds both consumers
//     and there is no second transition-detection path. The hook never blocks: a full queue
//     sheds the transition, counted and logged.
//   - Match: the task's push configs are read per transition; every config becomes its own
//     delivery job on a second bounded queue, so one config's retries never delay a sibling's
//     first attempt. The config is re-read before every attempt, so a delete stops the next one.
//   - Dial: the url is re-validated by the SSRF guard immediately before every attempt (the
//     DNS-rebinding defense), and the connection goes to an address from that same resolution
//     (no second lookup), with TLS verified against the URL's host, no proxy and no redirects:
//     a 3xx from the target is a delivery failure, not followed. A host that does not resolve
//     (a resolver outage) is retried; an address-policy refusal fails closed without connecting.
//   - Retry: bounded exponential backoff — one second doubling to a thirty-second cap, jittered
//     ±20% — up to a configurable attempt cap; 408, 429, 5xx and a redirect retry, every other
//     non-2xx ends the delivery. After the cap the failure is recorded, not dropped.
//   - Dedup: every attempt of one transition carries the task's monotonically increasing
//     sequence number, stable across the transition's retries, so a receiver that saw the
//     original can discard the duplicate. At-least-once, not exactly-once.
//
// Nothing is persisted: a restart loses in-flight deliveries and nothing else.
//
// Governing: SPEC-0019 design.md "Delivery triggers off the same commit hook as everything
// else", "At-least-once delivery with a sequence number, not exactly-once", "No automatic
// redirect following on delivery".

package a2a

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stump-wtf/switchboard/internal/buildinfo"
	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/store"
)

// Fixed delivery constants, overridable through PushDispatcherOptions. The queue size, worker
// count, attempt budget, attempt timeout and per-host rate are the operator's knobs; the backoff
// schedule is the house one (the notify hook's and the relay's twin), computed when the options
// carry no fixed schedule.
const (
	// DefaultPushQueueSize is the capacity of each of the dispatcher's two bounded queues.
	DefaultPushQueueSize = 1024
	// DefaultPushWorkers is how many push deliveries one instance runs at once.
	DefaultPushWorkers = 8
	// DefaultPushAttemptTimeout bounds one attempt: connection, TLS and response headers.
	DefaultPushAttemptTimeout = 5 * time.Second
	// DefaultPushMaxAttempts is the attempt budget of one delivery.
	DefaultPushMaxAttempts = 5
	// DefaultPushRatePerMinute is the per-destination-host outbound rate: notifications a minute
	// per host, bursting to the same number, so a busy producer cannot turn switchboard into an
	// amplifier against a third-party target (SPEC-0019 "Rate Limiting").
	DefaultPushRatePerMinute = 120
	// pushMaxResponseRead is how much of a receiver's response is read before it is discarded.
	pushMaxResponseRead = 64 << 10
	// pushBackoffCap is the ceiling of the computed exponential backoff.
	pushBackoffCap = 30 * time.Second
	// pushSeqPruneIdle is how long a task may sit without a transition before its sequence entry
	// is pruned, and pushSeqPruneLen the map size that triggers a prune sweep.
	pushSeqPruneIdle = 30 * time.Minute
	pushSeqPruneLen  = 4096
)

// PushDeliveryOutcome label values of switchboard_a2a_push_deliveries_total.
const (
	PushOutcomeDelivered = "delivered"
	PushOutcomeFailed    = "failed"
	PushOutcomeDropped   = "dropped"
)

// Push attempt results, the bounded label set of switchboard_a2a_push_attempts_total — the same
// set the notify hook's and the relay's attempts carry, so one dashboard reads all three.
const (
	PushResult2xx          = "2xx"
	PushResult3xx          = "3xx"
	PushResult4xx          = "4xx"
	PushResult5xx          = "5xx"
	PushResultTimeout      = "timeout"
	PushResultNetwork      = "network"
	PushResultTLS          = "tls"
	PushResultRejectedSSRF = "rejected_ssrf"
)

// Sentinel errors classify a failed attempt (SPEC-0019 REQ "Error Handling Standards"). A Sender-
// level failure wraps one of them; deliver maps any other error to a retryable network failure.
var (
	// ErrPushRejectedSSRF: the target's address failed the SSRF guard. Nothing was dialled, and
	// this is never retried.
	ErrPushRejectedSSRF = errors.New("a2a push: target rejected by the ssrf guard")
	// ErrPushRedirect: the receiver answered with a redirect. It is not followed: its Location
	// has not been SSRF-validated.
	ErrPushRedirect = errors.New("a2a push: receiver answered with a redirect")
	// ErrPushTimeout: the attempt did not finish inside its per-attempt deadline.
	ErrPushTimeout = errors.New("a2a push: attempt timed out")
	// ErrPushRetryable: a failure the bounded backoff retries.
	ErrPushRetryable = errors.New("a2a push: attempt failed; retryable")
	// ErrPushPermanent: a failure the bounded backoff does not retry.
	ErrPushPermanent = errors.New("a2a push: attempt failed; not retryable")
)

// PushDispatchStore is the slice of the store the push dispatcher needs; *store.Store satisfies
// it. ListPushConfigs is the dispatch read — every config of the task becomes one delivery job —
// and GetPushConfig is the per-attempt reload that lets a delete stop the next attempt.
type PushDispatchStore interface {
	ListPushConfigs(ctx context.Context, taskID string) ([]store.PushConfig, error)
	GetPushConfig(ctx context.Context, id, taskID string) (store.PushConfig, error)
}

// PushMetrics is the counter seam; *metrics.Metrics satisfies it and is nil-safe.
type PushMetrics interface {
	PushDelivery(outcome string)
	PushAttempt(result string)
}

type nopPushMetrics struct{}

func (nopPushMetrics) PushDelivery(string) {}
func (nopPushMetrics) PushAttempt(string)  {}

// PushDelivery is the outcome of one config's delivery for one transition, after all its
// attempts.
type PushDelivery struct {
	ConfigID  string
	TaskID    string
	Delivered bool
	Attempts  int
	Status    *int   // the last HTTP status, nil when the attempt failed before a response
	Result    string // the last attempt's result (PushResult*)
	Err       error  // the last attempt's classified error; nil when delivered
}

// PushDispatcherOptions configure a PushDispatcher. Store and Validator are required; the rest
// default to the house values and exist so tests can run fast.
type PushDispatcherOptions struct {
	Store     PushDispatchStore
	Validator *push.Validator
	Log       *slog.Logger
	// QueueSize is the capacity of each bounded queue.
	QueueSize int
	// Workers is how many deliveries run at once.
	Workers int
	// AttemptTimeout bounds one attempt.
	AttemptTimeout time.Duration
	// MaxAttempts is the attempt budget: the bounded exponential backoff retries until it is
	// reached, then the delivery ends with its last attempt's result recorded.
	MaxAttempts int
	// Backoff lists the wait before each retry after the first; empty is the computed schedule
	// (one second doubling to a thirty-second cap).
	Backoff []time.Duration
	// RatePerMinute bounds outbound attempts per destination host.
	RatePerMinute int
	// TLSConfig, when set, is cloned for every dial (tests add a RootCAs pool). ServerName is
	// always overwritten with the URL's host.
	TLSConfig *tls.Config
	// Metrics receives the counters; nil counts nothing.
	Metrics PushMetrics
	// OnDrop observes a delivery shed before any attempt: "queue_full", "rate_limited" or
	// "stopped".
	OnDrop func(reason string)
	// OnDelivery observes every finished delivery, after its outcome is counted. It must not
	// block.
	OnDelivery func(PushDelivery)
}

// pushNotice is one committed todo transition waiting for its push configs to be read: the unit
// the dispatch worker runs. The whole todo rides, because the Task projection is built from it.
type pushNotice struct {
	verb string
	todo store.Todo
}

// pushJob is one config's delivery for one transition: the unit a delivery worker runs, retries
// included. seq is the task's sequence number for this transition, stable across every attempt.
type pushJob struct {
	notice pushNotice
	seq    uint64
	cfg    store.PushConfig
}

// PushDispatcher owns the two bounded queues and their workers: transitions waiting to be matched
// against their task's push configs, and (transition, config) deliveries waiting to be sent.
type PushDispatcher struct {
	opts       PushDispatcherOptions
	log        *slog.Logger
	queue      chan pushNotice
	deliveries chan pushJob
	seq        taskSeqBook
	limiter    *pushHostLimiter
	dropped    atomic.Int64
	started    atomic.Bool
	// exited is set, under enqueueMu, once Run has returned; Enqueue holds the read side so a
	// transition can never land in a queue nobody will drain.
	enqueueMu sync.RWMutex
	exited    bool
	// running is closed once Run has returned: every worker has exited and the dispatcher refuses
	// further Enqueue. A caller that starts Run on a lifecycle context waits on it at shutdown,
	// the way the relay trigger's Stop joins its worker, so an in-flight attempt finishes its
	// teardown before the process goes.
	running chan struct{}
}

// NewPushDispatcher builds a dispatcher; Run starts it.
func NewPushDispatcher(o PushDispatcherOptions) *PushDispatcher {
	if o.QueueSize <= 0 {
		o.QueueSize = DefaultPushQueueSize
	}
	if o.Workers <= 0 {
		o.Workers = DefaultPushWorkers
	}
	if o.AttemptTimeout <= 0 {
		o.AttemptTimeout = DefaultPushAttemptTimeout
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = DefaultPushMaxAttempts
	}
	if o.RatePerMinute <= 0 {
		o.RatePerMinute = DefaultPushRatePerMinute
	}
	if o.Metrics == nil {
		o.Metrics = nopPushMetrics{}
	}
	log := o.Log
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &PushDispatcher{
		opts:       o,
		log:        log,
		queue:      make(chan pushNotice, o.QueueSize),
		deliveries: make(chan pushJob, o.QueueSize),
		limiter:    newPushHostLimiter(o.RatePerMinute),
		running:    make(chan struct{}),
	}
}

// Dropped reports how many deliveries were shed before any attempt.
func (d *PushDispatcher) Dropped() int64 { return d.dropped.Load() }

// Stopped returns a channel that is closed once Run has returned: every worker has exited and the
// dispatcher refuses further Enqueue. Waiting on it at shutdown lets an in-flight attempt finish
// its teardown before the process goes, the way the relay trigger's Stop joins its worker.
func (d *PushDispatcher) Stopped() <-chan struct{} { return d.running }

// Enqueue hands one committed todo transition to the workers. It never blocks and never fails
// the caller: it runs on the store's commit path. A full queue — or a dispatcher that has stopped
// — sheds the transition: counted and logged with the task id only, never the URL.
func (d *PushDispatcher) Enqueue(verb string, t store.Todo) {
	d.enqueueMu.RLock()
	defer d.enqueueMu.RUnlock()
	if d.exited {
		d.drop("stopped", "task", t.ID)
		return
	}
	select {
	case d.queue <- pushNotice{verb: verb, todo: t}:
	default:
		d.drop("queue_full", "task", t.ID)
	}
}

// drop counts a delivery shed before any attempt and logs it. Attrs name task and config ids
// only, never a URL.
func (d *PushDispatcher) drop(reason string, attrs ...any) {
	d.dropped.Add(1)
	d.opts.Metrics.PushDelivery(PushOutcomeDropped)
	if d.opts.OnDrop != nil {
		d.opts.OnDrop(reason)
	}
	d.log.Warn("a2a push delivery dropped", append([]any{"reason", reason}, attrs...)...)
}

// Run starts the workers and blocks until ctx is done and every worker has returned, then
// refuses further Enqueue. Cancelling ctx aborts in-flight attempts through their context and
// ends any pending backoff wait, so shutdown is bounded by one attempt's teardown. Run may be
// called once. Governing: SPEC-0019 REQ "Concurrency Safety" (explicit worker lifecycle).
func (d *PushDispatcher) Run(ctx context.Context) {
	if !d.started.CompareAndSwap(false, true) {
		return
	}
	defer close(d.running)
	var wg sync.WaitGroup
	for i := 0; i < d.opts.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case n := <-d.queue:
					d.dispatch(ctx, n)
				case j := <-d.deliveries:
					d.deliver(ctx, j)
				}
			}
		}()
	}
	wg.Wait()
	// Nothing is delivering any more, so whatever is left in the queues will never be attempted.
	// Under the write side of enqueueMu, so no transition can slip in behind the shutdown.
	d.enqueueMu.Lock()
	d.exited = true
	d.enqueueMu.Unlock()
}

// dispatch reads one transition's push configs and queues one delivery job per config, so each
// config's attempts and retries run independently of its siblings'. The sequence number is minted
// here, once per transition, and rides every attempt of every config's delivery.
func (d *PushDispatcher) dispatch(ctx context.Context, n pushNotice) {
	seq := d.seq.next(n.todo.ID)
	configs, err := d.opts.Store.ListPushConfigs(ctx, n.todo.ID)
	if err != nil {
		d.log.Warn("a2a push dispatch: list configs", "task", n.todo.ID,
			"err", fmt.Errorf("dispatch %s: %w", n.todo.ID, err))
		return
	}
	for _, cfg := range configs {
		if !d.limiter.allow(pushHostKey(cfg.URL, cfg.ID), time.Now()) {
			d.drop("rate_limited", "config", cfg.ID, "task", n.todo.ID)
			continue
		}
		select {
		case d.deliveries <- pushJob{notice: n, seq: seq, cfg: cfg}:
		default:
			d.drop("queue_full", "config", cfg.ID, "task", n.todo.ID)
		}
	}
}

// deliver runs one config's delivery for one transition: its attempts, retries included. A
// shutdown mid-delivery abandons it: no attempt is sent after ctx is done.
func (d *PushDispatcher) deliver(ctx context.Context, j pushJob) {
	n := j.notice
	out := PushDelivery{ConfigID: j.cfg.ID, TaskID: n.todo.ID}
	// betweenAttempts is set when an attempt failed with a retry pending: the delivery has NOT
	// failed, it was about to try again.
	betweenAttempts := false
	// stopped names why the loop ended before a retry it would otherwise have made (a config
	// delete or a failed reload). Once an attempt has been sent, stopping early still finishes the
	// delivery with the last attempt's result, so it gets exactly one outcome too.
	stopped := ""
	var body []byte
	for attempt := 1; attempt <= d.opts.MaxAttempts && ctx.Err() == nil; attempt++ {
		betweenAttempts = false
		if attempt > 1 && !sleepCtx(ctx, jitter(pushBackoff(d.opts.Backoff, attempt))) {
			return // shutting down: abandon mid-delivery (nothing is persisted)
		}
		// The config is re-read before every attempt, so a delete stops the next one.
		cfg, err := d.opts.Store.GetPushConfig(ctx, j.cfg.ID, n.todo.ID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				stopped = "config deleted"
			} else {
				d.log.Warn("a2a push: config reload", "config", j.cfg.ID, "task", n.todo.ID,
					"attempt", attempt, "err", fmt.Errorf("config %s reload: %w", j.cfg.ID, err))
				stopped = "config reload failed"
			}
			break
		}
		if body == nil {
			if body, err = pushBody(n.verb, n.todo); err != nil {
				d.log.Error("a2a push: body", "config", j.cfg.ID, "task", n.todo.ID, "err", err)
				return
			}
		}
		start := time.Now()
		attemptCtx, cancel := context.WithTimeout(ctx, d.opts.AttemptTimeout)
		status, result, aerr := d.attempt(attemptCtx, cfg, body, j.seq)
		cancel()
		if aerr != nil && ctx.Err() != nil {
			return // cut off at shutdown: not a receiver failure, nothing to count
		}
		out.Attempts, out.Status, out.Result, out.Err = attempt, status, result, aerr
		d.opts.Metrics.PushAttempt(result)
		// One line per attempt: ids, attempt number, outcome and the attempt's duration. The
		// error text is left out on purpose: transport errors quote the request URL.
		attrs := []any{
			"config", j.cfg.ID, "task", n.todo.ID, "attempt", attempt,
			"result", result, "duration_ms", time.Since(start).Milliseconds(),
		}
		if aerr == nil {
			out.Delivered = true
			d.log.Info("a2a push attempt", attrs...)
			break
		}
		d.log.Warn("a2a push attempt", attrs...)
		betweenAttempts = errors.Is(aerr, ErrPushRetryable) || errors.Is(aerr, ErrPushTimeout) || errors.Is(aerr, ErrPushRedirect)
		if !betweenAttempts {
			break
		}
	}
	if out.Attempts == 0 {
		return // stopped before anything was sent: no attempt, so no outcome
	}
	// A shutdown that lands between two attempts ends the delivery with no outcome, whatever the
	// loop condition saw: the retry is the delivery's, and counting the attempt as its failure
	// would charge the receiver for a delivery switchboard itself called off.
	if betweenAttempts && ctx.Err() != nil {
		return
	}
	if out.Delivered {
		d.opts.Metrics.PushDelivery(PushOutcomeDelivered)
	} else {
		d.opts.Metrics.PushDelivery(PushOutcomeFailed)
		// The exhausted-retry failure is recorded, not dropped (SPEC-0019): this line is the
		// record — config id, task id, attempt count, result and reason.
		attrs := []any{
			"config", j.cfg.ID, "task", n.todo.ID,
			"attempts", out.Attempts, "result", out.Result,
		}
		if stopped != "" {
			attrs = append(attrs, "stopped", stopped)
		}
		d.log.Warn("a2a push delivery failed", append(attrs, "err", fmt.Errorf("config %s: %w", j.cfg.ID, out.Err))...)
	}
	if d.opts.OnDelivery != nil {
		d.opts.OnDelivery(out)
	}
}

// attempt sends one POST. It returns the HTTP status (nil without a response), the result label,
// and nil or a classified error.
func (d *PushDispatcher) attempt(ctx context.Context, cfg store.PushConfig, body []byte, seq uint64) (*int, string, error) {
	if d.opts.Validator == nil {
		return nil, PushResultNetwork, fmt.Errorf("%w: no validator configured", ErrPushPermanent)
	}
	// The SSRF guard re-validates the url on every attempt: a host that rebound to a disallowed
	// address since registration fails this attempt closed, without connecting.
	target, err := d.opts.Validator.Resolve(ctx, cfg.URL)
	if err != nil {
		return classifyPushValidateErr(ctx, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.URL.String(), bytes.NewReader(body))
	if err != nil {
		return nil, PushResultNetwork, fmt.Errorf("%w: build request", ErrPushPermanent)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "switchboard/"+buildinfo.Get().Version)
	// The per-task sequence number rides every attempt of the transition, stable across retries,
	// so a receiver can discard a duplicate of an ambiguous failure (SPEC-0019 REQ "Delivery
	// Deduplication").
	req.Header.Set("X-Switchboard-Sequence", strconv.FormatUint(seq, 10))
	if cfg.Token != nil && *cfg.Token != "" {
		req.Header.Set("X-Switchboard-Token", *cfg.Token)
	}
	if err := applyPushAuth(req.Header, cfg.Authentication); err != nil {
		return nil, PushResultNetwork, fmt.Errorf("%w: authentication descriptor: %w", ErrPushPermanent, err)
	}
	client := &http.Client{
		// A redirect is a delivery failure, not followed: its Location has not been
		// SSRF-validated (SPEC-0019 "Redirect Validation").
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     d.pinnedTransport(target),
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, PushResultNetwork, err
		}
		return classifyPushNetErr(ctx, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, pushMaxResponseRead))
	_ = resp.Body.Close()
	status := resp.StatusCode
	switch {
	case status >= 200 && status < 300:
		return &status, PushResult2xx, nil
	case status >= 300 && status < 400:
		return &status, PushResult3xx, fmt.Errorf("%w: status %d", ErrPushRedirect, status)
	case status == http.StatusRequestTimeout || status == http.StatusTooManyRequests:
		return &status, PushResult4xx, fmt.Errorf("%w: status %d", ErrPushRetryable, status)
	case status >= 500:
		return &status, PushResult5xx, fmt.Errorf("%w: status %d", ErrPushRetryable, status)
	default:
		return &status, PushResult4xx, fmt.Errorf("%w: status %d", ErrPushPermanent, status)
	}
}

// applyPushAuth applies the config's authentication descriptor to the outbound request headers.
// The descriptor is the caller-supplied JSON the registration stored, in either accepted shape:
// the A2A AuthenticationInfo object ({scheme, credentials}) or the house peer-auth object
// ({scheme, header, secret}) — the secret is read from "secret" first, else "credentials". The
// schemes: none (no header), bearer (Authorization: Bearer), api_key (the named header,
// defaulting to X-API-Key), and any other IANA-registered scheme, which rides Authorization as
// "<scheme> <secret>" (scheme names are case-insensitive per RFC 9110). An absent descriptor is
// not an error: the call simply goes out unauthenticated.
func applyPushAuth(h http.Header, raw []byte) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var d struct {
		Scheme      string `json:"scheme"`
		Header      string `json:"header"`
		Secret      string `json:"secret"`
		Credentials string `json:"credentials"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return fmt.Errorf("%w: descriptor is not a JSON object", ErrInvalidPeerAuth)
	}
	secret := strings.TrimSpace(d.Secret)
	if secret == "" {
		secret = strings.TrimSpace(d.Credentials)
	}
	scheme := strings.ToLower(strings.TrimSpace(d.Scheme))
	switch scheme {
	case "", PeerAuthNone:
		if secret != "" {
			return fmt.Errorf("%w: scheme none carries no secret", ErrInvalidPeerAuth)
		}
		return nil
	case PeerAuthBearer:
		if secret == "" {
			return fmt.Errorf("%w: bearer descriptor requires a secret with no line breaks", ErrInvalidPeerAuth)
		}
		h.Set("Authorization", "Bearer "+secret)
		return nil
	case PeerAuthAPIKey:
		header := strings.TrimSpace(d.Header)
		if header == "" {
			header = DefaultPeerAPIKeyHeader
		}
		if !validHeaderName(header) {
			return fmt.Errorf("%w: header name is not a valid http header name", ErrInvalidPeerAuth)
		}
		h.Set(header, secret)
		return nil
	default:
		if secret == "" {
			return fmt.Errorf("%w: %s descriptor requires a secret with no line breaks", ErrInvalidPeerAuth, scheme)
		}
		h.Set("Authorization", strings.TrimSpace(d.Scheme)+" "+secret)
		return nil
	}
}

// pushBody projects one committed transition into the A2A StreamResponse shape a webhook
// receiver expects: the full Task for a creation or a completion — a completion carries its
// result as the Task's artifact — and the status-update event for every other transition. There
// are no separate artifact-update events: a todo carries its whole result at completion, so the
// completion Task is the artifact delivery.
func pushBody(verb string, t store.Todo) ([]byte, error) {
	task := TaskFromTodo(t)
	switch verb {
	case "created", "done":
		return json.Marshal(task)
	default:
		event := TaskStatusUpdateEvent{
			Kind:      "status-update",
			TaskID:    task.ID,
			ContextID: task.ContextID,
			Status:    task.Status,
			Final:     isTerminalTaskState(task.Status.State),
		}
		return json.Marshal(event)
	}
}

// isTerminalTaskState reports whether the projected state ends the task's lifecycle, which is
// what the status-update event's final flag marks.
func isTerminalTaskState(s TaskState) bool {
	switch s {
	case TaskStateCompleted, TaskStateFailed, TaskStateCanceled, TaskStateRejected:
		return true
	default:
		return false
	}
}

// taskSeqBook mints the per-task delivery sequence numbers: one monotonic counter per task id,
// safe for concurrent use — the mutex serializes the read-modify-write, so two transitions for
// one task committing in rapid succession get strictly increasing, never colliding numbers
// (SPEC-0019 REQ "Concurrency Safety"). The book is bounded by construction: once it holds more
// than pushSeqPruneLen tasks, entries idle past pushSeqPruneIdle are pruned on use, so a
// long-running instance's map tracks busy tasks only. A task idle long enough to be pruned
// restarts its count at one when it next transitions.
type taskSeqBook struct {
	mu        sync.Mutex
	seqs      map[string]taskSeqEntry
	lastPrune time.Time
}

type taskSeqEntry struct {
	seq  uint64
	seen time.Time
}

// next returns the task's next sequence number: one for a task's first transition, then strictly
// increasing for every transition after it.
func (b *taskSeqBook) next(taskID string) uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now()
	if b.seqs == nil {
		b.seqs = map[string]taskSeqEntry{}
	}
	if len(b.seqs) > pushSeqPruneLen && now.Sub(b.lastPrune) >= time.Minute {
		b.lastPrune = now
		for k, v := range b.seqs {
			if now.Sub(v.seen) > pushSeqPruneIdle {
				delete(b.seqs, k)
			}
		}
	}
	e := b.seqs[taskID]
	e.seq++
	e.seen = now
	b.seqs[taskID] = e
	return e.seq
}

// pushHostLimiter is a per-destination-host token bucket: RatePerMinute attempts a minute,
// bursting to the same number, so switchboard cannot be turned into a request amplifier against
// a third-party target (SPEC-0019 "Rate Limiting"). Every config pointing at the same host
// shares one bucket.
type pushHostLimiter struct {
	mu      sync.Mutex
	perSec  float64
	burst   float64
	buckets map[string]*pushHostBucket
}

type pushHostBucket struct {
	tokens float64
	last   time.Time
}

func newPushHostLimiter(perMinute int) *pushHostLimiter {
	return &pushHostLimiter{perSec: float64(perMinute) / 60, burst: float64(perMinute), buckets: map[string]*pushHostBucket{}}
}

func (l *pushHostLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[key]
	if b == nil {
		b = &pushHostBucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	}
	b.tokens = min(l.burst, b.tokens+now.Sub(b.last).Seconds()*l.perSec)
	b.last = now
	// A full, idle bucket carries no state worth keeping; prune them so the map tracks busy hosts.
	if len(l.buckets) > 4096 {
		for k, v := range l.buckets {
			if now.Sub(v.last) > 2*time.Minute {
				delete(l.buckets, k)
			}
		}
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// pushHostKey is the rate-limit bucket key for one config's target: its host (with port when the
// URL names one), so every config pointing at the same destination shares one bucket. An
// unparseable URL falls back to the config id — the bucket still bounds it.
func pushHostKey(rawURL, configID string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		return u.Host
	}
	return configID
}

// pushBackoff returns the wait before the given (1-based) attempt: the fixed schedule when the
// options carry one, else exponential from one second, doubling per attempt, capped at
// pushBackoffCap.
func pushBackoff(schedule []time.Duration, attempt int) time.Duration {
	if len(schedule) > 0 {
		return schedule[min(attempt-2, len(schedule)-1)]
	}
	if attempt <= 2 {
		return time.Second
	}
	d := time.Second << (attempt - 2)
	if d > pushBackoffCap {
		d = pushBackoffCap
	}
	return d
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

// classifyPushValidateErr maps a per-attempt SSRF-guard failure. A host that did not resolve (a
// resolver outage, SERVFAIL, NXDOMAIN, or the lookup hitting the attempt deadline) is a network
// error or a timeout, which retries; nothing was dialled either way, so no connection is ever
// opened on an unknown answer. Only an address-policy rejection (a disallowed or rebound
// address, a bad scheme or URL) is rejected_ssrf, and that is never retried.
func classifyPushValidateErr(ctx context.Context, err error) (*int, string, error) {
	if !errors.Is(err, push.ErrResolve) {
		return nil, PushResultRejectedSSRF, fmt.Errorf("%w: %w", ErrPushRejectedSSRF, err)
	}
	var dnsErr *net.DNSError
	if errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded ||
		(errors.As(err, &dnsErr) && dnsErr.IsTimeout) {
		return nil, PushResultTimeout, fmt.Errorf("%w: resolving the webhook host", ErrPushTimeout)
	}
	return nil, PushResultNetwork, fmt.Errorf("%w: resolving the webhook host", ErrPushRetryable)
}

// classifyPushNetErr maps a transport error to a result label and a sentinel. The message is the
// class only: net/http errors quote the request URL.
func classifyPushNetErr(ctx context.Context, err error) (*int, string, error) {
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded ||
		(errors.As(err, &netErr) && netErr.Timeout()):
		return nil, PushResultTimeout, fmt.Errorf("%w", ErrPushTimeout)
	case isTLSError(err):
		return nil, PushResultTLS, fmt.Errorf("%w: tls", ErrPushRetryable)
	default:
		return nil, PushResultNetwork, fmt.Errorf("%w: network", ErrPushRetryable)
	}
}

// isTLSError reports a failed handshake or certificate check.
func isTLSError(err error) bool {
	var (
		verr  *tls.CertificateVerificationError
		rherr tls.RecordHeaderError
		alert tls.AlertError
		uaerr x509.UnknownAuthorityError
		hnerr x509.HostnameError
		cierr x509.CertificateInvalidError
		ech   *tls.ECHRejectionError
	)
	return errors.As(err, &verr) || errors.As(err, &rherr) || errors.As(err, &alert) ||
		errors.As(err, &uaerr) || errors.As(err, &hnerr) || errors.As(err, &cierr) ||
		errors.As(err, &ech)
}

// pinnedTransport dials only the addresses the validator just approved, never re-resolving the
// host, verifies TLS against the URL's host, uses no proxy and keeps no connection.
func (d *PushDispatcher) pinnedTransport(target push.Target) *http.Transport {
	var tlsCfg *tls.Config
	if d.opts.TLSConfig != nil {
		tlsCfg = d.opts.TLSConfig.Clone()
	} else {
		tlsCfg = &tls.Config{}
	}
	tlsCfg.ServerName = target.Host
	if tlsCfg.MinVersion < tls.VersionTLS12 {
		tlsCfg.MinVersion = tls.VersionTLS12
	}
	ips, port := target.IPs, target.Port
	return &http.Transport{
		Proxy: nil, // an environment proxy would resolve the host itself and unpin the dial
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var dialer net.Dialer
			var lastErr error
			for _, ip := range ips {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			if lastErr == nil {
				lastErr = errors.New("no validated address to dial")
			}
			return nil, lastErr
		},
		TLSClientConfig:        tlsCfg,
		DisableKeepAlives:      true,
		ForceAttemptHTTP2:      true,
		TLSHandshakeTimeout:    d.opts.AttemptTimeout,
		ResponseHeaderTimeout:  d.opts.AttemptTimeout,
		MaxResponseHeaderBytes: pushMaxResponseRead,
	}
}
