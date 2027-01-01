// Package reconcile is the reconcile pass (#616): a scheduled read of each configured provider's
// recently-updated items, diffed against what intake recorded for the webhook, that re-drives the
// genuinely stranded ones through normal intake — synthesized as forge-shaped deliveries and
// admitted by the same trust gate, the same rules and the same transaction a delivery is — so a
// delivery a producer never sent, or switchboard never took, is recovered rather than lost.
//
// The pass in order, per webhook with a provider address:
//
//   - read: only a webhook whose connection is ready (a credential stored) and whose address is
//     inside the operator's allowlist is read; an awaiting_credential webhook is skipped and said
//     so, so a human can tell "nothing to reconcile" from "nothing configured".
//   - list: the provider's recently-updated issues and pull requests (internal/provider), since
//     now-lookback, newest first.
//   - diff: an item is stranded when the latest event intake recorded about its number is older
//     than the item's update by more than the clock skew — intake never saw that update. Every
//     recorded event counts as seen whatever its disposition: a delivery a rule dropped or the
//     gate quarantined was seen, and re-driving it would only mint the same outcome again.
//   - gate: an item updated less than age-gate ago is left alone. Its delivery is probably still
//     in flight, and re-driving it would double it.
//   - cap and space: at most batch-cap items per webhook per pass, oldest update first, with a
//     pause between writes so a pass never lands a burst on the routing sandbox or a queue.
//   - dry run: by default the pass reports what it would re-drive and writes nothing, so it is
//     safe before any credential exists and an operator can read what it would do first.
//
// The pass mints nothing itself. A re-drive is a delivery to the webhook, so it can mint todos
// only on that webhook's own targets (ADR-0022), it is never verified, and its trust gate reads
// the webhook's stored trusted_actors (ADR-0052 Decision 2); internal/ingest.Redrive enforces all
// three. What the pass owns is the choice of items, and every bound here fails closed: a
// provider read that errors, a listing walk that exceeds its page cap, or an intake window that
// exceeds its row cap makes the webhook unreadable for the pass and drives nothing, because a
// partial answer looks exactly like a list of stranded items.
//
// Governing: stump.wtf/switchboard#616 (part of #587); ADR-0022, ADR-0052, ADR-0063.
package reconcile

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/stump-wtf/switchboard/internal/ingest"
	"github.com/stump-wtf/switchboard/internal/provider"
	"github.com/stump-wtf/switchboard/internal/store"
)

// Defaults for Config, and the walk bounds that are not configuration. The age gate is several
// times a delivery's normal latency; the lookback is a day, past which a stranded item is history
// and a human's to find; the cap and spacing are the reporter's own working numbers.
const (
	DefaultAgeGate     = 15 * time.Minute
	DefaultLookback    = 24 * time.Hour
	DefaultBatchCap    = 5
	DefaultSpacing     = 2 * time.Second
	DefaultClockSkew   = 2 * time.Minute
	DefaultReadTimeout = 10 * time.Second
	DefaultMaxEvents   = 5000

	// maxPages and maxListItems bound one listing walk: a repository whose recent activity
	// exceeds either is unreadable for the pass rather than diffed against a prefix.
	maxPages     = 50
	maxListItems = 10000

	// maxReported bounds the dry-run memory of items already reported, so a process that never
	// applies cannot grow without limit on a permanently stranded repository.
	maxReported = 10000
)

// Config bounds a pass. The zero value is DefaultConfig; every field is a floor or a cap the
// pass enforces itself, never a suggestion.
type Config struct {
	// Apply turns writes on. The default is a dry run: the pass reads, diffs, reports and re-drives
	// nothing.
	Apply bool
	// AgeGate leaves an item alone until its update is at least this old.
	AgeGate time.Duration
	// Lookback lists items updated in the last this long, and bounds the intake read to the same
	// window.
	Lookback time.Duration
	// BatchCap is the most items one pass re-drives per webhook; the rest wait for the next pass.
	BatchCap int
	// Spacing is the pause between two re-driven items.
	Spacing time.Duration
	// ClockSkew is how much older than an item's update the latest recorded delivery may be and
	// still count as having seen it: it absorbs the provider's clock running ahead of
	// switchboard's.
	ClockSkew time.Duration
	// ReadTimeout bounds one provider read.
	ReadTimeout time.Duration
	// MaxEvents is the most events the intake read scans per webhook per pass; a webhook that
	// recorded more since the window opened is unreadable for the pass.
	MaxEvents int
}

