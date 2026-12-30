package relay

// Trigger tests against a fake TriggerStore and a fake Sender: what decides whether a ready todo
// becomes a relay, and what happens to the claim the relay holds on its behalf.
//
// Governing: SPEC-0040 REQ-1 (trigger, sender-gate reasons, the relay-held claim), REQ-4.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/store"
)

const endpointA = "33333333-3333-4333-8333-333333333333"

// fakeTriggerStore is the slice of the store the trigger reads. peers maps an endpoint to its
// card URL, or "" for an endpoint that is not a relay target; claimErr is what a claim answers.
type fakeTriggerStore struct {
	mu    sync.Mutex
	peers map[string]string
	// dialect maps an endpoint to the [protocolVersion, tenant] its cached card names (#679),
	// empty when the card names neither.
	dialect    map[string][2]string
	claimErr   error
	claims     []string // "endpoint/todo/owner"
	releases   []string // "endpoint/todo/owner:summary"
	heartbeats []string // "endpoint/todo/owner"
	backoffs   []bool   // per release: whether it asked for a growing wait
	fails      []string // "endpoint/todo/owner:summary"
	due        []store.Todo
	enabled    []string // endpoints a busy answer enabled
	ttls       []time.Duration
	attempt    int // the claimed todo's attempt count

	// outcomes is every finished relay reported to the peer's health (REQ-5); the answer is
	// scripted, since the counting itself is the store's and is tested there.
	outcomes     []store.RelayOutcome
	health       store.RelayHealth
	justDisabled bool
	outcomeErr   error
}

func (f *fakeTriggerStore) RecordRelayOutcome(_ context.Context, o store.RelayOutcome) (store.RelayHealth, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.outcomes = append(f.outcomes, o)
	return f.health, f.justDisabled, f.outcomeErr
}

var errFake = errors.New("fake store outage")

func (f *fakeTriggerStore) RelayPeer(_ context.Context, endpointID string) (store.RelayPeer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	url, ok := f.peers[endpointID]
	if !ok || url == "" {
		return store.RelayPeer{}, store.ErrNotFound
	}
	p := store.RelayPeer{AgentID: peerA, URL: url}
	if d, ok := f.dialect[endpointID]; ok {
		p.ProtocolVersion, p.Tenant = d[0], d[1]
	}
	return p, nil
}

func (f *fakeTriggerStore) ClaimTodoWith(_ context.Context, endpointID, id, owner string, o store.ClaimOpts) (store.Todo, store.ClaimedAttempt, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims = append(f.claims, endpointID+"/"+id+"/"+owner)
	f.ttls = append(f.ttls, o.TTL)
	if f.claimErr != nil {
		return store.Todo{}, store.ClaimedAttempt{}, f.claimErr
	}
	return store.Todo{ID: id, EndpointID: endpointID, State: "claimed", Owner: owner, Attempt: f.attempt}, store.ClaimedAttempt{}, nil
}

func (f *fakeTriggerStore) DeferRelay(_ context.Context, endpointID, id, owner string, r store.Report, backoff bool) (store.Todo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.releases = append(f.releases, endpointID+"/"+id+"/"+owner+":"+r.Summary)
	f.backoffs = append(f.backoffs, backoff)
	return store.Todo{ID: id, State: "pending"}, nil
}

func (f *fakeTriggerStore) DueRelays(context.Context, int) ([]store.Todo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	due := f.due
	f.due = nil
	return due, nil
}

func (f *fakeTriggerStore) PeerTrials(context.Context) ([]store.Todo, error) { return nil, nil }

func (f *fakeTriggerStore) RelayPeerForTrial(ctx context.Context, endpointID string) (store.RelayPeer, error) {
	return f.RelayPeer(ctx, endpointID)
}

func (f *fakeTriggerStore) ReenableA2APeerRelay(_ context.Context, endpointID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enabled = append(f.enabled, endpointID)
	return nil
}

func (f *fakeTriggerStore) FailTodoWith(_ context.Context, endpointID, id, owner string, r store.Report) (store.Todo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fails = append(f.fails, endpointID+"/"+id+"/"+owner+":"+r.Summary)
	return store.Todo{ID: id, State: "failed"}, nil
}

