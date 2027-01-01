package relay

// Reconcile an expired relay claim with the task the peer says it owns. Push callbacks remain the
// normal completion path; this is the bounded fallback for a peer that accepted a task and then
// went quiet. A short probe lease fences the claim before the network read, so the ordinary reaper
// cannot requeue it while the answer is in flight. An uncertain answer receives a bounded retry lease;
// only a claim at the maximum lease age falls back to the exact ordinary lease transition. The
// production ordinary sweep skips relay A2A claims so it cannot win that race between listing and
// querying.

import (
	"context"
	"errors"
	"time"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/lease"
	"github.com/stump-wtf/switchboard/internal/store"
)

const (
	relayReconcileLimit  = 32
	relayReconcileProbe  = 15 * time.Second
	relayReconcileRetry  = 15 * time.Minute
	relayReconcileBudget = 10 * time.Second
)

// ReconcileStore is the store surface used by the fallback. *store.Store satisfies it.
type ReconcileStore interface {
	ExpiredRelayClaims(ctx context.Context, owner string, limit int) ([]store.Todo, error)
	HeartbeatRelayClaim(ctx context.Context, expected store.Todo, ttl time.Duration) (store.Todo, error)
	RelayPeer(ctx context.Context, endpointID string) (store.RelayPeer, error)
	ApplyRelayFrameForClaim(ctx context.Context, expected store.Todo, f store.RelayFrame, ttl time.Duration) (store.RelayFrameResult, error)
	ReapRelayClaim(ctx context.Context, expected store.Todo) (bool, error)
}

// ReconcileExpired asks each expired, relay-owned A2A task what state it is in. A peer error is not
// mistaken for either completion or liveness: the exact fenced claim is deferred for a later query,
// with a bounded fallback to the ordinary lease transition once the claim is old. Store failures and
// claim races are distinguished from that fallback.
func ReconcileExpired(ctx context.Context, st ReconcileStore, getter TaskGetter) error {
	if st == nil || getter == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, relayReconcileBudget)
	defer cancel()

	claims, err := st.ExpiredRelayClaims(ctx, RelayClaimant, relayReconcileLimit)
	if err != nil {
		return err
	}
	// Fence the whole batch before doing any network I/O. Otherwise an expired claim later in the
	// batch could be reaped by another instance while this instance is still probing an earlier one.
	fenced := make([]store.Todo, 0, len(claims))
	for _, claim := range claims {
		next, err := st.HeartbeatRelayClaim(ctx, claim, relayReconcileProbe)
		if errors.Is(err, store.ErrConflict) {
			// A callback, a newer attempt, or another reconciler owns the next transition.
			continue
		}
		if err != nil {
			return err
		}
		fenced = append(fenced, next)
	}

	for _, claim := range fenced {
		if ctx.Err() != nil {
			return nil
		}
		peer, err := st.RelayPeer(ctx, claim.EndpointID)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, store.ErrNotFound) {
				if err := reapUnusableRelayClaim(ctx, st, claim); err != nil {
					return err
				}
				continue
			}
			// A store failure says nothing about the peer's task. Leave the fenced claim for the
			// next pass rather than requeuing it on an infrastructure error.
			return err
		}
		r := Relay{
			PeerID: peer.AgentID, EndpointID: claim.EndpointID, TodoID: claim.ID,
			Queue: claim.Queue, URL: peer.URL, MessageID: newMessageID(),
			ProtocolVersion: peer.ProtocolVersion, Tenant: peer.Tenant,
		}
		task, err := getter.GetTask(ctx, r, claim.A2ATaskID)
		if err != nil || task.ID != claim.A2ATaskID {
			if ctx.Err() != nil {
				return nil
			}
			// A timeout, transport failure, or malformed answer says nothing about the task. Defer
			// the exact fenced claim instead of requeueing a peer that is merely slow. The helper
			// retains a bounded dead-peer fallback after the claim's maximum age.
			if err := retryOrReapRelayClaim(ctx, st, claim); err != nil {
				return err
			}
			continue
		}
		state := a2a.NormalizeTaskState(task.Status.State)
		if state == a2a.TaskStateUnknown {
			// An unfamiliar state is not evidence that the peer died or finished. Defer the exact
			// fence rather than risking a duplicate relay.
			if err := retryOrReapRelayClaim(ctx, st, claim); err != nil {
				return err
			}
			continue
		}
		task.Status.State = state
		frame := storeFrame(a2a.Frame{
			Kind: "task", TaskID: task.ID, State: state,
			Message: task.Status.Message, Artifacts: task.Artifacts,
		})
		var ttl time.Duration
		if state == a2a.TaskStateSubmitted || state == a2a.TaskStateWorking {
			ttl = lease.TTL(0, peer.DefaultLeaseTTLSeconds)
		}
		if _, err := st.ApplyRelayFrameForClaim(ctx, claim, frame, ttl); err != nil {
			if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
				continue
			}
			return err
		}
	}
	return nil
}

// retryOrReapRelayClaim defers an uncertain task query without allowing the ordinary reaper or a
// direct claim to take over the row. A claim that has already reached the lease package's maximum
// age gets the ordinary exact-claim fallback; before then, a fresh retry lease bounds how often a
// slow or temporarily unavailable peer is queried. A lost fence belongs to a callback or newer
// attempt and is not an error.
func retryOrReapRelayClaim(ctx context.Context, st ReconcileStore, claim store.Todo) error {
	if claim.ClaimedAt != nil && time.Since(*claim.ClaimedAt) >= lease.MaxTTL {
		return reapUnusableRelayClaim(ctx, st, claim)
	}
	_, err := st.HeartbeatRelayClaim(ctx, claim, relayReconcileRetry)
	if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// reapUnusableRelayClaim retains the ordinary dead-peer recovery path without leaving a window in
// which the ordinary sweep can reap an unqueried claim. A lost fence is simply another owner winning
// the transition; it is not an error for this reconciler.
func reapUnusableRelayClaim(ctx context.Context, st ReconcileStore, claim store.Todo) error {
	_, err := st.ReapRelayClaim(ctx, claim)
	if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}
