package relay

// Re-sending a relay its peer did not take (SPEC-0040 REQ-4). The due time lives on the todo
// (store/relay_defer.go); this is the timer that asks for due ones and puts each through the single
// relay's own path, where the peer, its presence and the claim are all checked again.
//
// Governing: ADR-0060, SPEC-0040 REQ-1, REQ-4.
//
// @joestump 12/29/2026 - Added for stump.wtf/switchboard#704.

import (
	"context"
	"time"

	"github.com/stump-wtf/switchboard/internal/store"
)

const (
	// DefaultDueInterval is how often due re-sends are looked for.
	DefaultDueInterval = 15 * time.Second
	// maxDueRelays bounds one pass; the rest stay due for the next.
	maxDueRelays = 100
)

// runDue relays due todos until ctx is done.
func (t *Trigger) runDue(ctx context.Context) {
	tick := time.NewTicker(t.opts.DueInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			t.relayDue(ctx)
		}
	}
}

// relayDue stages every todo whose re-send is due.
func (t *Trigger) relayDue(ctx context.Context) {
	todos, err := t.opts.Store.DueRelays(ctx, maxDueRelays)
	if err != nil {
		if ctx.Err() == nil {
			t.log.Warn("agent relay: due relays", "err", err)
		}
		return
	}
	for _, td := range todos {
		t.OnTodoReady(td, store.ReadyRequeued)
	}
	if len(todos) > 0 {
		t.log.Info("agent relay re-sending", "todos", len(todos))
	}
}