// DefaultConfig is the pass's configuration: a dry run.
func DefaultConfig() Config {
	return Config{
		AgeGate: DefaultAgeGate, Lookback: DefaultLookback, BatchCap: DefaultBatchCap,
		Spacing: DefaultSpacing, ClockSkew: DefaultClockSkew, ReadTimeout: DefaultReadTimeout,
		MaxEvents: DefaultMaxEvents,
	}
}

// normalized fills every zero field with its default, and the cap and the spacing whatever they
// are below one: a cap of zero would re-drive nothing, and a negative spacing is no configuration.
func (c Config) normalized() Config {
	d := DefaultConfig()
	if c.AgeGate <= 0 {
		c.AgeGate = d.AgeGate
	}
	if c.Lookback <= 0 {
		c.Lookback = d.Lookback
	}
	if c.BatchCap <= 0 {
		c.BatchCap = d.BatchCap
	}
	if c.Spacing <= 0 {
		c.Spacing = d.Spacing
	}
	if c.ClockSkew <= 0 {
		c.ClockSkew = d.ClockSkew
	}
	if c.ReadTimeout <= 0 {
		c.ReadTimeout = d.ReadTimeout
	}
	if c.MaxEvents <= 0 {
		c.MaxEvents = d.MaxEvents
	}
	return c
}

// Read outcomes for switchboard_reconcile_reads_total, one per webhook per pass.
const (
	ReadRead       = "read"
	ReadSkipped    = "skipped"
	ReadUnreadable = "unreadable"
)

// Item outcomes for switchboard_reconcile_items_total.
const (
	OutcomeStranded = "stranded"
	OutcomeCapped   = "capped"
	OutcomeFailed   = "failed"
)

// Metrics receives the pass's counters. *metrics.Metrics satisfies it. Implementations must be
// cheap, non-blocking, and bound their own label values; the values handed over are the literals
// above and the intake dispositions (routed, dropped, quarantined, faulted).
type Metrics interface {
	// ReconcileRead counts one webhook's place in one pass.
	ReconcileRead(webhookID, outcome string)
	// ReconcileItem counts one item the pass found stranded, left for a later pass, or failed to
	// re-drive.
	ReconcileItem(webhookID, outcome string)
	// ReconcileRedriven counts one item intake recorded from a re-drive, by its disposition.
	ReconcileRedriven(webhookID, disposition string)
}

// Store is what the pass reads. *store.Store satisfies it.
type Store interface {
	ProviderConnectedWebhooks(ctx context.Context) ([]store.Webhook, error)
	ProviderReadConnection(ctx context.Context, webhookID string) (store.ProviderConnection, error)
	RecentIntakeForWebhook(ctx context.Context, webhookID string, since time.Time, maxEvents int) (map[int]time.Time, error)
}

// Redriver admits a synthesis through normal intake. *ingest.Ingest satisfies it.
type Redriver interface {
	Redrive(ctx context.Context, s ingest.Synthesis) (ingest.RedriveOutcome, error)
}

// NewReaderFunc builds the read client for one webhook's provider with the credential in the
// client's transport and nowhere else. NewReader is the one production uses; a test installs one
// that points at its own server.
type NewReaderFunc func(sourceType, baseURL, token string, timeout time.Duration) (provider.Reader, error)

// Pass is one runnable reconcile pass. Run it on a schedule; each Run is one pass over every
// provider-connected webhook, in the caller's context.
type Pass struct {
	store     Store
	redriver  Redriver
	newReader NewReaderFunc
	allowed   []string
	log       *slog.Logger
	metrics   Metrics
	cfg       Config
	now       func() time.Time
	sleep     func(context.Context, time.Duration) error
	reported  *reportedSet
}

