package relay

// Worker tests against a fake Sender (nothing is dialled) and a JSON log handler, so every line a
// relay produces can be read back as key-value pairs.
//
// Governing: SPEC-0040 REQ-4, REQ-7, REQ-9.

import (
	"bytes"
	"context"
	"encoding/json"
	"go/parser"
	"go/token"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	peerA   = "11111111-1111-4111-8111-111111111111"
	todoA   = "22222222-2222-4222-8222-222222222222"
	cardURL = "https://a2a.example.com:8443/a2a?api_key=s3cret"
)

// fakeSender records every attempt and answers from fn, built per call.
type fakeSender struct {
	mu    sync.Mutex
	calls []int // the attempt numbers it was asked to send
	fn    func(ctx context.Context, r Relay, attempt int) (int, error)
}

func (f *fakeSender) Send(ctx context.Context, r Relay, attempt int) (int, error) {
	f.mu.Lock()
	fn := f.fn
	f.calls = append(f.calls, attempt)
	f.mu.Unlock()
	if fn == nil {
		return 200, nil
	}
	return fn(ctx, r, attempt)
}

func (f *fakeSender) attemptCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// counters is a race-safe in-memory Metrics.
type counters struct {
	mu       sync.Mutex
	relays   map[string]int64
	attempts map[string]int64
}

func (c *counters) bump(m map[string]int64, k string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m[k]++
}

func (c *counters) RelayRelay(outcome string) {
	c.bump(c.relays, outcome)
}

func (c *counters) RelayAttempt(result string) {
	c.bump(c.attempts, result)
}

func (c *counters) get(m map[string]int64, k string) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return m[k]
}

// harness is a worker with a fast backoff, a JSON log and its counters.
type harness struct {
	w      *Worker
	sender *fakeSender
	log    *bytes.Buffer
	m      *counters
	drop   atomic.Int64
	done   chan Delivery

	abandoned []string // todo ids OnAbandon was given; read only after Stop
}

func newHarness(t *testing.T, size int, fn func(context.Context, Relay, int) (int, error)) *harness {
	t.Helper()
	h := &harness{sender: &fakeSender{fn: fn}, m: &counters{relays: map[string]int64{}, attempts: map[string]int64{}}, done: make(chan Delivery, 64)}
	h.log = &bytes.Buffer{}
	h.w = New(Options{
		Sender: h.sender, Log: slog.New(slog.NewJSONHandler(h.log, nil)), QueueSize: size, Workers: 2,
		AttemptTimeout: 200 * time.Millisecond, Backoff: []time.Duration{time.Millisecond, time.Millisecond},
		Metrics: h.m, OnDrop: func() { h.drop.Add(1) }, OnDelivery: func(d Delivery) { h.done <- d },
	})
	return h
}

// start runs the worker until stop is called, then waits for it to return.
func (h *harness) start(t *testing.T) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() { defer close(ended); h.w.Run(ctx) }()
	return func() {
		cancel()
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Error("worker did not stop within 5s of its context ending")
		}
	}
}

// lines parses every log line the worker wrote.
func (h *harness) lines(t *testing.T) []map[string]any {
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

// waitDelivery returns the next finished relay.
func (h *harness) waitDelivery(t *testing.T) Delivery {
	t.Helper()
	select {
	case d := <-h.done:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("no delivery finished within 5s")
		return Delivery{}
	}
}

func testRelay(id string) Relay {
	return Relay{PeerID: peerA, EndpointID: "ep-1", TodoID: id, Queue: "inbox", URL: cardURL, Work: map[string]any{"k": "v"}}
}

func TestWorkerWritesNothingToStorage(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "worker.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range f.Imports {
		if p := strings.Trim(imp.Path.Value, `"`); strings.HasPrefix(p, "github.com/stump-wtf/switchboard/internal/store") ||
			strings.HasPrefix(p, "github.com/stump-wtf/switchboard/internal/db") {
			t.Errorf("the relay worker must not hold a store (REQ-4: no persisted pending deliveries), imports %s", p)
		}
	}
}

