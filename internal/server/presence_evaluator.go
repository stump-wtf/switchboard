package server

// The presence evaluator as it runs on an instance (SPEC-0022 REQ "Clock-In Digest", issue #466).
//
// presence.Evaluate is pure: given the stored rows and a clock it claims the transitions that are
// due. This file is when it runs —
//
//   - on a ticker, at least every presence.MinEvaluateInterval, so a shift start or an override
//     expiry that nobody triggered is still detected;
//   - at once, on every instance, after any presence write: each write notifies endpoint_presence
//     with the endpoint id, and every instance's listener answers it by evaluating that endpoint.
//
// Several instances therefore evaluate the same endpoint at the same moment, which is the point:
// the claim is a conditional row update, exactly one of them wins, and only the winner acts here.
// An evaluation already running for an endpoint is not started again; a write that lands during it is
// kept and evaluated once it finishes (evaluateOneBy).
//
// Every claimed transition is logged with the endpoint slug, old and new presence and who changed
// it (SPEC-0022 REQ "Presence Error Handling and Audit"). A return is handed to onIn, which
// delivers this instance's digest; an instance hearing the transition's broadcast does the same,
// so the claimant and its neighbours each send at most one.

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/relay"
	"github.com/stump-wtf/switchboard/internal/store"
)

// presenceEvaluator runs the transition evaluator on one instance.
type presenceEvaluator struct {
	store presence.TransitionStore
	log   *slog.Logger
	// onIn receives each transition this instance claimed whose endpoint came back in.
	onIn func(presence.Transition)

	mu      sync.Mutex
	rushing map[string]bool   // endpoints with an evaluation in flight
	pending map[string]string // endpoints written to mid-evaluation: the latest notification's actor
}

func newPresenceEvaluator(st presence.TransitionStore, log *slog.Logger, onIn func(presence.Transition)) *presenceEvaluator {
	return &presenceEvaluator{store: st, log: log, onIn: onIn, rushing: map[string]bool{}, pending: map[string]string{}}
}

// setOnIn replaces what a claimed return is handed to, under the evaluator's mutex so a change
// never races an announce in flight. The server sets it once at wiring; a test that starts its
// process before it has the relay to hand it uses it after.
func (e *presenceEvaluator) setOnIn(onIn func(presence.Transition)) {
	e.mu.Lock()
	e.onIn = onIn
	e.mu.Unlock()
}

// sweep is one periodic pass: every candidate endpoint, once.
func (e *presenceEvaluator) sweep(ctx context.Context) {
	claimed, err := presence.EvaluateAll(ctx, e.store, time.Now())
	if err != nil {
		e.log.Warn("presence evaluator", "err", err)
		return
	}
	e.announce(claimed)
}

// evaluateOne is the immediate evaluation after a presence write named endpointID. It never
// queues behind another evaluation of the same endpoint and never blocks the listener.
func (e *presenceEvaluator) evaluateOne(endpointID string) {
	e.evaluateOneBy(endpointID, "")
}

// evaluateOneBy is evaluateOne for a write whose notification named its actor, so the transition
// is recorded against them when the write cleared an override or a shift.
//
// A write that lands while an evaluation of the same endpoint is in flight is kept, not dropped
// (issue #675): the in-flight evaluation may already have read the row before that write, so the
// endpoint is evaluated once more when it finishes, against the latest write's actor. Several
// writes in one evaluation's flight coalesce into that one further evaluation. Each endpoint has
// its own goroutine, at most one, and it ends with its last evaluation: nothing outlives a sweep's
// worth of work after the last write.
func (e *presenceEvaluator) evaluateOneBy(endpointID, actor string) {
	e.mu.Lock()
	if e.rushing[endpointID] {
		e.pending[endpointID] = actor
		e.mu.Unlock()
		return
	}
	e.rushing[endpointID] = true
	e.mu.Unlock()
	go func() {
		for {
			ctx, cancel := context.WithTimeout(context.Background(), presenceEvaluateTimeout)
			claimed, err := presence.EvaluateEndpointBy(ctx, e.store, time.Now(), endpointID, actor)
			cancel()
			if err != nil {
				e.log.Warn("presence evaluator", "endpoint_id", endpointID, "err", err)
			} else {
				e.announce(claimed)
			}
			e.mu.Lock()
			next, again := e.pending[endpointID]
			if again {
				delete(e.pending, endpointID)
			} else {
				delete(e.rushing, endpointID)
			}
			e.mu.Unlock()
			if !again {
				return
			}
			actor = next
		}
	}()
}