// New builds a pass over st and redriver with configuration cfg. allowedOrigins is the operator's
// SWITCHBOARD_PROVIDER_READ_ALLOWED_ORIGINS (config.Config.ProviderReadOrigins); empty admits any
// address, which is the same rule the write of the address applied.
func New(st Store, redriver Redriver, log *slog.Logger, cfg Config, allowedOrigins []string) *Pass {
	if log == nil {
		log = slog.Default()
	}
	return &Pass{
		store:     st,
		redriver:  redriver,
		newReader: NewReader,
		allowed:   allowedOrigins,
		log:       log,
		cfg:       cfg.normalized(),
		now:       time.Now,
		sleep:     sleepContext,
		reported:  newReportedSet(maxReported),
	}
}

// SetMetrics registers the counters; nil clears them, and an unset sink makes every count a no-op.
func (p *Pass) SetMetrics(m Metrics) { p.metrics = m }

// Config is the pass's normalized configuration, for the caller to log at startup.
func (p *Pass) Config() Config { return p.cfg }

// Report is one pass's tally, newest last: what the pass found and what it did about it.
type Report struct {
	// DryRun reports that nothing was written.
	DryRun bool
	// StartedAt is when the pass began, in the pass's clock.
	StartedAt time.Time
	// Webhooks is how many provider-connected webhooks the pass examined.
	Webhooks int
	// Skipped is how many it did not read: awaiting a credential, or outside the allowlist.
	Skipped int
	// Unreadable is how many it could not diff: the provider read failed, or intake recorded more
	// events than the cap since the window opened.
	Unreadable int
	// Stranded is how many items intake never saw — re-driven, or reported in a dry run.
	Stranded int
	// Capped is how many stranded items were left for a later pass.
	Capped int
	// Failed is how many re-drives intake refused or could not record; those items are still
	// stranded, and the next pass tries again.
	Failed int
	// Redriven is how many items intake recorded from this pass.
	Redriven int
}

// Run is one pass. It returns an error only when the pass could not begin (the webhook listing
// failed); everything after that is per-webhook and counted, because one webhook's broken
// provider must not stop the pass from reaching the others.
func (p *Pass) Run(ctx context.Context) (Report, error) {
	rep := Report{DryRun: !p.cfg.Apply, StartedAt: p.now()}
	webhooks, err := p.store.ProviderConnectedWebhooks(ctx)
	if err != nil {
		return rep, fmt.Errorf("reconcile: list provider-connected webhooks: %w", err)
	}
	for _, wh := range webhooks {
		if ctx.Err() != nil {
			break
		}
		rep.Webhooks++
		p.reconcileWebhook(ctx, wh, &rep)
	}
	// Silent when there is nothing to do: a pass that found nothing logs at Debug, and its
	// heartbeat is switchboard_reconcile_reads_total rather than a line every interval.
	tally := []any{"webhooks", rep.Webhooks, "skipped", rep.Skipped,
		"unreadable", rep.Unreadable, "stranded", rep.Stranded, "capped", rep.Capped,
		"redriven", rep.Redriven, "failed", rep.Failed, "dry_run", rep.DryRun,
		"elapsed", p.now().Sub(rep.StartedAt).Round(time.Millisecond)}
	if rep.Stranded+rep.Capped+rep.Failed+rep.Unreadable > 0 {
		p.log.Info("reconcile pass done", tally...)
	} else {
		p.log.Debug("reconcile pass done", tally...)
	}
	return rep, nil
}