// TestQueueOverflowDrops: a full queue drops the relay, logs one warning carrying the peer and
// todo ids and no URL, counts the drop, and sends nothing.
func TestQueueOverflowDrops(t *testing.T) {
	h := newHarness(t, 1, nil)
	if !h.w.Enqueue(testRelay(todoA)) {
		t.Fatal("first relay was dropped from an empty queue")
	}
	if h.w.Enqueue(testRelay("todo-2")) {
		t.Fatal("second relay was queued past capacity 1")
	}
	if h.w.Dropped() != 1 || h.drop.Load() != 1 || h.m.get(h.m.relays, OutcomeDropped) != 1 {
		t.Fatalf("drops: counter %d, hook %d, metric %d", h.w.Dropped(), h.drop.Load(), h.m.get(h.m.relays, OutcomeDropped))
	}
	lines := h.lines(t)
	if len(lines) != 1 || lines[0]["level"] != "WARN" || lines[0]["msg"] != "agent relay dropped" {
		t.Fatalf("want exactly one drop warning, got %v", lines)
	}
	for k, want := range map[string]string{"reason": "queue_full", "peer": peerA, "todo": "todo-2"} {
		if lines[0][k] != want {
			t.Errorf("drop line %s = %v, want %q", k, lines[0][k], want)
		}
	}
	assertNoURL(t, h.log.String())
	if h.sender.attemptCount() != 0 {
		t.Error("a dropped relay was sent")
	}
}

// assertNoURL fails when any log output carries the card URL or any part of it.
func assertNoURL(t *testing.T, out string) {
	t.Helper()
	for _, part := range []string{cardURL, "a2a.example.com", "api_key", "s3cret", "/a2a", "https://"} {
		if strings.Contains(out, part) {
			t.Errorf("log output carries URL part %q:\n%s", part, out)
		}
	}
}

// TestAttemptBudget covers the acceptance criteria: three timeouts are three attempts and a
// failed relay; a 404 is one attempt and no retry; a rejected_ssrf refusal dials nothing more.
func TestAttemptBudget(t *testing.T) {
	t.Run("timeouts", func(t *testing.T) {
		h := newHarness(t, 4, func(context.Context, Relay, int) (int, error) { return 0, ErrTimeout })
		stop := h.start(t)
		defer stop()
		h.w.Enqueue(testRelay(todoA))
		d := h.waitDelivery(t)
		if d.Delivered || d.Attempts != 3 || d.Result != ResultTimeout || d.Status != nil {
			t.Errorf("delivery = %+v", d)
		}
		if h.m.get(h.m.relays, OutcomeFailed) != 1 || h.m.get(h.m.relays, OutcomeDelivered) != 0 {
			t.Errorf("relay outcomes: %v", h.m.relays)
		}
		if h.m.get(h.m.attempts, ResultTimeout) != 3 || h.sender.attemptCount() != 3 {
			t.Errorf("attempts: metric %d, sent %d", h.m.get(h.m.attempts, ResultTimeout), h.sender.attemptCount())
		}
	})
	t.Run("404", func(t *testing.T) {
		h := newHarness(t, 4, func(context.Context, Relay, int) (int, error) { return 404, nil })
		stop := h.start(t)
		defer stop()
		h.w.Enqueue(testRelay(todoA))
		d := h.waitDelivery(t)
		if d.Delivered || d.Attempts != 1 || d.Result != Result4xx || d.Status == nil || *d.Status != 404 {
			t.Errorf("delivery = %+v", d)
		}
		if h.m.get(h.m.attempts, Result4xx) != 1 || h.sender.attemptCount() != 1 {
			t.Errorf("a 404 was retried: attempts %d", h.sender.attemptCount())
		}
	})
	t.Run("ssrf", func(t *testing.T) {
		h := newHarness(t, 4, func(context.Context, Relay, int) (int, error) { return 0, ErrRejectedSSRF })
		stop := h.start(t)
		defer stop()
		h.w.Enqueue(testRelay(todoA))
		d := h.waitDelivery(t)
		if d.Delivered || d.Attempts != 1 || d.Result != ResultRejectedSSRF {
			t.Errorf("delivery = %+v", d)
		}
		if h.m.get(h.m.attempts, ResultRejectedSSRF) != 1 {
			t.Error("rejected_ssrf was not counted")
		}
	})
}

