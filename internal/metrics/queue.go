package metrics

// Queue liveness collector
//
// switchboard_queue_todos{queue,state} and switchboard_queue_oldest_pending_seconds{queue,endpoint}
// are the mandatory pair: together they make "work is waiting and nothing holds it" a series an
// alert can read. They are computed at scrape time from one aggregate read of the store, never
// maintained inline — an inline gauge drifts the first time a transition path forgets to adjust it,
// and a permanently wrong graph that looks plausible is worse than none (design.md "Shape").
//
// Every known queue reports all four states, zeros included, because the alert condition is
// literally claimed == 0 and PromQL reads a zero far more cleanly than an absent series. Queue
// labels pass through the shared, sticky queue limiter, so a queue reads the same here as on the
// lifecycle counters; queues past the cap are summed into queue="__other__", whose oldest-pending
// age is the maximum across the queues folded into it (REQ-5).
//
// The oldest-pending family also carries `endpoint`: the owning agent's name. A queue name is a
// global namespace (SPEC-0003), so more than one endpoint can hold a queue called `reviews` or
// `inbox`; an age keyed by queue alone cannot say whose stall it is, and a watcher reading it
// either restarts the wrong worker or refuses while the stall ages. Each series is that endpoint's
// own oldest pending todo on that queue, enumerated for every (queue, endpoint) pair the store
// knows, zeros included, so the label answers instead of being reconstructed. The endpoint label is
// bounded by the same kind of limiter as queue (past the cap it reads __other__).
//
// The read runs under a deadline shorter than any sane scrape interval. On error or timeout the
// collector emits NEITHER family — no zeros, no cached values — and increments
// switchboard_metrics_collection_errors_total{collector="queue"}, so a broken collector is itself
// visible instead of flattening the graph to the exact reading this surface exists to prevent
// (REQ-6).
//
// The same read also yields switchboard_quarantine_oldest_seconds (SPEC-0026 REQ-11): the age of the
// oldest held delivery, taken from the reserved quarantine queue's row before label limiting, so it
// can never fold into __other__. It is unlabeled, reports 0 when nothing is held, and shares the
// collector's all-or-nothing rule. Nothing claims from quarantine, so the liveness alert would fire
// on it forever; the documented alerts exclude queue="quarantine" and read this gauge instead.
//
// Governing: SPEC-0023 REQ-2 "Queue liveness — the mandatory pair", REQ-5 "Cardinality", REQ-6
// "Honest absence"; design.md "Shape", "Zero-value series", "Cardinality control"; ADR-0028.
// SPEC-0026 REQ-11 "Metrics"; ADR-0031.
//
// @joestump-agent 09/21/2026 - Added for issue #273 (SPEC-0023 story 2).
// @joestump-agent 09/25/2026 - switchboard_quarantine_oldest_seconds, for #392.

import (
	"context"
	"sort"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/stump-wtf/switchboard/internal/store"
)

// DefaultQueueStatsTimeout bounds one scrape's queue-liveness read. It sits well under the 15–60s
// scrape intervals design.md assumes, so a slow database costs one omitted reading, not a pile of
// overlapping scrapes.
const DefaultQueueStatsTimeout = 5 * time.Second

// queueCollectorName is the collector label the queue-liveness collector reports failures under.
const queueCollectorName = "queue"

// queueStates is the state label domain REQ-2 enumerates, in exposition order. The A2A states the
// todos table also admits are deliberately absent. `blocked` joins them (issue #583): a held todo is
// neither pending work nor failed work, and collapsing it into either is the confusion the hold exists
// to end.
var queueStates = [...]string{"pending", "claimed", "done", "failed", "blocked"}

// QueueStatsSource is the one read the collector needs. *store.Store satisfies it; tests fake it.
type QueueStatsSource interface {
	// QueueStats returns a zero-filled row per known queue. It must honour ctx's deadline.
	QueueStats(ctx context.Context) ([]store.QueueStat, error)
	// QueueOwnerOldest returns a zero-filled row per (queue, owning agent) pair. It must honour
	// ctx's deadline.
	QueueOwnerOldest(ctx context.Context) ([]store.QueueOwnerOldest, error)
}

// QueueOption configures RegisterQueueStats.
type QueueOption func(*queueCollector)

// WithQueueStatsTimeout overrides DefaultQueueStatsTimeout. Non-positive values keep the default.
func WithQueueStatsTimeout(d time.Duration) QueueOption {
	return func(c *queueCollector) {
		if d > 0 {
			c.timeout = d
		}
	}
}

// RegisterQueueStats registers the queue-liveness collector over src on the dedicated registry and
// pre-creates its collection-error series at zero, so an increase() alert over it has a baseline
// from the first scrape. Call it once per *Metrics: a second call panics on the duplicate
// descriptors, like any MustRegister. A nil receiver or nil src is a no-op.
func (m *Metrics) RegisterQueueStats(src QueueStatsSource, opts ...QueueOption) {
	if m == nil || src == nil {
		return
	}
	c := &queueCollector{
		src:     src,
		m:       m,
		timeout: DefaultQueueStatsTimeout,
		todos: prometheus.NewDesc("switchboard_queue_todos",
			"Todos on each known queue by state (pending|claimed|done|failed), computed at scrape time; every known queue reports every state, zeros included.",
			[]string{"queue", "state"}, nil),
		oldest: prometheus.NewDesc("switchboard_queue_oldest_pending_seconds",
			"Age in seconds of the oldest pending todo on each known queue, by the owning endpoint (agent name), computed at scrape time; 0 when none is pending.",
			[]string{"queue", "endpoint"}, nil),
		quarantineOldest: prometheus.NewDesc("switchboard_quarantine_oldest_seconds",
			"Age in seconds of the oldest delivery waiting in quarantine, computed at scrape time; 0 when nothing is held.",
			nil, nil),
	}
	for _, opt := range opts {
		opt(c)
	}
	m.InitCollectionErrors(queueCollectorName)
	m.reg.MustRegister(c)
}

