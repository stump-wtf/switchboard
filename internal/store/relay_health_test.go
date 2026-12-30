package store

// DB-backed tests for a peer's relay health (SPEC-0040 REQ-5): the counting, the threshold that
// disables a peer once under concurrency, the manual re-enable, and what the listing shows.
//
// Governing: ADR-0060 (agent relay), SPEC-0040 REQ-5; SPEC-0039 REQ "Peer Health and Visibility".

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

// relayPeer registers one relayable peer for a fresh human and returns its endpoint id.
func relayPeer(t *testing.T, s *Store, ctx context.Context, name string) string {
	t.Helper()
	h := mustHuman(t, s, ctx, "pocket|"+name, name)
	res, err := s.RegisterA2APeer(ctx, registerParams(h.ID, name))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	return res.Endpoint.ID
}

func failedRelay(endpointID, class string, status int) RelayOutcome {
	return RelayOutcome{EndpointID: endpointID, ErrorClass: class, Status: status}
}

// Nine failures count, the tenth disables with the reason and the time, and the tenth write alone
// says so. Nothing else about the peer moves: it is still an active endpoint, only not a relay
// target.
func TestRecordRelayOutcomeDisablesThePeerAtTenFailures(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	h := mustHuman(t, s, ctx, "pocket|health-threshold", "health-threshold")
	ep := relayPeer(t, s, ctx, "health-threshold")

	health, err := s.RelayHealthFor(ctx, ep)
	if err != nil || health != (RelayHealth{}) {
		t.Fatalf("a peer never relayed to has health %+v, %v; want the zero value", health, err)
	}
	for i := 1; i < PeerRelayFailureThreshold-1; i++ {
		health, just, err := s.RecordRelayOutcome(ctx, failedRelay(ep, "network", 0))
		if err != nil || just || health.ConsecutiveFailures != i || health.DisabledReason != "" {
			t.Fatalf("failure %d: health %+v justDisabled %v err %v", i, health, just, err)
		}
		if health.LastStatus != nil || health.LastError != "network" || health.LastRelayAt == nil {
			t.Fatalf("failure %d recorded a network error as %+v", i, health)
		}
	}
	// A status failure keeps the code beside its class.
	if health, _, err = s.RecordRelayOutcome(ctx, failedRelay(ep, "5xx", 503)); err != nil ||
		health.ConsecutiveFailures != 9 || health.LastStatus == nil || *health.LastStatus != 503 || health.LastError != "5xx" {
		t.Fatalf("a 503: health %+v, %v", health, err)
	}
	health, just, err := s.RecordRelayOutcome(ctx, failedRelay(ep, "timeout", 0))
	if err != nil || !just || health.ConsecutiveFailures != PeerRelayFailureThreshold ||
		health.DisabledReason != PeerDisabledConsecutiveFailures || health.DisabledAt == nil ||
		health.LastError != "timeout" || health.LastStatus != nil {
		t.Fatalf("tenth failure: health %+v justDisabled %v err %v", health, just, err)
	}
	if _, err := s.RelayPeer(ctx, ep); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a disabled peer is still a relay target: %v", err)
	}
	peers, err := s.ListA2APeers(ctx, h.ID)
	if err != nil || len(peers) != 1 || peers[0].State != "active" ||
		peers[0].Relay.DisabledReason != PeerDisabledConsecutiveFailures ||
		peers[0].Relay.ConsecutiveFailures != 10 || peers[0].Relay.LastError != "timeout" ||
		peers[0].DisabledReason("card_missing") != PeerDisabledConsecutiveFailures {
		t.Fatalf("listing = %+v, %v; want the active peer showing its relay disable", peers, err)
	}

	// An eleventh failure neither reports the threshold again nor changes the reason.
	if _, just, err = s.RecordRelayOutcome(ctx, failedRelay(ep, "network", 0)); err != nil || just {
		t.Fatalf("eleventh failure reported a second disable: just %v err %v", just, err)
	}
	// A delivery shows the peer is back: the run and the disable are both cleared, and it says so.
	if health, just, err = s.RecordRelayOutcome(ctx, RelayOutcome{EndpointID: ep, Delivered: true}); err != nil || just ||
		health.ConsecutiveFailures != 0 || health.LastError != "" || !health.Reenabled ||
		health.DisabledReason != "" || health.DisabledAt != nil || health.NextTrialAt != nil {
		t.Fatalf("after a delivery to a disabled peer: health %+v just %v err %v", health, just, err)
	}
	if _, err := s.RelayPeer(ctx, ep); err != nil {
		t.Fatalf("a peer enabled by a delivery is not a relay target: %v", err)
	}
	if health, _, err = s.RecordRelayOutcome(ctx, RelayOutcome{EndpointID: ep, Delivered: true}); err != nil || health.Reenabled {
		t.Fatalf("a delivery to an enabled peer reported a re-enable: %+v, %v", health, err)
	}

	// The manual re-enable lifts it without waiting for a trial.
	for i := 0; i < PeerRelayFailureThreshold; i++ {
		if _, _, err := s.RecordRelayOutcome(ctx, failedRelay(ep, "network", 0)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ReenableA2APeerRelay(ctx, ep); err != nil {
		t.Fatalf("re-enable: %v", err)
	}
	if health, err = s.RelayHealthFor(ctx, ep); err != nil || health.DisabledReason != "" ||
		health.DisabledAt != nil || health.ConsecutiveFailures != 0 {
		t.Fatalf("after re-enable: health %+v, %v", health, err)
	}
	if _, err := s.RelayPeer(ctx, ep); err != nil {
		t.Fatalf("a re-enabled peer is not a relay target: %v", err)
	}
}

// Concurrent successes and failures leave the run at its true value: every outcome is counted by
// the database under the row lock, not read and written in Go. The threshold fires exactly once.
func TestRecordRelayOutcomeCountsTrueUnderConcurrency(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	record := func(o RelayOutcome) (bool, error) {
		_, just, err := s.RecordRelayOutcome(ctx, o)
		return just, err
	}

	// 6 failures and 6 deliveries, interleaved by the scheduler: the run ends somewhere in 0..6.
	ep := relayPeer(t, s, ctx, "health-race")
	var wg sync.WaitGroup
	var mu sync.Mutex
	type write struct {
		delivered bool
		run       int // the run this write's own RETURNING row reported
	}
	var writes []write
	runs, failures := map[int]bool{}, map[int]bool{}
	for i := 0; i < 12; i++ {
		o := failedRelay(ep, "network", 0)
		if i%2 == 0 {
			o = RelayOutcome{EndpointID: ep, Delivered: true}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			h, _, err := s.RecordRelayOutcome(ctx, o)
			if err != nil || h.LastRelayAt == nil {
				t.Errorf("record: %+v, %v", h, err)
				return
			}
			mu.Lock()
			writes = append(writes, write{delivered: o.Delivered, run: h.ConsecutiveFailures})
			mu.Unlock()
		}()
	}
	wg.Wait()
	// Every write read and bumped the counter under the row lock, so the runs the 12 writes
	// reported are one serial history, whichever order the database locked them in: a delivery
	// reports 0, a failure reports one more than the counter it found. A read-then-write in Go
	// loses updates; now() is the statement's start, not its lock time, so the stamps cannot order
	// the writes, but these hold in every order: a delivery never reports a run, a failure never
	// reports 0, a failure's run was reported by the failure before it (or is 1), and the row ends
	// on a run some write reported, still enabled.
	for _, w := range writes {
		runs[w.run] = true
		switch {
		case w.delivered && w.run != 0:
			t.Fatalf("a delivery reported run %d; want 0", w.run)
		case w.delivered:
		case w.run == 0:
			t.Fatalf("a failure reported run 0")
		default:
			failures[w.run] = true
		}
	}
	for k := range failures {
		if k > 1 && !failures[k-1] {
			t.Fatalf("a failure reported run %d and none reported %d before it", k, k-1)
		}
	}
	health, err := s.RelayHealthFor(ctx, ep)
	if err != nil || health.DisabledReason != "" || !runs[health.ConsecutiveFailures] {
		t.Fatalf("after 6 failures and 6 deliveries: health %+v err %v; want the row to be a run some write reported (%v), still enabled",
			health, err, runs)
	}

	// 40 failures at once: the count is all of them and exactly one write reported the disable.
	ep2 := relayPeer(t, s, ctx, "health-race-threshold")
	var disabled atomic.Int32
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			just, err := record(failedRelay(ep2, "tls", 0))
			if err != nil {
				t.Errorf("record: %v", err)
			}
			if just {
				disabled.Add(1)
			}
		}()
	}
	wg.Wait()
	health, err = s.RelayHealthFor(ctx, ep2)
	if err != nil || health.ConsecutiveFailures != 40 || disabled.Load() != 1 ||
		health.DisabledReason != PeerDisabledConsecutiveFailures || health.DisabledAt == nil {
		t.Fatalf("after 40 concurrent failures: health %+v disables %d err %v; want 40 and one disable", health, disabled.Load(), err)
	}
}