// TestDelivered: a 503 then a 200 is two attempts and one delivered relay; a caller's message id
// is kept across attempts.
func TestDelivered(t *testing.T) {
	seen := make(chan string, 2)
	h := newHarness(t, 4, func(_ context.Context, r Relay, attempt int) (int, error) {
		seen <- r.MessageID
		if attempt == 1 {
			return 503, nil
		}
		return 200, nil
	})
	stop := h.start(t)
	defer stop()
	r := testRelay(todoA)
	r.MessageID = "msg_fixed"
	h.w.Enqueue(r)
	if d := h.waitDelivery(t); !d.Delivered || d.Attempts != 2 {
		t.Errorf("delivery = %+v", d)
	}
	close(seen)
	for id := range seen {
		if id != "msg_fixed" {
			t.Errorf("attempt carried message id %q", id)
		}
	}
	if h.m.get(h.m.relays, OutcomeDelivered) != 1 || h.m.get(h.m.attempts, Result5xx) != 1 || h.m.get(h.m.attempts, Result2xx) != 1 {
		t.Errorf("counters relays %v attempts %v", h.m.relays, h.m.attempts)
	}
}

// TestAttemptTimeoutBoundsTheAttempt: a sender that honours its context is cut off by the
// per-attempt deadline and recorded as a timeout, not left waiting on the peer.
func TestAttemptTimeoutBoundsTheAttempt(t *testing.T) {
	h := newHarness(t, 4, func(ctx context.Context, _ Relay, _ int) (int, error) {
		<-ctx.Done()
		return 0, ctx.Err() //nolint:staticcheck // the fake returns the cancellation like a transport would
	})
	h.w.opts.AttemptTimeout = 30 * time.Millisecond
	start := time.Now()
	d := h.w.Deliver(context.Background(), testRelay(todoA))
	if d.Result != ResultTimeout || d.Attempts != 3 || time.Since(start) > 2*time.Second {
		t.Errorf("delivery = %+v in %s", d, time.Since(start))
	}
}

// TestAttemptLogLines: every attempt writes one structured line with the peer id, todo id,
// attempt number and outcome, and no line carries a URL.
func TestAttemptLogLines(t *testing.T) {
	h := newHarness(t, 4, func(_ context.Context, _ Relay, attempt int) (int, error) {
		if attempt < 3 {
			return 503, nil
		}
		return 200, nil
	})
	h.w.Deliver(context.Background(), testRelay(todoA))
	var attempts []map[string]any
	for _, l := range h.lines(t) {
		if l["msg"] == "agent relay attempt" {
			attempts = append(attempts, l)
		}
	}
	if len(attempts) != 3 {
		t.Fatalf("want one line per attempt, got %d: %v", len(attempts), h.lines(t))
	}
	for i, l := range attempts {
		for k, want := range map[string]any{"peer": peerA, "todo": todoA, "message": attempts[0]["message"],
			"attempt": float64(i + 1), "result": []string{Result5xx, Result5xx, Result2xx}[i]} {
			if l[k] != want {
				t.Errorf("attempt line %d: %s = %v, want %v", i+1, k, l[k], want)
			}
		}
		if l["level"] != map[int]string{0: "WARN", 1: "WARN", 2: "INFO"}[i] {
			t.Errorf("attempt line %d level %v", i+1, l["level"])
		}
	}
	assertNoURL(t, h.log.String())
}

// TestShutdownAbandonsInFlight: cancelling the lifecycle context ends a blocked attempt and Run
// returns; the abandoned relay has no outcome and no retry.
func TestShutdownAbandonsInFlight(t *testing.T) {
	entered := make(chan struct{}, 1)
	h := newHarness(t, 4, func(ctx context.Context, _ Relay, _ int) (int, error) {
		entered <- struct{}{}
		<-ctx.Done()
		return 0, ctx.Err()
	})
	stop := h.start(t)
	h.w.Enqueue(testRelay(todoA))
	<-entered
	stop()
	select {
	case d := <-h.done:
		t.Errorf("an abandoned relay produced an outcome: %+v", d)
	default:
	}
	if h.m.get(h.m.relays, OutcomeFailed) != 0 {
		t.Error("shutdown was counted as a failed relay")
	}
}