func (f *fakeTriggerStore) HeartbeatTodoWith(_ context.Context, endpointID, id, owner string, ttl time.Duration, _ []byte) (store.Todo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.heartbeats = append(f.heartbeats, endpointID+"/"+id+"/"+owner)
	f.ttls = append(f.ttls, ttl)
	return store.Todo{ID: id, State: "claimed"}, nil
}

// triggerHarness is a trigger over a fake store and a worker whose sender records relays.
type triggerHarness struct {
	t    *Trigger
	st   *fakeTriggerStore
	sent chan Relay
	m    *counters
	log  *bytes.Buffer
}

func newTriggerHarness(t *testing.T, send func(context.Context, Relay, int) (int, error), mutate ...func(*Worker, *Trigger)) *triggerHarness {
	t.Helper()
	h := &triggerHarness{st: &fakeTriggerStore{peers: map[string]string{}, dialect: map[string][2]string{}}, sent: make(chan Relay, 64), m: &counters{relays: map[string]int64{}, attempts: map[string]int64{}},
		log: &bytes.Buffer{}}
	w := New(Options{
		Sender: &fakeSender{fn: func(ctx context.Context, r Relay, attempt int) (int, error) {
			h.sent <- r
			if send != nil {
				return send(ctx, r, attempt)
			}
			return 200, nil
		}},
		QueueSize: 8, Workers: 1, AttemptTimeout: time.Second, Backoff: []time.Duration{time.Millisecond, time.Millisecond},
		Metrics: h.m,
	})
	h.t = NewTrigger(TriggerOptions{Store: h.st, Worker: w, Metrics: h.m, ClaimTTL: time.Minute,
		Log: slog.New(slog.NewJSONHandler(h.log, nil))})
	for _, m := range mutate { // applied before Run, so Run sees them
		m(w, h.t)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { h.t.Run(ctx); close(ended) }()
	t.Cleanup(func() {
		h.t.Stop()
		cancel()
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Error("trigger did not stop within 5s")
		}
	})
	return h
}

func (h *triggerHarness) addPeer(endpointID string) {
	h.st.mu.Lock()
	defer h.st.mu.Unlock()
	h.st.peers[endpointID] = cardURL
}

// addPeerDialect seeds a peer whose cached card names a wire version and a tenant (#679), so the
// trigger's claim carries them through to the Relay it hands the worker.
func (h *triggerHarness) addPeerDialect(endpointID, version, tenant string) {
	h.st.mu.Lock()
	defer h.st.mu.Unlock()
	h.st.peers[endpointID] = cardURL
	h.st.dialect[endpointID] = [2]string{version, tenant}
}

// The relay carries the peer card's dialect through to the sender (#679): a 1.0-era peer's
// protocol version and tenant ride the Relay the worker is handed, where the sender keys its wire
// dialect off them.
func TestTriggerCarriesTheV10Dialect(t *testing.T) {
	h := newTriggerHarness(t, nil)
	h.addPeerDialect(endpointA, "1.0", "kagent/review-qwen")
	h.t.OnTodoReady(readyA2A(store.Todo{}), store.ReadyCreated)
	r := h.waitSent(t)
	if r.ProtocolVersion != "1.0" {
		t.Errorf("relay protocol version = %q, want 1.0", r.ProtocolVersion)
	}
	if r.Tenant != "kagent/review-qwen" {
		t.Errorf("relay tenant = %q, want kagent/review-qwen", r.Tenant)
	}
	if r.URL != cardURL {
		t.Errorf("relay url = %q, want the card url", r.URL)
	}
}

// waitSent returns the next relay the sender was handed.
func (h *triggerHarness) waitSent(t *testing.T) Relay {
	t.Helper()
	select {
	case r := <-h.sent:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("no relay was sent")
		return Relay{}
	}
}