// announce logs each transition this instance claimed and hands a return to the digest. The line
// is the presence audit trail (SPEC-0022 REQ "Presence Error Handling and Audit"): the endpoint,
// the old and new EFFECTIVE presence (not the override columns), who or what changed it, when
// that answer next changes, and — for a return — the digest reason. Exactly one instance writes it
// for a change, the claimant, and nothing in it carries a credential.
func (e *presenceEvaluator) announce(claimed []presence.Transition) {
	for _, t := range claimed {
		e.log.Info("endpoint presence changed", "slug", t.Slug, "endpoint_id", t.EndpointID,
			"from", t.From, "to", t.To, "source", t.ChangedBy, "until", untilString(t.Until), "reason", t.Reason)
		if t.To == presence.In {
			e.mu.Lock()
			onIn := e.onIn
			e.mu.Unlock()
			if onIn != nil {
				onIn(t)
			}
		}
	}
}

// untilString renders a transition's `until` for the log: RFC 3339 in UTC, or "never" when
// nothing stored ends the answer.
func untilString(u *time.Time) string {
	if u == nil {
		return "never"
	}
	return u.UTC().Format(time.RFC3339)
}

// presenceEvaluateTimeout bounds one evaluation, including the digest the claimant sends.
const presenceEvaluateTimeout = 30 * time.Second

// onReturn is the evaluator's onIn: for a return THIS instance claimed, this instance's clock-in
// digest, and the agent relay's re-fire of the peer endpoint's held todos (SPEC-0040 REQ-6, one
// relay per todo). The digest's and the re-fire's are both decided by this same claim, so neither
// can happen twice for one transition. The digest runs inline, as before; the re-fire lists its
// todos off the evaluator's goroutine under its own bound, so a slow store never holds the next
// evaluation of any endpoint. A nil relay (nothing can be relayed on this deployment) re-fires
// nothing, exactly as it sends no single relay.
func onReturn(ctx context.Context, mcph presenceHandler, rt *relay.Trigger) func(presence.Transition) {
	return func(t presence.Transition) {
		mcph.DeliverDigest(t)
		if rt != nil { // a typed nil: nothing can be relayed on this deployment
			bctx, cancel := context.WithTimeout(ctx, presenceEvaluateTimeout)
			go func() {
				defer cancel()
				rt.RelayBacklog(bctx, t)
			}()
		}
	}
}

// runPresenceEvaluator is the periodic loop: one pass per interval until ctx ends.
// Governing: SPEC-0022 REQ "Clock-In Digest" (a periodic evaluation at least every 30 seconds).
func runPresenceEvaluator(ctx context.Context, e *presenceEvaluator, interval time.Duration) {
	e.sweep(ctx) // once at startup: an override may have ended while this instance was down
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			sctx, cancel := context.WithTimeout(ctx, presenceEvaluateTimeout)
			e.sweep(sctx)
			cancel()
		}
	}
}

// onPresenceNotification is what an instance does with one payload on endpoint_presence.
//
// A presence write, on this or any instance, is "<id>|write|<actor>" or — a write with no writer
// to name, or one from an instance on an older build — the bare endpoint id. It refreshes the inputs
// (the doorbell hold, SPEC-0022 REQ-5), then evaluate that endpoint now.
//
// "<id>|<to>|<changed_at>|<reason>" (store.PresenceTransitionPayload) is a claimed
// transition's broadcast, sent by the claimant alone: refresh, and on a return deliver this
// instance's digest for it. The claimant hears its own broadcast too, after delivering on
// claiming; the handler keeps that to one digest.
func onPresenceNotification(ctx context.Context, payload string, mcph presenceHandler, e *presenceEvaluator) {
	if id, actor, ok := store.PresenceWriteActor(payload); ok {
		// A write whose payload names its writer: a cleared override is attributed to them.
		mcph.RefreshPresence(ctx, id)
		e.evaluateOneBy(id, actor)
		return
	}
	endpointID, transition, ok := store.ParsePresenceTransitionPayload(payload)
	if !ok {
		return // not a payload this version wrote: nothing to act on
	}
	mcph.RefreshPresence(ctx, endpointID)
	if transition == nil {
		e.evaluateOne(endpointID)
		return
	}
	if transition.To == presence.In {
		mcph.DeliverDigest(*transition)
	}
}

// presenceHandler is the MCP handler's surface the presence channel drives.
type presenceHandler interface {
	RefreshPresence(ctx context.Context, endpointIDs ...string)
	DeliverDigest(t presence.Transition)
}