// TestConcurrentEnqueueIsLossless: with no worker draining, every relay is either queued or
// counted as dropped, never both and never neither (the drop counter and the queue are shared by
// many producers). Run under -race.
func TestConcurrentEnqueueIsLossless(t *testing.T) {
	const n, size = 500, 7
	h := newHarness(t, size, nil)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.w.Enqueue(testRelay("todo"))
		}()
	}
	wg.Wait()
	if got := h.w.Dropped() + int64(len(h.w.queue)); got != n || h.w.Dropped() != n-size {
		t.Errorf("dropped %d + queued %d = %d, want %d", h.w.Dropped(), len(h.w.queue), got, n)
	}
	if h.m.get(h.m.relays, OutcomeDropped) != n-size {
		t.Errorf("dropped metric = %d", h.m.get(h.m.relays, OutcomeDropped))
	}
}

// TestConcurrentDeliveriesCountExactly: many relays through several workers produce one delivered
// outcome and one attempt each. Run under -race.
func TestConcurrentDeliveriesCountExactly(t *testing.T) {
	h := newHarness(t, 256, nil)
	stop := h.start(t)
	defer stop()
	const n = 200
	for i := 0; i < n; i++ {
		h.w.Enqueue(testRelay("todo"))
	}
	for i := 0; i < n; i++ {
		if d := h.waitDelivery(t); !d.Delivered || d.Attempts != 1 {
			t.Fatalf("delivery %d = %+v", i, d)
		}
	}
	if h.m.get(h.m.relays, OutcomeDelivered) != n || h.m.get(h.m.attempts, Result2xx) != n {
		t.Errorf("relays %v attempts %v", h.m.relays, h.m.attempts)
	}
}

// TestNewDefaults pins the spec's fixed values.
func TestNewDefaults(t *testing.T) {
	w := New(Options{})
	for _, c := range []struct {
		got, want any
	}{{cap(w.queue), DefaultQueueSize}, {w.opts.Workers, DefaultWorkers}, {w.opts.AttemptTimeout, DefaultAttemptTimeout},
		{w.opts.MaxAttempts, MaxAttempts}} {
		if c.got != c.want {
			t.Errorf("default = %v, want %v", c.got, c.want)
		}
	}
	if !slices.Equal(w.opts.Backoff, DefaultBackoff) {
		t.Errorf("backoff = %v", w.opts.Backoff)
	}
	if w := New(Options{QueueSize: 5, MaxAttempts: 99}); cap(w.queue) != 5 || w.opts.MaxAttempts != MaxAttemptsCeiling {
		t.Errorf("overrides: cap %d attempts %d", cap(w.queue), w.opts.MaxAttempts)
	}
	if !newMessageIDMatcher(newMessageID()) {
		t.Error("message id is not msg_ plus a 26-character ULID")
	}
	TestMessageIDsAreUniquePerRelay(t)
}

func newMessageIDMatcher(id string) bool {
	if len(id) != 30 || !strings.HasPrefix(id, "msg_") {
		return false
	}
	for _, c := range id[4:] {
		if !strings.ContainsRune("0123456789ABCDEFGHJKMNPQRSTVWXYZ", c) {
			return false
		}
	}
	return true
}

// TestAttemptLogCarriesDuration: the attempt line's duration_ms measures the attempt itself, not
// the bookkeeping after it (it was started after the sender returned, so it always read 0).
func TestAttemptLogCarriesDuration(t *testing.T) {
	h := newHarness(t, 4, func(context.Context, Relay, int) (int, error) {
		time.Sleep(20 * time.Millisecond)
		return 200, nil
	})
	h.w.Deliver(context.Background(), testRelay(todoA))
	for _, l := range h.lines(t) {
		if l["msg"] != "agent relay attempt" {
			continue
		}
		if d, _ := l["duration_ms"].(float64); d < 15 {
			t.Errorf("duration_ms = %v for a 20ms attempt", l["duration_ms"])
		}
		return
	}
	t.Fatal("no attempt line")
}