// assertQuiet asserts no relay is sent for a moment. It does not look at claims: whether a claim
// was attempted is the test's own business, since a refused claim is not a relay either.
func (h *triggerHarness) assertQuiet(t *testing.T) {
	t.Helper()
	select {
	case r := <-h.sent:
		t.Fatalf("unexpected relay for todo %s", r.TodoID)
	case <-time.After(150 * time.Millisecond):
	}
}

// waitClaimCount blocks until n claims have been attempted.
func (h *triggerHarness) waitClaimCount(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(h.snapshot().claims) >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("claims = %v, want %d", h.snapshot().claims, n)
}

// waitReleases blocks until n claims have been given back.
func (h *triggerHarness) waitReleases(t *testing.T, n int) fakeSnapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s := h.snapshot(); len(s.releases) >= n {
			return s
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("releases = %v, want %d", h.snapshot().releases, n)
	return fakeSnapshot{}
}

type fakeSnapshot struct {
	claims, releases, heartbeats []string
	ttls                         []time.Duration
	outcomes                     []store.RelayOutcome // finished relays reported to the peer's health
}

func (h *triggerHarness) snapshot() fakeSnapshot {
	h.st.mu.Lock()
	defer h.st.mu.Unlock()
	return fakeSnapshot{claims: append([]string(nil), h.st.claims...), releases: append([]string(nil), h.st.releases...), heartbeats: append([]string(nil), h.st.heartbeats...), outcomes: append([]store.RelayOutcome(nil), h.st.outcomes...),
		ttls: append([]time.Duration(nil), h.st.ttls...)}
}

func readyA2A(todo store.Todo) store.Todo {
	todo.EndpointID, todo.Queue, todo.State, todo.Title = endpointA, "inbox", "pending", "PR #482 opened"
	todo.ID = todoA
	return todo
}

// Scenario "Two instances, one relay" minus the instances: one transition, one claim in the peer
// endpoint's scope under the relay claimant, one message/send carrying the card URL and the work
// item, and the claim kept because the relay was delivered.
func TestTriggerClaimsThenRelaysOnce(t *testing.T) {
	h := newTriggerHarness(t, nil)
	h.addPeer(endpointA)
	td := readyA2A(store.Todo{Kind: "pull_request", Source: "gitea", Payload: []byte(`{"body":"x"}`), RoutingTrace: []byte(`{}`)})

	h.t.OnTodoReady(td, store.ReadyCreated)
	r := h.waitSent(t)
	if r.PeerID != peerA || r.EndpointID != endpointA || r.TodoID != todoA || r.Queue != "inbox" || r.URL != cardURL {
		t.Fatalf("relay = %+v", r)
	}
	wi, ok := r.Work.(WorkItem)
	if !ok || wi.TodoID != todoA || wi.Queue != "inbox" || wi.Kind != "pull_request" || wi.Source != "gitea" ||
		string(wi.Payload) != `{"body":"x"}` || string(wi.RoutingTrace) != `{}` || wi.Title != "PR #482 opened" || wi.Attempt != 0 {
		t.Fatalf("work item = %+v", r.Work)
	}
	s := h.snapshot()
	if len(s.claims) != 1 || s.claims[0] != endpointA+"/"+todoA+"/"+RelayClaimant || s.claims[0] == "" {
		t.Fatalf("claims = %v", s.claims)
	}
	if len(s.releases) != 0 {
		t.Fatalf("a delivered relay gave back its claim: %v", s.releases)
	}
	h.assertQuiet(t)
	if s := h.snapshot(); len(s.claims) != 1 {
		t.Fatalf("claims = %v, want exactly one for one transition", s.claims)
	}
}

// Scenario "the same delivery to an mcp endpoint produces none": an endpoint that is not a peer
// is never claimed and never sent for.
func TestTriggerSkipsNonPeerEndpoints(t *testing.T) {
	h := newTriggerHarness(t, nil)
	h.t.OnTodoReady(readyA2A(store.Todo{}), store.ReadyCreated)
	h.assertQuiet(t)
	if s := h.snapshot(); len(s.claims) != 0 {
		t.Fatalf("a non-peer endpoint was claimed: %v", s.claims)
	}
}

