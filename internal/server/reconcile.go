package server

// The Reconcile Pass
//
// Switchboard's intake is push-only: a delivery a producer never sent, or sent while switchboard
// refused it, leaves a gap no queue state can show. Every interval this loop runs the reconcile pass
// (internal/reconcile, #616): for each webhook with a provider connection it reads the provider's
// recently-updated issues and pull requests, diffs them against what intake recorded for that
// webhook, and re-drives the genuinely stranded ones through normal intake — the same trust gate,
// the same rules, the same transaction a delivery gets — so a missed delivery is recovered rather
// than lost.
//
// It runs in the same context-managed shape as the reaper, the retention pruner and the dependency
// recheck: one pass at startup, then a tick per interval, exit on shutdown, errors logged and
// survived. Until the operator sets SWITCHBOARD_RECONCILE_APPLY the pass is a dry run that reports
// what it would re-drive and writes nothing, so the loop is safe to start before any credential
// exists. Each instance runs its own pass; a re-drive is idempotent on the item and its update time,
// so two instances finding the same stranded item record it once.
//
// Governing: stump.wtf/switchboard#616; ADR-0022, ADR-0052, ADR-0063.

import (
	"context"
	"log/slog"
	"time"

	"github.com/stump-wtf/switchboard/internal/config"
	"github.com/stump-wtf/switchboard/internal/reconcile"
)

// reconcilePass is the loop's whole dependence on the pass, so the wiring is testable without a
// database or a provider to dial (mirrors dependencyRechecker and pruneStore). *reconcile.Pass
// satisfies it.
type reconcilePass interface {
	Run(ctx context.Context) (reconcile.Report, error)
}

// reconcileLoop runs one pass and then ticks. The first pass runs immediately: a restart should not
// leave a stranded item unreconciled for a whole interval, since the instance may have been down
// while deliveries went missing. The pass logs its own per-item lines and its own tally, so the loop
// adds only the line for a pass that could not begin.
func reconcileLoop(ctx context.Context, p reconcilePass, interval time.Duration, log *slog.Logger) {
	if interval <= 0 {
		interval = config.DefaultReconcileInterval
	}
	pass := func() {
		if _, err := p.Run(ctx); err != nil {
			if ctx.Err() != nil {
				return // shutdown cancelled the in-flight pass; not a failure worth logging
			}
			log.Warn("reconcile pass failed", "err", err)
		}
	}
	pass()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pass()
		}
	}
}
