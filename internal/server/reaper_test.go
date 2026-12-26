package server

// Reaper loop-wiring tests for endpoint credential-lifetime enforcement, against a fake store (no
// database): every tick sweeps expired endpoints, each flipped endpoint's live MCP sessions are
// closed through the closeSessions seam (the same CloseEndpointSessions path a web-UI revoke
// rings), a store error is logged without killing the loop, and the loop exits on context
// cancellation. The UPDATE semantics themselves (state flip, revoked_at, idempotency) are covered
// by the DB-backed tests in internal/store/endpoint_expiry_test.go.
// Governing: SPEC-0016 REQ "Credential Lifetime" (scenario "Expiry enforcement"), ADR-0019,
// SPEC-0007 revocation semantics reused.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/store"
)

// fakeReapStore scripts ExpireEndpoints results per call and records everything; the todo-lease
// verbs are inert so these tests bind only to the expiry wiring.
type fakeReapStore struct {
	mu         sync.Mutex
	calls      int
	expired    [][]string     // expired[i] returned on call i (nil past the end)
	ring       [][]store.Todo // ring[i] returned by RingUnclaimed on call i
	attached   [][]string     // attached[i] is the receiver set RingUnclaimed saw on call i
	errs       []error        // errs[i] returned on call i (nil past the end)
	stallCalls int            // NudgeStalledQueues calls
	stallErrs  []error        // stallErrs[i] returned by NudgeStalledQueues on call i
}

func (f *fakeReapStore) ReapExpired(ctx context.Context) (int64, error)       { return 0, nil }
func (f *fakeReapStore) RequeueDueRetries(ctx context.Context) (int64, error) { return 0, nil }

// NudgeStalledQueues records how often the tick asked, so a test can tell "rides every tick" from
// "ran once and stopped". The store fires the wake itself, so there is nothing for the loop to
// publish and nothing to script beyond an error. Governing: ADR-0045.
func (f *fakeReapStore) NudgeStalledQueues(_ context.Context) ([]store.Todo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.stallCalls
	f.stallCalls++
	if i < len(f.stallErrs) && f.stallErrs[i] != nil {
		return nil, f.stallErrs[i]
	}
	return nil, nil
}

func (f *fakeReapStore) stallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stallCalls
}

// rung is what the heartbeat sweep hands back for re-publishing, scripted per call. The receiver set
// it was called with is recorded: the sweep must charge only rows whose endpoint has a session
// attached to this instance (SPEC-0011 REQ "Doorbell Heartbeat").
func (f *fakeReapStore) RingUnclaimed(_ context.Context, attached []string) ([]store.Todo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attached = append(f.attached, append([]string(nil), attached...))
	if len(f.ring) == 0 {
		return nil, nil
	}
	out := f.ring[0]
	f.ring = f.ring[1:]
	return out, nil
}

// receiverSets is what each sweep was told could hear it, oldest call first.
func (f *fakeReapStore) receiverSets() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, 0, len(f.attached))
	for _, set := range f.attached {
		out = append(out, append([]string(nil), set...))
	}
	return out
}

func (f *fakeReapStore) ExpireEndpoints(ctx context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := f.calls
	f.calls++
	if i < len(f.errs) && f.errs[i] != nil {
		return nil, f.errs[i]
	}
	if i < len(f.expired) {
		return f.expired[i], nil
	}
	return nil, nil
}

func (f *fakeReapStore) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// closeRecorder captures the endpoint ids the reaper asked to tear sessions down for.
type closeRecorder struct {
	mu  sync.Mutex
	ids []string
}

func (c *closeRecorder) close(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ids = append(c.ids, id)
}

func (c *closeRecorder) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.ids...)
}

// startReaper runs reaper in a goroutine and returns a channel closed when it exits.
func startReaper(ctx context.Context, st reapStore, log *slog.Logger, closeSessions func(string), ringFn func(store.Todo), receivers func() []string, interval time.Duration) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		reaper(ctx, st, log, closeSessions, ringFn, receivers, interval)
	}()
	return done
}