// Stop must not return while an attempt is in flight: a caller that holds the relay's claim
// releases it once Stop returns, and releasing under a sender that is still dialling would hand
// the todo to another worker while this one is still sending for it.
func TestWorkerStopWaitsForInFlightAttempt(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	h := newHarness(t, 4, func(context.Context, Relay, int) (int, error) {
		close(entered)
		<-release // holds the attempt until the test lets it go
		return 200, nil
	})
	h.w.Enqueue(Relay{PeerID: "peer-1", TodoID: "todo-1"})
	go func() { h.w.Run(context.Background()) }()
	<-entered

	stopped := make(chan struct{})
	go func() { h.w.Stop(); close(stopped) }()
	select {
	case <-stopped:
		t.Fatal("Stop returned while an attempt was in flight")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not return after the attempt ended")
	}
	// The attempt that was in flight is not abandoned: it ended on its own terms.
	select {
	case d := <-h.done:
		if d.Attempts != 1 {
			t.Fatalf("delivery = %+v, want the one attempt that was in flight", d)
		}
	default:
		t.Fatal("the in-flight attempt produced no delivery")
	}
}

// A relay still queued when the worker stops is never attempted, and OnAbandon is told about it
// so nothing is held on its behalf after shutdown.
func TestWorkerStopAbandonsQueuedRelays(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	h := newHarness(t, 4, func(context.Context, Relay, int) (int, error) {
		close(entered)
		<-release
		return 200, nil
	})
	h.w.opts.Workers = 1
	h.w.opts.OnAbandon = func(r Relay) { h.abandoned = append(h.abandoned, r.TodoID) } // set before Run
	h.w.Enqueue(Relay{PeerID: "peer-1", TodoID: "todo-1"})
	h.w.Enqueue(Relay{PeerID: "peer-1", TodoID: "todo-2"})
	go func() { h.w.Run(context.Background()) }()
	<-entered
	go func() { h.w.Stop() }()
	// Give Stop time to cancel, then let the in-flight attempt finish.
	time.Sleep(50 * time.Millisecond)
	close(release)
	h.w.Stop()
	if len(h.abandoned) != 1 || h.abandoned[0] != "todo-2" {
		t.Fatalf("abandoned = %v, want only the relay still queued at stop", h.abandoned)
	}
	if d := <-h.done; d.TodoID != "todo-1" || !d.Delivered {
		t.Fatalf("the attempt that finished at shutdown = %+v, want todo-1 delivered", d)
	}
}

// A relay the shutdown catches after an attempt was already sent is not left without a report:
// OnAbandon or OnDelivery (a failure) is how a caller that holds something on its behalf (the
// relay-held claim, SPEC-0040 REQ-1) gives it back, so an unreported path held the claim until the
// lease lapsed. Which of the two it is depends on when the cancel lands: caught between attempts or
// mid-attempt it is abandoned; landing just before the next attempt's start check it is a failure.
func TestWorkerStopReportsARelayCutOffAfterAnAttempt(t *testing.T) {
	for _, name := range []string{"backoff interrupted", "attempt cut short"} {
		t.Run(name, func(t *testing.T) {
			cutShort := name == "attempt cut short"
			h := newHarness(t, 4, func(ctx context.Context, _ Relay, _ int) (int, error) {
				if cutShort {
					<-ctx.Done()
					return 0, ctx.Err()
				}
				return 0, ErrRetryable
			})
			h.w.opts.Backoff = []time.Duration{time.Hour, time.Hour}
			h.w.opts.Workers = 1
			var abandoned atomic.Int32
			h.w.opts.OnAbandon = func(Relay) { abandoned.Add(1) }
			h.w.Enqueue(Relay{PeerID: "peer-1", TodoID: "todo-1"})
			go func() { h.w.Run(context.Background()) }()
			deadline := time.After(5 * time.Second)
			for h.sender.attemptCount() == 0 {
				select {
				case <-deadline:
					t.Fatal("no attempt was sent")
				default:
					time.Sleep(time.Millisecond)
				}
			}
			h.w.Stop()
			var d Delivery
			select {
			case d = <-h.done:
			default:
			}
			switch {
			case cutShort && abandoned.Load() != 1:
				t.Fatalf("OnAbandon called %d times, want 1: the cut-off attempt has no outcome", abandoned.Load())
			case !cutShort && abandoned.Load() == 0 && (d.Delivered || d.TodoID != "todo-1"):
				t.Fatalf("the cut-off relay was neither abandoned nor reported failed: abandoned=%d delivery=%+v", abandoned.Load(), d)
			}
		})
	}
}