// reconcileWebhook is one webhook's place in the pass: read, diff, and either report or re-drive.
func (p *Pass) reconcileWebhook(ctx context.Context, wh store.Webhook, rep *Report) {
	conn, err := p.store.ProviderReadConnection(ctx, wh.ID)
	if err != nil {
		p.log.Error("reconcile: open provider connection", "webhook", wh.ID, "err", err)
		p.countRead(wh.ID, ReadUnreadable)
		rep.Unreadable++
		return
	}
	if conn.State != store.ProviderConnectionReady {
		// Nothing dials a provider without a credential (#615): the webhook's human has more to do.
		p.log.Info("reconcile: webhook awaiting its provider credential; nothing to read",
			"webhook", wh.ID, "state", conn.State)
		p.countRead(wh.ID, ReadSkipped)
		rep.Skipped++
		return
	}
	if err := provider.CheckAllowedBaseURL(conn.BaseURL, p.allowed); err != nil {
		// The address was checked where it was stored; the allowlist can have tightened since.
		p.log.Warn("reconcile: provider address outside the allowed origins; nothing to read",
			"webhook", wh.ID, "err", err)
		p.countRead(wh.ID, ReadSkipped)
		rep.Skipped++
		return
	}
	repo, err := provider.ParseRepoSpec(conn.Repo)
	if err != nil {
		p.log.Error("reconcile: provider repository", "webhook", wh.ID, "err", err)
		p.countRead(wh.ID, ReadUnreadable)
		rep.Unreadable++
		return
	}
	reader, err := p.newReader(wh.SourceType, conn.BaseURL, conn.Token, p.cfg.ReadTimeout)
	if err != nil {
		p.log.Error("reconcile: build provider client", "webhook", wh.ID, "source", wh.SourceType, "err", err)
		p.countRead(wh.ID, ReadUnreadable)
		rep.Unreadable++
		return
	}

	since := rep.StartedAt.Add(-p.cfg.Lookback)
	items, err := p.list(ctx, reader, repo, since)
	if err != nil {
		p.log.Error("reconcile: provider read failed; nothing re-driven", "webhook", wh.ID,
			"repo", repo.String(), "err", err)
		p.countRead(wh.ID, ReadUnreadable)
		rep.Unreadable++
		return
	}
	// The intake read is bounded below by the same window, widened by the clock skew so a delivery
	// recorded just before the window for an item updated just inside it still counts as seen.
	seen, err := p.store.RecentIntakeForWebhook(ctx, wh.ID, since.Add(-p.cfg.ClockSkew), p.cfg.MaxEvents)
	if err != nil {
		// A prefix is not an answer: diffing against one would call seen items stranded.
		p.log.Error("reconcile: intake history unreadable; nothing re-driven", "webhook", wh.ID, "err", err)
		p.countRead(wh.ID, ReadUnreadable)
		rep.Unreadable++
		return
	}
	p.countRead(wh.ID, ReadRead)

	stranded := p.diff(items, seen, rep.StartedAt)
	stranded = p.firstReport(wh.ID, stranded)
	drive, capped := stranded, 0
	if len(drive) > p.cfg.BatchCap {
		drive, capped = drive[:p.cfg.BatchCap], len(drive)-p.cfg.BatchCap
	}
	if capped > 0 {
		p.countItem(wh.ID, OutcomeCapped, capped)
		rep.Capped += capped
		p.log.Warn("reconcile: more stranded items than one pass re-drives; the rest wait for the next pass",
			"webhook", wh.ID, "capped", capped, "cap", p.cfg.BatchCap)
	}
	if len(stranded) == 0 {
		return // silent when there is nothing to do
	}
	// The tally counts what the pass found whether or not it drove it all: a pass cancelled between
	// items still reports the stranding it saw.
	rep.Stranded += len(stranded)
	if rep.DryRun {
		for _, item := range stranded {
			p.countItem(wh.ID, OutcomeStranded, 1)
			p.log.Info("reconcile: would re-drive stranded item (dry run)",
				"webhook", wh.ID, "repo", repo.String(), "item", itemLabel(item), "updated_at", item.UpdatedAt)
		}
		return
	}
	for i, item := range drive {
		if i > 0 {
			if err := p.sleep(ctx, p.cfg.Spacing); err != nil {
				p.log.Warn("reconcile: pass stopped between items", "webhook", wh.ID, "err", err)
				return
			}
		}
		p.redrive(ctx, wh, repo, item, rep)
	}
}

// redrive sends one stranded item through intake and counts what intake did with it.
func (p *Pass) redrive(ctx context.Context, wh store.Webhook, repo provider.Repo, item provider.WorkItem, rep *Report) {
	syn, err := synthesize(wh, repo, item)
	if err != nil {
		p.countItem(wh.ID, OutcomeFailed, 1)
		rep.Failed++
		p.log.Error("reconcile: build synthesis", "webhook", wh.ID, "item", itemLabel(item), "err", err)
		return
	}
	out, err := p.redriver.Redrive(ctx, syn)
	if err != nil {
		p.countItem(wh.ID, OutcomeFailed, 1)
		rep.Failed++
		p.log.Error("reconcile: re-drive failed; the next pass tries again",
			"webhook", wh.ID, "item", itemLabel(item), "err", err)
		return
	}
	if out.Refused {
		p.countItem(wh.ID, OutcomeFailed, 1)
		rep.Failed++
		p.log.Warn("reconcile: re-drive refused; the next pass tries again",
			"webhook", wh.ID, "item", itemLabel(item), "updated_at", item.UpdatedAt)
		return
	}
	p.countItem(wh.ID, OutcomeStranded, 1)
	rep.Redriven++
	p.metricsOrNop().ReconcileRedriven(wh.ID, out.Disposition)
	p.log.Info("reconcile: re-drove stranded item",
		"webhook", wh.ID, "repo", repo.String(), "item", itemLabel(item), "updated_at", item.UpdatedAt,
		"disposition", out.Disposition, "recorded", out.Inserted, "todos", len(out.Todos))
}