// Only the two transitions relay. A stall or resume wake, an unknown reason, and a todo with no
// endpoint are all ignored before anything is read.
func TestTriggerRelaysOnlyTransitions(t *testing.T) {
	h := newTriggerHarness(t, nil)
	h.addPeer(endpointA)
	for _, reason := range []string{store.ReadyStalled, store.ReadyResumed, "something_new"} {
		h.t.OnTodoReady(readyA2A(store.Todo{}), reason)
	}
	noEndpoint := readyA2A(store.Todo{})
	noEndpoint.EndpointID = ""
	h.t.OnTodoReady(noEndpoint, store.ReadyCreated)
	h.assertQuiet(t)
}

// Scenario "An already-claimed todo is not relayed": a todo a session holds is the session's.
func TestTriggerDoesNotSendForAnotherOwnersTodo(t *testing.T) {
	h := newTriggerHarness(t, nil)
	h.addPeer(endpointA)
	h.st.mu.Lock()
	h.st.claimErr = store.ErrConflict
	h.st.mu.Unlock()

	h.t.OnTodoReady(readyA2A(store.Todo{}), store.ReadyRequeued)
	h.assertQuiet(t)
	if s := h.snapshot(); len(s.claims) != 1 || len(s.releases) != 0 {
		t.Fatalf("claims %v releases %v, want one refused claim and no release", s.claims, s.releases)
	}
}

// A store outage on the claim is not a relay and not a release: the todo is untouched.
func TestTriggerStoreOutageIsQuiet(t *testing.T) {
	h := newTriggerHarness(t, nil)
	h.addPeer(endpointA)
	h.st.mu.Lock()
	h.st.claimErr = errFake
	h.st.mu.Unlock()
	h.t.OnTodoReady(readyA2A(store.Todo{}), store.ReadyCreated)
	h.assertQuiet(t)
}

// Scenario "A failed relay releases the todo": three failed attempts give the claim back with the
// failure recorded on the attempt, and nothing is released before the last attempt.
func TestTriggerReleasesClaimWhenEveryAttemptFails(t *testing.T) {
	attempts := 0
	var h *triggerHarness
	h = newTriggerHarness(t, func(_ context.Context, _ Relay, n int) (int, error) {
		attempts++
		if n < 3 && len(h.snapshot().releases) != 0 {
			t.Errorf("the claim was released before the relay gave up")
		}
		return 0, ErrRetryable
	})
	h.addPeer(endpointA)
	h.t.OnTodoReady(readyA2A(store.Todo{Attempt: 1}), store.ReadyRequeued)
	h.waitSent(t)
	s := h.waitReleases(t, 1)
	if attempts != 3 || len(s.releases) != 1 || s.releases[0] != endpointA+"/"+todoA+"/"+RelayClaimant+":relay not delivered: network" {
		t.Fatalf("attempts %d, releases %v", attempts, s.releases)
	}
	if h.m.get(h.m.relays, OutcomeFailed) != 1 {
		t.Fatalf("failed relays counted = %d", h.m.get(h.m.relays, OutcomeFailed))
	}
}

// A status REQ-4 does not retry ends the relay on its first attempt and releases the claim too.
func TestTriggerReleasesClaimOnPermanentStatus(t *testing.T) {
	h := newTriggerHarness(t, func(context.Context, Relay, int) (int, error) { return 404, nil })
	h.addPeer(endpointA)
	h.t.OnTodoReady(readyA2A(store.Todo{}), store.ReadyCreated)
	h.waitSent(t)
	if s := h.waitReleases(t, 1); s.releases[0] != endpointA+"/"+todoA+"/"+RelayClaimant+":relay not delivered: 4xx" {
		t.Fatalf("releases = %v", s.releases)
	}
}