// TestReaperClosesSessionsForExpiredEndpoints: ids returned by the expiry sweep are each handed to
// closeSessions — expiry tears down live sessions through the same path as a revoke — and the loop
// keeps ticking afterwards, then exits promptly on cancellation.
func TestReaperClosesSessionsForExpiredEndpoints(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := &fakeReapStore{expired: [][]string{{"ep-1", "ep-2"}}}
	rec := &closeRecorder{}
	log := slog.New(slog.NewTextHandler(&syncBuffer{}, nil))

	done := startReaper(ctx, fake, log, rec.close, nil, nil, 2*time.Millisecond)
	waitFor(t, func() bool { return len(rec.snapshot()) >= 2 }, "reaper never closed sessions for the expired endpoints")
	waitFor(t, func() bool { return fake.count() >= 3 }, "reaper stopped ticking after an expiry sweep")

	got := rec.snapshot()
	if got[0] != "ep-1" || got[1] != "ep-2" {
		t.Fatalf("closed sessions for %v; want [ep-1 ep-2] in sweep order", got[:2])
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reaper did not exit after context cancellation")
	}
}

// TestReaperSurvivesExpirySweepErrors: a failed sweep is logged and does NOT kill the loop —
// enforcement resumes on later ticks, so a transient DB failure can never disable credential
// lifetimes for the life of the process (mirroring the pruner's contract).
func TestReaperSurvivesExpirySweepErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := &fakeReapStore{
		errs:    []error{errors.New("db hiccup")},
		expired: [][]string{nil, {"ep-late"}}, // first call errors; the id lands on a later tick
	}
	rec := &closeRecorder{}
	var buf syncBuffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	done := startReaper(ctx, fake, log, rec.close, nil, nil, 2*time.Millisecond)
	waitFor(t, func() bool { return len(rec.snapshot()) >= 1 }, "reaper never recovered after a failed expiry sweep")
	cancel()
	<-done

	if !strings.Contains(buf.String(), "endpoint expiry") {
		t.Fatalf("expected a warn log for the failed expiry sweep; got: %q", buf.String())
	}
	if got := rec.snapshot(); got[0] != "ep-late" {
		t.Fatalf("post-error sweep closed %v; want [ep-late]", got)
	}
}

// TestReaperNilCloseSessionsIsSafe: wiring without a session-closer (as a future caller might) must
// not panic — the store flip alone already kills the credential at auth.
func TestReaperNilCloseSessionsIsSafe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := &fakeReapStore{expired: [][]string{{"ep-1"}}}
	log := slog.New(slog.NewTextHandler(&syncBuffer{}, nil))

	done := startReaper(ctx, fake, log, nil, nil, nil, 2*time.Millisecond)
	waitFor(t, func() bool { return fake.count() >= 2 }, "reaper with nil closeSessions stopped ticking")
	cancel()
	<-done
}

// TestReaperRingsOnlyAttachedEndpoints: the sweep is handed the endpoints with a session attached to
// this instance, so it charges rows a ring can actually reach instead of spending re-rings on an
// empty room. Governing: SPEC-0011 REQ "Doorbell Heartbeat".
func TestReaperRingsOnlyAttachedEndpoints(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := &fakeReapStore{}
	log := slog.New(slog.NewTextHandler(&syncBuffer{}, nil))

	var mu sync.Mutex
	attached := []string{"ep-live", "ep-also-live"}
	done := startReaper(ctx, fake, log, nil, nil, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), attached...)
	}, 2*time.Millisecond)

	waitFor(t, func() bool { return len(fake.receiverSets()) > 0 }, "the heartbeat sweep never ran")
	set := fake.receiverSets()[0]
	if len(set) != 2 || set[0] != "ep-live" || set[1] != "ep-also-live" {
		t.Fatalf("sweep was told %v, want the registry's attached endpoints", set)
	}

	mu.Lock()
	attached = nil
	mu.Unlock()
	waitFor(t, func() bool {
		sets := fake.receiverSets()
		return len(sets) > 1 && len(sets[len(sets)-1]) == 0
	}, "the sweep kept ringing after every session detached")

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("reaper did not exit after context cancellation")
	}
}