// The shutdown drain has a total bound (#648, from the #654 review). Each abandoned relay is handed
// back through a store write bounded at 5 s, so a full queue draining while the store is down would
// hold shutdown one relay at a time past its grace period. Past the bound the rest are left for the
// lease reaper and counted in one log line.
// TestWorkerStopBoundsTheDrain: the shutdown drain hands queued relays back only until its bound
// passes; the rest are left for the lease reaper and counted in one line. It is driven by an
// injected clock, not the wall: each slow hand-back (250 ms) moves the clock, so the first two
// relays are handed back (the second ends past the 300 ms bound) and the other four are undrained — the same answer under -race
// and under load, with no elapsed-time assertion.
func TestWorkerStopBoundsTheDrain(t *testing.T) {
	var abandoned atomic.Int64
	var clock atomic.Int64 // nanoseconds since the drain began
	h := newHarness(t, 8, nil)
	h.w.opts.Workers = 0 // nothing delivers: every relay stays queued for the drain
	h.w.opts.DrainTimeout = 300 * time.Millisecond
	h.w.clock = func() time.Time { return time.Unix(0, clock.Load()) }
	h.w.opts.OnAbandon = func(Relay) {
		abandoned.Add(1)
		clock.Add(int64(250 * time.Millisecond)) // one slow store write
	}
	for i := 0; i < 6; i++ {
		h.w.Enqueue(Relay{PeerID: "peer-1", TodoID: "todo-1", MessageID: "m"})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan struct{})
	go func() { defer close(ended); h.w.Run(ctx) }()
	cancel()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the drain was not bounded")
	}
	if n := abandoned.Load(); n != 2 {
		t.Fatalf("handed back %d of 6, want exactly the two whose hand-backs began inside the bound", n)
	}
	var bounded map[string]any
	for _, l := range h.lines(t) {
		if l["msg"] == "agent relay drain bounded" {
			bounded = l
		}
	}
	if bounded == nil || bounded["undrained"].(float64) != 4 || bounded["timeout_ms"].(float64) != 300 {
		t.Fatalf("drain line = %v, want 4 undrained of 6", bounded)
	}
}

// TestMessageIDsAreUniquePerRelay checks the property SPEC-0040 REQ-2 leans on: the message id of
// one relay differs from another's, while the time prefix is really the time. A mint that kept only
// the lowest 5 bits (one character, 32 possible ids) failed here on every run, where two relays
// collided only now and then.
func TestMessageIDsAreUniquePerRelay(t *testing.T) {
	seen := make(map[string]struct{}, 256)
	for i := 0; i < 256; i++ {
		id := newMessageID()
		if !newMessageIDMatcher(id) {
			t.Fatalf("message id %q is not msg_ plus a 26-character ULID", id)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("message id %q minted twice in %d relays", id, i+1)
		}
		seen[id] = struct{}{}
		// The first 10 characters carry the millisecond time, the last 16 the 80 random bits:
		// neither may be all zeros.
		if strings.Trim(id[4:14], "0") == "" {
			t.Fatalf("message id %q carries no time", id)
		}
		if strings.Trim(id[14:], "0") == "" {
			t.Fatalf("message id %q carries no random bits", id)
		}
	}
}