// Scenario "Queue overflow": a delivery queue with no room sheds the relay, counts it, and the
// claim goes back at once so the todo stays claimable. One worker holds the first relay; eight
// more fill the queue; the last one finds no room.
func TestTriggerReleasesClaimWhenDeliveryQueueIsFull(t *testing.T) {
	block := make(chan struct{})
	h := newTriggerHarness(t, func(context.Context, Relay, int) (int, error) { <-block; return 200, nil },
		func(w *Worker, _ *Trigger) { w.opts.Workers = 1 })
	h.addPeer(endpointA)
	h.t.OnTodoReady(readyA2A(store.Todo{}), store.ReadyCreated)
	h.waitSent(t)
	for i := 0; i < 8; i++ {
		h.t.OnTodoReady(store.Todo{ID: todoA, EndpointID: endpointA, Queue: "inbox"}, store.ReadyCreated)
	}
	h.t.OnTodoReady(store.Todo{ID: todoA, EndpointID: endpointA, Queue: "inbox"}, store.ReadyCreated)
	s := h.waitReleases(t, 1)
	if len(s.releases) != 1 || s.releases[0] != endpointA+"/"+todoA+"/"+RelayClaimant+":relay not delivered: queue_full" {
		t.Fatalf("releases = %v", s.releases)
	}
	if h.t.Worker().Dropped() != 1 || h.m.get(h.m.relays, OutcomeDropped) != 1 {
		t.Fatalf("dropped = %d, counted %d", h.t.Worker().Dropped(), h.m.get(h.m.relays, OutcomeDropped))
	}
	close(block)
}

// A full staging queue sheds the todo before anything is read: counted as a dropped relay, and the
// todo is untouched.
func TestTriggerDropsWhenStageIsFull(t *testing.T) {
	h := newTriggerHarness(t, nil, func(_ *Worker, tr *Trigger) { tr.opts.StageWorkers = 0 }) // nobody resolves
	for i := 0; i < h.t.opts.StageSize; i++ {
		h.t.OnTodoReady(store.Todo{ID: todoA, EndpointID: endpointA}, store.ReadyCreated)
	}
	h.t.OnTodoReady(store.Todo{ID: todoA, EndpointID: endpointA}, store.ReadyCreated)
	if h.t.Dropped() != 1 || h.m.get(h.m.relays, OutcomeDropped) != 1 {
		t.Fatalf("dropped = %d, counted %d", h.t.Dropped(), h.m.get(h.m.relays, OutcomeDropped))
	}
}

// The lease the relay's claim takes is the endpoint's default, or the server default without one.
func TestTriggerClaimTTL(t *testing.T) {
	h := newTriggerHarness(t, nil)
	h.t.opts.ClaimTTL = 0
	h.addPeer(endpointA)
	td := readyA2A(store.Todo{})
	h.t.OnTodoReady(td, store.ReadyCreated)
	h.waitSent(t)
	if _, err := h.t.HeartbeatClaim(context.Background(), endpointA, todoA); err != nil {
		t.Fatal(err)
	}
	s := h.snapshot()
	if len(s.ttls) != 2 {
		t.Fatalf("ttls = %v", s.ttls)
	}
}

// The claim is held in the store, so a frame heartbeat names it by todo alone.
func TestHeartbeatClaimUsesTheRelayClaimant(t *testing.T) {
	h := newTriggerHarness(t, nil)
	if _, err := h.t.HeartbeatClaim(context.Background(), endpointA, todoA); err != nil {
		t.Fatal(err)
	}
	if s := h.snapshot(); len(s.heartbeats) != 1 || s.heartbeats[0] != endpointA+"/"+todoA+"/"+RelayClaimant || s.ttls[0] != time.Minute {
		t.Fatalf("heartbeats = %v ttls = %v", s.heartbeats, s.ttls)
	}
}

