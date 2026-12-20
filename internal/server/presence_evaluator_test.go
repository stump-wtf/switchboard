package server

// The evaluator's runner and the presence channel's routing (SPEC-0022 REQ "Clock-In Digest").
// The evaluator itself is tested as pure code in internal/presence; this is that it runs at
// startup and on every tick until the context ends, and that a payload on endpoint_presence
// reaches the right one of its two paths. The interval is the test's, so no assertion waits on
// the wall clock beyond "a tick happens".

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
)

// runnerStore is a TransitionStore over one candidate that counts what the runner asked of it
// and claims at most one transition for that candidate.
type runnerStore struct {
	mu        sync.Mutex
	sweeps    int // PresenceCandidates reads: one per periodic sweep
	reads     int // PresenceCandidate reads: one per immediate evaluation
	claims    int // claims that moved the row
	candidate presence.Candidate
	gate      chan struct{} // closed makes an immediate evaluation block until released
}

func (r *runnerStore) PresenceCandidates(context.Context) ([]presence.Candidate, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sweeps++
	return []presence.Candidate{r.candidate}, nil
}

func (r *runnerStore) PresenceCandidate(context.Context, string) (presence.Candidate, error) {
	r.mu.Lock()
	r.reads++
	gate := r.gate
	r.mu.Unlock()
	if gate != nil {
		<-gate
	}
	return r.candidate, nil
}

func (r *runnerStore) ClaimPresenceTransition(_ context.Context, id, to, by, reason string) (presence.Transition, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.candidate.Seen == to {
		return presence.Transition{}, false, nil // decided: by an earlier sweep, or another instance
	}
	r.candidate.Seen = to
	r.claims++
	return presence.Transition{EndpointID: id, Slug: r.candidate.Slug, From: "out", To: to, ChangedBy: by,
		Reason: reason, ChangedAt: time.Unix(1, 0).UTC()}, true, nil
}

func (r *runnerStore) counts() (sweeps, reads, claims int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sweeps, r.reads, r.claims
}

// recordingHandler is the MCP handler's surface, recording what the channel drove.
type recordingHandler struct {
	mu      sync.Mutex
	refresh []string
	digests []presence.Transition
}

func (h *recordingHandler) RefreshPresence(_ context.Context, endpointIDs ...string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.refresh = append(h.refresh, endpointIDs...)
}

func (h *recordingHandler) DeliverDigest(t presence.Transition) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.digests = append(h.digests, t)
}

func (h *recordingHandler) got() (refresh []string, digests []presence.Transition) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.refresh...), append([]presence.Transition(nil), h.digests...)
}

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// A candidate seen out whose stored inputs say in: one undecided return.
func aPendingReturn() presence.Candidate {
	return presence.Candidate{ID: "ep-1", Slug: "one", Seen: presence.Out}
}

// The runner sweeps once at startup — an override may have ended while the instance was down —
// and then once per interval, and stops when the context ends: no sweep arrives afterwards.
// However many sweeps run, the one pending return is handed to the digest exactly once.
func TestPresenceEvaluatorRunsAtStartupOnTicksAndStops(t *testing.T) {
	st := &runnerStore{candidate: aPendingReturn()}
	h := &recordingHandler{}
	e := newPresenceEvaluator(st, testLogger(), h.DeliverDigest)
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan struct{})
	go func() {
		defer close(done)
		runPresenceEvaluator(ctx, e, 5*time.Millisecond)
	}()

	// Several ticks land: the startup sweep, then one per interval.
	deadline := time.After(5 * time.Second)
	for {
		if sweeps, _, _ := st.counts(); sweeps >= 4 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("only %d sweeps ran in 5s", mustSweeps(st))
		case <-time.After(time.Millisecond):
		}
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the evaluator goroutine did not return within 5s of the context ending")
	}
	sweeps, _, claims := st.counts()
	if claims != 1 {
		t.Fatalf("%d sweeps claimed the one return %d times, want once", sweeps, claims)
	}
	time.Sleep(30 * time.Millisecond) // several intervals: a stopped runner stays stopped
	if after, _, _ := st.counts(); after != sweeps {
		t.Fatalf("%d sweeps ran after the context ended", after-sweeps)
	}
	_, digests := h.got()
	if len(digests) != 1 || digests[0].EndpointID != "ep-1" || digests[0].To != presence.In {
		t.Fatalf("digests handed on = %+v, want exactly one return for ep-1", digests)
	}
}

func mustSweeps(st *runnerStore) int {
	sweeps, _, _ := st.counts()
	return sweeps
}