// queueCollector is the scrape-time prometheus.Collector behind the REQ-2 gauges. It holds no
// mutable state, so concurrent scrapes are safe; the shared queue limiter is itself concurrency-safe.
type queueCollector struct {
	src     QueueStatsSource
	m       *Metrics
	timeout time.Duration
	todos   *prometheus.Desc
	oldest  *prometheus.Desc
	// quarantineOldest is SPEC-0026 REQ-11's unlabeled age gauge.
	quarantineOldest *prometheus.Desc
}

// Describe implements prometheus.Collector. Both families are described up front so the registry
// checks every emitted series against them.
func (c *queueCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.todos
	ch <- c.oldest
	ch <- c.quarantineOldest
}

// Collect implements prometheus.Collector: one bounded read, then either every series or none.
func (c *queueCollector) Collect(ch chan<- prometheus.Metric) {
	// Collect carries no context, so the deadline is rooted here.
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	stats, err := c.src.QueueStats(ctx)
	if err == nil {
		// A source that ignores its deadline and answers late has still overrun the scrape budget;
		// treat it as the timeout it is rather than serving a reading the scraper may have dropped.
		err = ctx.Err()
	}
	var owners []store.QueueOwnerOldest
	if err == nil {
		owners, err = c.src.QueueOwnerOldest(ctx)
	}
	if err == nil {
		err = ctx.Err()
	}
	var out []prometheus.Metric
	if err == nil {
		out, err = c.build(stats, owners)
	}
	if err != nil {
		// All or nothing: out is only sent once every series built, so a failure never leaves a
		// partial family that reads as a subset of queues sitting at zero. The registry gathers
		// collectors concurrently, so this increment shows on this scrape or, at the latest, the next.
		c.m.CollectionError(queueCollectorName)
		if c.m.log != nil {
			c.m.log.Warn("metrics: queue liveness collector failed; gauges omitted", "err", err)
		}
		return
	}
	for _, metric := range out {
		ch <- metric
	}
}

// queueAgg accumulates one label value's reading: a single queue, or every queue folded into
// Other. counts is indexed like queueStates.
type queueAgg struct {
	counts [len(queueStates)]int64
	oldest float64
}

// build folds stats onto their limited labels and renders every series. Each label value appears
// exactly once per family however many queues map onto it, so the registry never sees two series
// with identical label sets. The oldest-pending family is keyed by (queue, endpoint): queues past
// the cap and endpoints past the cap fold into __other__ and keep the maximum age within each fold.
func (c *queueCollector) build(stats []store.QueueStat, owners []store.QueueOwnerOldest) ([]prometheus.Metric, error) {
	byLabel := make(map[string]*queueAgg, len(stats))
	order := make([]string, 0, len(stats))
	var quarantineOldest float64
	for _, s := range stats {
		if s.Queue == store.QueueQuarantine {
			quarantineOldest = s.OldestPendingSeconds
		}
		label := c.m.QueueLabel(s.Queue)
		a, ok := byLabel[label]
		if !ok {
			a = &queueAgg{}
			byLabel[label] = a
			order = append(order, label)
		}
		for i, n := range [len(queueStates)]int64{s.Pending, s.Claimed, s.Done, s.Failed, s.Blocked} { // queueStates order
			a.counts[i] += n
		}
	}
	// Owner series: queue label -> endpoint label -> oldest age, each folded bucket keeping the
	// maximum of the values that mapped into it.
	oldestBy := make(map[string]map[string]float64)
	for _, o := range owners {
		q := c.m.QueueLabel(o.Queue)
		e := c.m.EndpointLabel(o.Endpoint)
		byEP, ok := oldestBy[q]
		if !ok {
			byEP = make(map[string]float64)
			oldestBy[q] = byEP
		}
		byEP[e] = max(byEP[e], o.OldestPendingSeconds)
	}
	out := make([]prometheus.Metric, 0, len(order)*(len(queueStates)+1)+1)
	held, err := prometheus.NewConstMetric(c.quarantineOldest, prometheus.GaugeValue, quarantineOldest)
	if err != nil {
		return nil, err
	}
	out = append(out, held)
	for _, label := range order {
		a := byLabel[label]
		for i, state := range queueStates {
			metric, err := prometheus.NewConstMetric(c.todos, prometheus.GaugeValue, float64(a.counts[i]), label, state)
			if err != nil {
				return nil, err
			}
			out = append(out, metric)
		}
		for _, endpoint := range sortedKeys(oldestBy[label]) {
			metric, err := prometheus.NewConstMetric(c.oldest, prometheus.GaugeValue, oldestBy[label][endpoint], label, endpoint)
			if err != nil {
				return nil, err
			}
			out = append(out, metric)
		}
	}
	return out, nil
}

// sortedKeys returns m's keys in lexical order so an exposition is deterministic scrape to scrape.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