// A relay the worker never got to attempt is abandoned at stop, and its claim goes back; the one
// whose attempt was cut off is failed, and its claim goes back too. Stop returns only once every
// claim has been settled.
func TestTriggerSettlesEveryClaimAtShutdown(t *testing.T) {
	block := make(chan struct{})
	h := newTriggerHarness(t, func(context.Context, Relay, int) (int, error) { <-block; return 200, nil },
		func(w *Worker, _ *Trigger) { w.opts.Workers = 1 })
	h.addPeer(endpointA)
	h.t.OnTodoReady(readyA2A(store.Todo{}), store.ReadyCreated)
	h.waitSent(t)
	for i := 0; i < 2; i++ {
		h.t.OnTodoReady(store.Todo{ID: todoA, EndpointID: endpointA, Queue: "inbox"}, store.ReadyCreated)
	}
	h.waitClaimCount(t, 3)
	stopped := make(chan struct{})
	go func() { h.t.Stop(); close(stopped) }()
	time.Sleep(50 * time.Millisecond)
	close(block)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return")
	}
	// The in-flight attempt finished as delivered (its claim is kept); the two queued are abandoned.
	if s := h.snapshot(); len(s.releases) != 2 || s.releases[0] != endpointA+"/"+todoA+"/"+RelayClaimant+":relay not delivered: shutdown" {
		t.Fatalf("releases = %v", s.releases)
	}
}

// A relay the shutdown cuts off after an attempt was already sent — here waiting out its backoff —
// is ABANDONED, not failed (SPEC-0040 REQ-5): the cancel landed between attempts, the peer was not
// asked again, and nothing is known about whether it would have answered. Its claim goes back like
// any abandoned relay's, no failed relay is counted, and nothing is written to the peer's health,
// so a restart never adds to a peer's run of failures.
func TestTriggerReleasesClaimOfARelayCutOffAtShutdown(t *testing.T) {
	h := newTriggerHarness(t, func(context.Context, Relay, int) (int, error) { return 0, ErrRetryable },
		func(w *Worker, _ *Trigger) {
			w.opts.Workers = 1
			w.opts.Backoff = []time.Duration{time.Hour, time.Hour}
		})
	h.addPeer(endpointA)
	h.t.OnTodoReady(store.Todo{ID: todoA, EndpointID: endpointA, Queue: "inbox"}, store.ReadyCreated)
	h.waitSent(t)
	h.t.Stop()
	s := h.snapshot()
	if len(s.releases) != 1 || !strings.HasSuffix(s.releases[0], ":relay not delivered: shutdown") {
		t.Fatalf("releases = %v, want the cut-off relay's claim given back as abandoned", s.releases)
	}
	if len(s.outcomes) != 0 || h.m.get(h.m.relays, OutcomeFailed) != 0 {
		t.Fatalf("outcomes %v, failed relays %d: an abandoned relay was counted as a failure", s.outcomes, h.m.get(h.m.relays, OutcomeFailed))
	}
}

// A worker that has already stopped takes nothing: the relay is refused at the hand-off and the
// claim goes back rather than sitting in a queue nobody drains.
func TestTriggerReleasesWhenTheWorkerHasStopped(t *testing.T) {
	h := newTriggerHarness(t, nil, func(w *Worker, _ *Trigger) { w.opts.Workers = 0 })
	h.addPeer(endpointA)
	h.t.OnTodoReady(readyA2A(store.Todo{}), store.ReadyCreated)
	s := h.waitReleases(t, 1)
	if s.releases[0] != endpointA+"/"+todoA+"/"+RelayClaimant+":relay not delivered: shutdown" {
		t.Fatalf("releases = %v", s.releases)
	}
}

// logLines parses every line the trigger logged.
func (h *triggerHarness) logLines(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(h.log.String()), "\n") {
		if l == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("log line is not JSON: %v", err)
		}
		out = append(out, m)
	}
	return out
}

