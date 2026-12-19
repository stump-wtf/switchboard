package server

// The agent-relay delivery worker as Run wires it. Every worker test in internal/relay builds its
// own Worker, so none would notice Run dropping the operator's configuration or the process
// metrics. This drives startRelayWorker, the function Run calls, from an enqueued relay to a sent
// attempt and a counted outcome. Governing: SPEC-0040 REQ-4, REQ-7, REQ-9.

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/config"
	"github.com/stump-wtf/switchboard/internal/metrics"
	"github.com/stump-wtf/switchboard/internal/relay"
)

type wiringSender struct{ calls atomic.Int64 }

func (s *wiringSender) Send(context.Context, relay.Relay, int) (int, error) {
	s.calls.Add(1)
	return 200, nil
}

func TestStartRelayWorkerWiring(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if w := startRelayWorker(context.Background(), config.Config{}, nil, metrics.New(metrics.Options{}), log); w != nil {
		t.Error("a nil sender must start no worker")
	}

	s := &wiringSender{}
	mtr := metrics.New(metrics.Options{})
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		time.Sleep(50 * time.Millisecond)
	}()
	w := startRelayWorker(ctx, config.Config{RelayQueueSize: 4, RelayWorkers: 1, RelayAttemptTimeout: time.Second, RelayMaxAttempts: 2},
		s, mtr, log)
	if w == nil || w.Enqueue(relay.Relay{PeerID: "peer-1", TodoID: "todo-1"}) == false {
		t.Fatal("the worker was not started or did not accept a relay")
	}
	if w.Dropped() != 0 {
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