// TestReaperSweepsStalledQueuesEveryTick: the queue-stall nudge rides the reaper tick, and a failed
// sweep is logged without killing the loop — the same posture the lease reaper, the retry scheduler
// and the heartbeat already hold. The sweep's own SQL is covered by the DB-backed tests in
// internal/store/queue_stall_test.go; this binds only the wiring. Governing: ADR-0045.
func TestReaperSweepsStalledQueuesEveryTick(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fake := &fakeReapStore{stallErrs: []error{errors.New("stall sweep hiccup")}}
	var buf syncBuffer
	log := slog.New(slog.NewTextHandler(&buf, nil))

	done := startReaper(ctx, fake, log, nil, nil, nil, 2*time.Millisecond)
	waitFor(t, func() bool { return fake.stallCount() >= 3 }, "the queue-stall sweep did not run on every tick")
	waitFor(t, func() bool { return strings.Contains(buf.String(), "queue stall nudge") }, "the failed stall sweep was not logged")
	cancel()
	<-done
}

// tallyReapStore counts the reaper's receiver-blind sweeps: lease recovery and retry scheduling.
type tallyReapStore struct {
	fakeReapStore
	reaps, retries atomic.Int64
}

func (f *tallyReapStore) ReapExpired(context.Context) (int64, error) {
	f.reaps.Add(1)
	return 0, nil
}

func (f *tallyReapStore) RequeueDueRetries(context.Context) (int64, error) {
	f.retries.Add(1)
	return 0, nil
}

// TestReaperNarrowReceiversNarrowsOnlyTheDoorbell: the receiver list is the DOORBELL sweep's filter
// and nothing else's (SPEC-0022 REQ-5 "Held Doorbells": "the reaper and retry scheduling MUST be
// unchanged"). With one endpoint a receiver and another clocked out, every tick still reaps expired
// leases, schedules due retries and nudges stalled queues for the whole database, exactly as before;
// only RingUnclaimed is handed the list. Would fail if the receivers predicate leaked into a sweep
// that takes no list, or if an empty list skipped the tick.
func TestReaperNarrowReceiversNarrowsOnlyTheDoorbell(t *testing.T) {
	for name, receivers := range map[string][]string{"one receiver": {"ep-in"}, "none": nil} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			st := &tallyReapStore{}
			done := startReaper(ctx, st, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil,
				func() []string { return receivers }, 5*time.Millisecond)
			// Wait for two full ticks. The stall nudge runs AFTER the doorbell sweep on a tick, so
			// counting it means both sweeps above it have run for that tick.
			deadline := time.After(5 * time.Second)
			for st.stallCount() < 2 {
				select {
				case <-deadline:
					t.Fatal("the reaper did not tick")
				case <-time.After(time.Millisecond):
				}
			}
			cancel() // stop ticking before the tallies are read
			<-done
			cancel()
			<-done
			reaps, retries, rings, nudges := st.reaps.Load(), st.retries.Load(), int64(len(st.receiverSets())), int64(st.stallCount())
			if reaps < 2 || reaps != retries || rings != nudges {
				t.Fatalf("reaps = %d, retries = %d, doorbell sweeps = %d, stall nudges = %d; reaps and retries ride every tick together, and the doorbell sweep and the nudge ride it after them", reaps, retries, rings, nudges)
			}
			// Re-read after the loop stopped: nothing moved underneath the tally.
			if st.reaps.Load() != reaps || int64(st.stallCount()) != nudges {
				t.Fatal("sweeps ran after cancel")
			}
			for _, set := range st.receiverSets() {
				if strings.Join(set, ",") != strings.Join(receivers, ",") {
					t.Fatalf("RingUnclaimed was handed %v, want the receiver list %v verbatim", set, receivers)
				}
			}
		})
	}
}