// waitOutcomes blocks until n finished relays have been reported to the peer's health.
func (h *triggerHarness) waitOutcomes(t *testing.T, n int) []store.RelayOutcome {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if o := h.snapshot().outcomes; len(o) >= n {
			return o
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("outcomes = %v, want %d", h.snapshot().outcomes, n)
	return nil
}

// Every finished relay is reported to its peer's health (SPEC-0040 REQ-5) with a classified word
// and the status, never an error's text: a delivery, a relay out of attempts, and a status REQ-4
// does not retry. A store that cannot record it is logged and the claim still goes back.
func TestTriggerReportsEveryFinishedRelayToThePeerHealth(t *testing.T) {
	status := 0
	h := newTriggerHarness(t, func(context.Context, Relay, int) (int, error) {
		status++
		switch status {
		case 1, 2, 3:
			return 0, ErrRetryable // a relay out of attempts: a network error
		case 4:
			return 404, nil
		}
		return 200, nil
	})
	h.addPeer(endpointA)
	for i := 0; i < 3; i++ {
		h.t.OnTodoReady(store.Todo{ID: todoA, EndpointID: endpointA, Queue: "inbox"}, store.ReadyCreated)
		h.waitSent(t)
	}
	outcomes := h.waitOutcomes(t, 3)
	want := []store.RelayOutcome{
		{EndpointID: endpointA, Delivered: false, Status: 0, ErrorClass: "network"},
		{EndpointID: endpointA, Delivered: false, Status: 404, ErrorClass: "4xx"},
		{EndpointID: endpointA, Delivered: true, Status: 200, ErrorClass: "2xx"},
	}
	for i := range want {
		if outcomes[i] != want[i] {
			t.Fatalf("outcome %d = %+v, want %+v", i, outcomes[i], want[i])
		}
	}
}

// The write that disables a peer logs exactly one warning, with ids and the class and no URL.
func TestTriggerWarnsOnceWhenItDisablesThePeer(t *testing.T) {
	h := newTriggerHarness(t, nil)
	h.addPeer(endpointA)
	h.st.mu.Lock()
	h.st.justDisabled, h.st.health = true, store.RelayHealth{ConsecutiveFailures: 10, LastError: "tls", DisabledReason: store.PeerDisabledConsecutiveFailures}
	h.st.mu.Unlock()
	h.t.OnTodoReady(readyA2A(store.Todo{}), store.ReadyCreated)
	h.waitSent(t)
	h.waitOutcomes(t, 1)
	h.t.Stop() // the log is read below: settle the trigger's writers first
	var disabled []map[string]any
	for _, l := range h.logLines(t) {
		if l["msg"] == "a2a peer disabled: consecutive relay failures" {
			disabled = append(disabled, l)
		}
	}
	if len(disabled) != 1 || disabled[0]["endpoint"] != endpointA || disabled[0]["last_error"] != "tls" ||
		disabled[0]["consecutive_failures"].(float64) != 10 || strings.Contains(h.log.String(), cardURL) {
		t.Fatalf("disable warning = %v, want one line of ids and the class", disabled)
	}
}

// A peer the relay disabled is not a relay target: the trigger neither claims nor sends for its
// todos (SPEC-0040 REQ-5), so they stay pending and claimable.
func TestTriggerSendsNothingToADisabledPeer(t *testing.T) {
	h := newTriggerHarness(t, nil)
	h.addPeer(endpointA)
	h.t.OnTodoReady(readyA2A(store.Todo{}), store.ReadyCreated)
	h.waitSent(t)
	// The store answers ErrNotFound for a disabled peer, exactly as for one that is not a peer.
	h.st.mu.Lock()
	h.st.peers[endpointA] = ""
	h.st.mu.Unlock()
	h.t.OnTodoReady(readyA2A(store.Todo{}), store.ReadyRequeued)
	h.assertQuiet(t)
	if s := h.snapshot(); len(s.claims) != 1 || len(s.outcomes) != 1 {
		t.Fatalf("claims %v, outcomes %v: a disabled peer's todo was claimed or reported", s.claims, s.outcomes)
	}
}

// fakeCardRefresher is the trigger's card-TTL seam: it records the uses and answers whether the
// card was replaced, moving the peer's work url when it was.
type fakeCardRefresher struct {
	mu      sync.Mutex
	uses    []string
	changed bool
	fails   bool
}

func (f *fakeCardRefresher) EnsureFresh(_ context.Context, endpointID, ownerHumanID string) (a2a.RefreshResult, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uses = append(f.uses, endpointID+"/"+ownerHumanID)
	return a2a.RefreshResult{EndpointID: endpointID, Changed: f.changed}, !f.fails
}

// Before a relay dials a peer its card is re-fetched when past the TTL (SPEC-0039 "Stale card is
// re-fetched on use"): a replaced card's work url is the one dialed; a failed refresh keeps the
// old card and the relay goes ahead on it. The check is the system's, with no human to scope to.
func TestTriggerRefreshesAStaleCardBeforeTheDial(t *testing.T) {
	const moved = "https://moved.example/a2a"
	h := newTriggerHarness(t, nil)
	fr := &fakeCardRefresher{changed: true}
	h.t.opts.CardRefresher = fr
	h.addPeer(endpointA)
	h.t.OnTodoReady(readyA2A(store.Todo{}), store.ReadyCreated)
	if r := h.waitSent(t); r.URL != cardURL {
		t.Fatalf("a replaced card did not move the dial: %s", r.URL)
	}
	// The refresh runs before the dial: the second read of the peer is what the relay used.
	h.st.mu.Lock()
	h.st.peers[endpointA] = moved
	h.st.mu.Unlock()
	h.t.OnTodoReady(readyA2A(store.Todo{}), store.ReadyRequeued)
	if r := h.waitSent(t); r.URL != moved {
		t.Fatalf("relay URL = %s, want the refreshed card's %s", r.URL, moved)
	}
	// A failed refresh keeps the old card: the relay goes ahead on it.
	fr.mu.Lock()
	fr.changed = false
	fr.mu.Unlock()
	h.st.mu.Lock()
	h.st.peers[endpointA] = cardURL
	h.st.mu.Unlock()
	h.t.OnTodoReady(readyA2A(store.Todo{}), store.ReadyRequeued)
	if r := h.waitSent(t); r.URL != cardURL {
		t.Fatalf("a failed refresh changed the dial: %s", r.URL)
	}
	if uses := append([]string(nil), fr.uses...); len(uses) != 3 || uses[0] != endpointA+"/" {
		t.Fatalf("refresh uses = %v, want one unscoped check per relay", uses)
	}
}

// A hook the caller wired on the worker's OnDelivery before the trigger still sees every finished
// relay: the trigger chains its own reporting after it rather than replacing it. This is the
// server's wiring (the post-failure card refresh rides that hook).
func TestTriggerChainsTheCallersOnDeliveryHook(t *testing.T) {
	var seen atomic.Int64
	w := New(Options{Sender: &fakeSender{fn: func(context.Context, Relay, int) (int, error) { return 200, nil }},
		Workers: 1, OnDelivery: func(Delivery) { seen.Add(1) }})
	st := &fakeTriggerStore{peers: map[string]string{endpointA: cardURL}}
	_ = NewTrigger(TriggerOptions{Store: st, Worker: w}) // wires the chain; never Run
	w.opts.OnDelivery(Delivery{EndpointID: endpointA, Attempts: 1, Delivered: true, Status: intPtr(200), Result: Result2xx})
	if seen.Load() != 1 || len(st.outcomes) != 1 {
		t.Fatalf("hook ran %d times, outcomes %d; want the caller's hook AND the health write", seen.Load(), len(st.outcomes))
	}
}

// OnAbandon is chained the same way, so a caller's hook on it is not replaced by the trigger's
// claim release either.
func TestTriggerChainsTheCallersOnAbandonHook(t *testing.T) {
	var seen atomic.Int64
	w := New(Options{Sender: &fakeSender{fn: func(context.Context, Relay, int) (int, error) { return 200, nil }},
		Workers: 1, OnAbandon: func(Relay) { seen.Add(1) }})
	st := &fakeTriggerStore{peers: map[string]string{endpointA: cardURL}}
	_ = NewTrigger(TriggerOptions{Store: st, Worker: w}) // wires the chain; never Run
	w.opts.OnAbandon(Relay{PeerID: "p", EndpointID: endpointA, TodoID: todoA})
	if seen.Load() != 1 || len(st.releases) != 1 {
		t.Fatalf("hook ran %d times, releases %d; want the caller's hook AND the claim release", seen.Load(), len(st.releases))
	}
}

func intPtr(i int) *int { return &i }