// A presence write — the bare endpoint id, or "<id>|write|<actor>" naming who wrote — refreshes
// the cached inputs and evaluates that endpoint at once; with an actor, the claim is recorded
// against them, because a cleared override leaves the default deciding and would otherwise name
// nobody. A bare endpoint id is a presence write: the cached inputs are refreshed and that endpoint is
// evaluated at once. A claimed transition's broadcast refreshes too and, for a return, delivers
// this instance's digest without an evaluation of its own; a departure is a refresh only. A
// payload this version did not write drives nothing at all.
func TestOnPresenceNotificationRoutesEachPayload(t *testing.T) {
	aReturn := presence.Transition{EndpointID: "ep-1", To: presence.In, ChangedAt: time.Unix(1, 0).UTC(), Reason: presence.ReasonShiftStart}
	aDeparture := presence.Transition{EndpointID: "ep-1", To: presence.Out, ChangedAt: time.Unix(2, 0).UTC()}
	for _, c := range []struct {
		name     string
		payload  string
		evaluate bool                 // a presence write evaluates its endpoint
		digest   *presence.Transition // a claimed return delivers this
		refresh  bool                 // a payload this version wrote refreshes the cached inputs
	}{
		{"a presence write", "ep-1", true, nil, true},
		{"a presence write naming its writer", store.PresenceWritePayload("ep-1", "agent"), true, nil, true},
		{"a write with no writer", "ep-1|write|", false, nil, false},
		{"a claimed return", store.PresenceTransitionPayload(aReturn), false, &aReturn, true},
		{"a claimed departure", store.PresenceTransitionPayload(aDeparture), false, nil, true},
		{"a malformed transition", "ep-1|sideways|2026-01-06T09:00:00Z|", false, nil, false},
		{"an empty payload", "", false, nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := &runnerStore{candidate: presence.Candidate{ID: "ep-1", Slug: "one", Seen: presence.In}}
			h := &recordingHandler{}
			e := newPresenceEvaluator(st, testLogger(), h.DeliverDigest)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			onPresenceNotification(ctx, c.payload, h, e)

			// The immediate evaluation runs in a goroutine of its own: wait for its read.
			deadline := time.After(5 * time.Second)
			for {
				if _, reads, _ := st.counts(); (reads > 0) == c.evaluate {
					break
				}
				select {
				case <-deadline:
					t.Fatalf("endpoint evaluated %d times, want %v", mustReads(st), c.evaluate)
				case <-time.After(time.Millisecond):
				}
			}
			if !c.evaluate {
				time.Sleep(20 * time.Millisecond)
				if reads := mustReads(st); reads != 0 {
					t.Fatalf("a transition payload evaluated %d times; only a presence write does", reads)
				}
			}
			refresh, digests := h.got()
			if c.refresh && (len(refresh) != 1 || refresh[0] != "ep-1") {
				t.Fatalf("refreshed %v, want exactly [ep-1]", refresh)
			}
			if !c.refresh && (len(refresh) != 0 || len(digests) != 0) {
				t.Fatalf("a payload this version did not write refreshed %v and delivered %+v", refresh, digests)
			}
			if c.digest == nil && len(digests) != 0 {
				t.Fatalf("delivered %+v, want no digest", digests)
			}
			if c.digest != nil && (len(digests) != 1 || digests[0].ChangedAt != c.digest.ChangedAt || digests[0].Reason != c.digest.Reason) {
				t.Fatalf("delivered %+v, want one digest for %+v", digests, *c.digest)
			}
		})
	}
}

func mustReads(st *runnerStore) int {
	_, reads, _ := st.counts()
	return reads
}

// An evaluation already running for an endpoint is not started again, and another endpoint's is
// not held up by it; once each has finished its guard is released, so the next write starts a
// fresh one rather than being swallowed forever.
func TestEvaluateOneCollapsesRushesPerEndpointAndReleases(t *testing.T) {
	st := &runnerStore{candidate: presence.Candidate{ID: "ep-1", Slug: "one", Seen: presence.In}, gate: make(chan struct{})}
	e := newPresenceEvaluator(st, testLogger(), nil)
	e.evaluateOne("ep-1")
	waitReads(t, st, 1)

	e.evaluateOne("ep-1") // in flight: collapsed, not queued
	e.evaluateOne("ep-2") // another endpoint: not held by ep-1's guard
	waitReads(t, st, 2)
	e.mu.Lock()
	rushing := len(e.rushing)
	e.mu.Unlock()
	if rushing != 2 {
		t.Fatalf("%d endpoints marked as rushing, want ep-1 and ep-2", rushing)
	}

	close(st.gate) // both evaluations finish
	deadline := time.After(5 * time.Second)
	for {
		e.mu.Lock()
		rushing = len(e.rushing)
		e.mu.Unlock()
		if rushing == 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("%d endpoints still marked as rushing after their evaluations returned", rushing)
		case <-time.After(time.Millisecond):
		}
	}
}

func waitReads(t *testing.T, st *runnerStore, want int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for mustReads(st) < want {
		select {
		case <-deadline:
			t.Fatalf("the endpoint was evaluated %d times, want at least %d", mustReads(st), want)
		case <-time.After(time.Millisecond):
		}
	}
}
