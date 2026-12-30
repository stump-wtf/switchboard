package server

// The agent-relay delivery worker as Run wires it. Every worker test in internal/relay builds its
// own Worker, so none would notice Run dropping the operator's configuration or the process
// metrics. This drives startRelayWorker, the function Run calls, from an enqueued relay to a sent
// attempt and a counted outcome. Governing: SPEC-0040 REQ-4, REQ-7, REQ-9.

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/config"
	"github.com/stump-wtf/switchboard/internal/metrics"
	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/relay"
	"github.com/stump-wtf/switchboard/internal/store"
)

type wiringSender struct {
	calls atomic.Int64
	block <-chan struct{} // when set, Send holds the attempt until it closes, ignoring its context
}

func (s *wiringSender) Send(ctx context.Context, _ relay.Relay, _ int) (int, error) {
	s.calls.Add(1)
	_ = ctx
	if s.block != nil {
		<-s.block // stands in for a dial that has not noticed its deadline yet
	}
	return 200, nil
}

func TestStartRelayWorkerWiring(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if w := startRelayWorker(context.Background(), config.Config{}, nil, &wiringRelayStore{}, metrics.New(metrics.Options{}), log, nil, nil); w != nil {
		t.Error("a nil sender must start no worker")
	}

	s := &wiringSender{}
	mtr := metrics.New(metrics.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		time.Sleep(50 * time.Millisecond)
	}()
	st := &wiringRelayStore{}
	tr := startRelayWorker(ctx, config.Config{RelayQueueSize: 4, RelayWorkers: 1, RelayAttemptTimeout: time.Second, RelayMaxAttempts: 2},
		s, st, mtr, log, nil, nil)
	w := tr.Worker()
	if w == nil || w.Enqueue(relay.Relay{PeerID: "peer-1", TodoID: "todo-1"}) == false {
		t.Fatal("the worker was not started or did not accept a relay")
	}
	if n := st.subscribers(); n != 1 { // the trigger is subscribed to the store's ready hook, beside the dispatcher
		t.Fatalf("ready-hook subscribers = %d, want the trigger", n)
	}
	if tr.Dropped() != 0 {
		t.Error("a queued relay was dropped")
	}
	deadline := time.Now().Add(3 * time.Second)
	var delivered float64
	for delivered == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		mfs, err := mtr.Registry().Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, mf := range mfs {
			if mf.GetName() != "switchboard_relay_relays_total" {
				continue
			}
			for _, m := range mf.GetMetric() {
				for _, l := range m.GetLabel() {
					if l.GetValue() == "delivered" {
						delivered = m.GetCounter().GetValue()
					}
				}
			}
		}
	}
	if delivered != 1 || s.calls.Load() != 1 {
		t.Errorf("delivered %v after %d sender calls, want 1 and 1", delivered, s.calls.Load())
	}
}

// A stop while an attempt is in flight returns only after that attempt has (issue #647,
// ride-along): Run calls Stop at shutdown and must not tear the process down under a dial.
func TestStartRelayWorkerStopJoinsInFlightAttempt(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	release := make(chan struct{})
	s := &wiringSender{block: release}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tr := startRelayWorker(ctx, config.Config{RelayQueueSize: 4, RelayWorkers: 1, RelayAttemptTimeout: 5 * time.Second},
		s, &wiringRelayStore{}, metrics.New(metrics.Options{}), log, nil, nil)
	w := tr.Worker()
	if w == nil || !w.Enqueue(relay.Relay{PeerID: "peer-1", TodoID: "todo-1"}) {
		t.Fatal("the worker was not started or did not accept a relay")
	}
	deadline := time.Now().Add(3 * time.Second)
	for s.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if s.calls.Load() != 1 {
		t.Fatal("the attempt never started")
	}

	stopped := make(chan struct{})
	go func() { tr.Stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("Stop returned while the attempt was in flight")
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return after the attempt ended")
	}
}

// wiringRelayStore records the ready-hook subscribers startRelayWorker adds. Its store reads are
// never reached here: these tests hand the worker a relay directly, so they refuse everything.
type wiringRelayStore struct {
	mu    sync.Mutex
	hooks []store.TodoReadyHook
}

func (s *wiringRelayStore) AddTodoReadyHook(fn store.TodoReadyHook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hooks = append(s.hooks, fn)
}

func (s *wiringRelayStore) subscribers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.hooks)
}

func (*wiringRelayStore) RelayPeer(context.Context, string) (store.RelayPeer, error) {
	return store.RelayPeer{}, store.ErrNotFound
}

func (*wiringRelayStore) ClaimTodoWith(context.Context, string, string, string, store.ClaimOpts) (store.Todo, store.ClaimedAttempt, error) {
	return store.Todo{}, store.ClaimedAttempt{}, store.ErrConflict
}

func (*wiringRelayStore) DeferRelay(context.Context, string, string, string, store.Report, bool) (store.Todo, error) {
	return store.Todo{}, store.ErrConflict
}

func (*wiringRelayStore) DueRelays(context.Context, int) ([]store.Todo, error) { return nil, nil }

func (*wiringRelayStore) PeerTrials(context.Context) ([]store.Todo, error) { return nil, nil }

func (*wiringRelayStore) RelayPeerForTrial(context.Context, string) (store.RelayPeer, error) {
	return store.RelayPeer{}, store.ErrNotFound
}

func (*wiringRelayStore) ReenableA2APeerRelay(context.Context, string) error { return nil }

func (*wiringRelayStore) FailTodoWith(context.Context, string, string, string, store.Report) (store.Todo, error) {
	return store.Todo{}, store.ErrConflict
}

func (*wiringRelayStore) RecordRelayOutcome(context.Context, store.RelayOutcome) (store.RelayHealth, bool, error) {
	return store.RelayHealth{}, false, store.ErrNotFound
}

func (*wiringRelayStore) HeartbeatTodoWith(context.Context, string, string, string, time.Duration, []byte) (store.Todo, error) {
	return store.Todo{}, store.ErrConflict
}

// relayPoster builds the sender Run wires: the shared SSRF guard, the store and switchboard's own
// base URL, so the callback the peer is given is this server's /relay/{token}. Its comment promised
// a test and there was none (the #656 review).
func TestRelayPosterWiring(t *testing.T) {
	v := push.New()
	st := store.New(nil) // only its identity is compared; nothing is called
	p := relayPoster("https://switchboard.example/", v, st)
	if p.Validator != v || p.Store != st || p.CallbackBaseURL != "https://switchboard.example/" {
		t.Fatalf("poster = %+v", p)
	}
	if got, want := p.CallbackURL("tok"), "https://switchboard.example"+relay.CallbackRoutePath+"tok"; got != want {
		t.Fatalf("callback url = %q, want %q", got, want)
	}
}