// An unknown endpoint is not a peer, and a class outside the bounded set is refused before
// anything is written: last_error is a classified word, never an error's own text.
func TestRecordRelayOutcomeRefusesWhatItCannotRecord(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	ep := relayPeer(t, s, ctx, "health-refusals")
	if _, _, err := s.RecordRelayOutcome(ctx, failedRelay(ep, "dial tcp 10.0.0.1: connection refused", 0)); !errors.Is(err, ErrInvalidRelayOutcome) {
		t.Fatalf("an unclassified error text was recorded: %v", err)
	}
	for _, id := range []string{"not-a-uuid", "00000000-0000-4000-8000-000000000000"} {
		if _, _, err := s.RecordRelayOutcome(ctx, failedRelay(id, "network", 0)); !errors.Is(err, ErrNotFound) {
			t.Fatalf("endpoint %q recorded an outcome: %v", id, err)
		}
		if _, err := s.RelayHealthFor(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("health for %q = %v, want ErrNotFound", id, err)
		}
	}
	if err := s.ReenableA2APeerRelay(ctx, "not-a-uuid"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("re-enabling an unknown endpoint = %v, want ErrNotFound", err)
	}
	// Re-enabling a peer the relay did not disable is a no-op, not an error.
	if err := s.ReenableA2APeerRelay(ctx, ep); err != nil {
		t.Fatalf("re-enable of an enabled peer: %v", err)
	}
}
