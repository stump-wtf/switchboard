package relay

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/lease"
	"github.com/stump-wtf/switchboard/internal/store"
)

// stagedTaskGetter returns one task per call, in order. It is shared by the in-memory reconciler
// tests and the real-store acceptance test.
type stagedTaskGetter struct {
	mu     sync.Mutex
	states []a2a.TaskState
	calls  int
	err    error
}

func (g *stagedTaskGetter) GetTask(_ context.Context, _ Relay, taskID string) (a2a.Task, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	if g.err != nil {
		return a2a.Task{}, g.err
	}
	state := a2a.TaskStateWorking
	if g.calls-1 < len(g.states) {
		state = g.states[g.calls-1]
	}
	return a2a.Task{ID: taskID, Status: a2a.TaskStatus{State: state}}, nil
}

func (g *stagedTaskGetter) callCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.calls
}

type reconcileFakeStore struct {
	claims       []store.Todo
	peer         store.RelayPeer
	heartbeatErr error
	fenced       []store.Todo
	frames       []store.RelayFrame
	ttls         []time.Duration
	reaped       []store.Todo
}

func (f *reconcileFakeStore) ExpiredRelayClaims(context.Context, string, int) ([]store.Todo, error) {
	return append([]store.Todo(nil), f.claims...), nil
}

func (f *reconcileFakeStore) HeartbeatRelayClaim(_ context.Context, expected store.Todo, ttl time.Duration) (store.Todo, error) {
	if f.heartbeatErr != nil {
		return store.Todo{}, f.heartbeatErr
	}
	next := expected
	when := time.Now().Add(ttl)
	next.LeaseExpiresAt = &when
	f.fenced = append(f.fenced, next)
	return next, nil
}

func (f *reconcileFakeStore) RelayPeer(context.Context, string) (store.RelayPeer, error) {
	return f.peer, nil
}

func (f *reconcileFakeStore) ApplyRelayFrameForClaim(_ context.Context, _ store.Todo, frame store.RelayFrame, ttl time.Duration) (store.RelayFrameResult, error) {
	f.frames = append(f.frames, frame)
	f.ttls = append(f.ttls, ttl)
	return store.RelayFrameResult{}, nil
}

func (f *reconcileFakeStore) ReapRelayClaim(_ context.Context, expected store.Todo) (bool, error) {
	f.reaped = append(f.reaped, expected)
	return true, nil
}

func reconcileClaim() store.Todo {
	claimed := time.Now().Add(-time.Minute)
	expires := time.Now().Add(-time.Second)
	return store.Todo{
		ID: "todo-1", EndpointID: "endpoint-1", Queue: "inbox", State: "claimed",
		Owner: RelayClaimant, Attempt: 1, A2ATaskID: "task-1", ClaimedAt: &claimed, LeaseExpiresAt: &expires,
	}
}

func TestReconcileExpiredHeartbeatsAnActiveSilentTask(t *testing.T) {
	st := &reconcileFakeStore{claims: []store.Todo{reconcileClaim()}}
	getter := &stagedTaskGetter{states: []a2a.TaskState{a2a.TaskState("TASK_STATE_WORKING")}}
	if err := ReconcileExpired(context.Background(), st, getter); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(st.fenced) != 1 || len(st.frames) != 1 || len(st.reaped) != 0 {
		t.Fatalf("fenced=%d frames=%d reaped=%d, want one fence and frame, no reap", len(st.fenced), len(st.frames), len(st.reaped))
	}
	if st.frames[0].State != string(a2a.TaskStateWorking) || st.frames[0].TaskID != "task-1" {
		t.Fatalf("frame = %+v", st.frames[0])
	}
	if st.ttls[0] != lease.DefaultTTL {
		t.Fatalf("heartbeat ttl = %v, want %v", st.ttls[0], lease.DefaultTTL)
	}
}