// diff returns the listed items whose latest update intake never recorded, oldest first, and
// leaves alone every item too fresh to judge: one updated within the age gate is probably still
// in flight, and one with no number or time says nothing a diff can use.
func (p *Pass) diff(items []provider.WorkItem, seen map[int]time.Time, now time.Time) []provider.WorkItem {
	var out []provider.WorkItem
	for _, item := range items {
		if item.Number <= 0 || item.UpdatedAt.IsZero() {
			continue
		}
		if now.Sub(item.UpdatedAt) < p.cfg.AgeGate {
			continue
		}
		if latest, ok := seen[item.Number]; ok && !latest.Add(p.cfg.ClockSkew).Before(item.UpdatedAt) {
			continue // intake recorded a delivery at or after this update
		}
		out = append(out, item)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].UpdatedAt.Before(out[j].UpdatedAt) })
	return out
}

// firstReport drops the items this process already reported and could not have changed: in a dry
// run nothing is written, so the same stranded items would otherwise be counted and logged by
// every pass until they fall out of the lookback. An applied pass reports every stranded item,
// because a recorded event is what retires the next pass's view of it, and an item still stranded
// after a failed re-drive should be heard again.
func (p *Pass) firstReport(webhookID string, items []provider.WorkItem) []provider.WorkItem {
	if p.cfg.Apply {
		return items
	}
	return p.reported.first(webhookID, items)
}

// list walks the provider's recently-updated listing since, newest first, until it ends, and
// refuses to answer from a prefix: a walk that exceeds the page or item cap is an error, because
// the items it did not reach look exactly like stranded ones.
func (p *Pass) list(ctx context.Context, r provider.Reader, repo provider.Repo, since time.Time) ([]provider.WorkItem, error) {
	var items []provider.WorkItem
	cursor := ""
	for page := 0; page < maxPages; page++ {
		pg, err := r.ListRecentlyUpdated(ctx, repo, since, cursor)
		if err != nil {
			return nil, err
		}
		items = append(items, pg.Items...)
		if len(items) > maxListItems {
			return nil, fmt.Errorf("reconcile: listing %s since %s exceeds %d items", repo, since.UTC().Format(time.RFC3339), maxListItems)
		}
		if pg.NextCursor == "" {
			return items, nil
		}
		cursor = pg.NextCursor
	}
	return nil, fmt.Errorf("reconcile: listing %s since %s exceeds %d pages", repo, since.UTC().Format(time.RFC3339), maxPages)
}

// metricsOrNop is the registered sink or a no-op, so call sites count unconditionally.
func (p *Pass) metricsOrNop() Metrics {
	if p.metrics != nil {
		return p.metrics
	}
	return nopMetrics{}
}

// nopMetrics is the unset sink.
type nopMetrics struct{}

func (nopMetrics) ReconcileRead(string, string)     {}
func (nopMetrics) ReconcileItem(string, string)     {}
func (nopMetrics) ReconcileRedriven(string, string) {}

func (p *Pass) countRead(webhookID, outcome string) {
	p.metricsOrNop().ReconcileRead(webhookID, outcome)
}

// countItem counts n items at once: the capped remainder is counted per item like the rest.
func (p *Pass) countItem(webhookID, outcome string, n int) {
	m := p.metricsOrNop()
	for i := 0; i < n; i++ {
		m.ReconcileItem(webhookID, outcome)
	}
}

func itemLabel(item provider.WorkItem) string {
	return string(item.Kind) + " #" + itoa(item.Number)
}

func itoa(n int) string { return fmt.Sprint(n) }

// sleepContext pauses for d unless ctx ends first.
func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
