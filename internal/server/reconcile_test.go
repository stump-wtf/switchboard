package server

// Loop-wiring tests for the reconcile pass (ADR-0063, stump.wtf/switchboard#616), against a fake
// pass (no database, no provider): the first pass runs immediately so a restart does not leave
// stranded items unreconciled for a whole interval, ticks keep passing, a Run error is logged
// without killing the loop, a zero interval falls back to the default rather than a busy loop, and
// the loop exits on context cancellation. The pass semantics themselves are covered by
// internal/reconcile.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/config"
	"github.com/stump-wtf/switchboard/internal/reconcile"
)

type fakeReconcilePass struct {
	mu    sync.Mutex
	calls int
	errs  []error // errs[i] returned on call i (nil past the end)
}

func (f *fakeReconcilePass) Run(_ context.Context) (reconcile.Report, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.calls
	f.calls++
	if i < len(f.errs) && f.errs[i] != nil {
		return reconcile.Report{}, f.errs[i]
	}
	return reconcile.Report{DryRun: true}, nil
}

func (f *fakeReconcilePass) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// waitForCalls spins until the fake has run at least n passes, or fails at the deadline.
func waitForCalls(t *testing.T, f *fakeReconcilePass, n int) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for f.count() < n {
		select {
		case <-deadline:
			t.Fatalf("only %d passes in 2s, want %d", f.count(), n)
		default:
			time.Sleep(time.Millisecond)
		}
	}
}

// The immediate first pass plus at least one tick, and cancellation ends the loop.
func TestReconcileLoopTicksAndStops(t *testing.T) {
	f := &fakeReconcilePass{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		reconcileLoop(ctx, f, 10*time.Millisecond, quietLog())
	}()
	waitForCalls(t, f, 3)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not exit on cancellation")
	}
}

// A store or provider error mid-pass is a warning, not a death: the next tick still passes.
func TestReconcileLoopSurvivesErrors(t *testing.T) {
	f := &fakeReconcilePass{errs: []error{errors.New("boom")}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		reconcileLoop(ctx, f, 10*time.Millisecond, quietLog())
	}()
	waitForCalls(t, f, 2)
	cancel()
	<-done
}

// A zero interval is the default, never a busy loop: the first pass runs at once, and no second
// pass runs inside the time a busy loop would have run thousands.
func TestReconcileLoopZeroIntervalIsTheDefault(t *testing.T) {
	f := &fakeReconcilePass{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		reconcileLoop(ctx, f, 0, quietLog())
	}()
	waitForCalls(t, f, 1)
	time.Sleep(50 * time.Millisecond)
	if n := f.count(); n != 1 {
		t.Fatalf("%d passes in 50ms with a zero interval, want only the immediate one (default %s)", n, config.DefaultReconcileInterval)
	}
	cancel()
	<-done
}