func TestReconcileExpiredAppliesTerminalTask(t *testing.T) {
	st := &reconcileFakeStore{claims: []store.Todo{reconcileClaim()}}
	getter := &stagedTaskGetter{states: []a2a.TaskState{a2a.TaskStateCompleted}}
	if err := ReconcileExpired(context.Background(), st, getter); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(st.frames) != 1 || st.frames[0].State != string(a2a.TaskStateCompleted) || st.ttls[0] != 0 || len(st.reaped) != 0 {
		t.Fatalf("frames=%+v ttls=%v reaped=%d", st.frames, st.ttls, len(st.reaped))
	}
}

func TestReconcileExpiredDefersFailedProbe(t *testing.T) {
	st := &reconcileFakeStore{claims: []store.Todo{reconcileClaim()}}
	getter := &stagedTaskGetter{err: errors.New("peer unavailable")}
	if err := ReconcileExpired(context.Background(), st, getter); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(st.fenced) != 2 || len(st.frames) != 0 || len(st.reaped) != 0 {
		t.Fatalf("failed probe: fenced=%d frames=%d reaped=%d, want the initial fence and a retry lease", len(st.fenced), len(st.frames), len(st.reaped))
	}
	if st.fenced[1].LeaseExpiresAt == nil || !st.fenced[1].LeaseExpiresAt.After(*st.fenced[0].LeaseExpiresAt) {
		t.Fatalf("retry claim = %+v, want a later retry lease", st.fenced[1])
	}
}

func TestReconcileExpiredReapsAgedClaimAfterFailedProbe(t *testing.T) {
	claim := reconcileClaim()
	claimed := time.Now().Add(-lease.MaxTTL - time.Minute)
	claim.ClaimedAt = &claimed
	st := &reconcileFakeStore{claims: []store.Todo{claim}}
	getter := &stagedTaskGetter{err: errors.New("peer unavailable")}
	if err := ReconcileExpired(context.Background(), st, getter); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(st.fenced) != 1 || len(st.frames) != 0 || len(st.reaped) != 1 {
		t.Fatalf("aged failed probe: fenced=%d frames=%d reaped=%d, want one exact reap", len(st.fenced), len(st.frames), len(st.reaped))
	}
	if st.reaped[0].ID != "todo-1" || st.reaped[0].LeaseExpiresAt == nil ||
		!st.reaped[0].LeaseExpiresAt.After(*st.claims[0].LeaseExpiresAt) {
		t.Fatalf("reaped claim = %+v, want the fenced probe snapshot", st.reaped[0])
	}
}

func TestReconcileExpiredLeavesTimeoutForAnotherPass(t *testing.T) {
	st := &reconcileFakeStore{claims: []store.Todo{reconcileClaim()}}
	getter := &stagedTaskGetter{err: ErrTimeout}
	if err := ReconcileExpired(context.Background(), st, getter); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(st.fenced) != 2 || len(st.frames) != 0 || len(st.reaped) != 0 {
		t.Fatalf("timeout: fenced=%d frames=%d reaped=%d, want a retry lease without a reap", len(st.fenced), len(st.frames), len(st.reaped))
	}
}

func TestReconcileExpiredLeavesUnknownStateForAnotherPass(t *testing.T) {
	st := &reconcileFakeStore{claims: []store.Todo{reconcileClaim()}}
	getter := &stagedTaskGetter{states: []a2a.TaskState{a2a.TaskState("future-state")}}
	if err := ReconcileExpired(context.Background(), st, getter); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(st.fenced) != 2 || len(st.frames) != 0 || len(st.reaped) != 0 {
		t.Fatalf("unknown state: fenced=%d frames=%d reaped=%d, want a retry lease and neither frame nor reap", len(st.fenced), len(st.frames), len(st.reaped))
	}
}

func TestReconcileExpiredDoesNotProbeWhenFenceLoses(t *testing.T) {
	st := &reconcileFakeStore{claims: []store.Todo{reconcileClaim()}, heartbeatErr: store.ErrConflict}
	getter := &stagedTaskGetter{}
	if err := ReconcileExpired(context.Background(), st, getter); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if getter.callCount() != 0 || len(st.frames) != 0 {
		t.Fatalf("lost fence still probed: calls=%d frames=%d", getter.callCount(), len(st.frames))
	}
}
