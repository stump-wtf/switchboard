package a2a

// Tests for the outbound push-delivery engine (SPEC-0019 #67). The store fake stands in for
// *store.Store across the two reads the dispatcher rides — the per-transition config list and the
// per-attempt reload — so the whole worker pool runs against an in-memory ledger, while the
// receivers are real httptest TLS servers. The receiver is on 127.0.0.1, so the validator
// allowlists exactly 127.0.0.1/32 and resolves "example.com" (a name the httptest certificate
// covers) to it: every request therefore also proves the pinned dial and TLS verification against
// the URL's host.
//
// Governing: SPEC-0019 REQ "Authenticated, Retried Delivery", REQ "Delivery Deduplication",
// REQ "Error Handling Standards", REQ "Concurrency Safety"; design.md "Delivery triggers off the
// same commit hook as everything else", "At-least-once delivery with a sequence number, not
// exactly-once", "No automatic redirect following on delivery".

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/buildinfo"
	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/store"
)

// pushStore is an in-memory PushDispatchStore: the per-transition config list plus the per-attempt
// reload, with hooks for deleting or failing a config mid-delivery.
type pushStore struct {
	mu      sync.Mutex
	configs []store.PushConfig
	// onGet runs inside GetPushConfig before the answer, so a test can delete a config mid-flight.
	onGet func(id string)
	// getErr, when set, fails GetPushConfig (a store outage on the pre-attempt reload).
	getErr error
	// listErr, when set, fails ListPushConfigs (the dispatch read).
	listErr error
}

func newPushStore() *pushStore {
	return &pushStore{}
}

func (s *pushStore) add(cfg store.PushConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.configs = append(s.configs, cfg)
}

func (s *pushStore) delete(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.configs[:0]
	for _, c := range s.configs {
		if c.ID != id {
			kept = append(kept, c)
		}
	}
	s.configs = kept
}

func (s *pushStore) ListPushConfigs(_ context.Context, taskID string) ([]store.PushConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listErr != nil {
		return nil, s.listErr
	}
	var out []store.PushConfig
	for _, c := range s.configs {
		if c.TaskID == taskID {
			out = append(out, c)
		}
	}
	return out, nil
}

func (s *pushStore) GetPushConfig(_ context.Context, id, taskID string) (store.PushConfig, error) {
	s.mu.Lock()
	onGet, getErr := s.onGet, s.getErr
	s.mu.Unlock()
	if onGet != nil {
		onGet(id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if getErr != nil {
		return store.PushConfig{}, getErr
	}
	for _, c := range s.configs {
		if c.ID == id && c.TaskID == taskID {
			return c, nil
		}
	}
	return store.PushConfig{}, store.ErrNotFound
}

// pushRecv is an httptest TLS server recording every request and answering from a script.
type pushRecv struct {
	srv      *httptest.Server
	mu       sync.Mutex
	requests []pushHit
	statuses []int // answered in order; the last repeats
	redirect string
	delay    time.Duration // slept before answering, set through slow
}

type pushHit struct {
	header http.Header
	body   []byte
	at     time.Time
}

func newPushRecv(t *testing.T, statuses ...int) *pushRecv {
	t.Helper()
	r := &pushRecv{statuses: statuses}
	r.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.requests = append(r.requests, pushHit{header: req.Header.Clone(), body: body, at: time.Now()})
		status := http.StatusNoContent
		if len(r.statuses) > 0 {
			status = r.statuses[min(len(r.requests)-1, len(r.statuses)-1)]
		}
		redirect, delay := r.redirect, r.delay
		r.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		if redirect != "" {
			w.Header().Set("Location", redirect)
		}
		w.WriteHeader(status)
		_, _ = w.Write(bytes.Repeat([]byte("x"), 128<<10)) // more than the dispatcher may read
	}))
	t.Cleanup(r.srv.Close)
	return r
}

// slow makes the receiver hold every answer for d, standing in for a slow webhook consumer.
func (r *pushRecv) slow(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.delay = d
}

func (r *pushRecv) got() []pushHit {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.requests)
}

// url is the receiver's URL under the name its certificate covers.
func (r *pushRecv) url(path string) string {
	u, _ := url.Parse(r.srv.URL)
	return "https://example.com:" + u.Port() + path
}

func (r *pushRecv) tlsConfig() *tls.Config {
	pool := x509.NewCertPool()
	pool.AddCert(r.srv.Certificate())
	return &tls.Config{RootCAs: pool}
}

// pushMapResolver answers lookups from a fixed host→IP map, so the guard's verdicts are
// deterministic and the DNS-rebinding scenario is drivable without real DNS.
type pushMapResolver struct {
	mu sync.Mutex
	m  map[string]string
}

func (r *pushMapResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ip, ok := r.m[host]; ok {
		return []net.IPAddr{{IP: net.ParseIP(ip)}}, nil
	}
	return nil, errors.New("no such host")
}

// pushCountMetrics counts the dispatcher's two counter seams.
type pushCountMetrics struct {
	mu         sync.Mutex
	deliveries map[string]int
	attempts   map[string]int
}

func newPushCountMetrics() *pushCountMetrics {
	return &pushCountMetrics{deliveries: map[string]int{}, attempts: map[string]int{}}
}

func (c *pushCountMetrics) PushDelivery(outcome string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deliveries[outcome]++
}

func (c *pushCountMetrics) PushAttempt(result string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attempts[result]++
}

func (c *pushCountMetrics) snapshot() (map[string]int, map[string]int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := func(m map[string]int) map[string]int {
		out := map[string]int{}
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	return cp(c.deliveries), cp(c.attempts)
}

// newPushLockedLogger is a text logger whose writes are serialized, so a test can read the buffer
// while dispatcher workers are still logging.
func newPushLockedLogger(buf *bytes.Buffer, mu *sync.Mutex) *slog.Logger {
	return slog.New(slog.NewTextHandler(pushLockedWriter{buf: buf, mu: mu}, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

type pushLockedWriter struct {
	buf *bytes.Buffer
	mu  *sync.Mutex
}

func (w pushLockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

type pushHarness struct {
	d       *PushDispatcher
	st      *pushStore
	rcv     *pushRecv
	res     *pushMapResolver
	met     *pushCountMetrics
	done    chan PushDelivery
	log     *bytes.Buffer
	logMu   *sync.Mutex
	cancel  context.CancelFunc
	stopped chan struct{}
}

// newPushHarness starts a dispatcher against st and rcv, allowlisting only 127.0.0.1/32.
func newPushHarness(t *testing.T, st *pushStore, rcv *pushRecv, mutate ...func(*PushDispatcherOptions)) *pushHarness {
	t.Helper()
	h := &pushHarness{
		st:    st,
		rcv:   rcv,
		res:   &pushMapResolver{m: map[string]string{"example.com": "127.0.0.1"}},
		met:   newPushCountMetrics(),
		done:  make(chan PushDelivery, 64),
		log:   &bytes.Buffer{},
		logMu: &sync.Mutex{},
	}
	allow, err := push.ParseCIDRList("127.0.0.1/32")
	if err != nil {
		t.Fatal(err)
	}
	o := PushDispatcherOptions{
		Store:          st,
		Validator:      push.New(push.WithAllowCIDRs(allow...), push.WithResolver(h.res)),
		Workers:        2,
		AttemptTimeout: 2 * time.Second,
		MaxAttempts:    3,
		Backoff:        []time.Duration{20 * time.Millisecond, 20 * time.Millisecond},
		TLSConfig:      rcv.tlsConfig(),
		Metrics:        h.met,
		OnDelivery:     func(dl PushDelivery) { h.done <- dl },
		Log:            newPushLockedLogger(h.log, h.logMu),
	}
	for _, m := range mutate {
		m(&o)
	}
	h.d = NewPushDispatcher(o)
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.stopped = make(chan struct{})
	go func() { h.d.Run(ctx); close(h.stopped) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-h.stopped:
		case <-time.After(10 * time.Second):
			t.Error("dispatcher did not stop within 10s of cancellation")
		}
	})
	return h
}

func (h *pushHarness) wait(t *testing.T) PushDelivery {
	t.Helper()
	select {
	case dl := <-h.done:
		return dl
	case <-time.After(15 * time.Second):
		t.Fatal("no delivery finished within 15s")
		return PushDelivery{}
	}
}

// quiet asserts nothing more finishes for a moment.
func (h *pushHarness) quiet(t *testing.T) {
	t.Helper()
	select {
	case dl := <-h.done:
		t.Fatalf("unexpected delivery: %+v", dl)
	case <-time.After(300 * time.Millisecond):
	}
}

func (h *pushHarness) logLines() string {
	h.logMu.Lock()
	defer h.logMu.Unlock()
	return h.log.String()
}

// pushTodo mints a todo fixture for the given task id and state.
func pushTodo(id, queue, state string) store.Todo {
	return store.Todo{
		ID:         id,
		EndpointID: "ep-push",
		Queue:      queue,
		Source:     "gitea",
		Kind:       "pull_request",
		Title:      "PR #" + id,
		State:      state,
		Payload:    []byte(`{"body":"issue body","repo":"stump.wtf/switchboard"}`),
		CreatedAt:  time.Now().UTC(),
	}
}

func pushConfig(id, taskID, rawURL string) store.PushConfig {
	return store.PushConfig{ID: id, TaskID: taskID, URL: rawURL, CreatedAt: time.Now().UTC()}
}

func strPtr(s string) *string { return &s }

// Scenario "Successful delivery on first attempt": a 2xx ends the delivery after one attempt, with
// the Task body, the correlation headers, and both counters landing.
func TestPushDeliversOnFirstAttempt(t *testing.T) {
	t.Parallel()
	rcv := newPushRecv(t)
	st := newPushStore()
	st.add(pushConfig("pc-1", "td-1", rcv.url("/hook")))
	h := newPushHarness(t, st, rcv)

	td := pushTodo("td-1", "reviews", "pending")
	h.d.Enqueue("created", td)
	dl := h.wait(t)
	if !dl.Delivered || dl.Attempts != 1 || dl.Status == nil || *dl.Status != http.StatusNoContent || dl.Result != PushResult2xx {
		t.Fatalf("delivery = %+v, want delivered on attempt 1 with 204/2xx", dl)
	}
	if dl.ConfigID != "pc-1" || dl.TaskID != "td-1" {
		t.Errorf("delivery ids = %q/%q, want pc-1/td-1", dl.ConfigID, dl.TaskID)
	}
	reqs := rcv.got()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1 (no retry on a first-attempt 2xx)", len(reqs))
	}
	r := reqs[0]
	if got := r.header.Get("Content-Type"); got != "application/json" {
		t.Errorf("content-type = %q, want application/json", got)
	}
	if got := r.header.Get("User-Agent"); got != "switchboard/"+buildinfo.Get().Version {
		t.Errorf("user-agent = %q, want switchboard/%s", got, buildinfo.Get().Version)
	}
	if got := r.header.Get("X-Switchboard-Sequence"); got != "1" {
		t.Errorf("X-Switchboard-Sequence = %q, want 1 (the task's first transition)", got)
	}
	// The creation transition carries the full Task projection.
	var task Task
	if err := json.Unmarshal(r.body, &task); err != nil {
		t.Fatalf("body is not a Task: %v (%s)", err, r.body)
	}
	if task.ID != "td-1" || task.Kind != "task" || task.ContextID != "reviews" {
		t.Errorf("task = %+v, want id td-1, kind task, contextId reviews", task)
	}
	if task.Status.State != TaskStateSubmitted {
		t.Errorf("status = %q, want submitted (pending projects to submitted)", task.Status.State)
	}
	notes, attempts := h.met.snapshot()
	if notes[PushOutcomeDelivered] != 1 || attempts[PushResult2xx] != 1 {
		t.Errorf("metrics: deliveries %v attempts %v, want one delivered and one 2xx", notes, attempts)
	}
}

// pushBody projects each transition verb onto the A2A StreamResponse shape: the full Task for a
// creation or a completion, the status-update event otherwise, with final marking a terminal state.
func TestPushBodyShapes(t *testing.T) {
	t.Parallel()
	t.Run("created carries the full Task", func(t *testing.T) {
		td := pushTodo("td-a", "ops", "pending")
		body, err := pushBody("created", td)
		if err != nil {
			t.Fatalf("pushBody: %v", err)
		}
		var task Task
		if err := json.Unmarshal(body, &task); err != nil {
			t.Fatalf("body is not a Task: %v", err)
		}
		if task.ID != "td-a" || task.Kind != "task" || task.Status.State != TaskStateSubmitted {
			t.Errorf("task = %+v", task)
		}
	})
	t.Run("done carries the full Task with the result artifact", func(t *testing.T) {
		td := pushTodo("td-b", "ops", "done")
		td.Result = []byte(`{"verdict":"approved"}`)
		td.CompletedAt = ptrTime(time.Now().UTC())
		body, err := pushBody("done", td)
		if err != nil {
			t.Fatalf("pushBody: %v", err)
		}
		var task Task
		if err := json.Unmarshal(body, &task); err != nil {
			t.Fatalf("body is not a Task: %v", err)
		}
		if task.Status.State != TaskStateCompleted {
			t.Errorf("status = %q, want completed", task.Status.State)
		}
		if len(task.Artifacts) != 1 {
			t.Fatalf("artifacts = %+v, want one (the completion result)", task.Artifacts)
		}
	})
	t.Run("claimed is a non-final status update", func(t *testing.T) {
		td := pushTodo("td-c", "ops", "claimed")
		td.ClaimedAt = ptrTime(time.Now().UTC())
		body, err := pushBody("claimed", td)
		if err != nil {
			t.Fatalf("pushBody: %v", err)
		}
		var ev TaskStatusUpdateEvent
		if err := json.Unmarshal(body, &ev); err != nil {
			t.Fatalf("body is not a status-update event: %v", err)
		}
		if ev.Kind != "status-update" || ev.TaskID != "td-c" || ev.Status.State != TaskStateWorking {
			t.Errorf("event = %+v, want status-update for td-c in working", ev)
		}
		if ev.Final {
			t.Errorf("final = true, want false (working is not terminal)")
		}
	})
	t.Run("failed is a final status update", func(t *testing.T) {
		td := pushTodo("td-d", "ops", "failed")
		body, err := pushBody("failed", td)
		if err != nil {
			t.Fatalf("pushBody: %v", err)
		}
		var ev TaskStatusUpdateEvent
		if err := json.Unmarshal(body, &ev); err != nil {
			t.Fatalf("body is not a status-update event: %v", err)
		}
		if ev.Status.State != TaskStateFailed || !ev.Final {
			t.Errorf("event = %+v, want failed and final", ev)
		}
	})
}

func TestIsTerminalTaskState(t *testing.T) {
	t.Parallel()
	for s, want := range map[TaskState]bool{
		TaskStateCompleted: true, TaskStateFailed: true, TaskStateCanceled: true, TaskStateRejected: true,
		TaskStateSubmitted: false, TaskStateWorking: false, TaskStateInputRequired: false,
		TaskStateAuthRequired: false, TaskStateUnknown: false,
	} {
		if got := isTerminalTaskState(s); got != want {
			t.Errorf("isTerminalTaskState(%q) = %v, want %v", s, got, want)
		}
	}
}

// Scenario "Retries are bounded and recorded": an unreachable receiver retries to the cap, then the
// exhausted failure is recorded — not dropped — and Enqueue never waited.
func TestPushUnreachableRetriesBounded(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close() // nothing listens here now
	rcv := newPushRecv(t)
	st := newPushStore()
	st.add(pushConfig("pc-1", "td-1", "https://example.com:"+strconv.Itoa(port)+"/"))
	h := newPushHarness(t, st, rcv, func(o *PushDispatcherOptions) {
		o.AttemptTimeout = time.Second
		o.MaxAttempts = 3
		o.Backoff = []time.Duration{20 * time.Millisecond, 20 * time.Millisecond}
	})

	start := time.Now()
	h.d.Enqueue("created", pushTodo("td-1", "reviews", "pending"))
	if took := time.Since(start); took > 50*time.Millisecond {
		t.Fatalf("Enqueue blocked for %v", took)
	}
	dl := h.wait(t)
	if dl.Delivered || dl.Attempts != 3 || dl.Status != nil || dl.Result != PushResultNetwork || !errors.Is(dl.Err, ErrPushRetryable) {
		t.Fatalf("delivery = %+v, want 3 failed network attempts", dl)
	}
	notes, attempts := h.met.snapshot()
	if notes[PushOutcomeFailed] != 1 || attempts[PushResultNetwork] != 3 {
		t.Errorf("metrics: deliveries %v attempts %v, want one failed and three network", notes, attempts)
	}
	// The exhausted-retry failure is logged with the config id, task id, attempt count and reason.
	out := h.logLines()
	if !bytes.Contains([]byte(out), []byte("a2a push delivery failed")) ||
		!bytes.Contains([]byte(out), []byte("pc-1")) ||
		!bytes.Contains([]byte(out), []byte("td-1")) ||
		!bytes.Contains([]byte(out), []byte("attempts=3")) {
		t.Errorf("exhausted failure not logged with context:\n%s", out)
	}
}

// Scenario "A slow receiver does not block other deliveries": a black-hole target ordered first must
// not hold back a live sibling's first attempt behind its own attempt timeouts and retries.
func TestPushSlowReceiverIsolated(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	dead := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select { // a black hole: hold the request until the client gives up
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(dead.Close)
	t.Cleanup(func() { close(release) })
	deadURL, _ := url.Parse(dead.URL)

	rcv := newPushRecv(t)
	st := newPushStore()
	st.add(pushConfig("a-dead", "td-1", "https://example.com:"+deadURL.Port()+"/")) // listed first
	st.add(pushConfig("b-live", "td-1", rcv.url("/live")))
	h := newPushHarness(t, st, rcv, func(o *PushDispatcherOptions) {
		o.AttemptTimeout = time.Second
		o.Backoff = []time.Duration{300 * time.Millisecond, 300 * time.Millisecond}
	})

	start := time.Now()
	h.d.Enqueue("created", pushTodo("td-1", "reviews", "pending"))
	first := h.wait(t)
	if first.ConfigID != "b-live" || !first.Delivered {
		t.Fatalf("first finished delivery = %+v, want b-live delivered while a-dead is still retrying", first)
	}
	// Serially, b-live would wait out a-dead's three 1s timeouts and two backoffs (about 3.6s).
	if took := time.Since(start); took >= time.Second {
		t.Fatalf("b-live was delivered after %v: the dead sibling held it back", took)
	}
	second := h.wait(t)
	if second.ConfigID != "a-dead" || second.Delivered || second.Attempts != 3 || second.Result != PushResultTimeout {
		t.Fatalf("dead hook delivery = %+v, want 3 timeouts", second)
	}
}

// Scenario "Duplicate delivery is detectable by the receiver": a retry after an ambiguous failure
// carries the same sequence number as the original.
func TestPushRetryKeepsSequence(t *testing.T) {
	t.Parallel()
	rcv := newPushRecv(t, http.StatusServiceUnavailable, http.StatusAccepted)
	st := newPushStore()
	st.add(pushConfig("pc-1", "td-1", rcv.url("/hook")))
	h := newPushHarness(t, st, rcv)

	h.d.Enqueue("created", pushTodo("td-1", "reviews", "pending"))
	dl := h.wait(t)
	reqs := rcv.got()
	if !dl.Delivered || dl.Attempts != 2 || len(reqs) != 2 {
		t.Fatalf("delivery = %+v with %d requests, want delivered on attempt 2", dl, len(reqs))
	}
	if reqs[0].header.Get("X-Switchboard-Sequence") != reqs[1].header.Get("X-Switchboard-Sequence") {
		t.Fatalf("sequence changed between attempts: %q then %q",
			reqs[0].header.Get("X-Switchboard-Sequence"), reqs[1].header.Get("X-Switchboard-Sequence"))
	}
	if reqs[0].header.Get("X-Switchboard-Sequence") != "1" {
		t.Errorf("sequence = %q, want 1", reqs[0].header.Get("X-Switchboard-Sequence"))
	}
	// The bodies are byte-identical across the retry: the same transition re-sent, not a new one.
	if !bytes.Equal(reqs[0].body, reqs[1].body) {
		t.Errorf("retry body differs from the original")
	}
}

// Scenario "Sequence numbers stay monotonic under concurrent transitions": two transitions for the
// same task committing in rapid succession get strictly increasing, never colliding numbers, and a
// burst from many goroutines stays collision-free under the race detector.
func TestPushRapidTransitionsMonotonicSeq(t *testing.T) {
	t.Parallel()
	rcv := newPushRecv(t)
	st := newPushStore()
	st.add(pushConfig("pc-1", "td-1", rcv.url("/hook")))
	h := newPushHarness(t, st, rcv, func(o *PushDispatcherOptions) { o.Workers = 4 })

	h.d.Enqueue("created", pushTodo("td-1", "reviews", "pending"))
	h.d.Enqueue("claimed", pushTodo("td-1", "reviews", "claimed"))
	first, second := h.wait(t), h.wait(t)
	h.quiet(t)

	reqs := rcv.got()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2", len(reqs))
	}
	seqs := make([]string, 0, len(reqs))
	for _, r := range reqs {
		seqs = append(seqs, r.header.Get("X-Switchboard-Sequence"))
	}
	slices.Sort(seqs)
	if seqs[0] != "1" || seqs[1] != "2" {
		t.Errorf("sequence numbers = %v, want strictly increasing {1, 2}", seqs)
	}
	if first.TaskID != "td-1" || second.TaskID != "td-1" {
		t.Errorf("delivery task ids = %q/%q, want td-1", first.TaskID, second.TaskID)
	}

	// A burst from many goroutines: every transition gets a distinct number, no collisions.
	burst := newPushRecv(t)
	st2 := newPushStore()
	st2.add(pushConfig("pc-b", "td-burst", burst.url("/hook")))
	h2 := newPushHarness(t, st2, burst, func(o *PushDispatcherOptions) { o.Workers = 8 })
	const n = 40
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			h2.d.Enqueue("claimed", pushTodo("td-burst", "reviews", "claimed"))
		}(i)
	}
	wg.Wait()
	seen := map[string]bool{}
	deadline := time.Now().Add(15 * time.Second)
	for len(seen) < n && time.Now().Before(deadline) {
		for _, r := range burst.got() {
			seen[r.header.Get("X-Switchboard-Sequence")] = true
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(seen) != n {
		t.Fatalf("distinct sequence numbers = %d, want %d (no collisions)", len(seen), n)
	}
	for i := 1; i <= n; i++ {
		if !seen[strconv.Itoa(i)] {
			t.Errorf("sequence number %d missing from %v", i, len(seen))
		}
	}
}

// taskSeqBook mints per-task monotonic counters that are safe for concurrent use.
func TestTaskSeqBook(t *testing.T) {
	t.Parallel()
	var b taskSeqBook
	if got := b.next("t1"); got != 1 {
		t.Errorf("first next = %d, want 1", got)
	}
	if got := b.next("t1"); got != 2 {
		t.Errorf("second next = %d, want 2", got)
	}
	if got := b.next("t2"); got != 1 {
		t.Errorf("a different task restarts at 1, got %d", got)
	}
	// Concurrent minting for one task: every number distinct, forming a contiguous range.
	var cb taskSeqBook
	const n = 200
	got := make(chan uint64, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); got <- cb.next("race") }()
	}
	wg.Wait()
	close(got)
	seen := map[uint64]bool{}
	for v := range got {
		if seen[v] {
			t.Fatalf("collision: %d minted twice", v)
		}
		seen[v] = true
	}
	if len(seen) != n {
		t.Fatalf("distinct = %d, want %d", len(seen), n)
	}
	for i := uint64(1); i <= n; i++ {
		if !seen[i] {
			t.Fatalf("missing %d", i)
		}
	}
}

// Scenario "Redirect is a failure": a 3xx is not followed — its Location has not been
// SSRF-validated — and the redirect failure retries to the cap, then is recorded.
func TestPushRedirectIsFailure(t *testing.T) {
	t.Parallel()
	// A second server stands in for the redirect Location; it must receive nothing.
	var targetHits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	rcv := newPushRecv(t, http.StatusFound)
	rcv.redirect = target.URL + "/landed"
	st := newPushStore()
	st.add(pushConfig("pc-1", "td-1", rcv.url("/hook")))
	h := newPushHarness(t, st, rcv, func(o *PushDispatcherOptions) { o.MaxAttempts = 3 })

	h.d.Enqueue("created", pushTodo("td-1", "reviews", "pending"))
	dl := h.wait(t)
	if dl.Delivered || dl.Attempts != 3 || dl.Status == nil || *dl.Status != http.StatusFound ||
		dl.Result != PushResult3xx || !errors.Is(dl.Err, ErrPushRedirect) {
		t.Fatalf("delivery = %+v, want 3 redirect failures ending 3xx", dl)
	}
	if n := len(rcv.got()); n != 3 {
		t.Errorf("receiver saw %d requests, want 3 (one per attempt, redirect not followed)", n)
	}
	// The Location target got nothing: the redirect was surfaced, not followed.
	if n := targetHits.Load(); n != 0 {
		t.Errorf("redirect target received %d requests, want 0 (redirect not followed)", n)
	}
}

// Delivery-time SSRF re-validation: the guard re-resolves before every attempt. A resolver outage is
// a retryable network error or a timeout; an address-policy refusal fails closed without connecting.
func TestPushSSRFRevalidation(t *testing.T) {
	t.Parallel()

	t.Run("rebind to a disallowed address fails closed", func(t *testing.T) {
		rcv := newPushRecv(t)
		st := newPushStore()
		st.add(pushConfig("pc-1", "td-1", rcv.url("/hook")))
		// example.com now resolves to a private address the guard refuses; nothing is dialled.
		h := newPushHarness(t, st, rcv, func(o *PushDispatcherOptions) {
			o.Validator = push.New(push.WithResolver(&pushMapResolver{m: map[string]string{"example.com": "10.0.0.7"}}))
		})
		h.d.Enqueue("created", pushTodo("td-1", "reviews", "pending"))
		dl := h.wait(t)
		if dl.Delivered || dl.Result != PushResultRejectedSSRF || !errors.Is(dl.Err, ErrPushRejectedSSRF) || dl.Attempts != 1 {
			t.Fatalf("delivery = %+v, want one rejected_ssrf attempt", dl)
		}
		if n := len(rcv.got()); n != 0 {
			t.Fatalf("a rebound target received %d requests, want 0", n)
		}
	})

	t.Run("transient resolver failure then success", func(t *testing.T) {
		rcv := newPushRecv(t)
		st := newPushStore()
		st.add(pushConfig("pc-1", "td-1", rcv.url("/hook")))
		res := &flakyPushResolver{fails: 1, err: &net.DNSError{Err: "server misbehaving", Name: "example.com", IsTemporary: true}}
		// The receiver is on 127.0.0.1, so the replacement guard must carry the same loopback
		// exemption the harness validator does, or the successful attempt never gets to dial.
		allow, err := push.ParseCIDRList("127.0.0.1/32")
		if err != nil {
			t.Fatal(err)
		}
		h := newPushHarness(t, st, rcv, func(o *PushDispatcherOptions) {
			o.Validator = push.New(push.WithAllowCIDRs(allow...), push.WithResolver(res))
		})
		h.d.Enqueue("created", pushTodo("td-1", "reviews", "pending"))
		dl := h.wait(t)
		if !dl.Delivered || dl.Attempts != 2 || dl.Result != PushResult2xx {
			t.Fatalf("delivery = %+v, want delivered on attempt 2 after one DNS failure", dl)
		}
		if n := len(rcv.got()); n != 1 {
			t.Errorf("receiver saw %d requests, want 1", n)
		}
	})

	t.Run("persistent lookup timeout", func(t *testing.T) {
		rcv := newPushRecv(t)
		st := newPushStore()
		st.add(pushConfig("pc-1", "td-1", rcv.url("/hook")))
		res := &flakyPushResolver{fails: 100, err: &net.DNSError{Err: "i/o timeout", Name: "example.com", IsTimeout: true}}
		h := newPushHarness(t, st, rcv, func(o *PushDispatcherOptions) {
			o.Validator = push.New(push.WithResolver(res))
		})
		h.d.Enqueue("created", pushTodo("td-1", "reviews", "pending"))
		dl := h.wait(t)
		if dl.Delivered || dl.Attempts != 3 || dl.Result != PushResultTimeout ||
			!errors.Is(dl.Err, ErrPushTimeout) || errors.Is(dl.Err, ErrPushRejectedSSRF) {
			t.Fatalf("delivery = %+v, want 3 timeout attempts and no SSRF classification", dl)
		}
		if n := len(rcv.got()); n != 0 {
			t.Errorf("an unresolved host received %d requests, want 0", n)
		}
	})

	t.Run("nxdomain is a network error", func(t *testing.T) {
		rcv := newPushRecv(t)
		st := newPushStore()
		st.add(pushConfig("pc-1", "td-1", rcv.url("/hook")))
		res := &flakyPushResolver{fails: 100, err: &net.DNSError{Err: "no such host", Name: "example.com", IsNotFound: true}}
		h := newPushHarness(t, st, rcv, func(o *PushDispatcherOptions) {
			o.Validator = push.New(push.WithResolver(res))
		})
		h.d.Enqueue("created", pushTodo("td-1", "reviews", "pending"))
		dl := h.wait(t)
		if dl.Delivered || dl.Attempts != 3 || dl.Result != PushResultNetwork || !errors.Is(dl.Err, ErrPushRetryable) {
			t.Fatalf("delivery = %+v, want 3 network attempts", dl)
		}
	})
}

// flakyPushResolver answers its first `fails` lookups with err, and 127.0.0.1 after that.
type flakyPushResolver struct {
	mu    sync.Mutex
	fails int
	err   error
	calls int
}

func (r *flakyPushResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if r.calls <= r.fails {
		return nil, r.err
	}
	return []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, nil
}

// applyPushAuth maps the stored descriptor onto the outbound request headers, in both accepted
// shapes and every scheme.
func TestApplyPushAuth(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		raw      string
		want     map[string]string // header → value; empty means "no auth header"
		wantAuth string            // Authorization value, when one is set
	}{
		"absent": {raw: "", want: map[string]string{}},
		"bearer credentials shape": {
			raw:      `{"scheme":"bearer","credentials":"peer-token"}`,
			wantAuth: "Bearer peer-token",
		},
		"bearer secret shape": {
			raw:      `{"scheme":"bearer","secret":"peer-token"}`,
			wantAuth: "Bearer peer-token",
		},
		"api key default header": {
			raw:  `{"scheme":"api_key","secret":"k"}`,
			want: map[string]string{"X-API-Key": "k"},
		},
		"api key named header": {
			raw:  `{"scheme":"api_key","header":"X-Custom-Key","secret":"k"}`,
			want: map[string]string{"X-Custom-Key": "k"},
		},
		"none carries no header": {raw: `{"scheme":"none"}`, want: map[string]string{}},
		"custom scheme rides Authorization": {
			raw:      `{"scheme":"basic","credentials":"dXNlcjpwYXNz"}`,
			wantAuth: "basic dXNlcjpwYXNz",
		},
		"scheme case preserved on the wire": {
			raw:      `{"scheme":"Bearer","credentials":"t"}`,
			wantAuth: "Bearer t",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := http.Header{}
			var raw []byte
			if tc.raw != "" {
				raw = []byte(tc.raw)
			}
			if err := applyPushAuth(h, raw); err != nil {
				t.Fatalf("applyPushAuth: %v", err)
			}
			for k, v := range tc.want {
				if got := h.Get(k); got != v {
					t.Errorf("%s = %q, want %q", k, got, v)
				}
			}
			if tc.wantAuth != "" {
				if got := h.Get("Authorization"); got != tc.wantAuth {
					t.Errorf("Authorization = %q, want %q", got, tc.wantAuth)
				}
			} else if len(tc.want) == 0 && h.Get("Authorization") != "" {
				t.Errorf("Authorization = %q, want none", h.Get("Authorization"))
			}
		})
	}
	t.Run("secret wins over credentials", func(t *testing.T) {
		h := http.Header{}
		if err := applyPushAuth(h, []byte(`{"scheme":"bearer","secret":"s","credentials":"c"}`)); err != nil {
			t.Fatalf("applyPushAuth: %v", err)
		}
		if got := h.Get("Authorization"); got != "Bearer s" {
			t.Errorf("Authorization = %q, want Bearer s", got)
		}
	})
	t.Run("bearer without a secret is refused", func(t *testing.T) {
		h := http.Header{}
		err := applyPushAuth(h, []byte(`{"scheme":"bearer"}`))
		if !errors.Is(err, ErrInvalidPeerAuth) {
			t.Fatalf("err = %v, want ErrInvalidPeerAuth", err)
		}
	})
	t.Run("not a JSON object is refused", func(t *testing.T) {
		h := http.Header{}
		err := applyPushAuth(h, []byte(`bearer`))
		if !errors.Is(err, ErrInvalidPeerAuth) {
			t.Fatalf("err = %v, want ErrInvalidPeerAuth", err)
		}
	})
}

// The configured authentication descriptor rides the outbound request, and the caller's token is
// echoed for correlation.
func TestPushAuthAndToken(t *testing.T) {
	t.Parallel()
	rcv := newPushRecv(t)
	st := newPushStore()
	cfg := pushConfig("pc-1", "td-1", rcv.url("/hook"))
	cfg.Token = strPtr("correlate-me")
	cfg.Authentication = []byte(`{"scheme":"bearer","credentials":"peer-token"}`)
	st.add(cfg)
	h := newPushHarness(t, st, rcv)

	h.d.Enqueue("created", pushTodo("td-1", "reviews", "pending"))
	dl := h.wait(t)
	if !dl.Delivered {
		t.Fatalf("delivery = %+v, want delivered", dl)
	}
	r := rcv.got()[0]
	if got := r.header.Get("Authorization"); got != "Bearer peer-token" {
		t.Errorf("Authorization = %q, want Bearer peer-token", got)
	}
	if got := r.header.Get("X-Switchboard-Token"); got != "correlate-me" {
		t.Errorf("X-Switchboard-Token = %q, want correlate-me", got)
	}

	// A config without a token or descriptor goes out unauthenticated and without the token header.
	rcv2 := newPushRecv(t)
	st2 := newPushStore()
	st2.add(pushConfig("pc-2", "td-2", rcv2.url("/hook")))
	h2 := newPushHarness(t, st2, rcv2)
	h2.d.Enqueue("created", pushTodo("td-2", "reviews", "pending"))
	if dl2 := h2.wait(t); !dl2.Delivered {
		t.Fatalf("delivery = %+v, want delivered", dl2)
	}
	r2 := rcv2.got()[0]
	if got := r2.header.Get("Authorization"); got != "" {
		t.Errorf("Authorization = %q, want none for an absent descriptor", got)
	}
	if got := r2.header.Get("X-Switchboard-Token"); got != "" {
		t.Errorf("X-Switchboard-Token = %q, want none for an absent token", got)
	}
}

// The per-destination-host rate limit sheds excess deliveries to the same host, counted and logged,
// while a different host keeps its own bucket.
func TestPushRateLimited(t *testing.T) {
	t.Parallel()
	rcv := newPushRecv(t)
	st := newPushStore()
	st.add(pushConfig("pc-1", "td-1", rcv.url("/a")))
	st.add(pushConfig("pc-2", "td-1", rcv.url("/b")))
	h := newPushHarness(t, st, rcv, func(o *PushDispatcherOptions) { o.RatePerMinute = 2 })

	// Two configs share the host bucket (burst 2): both pass. A third transition is rate-limited.
	h.d.Enqueue("created", pushTodo("td-1", "reviews", "pending"))
	h.wait(t)
	h.wait(t)
	// Push past the burst: every config of these transitions is shed, so no further delivery
	// finishes and quiet holds; each shed is counted and logged.
	h.d.Enqueue("claimed", pushTodo("td-1", "reviews", "claimed"))
	h.d.Enqueue("done", pushTodo("td-1", "reviews", "done"))
	h.quiet(t)
	if h.d.Dropped() < 1 {
		t.Errorf("Dropped = %d, want at least one rate_limited shed past the burst", h.d.Dropped())
	}
	out := h.logLines()
	if !bytes.Contains([]byte(out), []byte("rate_limited")) {
		t.Errorf("rate limit not logged:\n%s", out)
	}
}

func TestPushHostLimiter(t *testing.T) {
	t.Parallel()
	l := newPushHostLimiter(120)
	now := time.Unix(1_700_000_000, 0)
	for i := 0; i < 120; i++ {
		if !l.allow("hook.example:443", now) {
			t.Fatalf("burst refused at %d", i)
		}
	}
	if l.allow("hook.example:443", now) {
		t.Fatal("121st attempt in the same instant allowed")
	}
	if !l.allow("other.example:443", now) {
		t.Fatal("limits leak across hosts")
	}
	if !l.allow("hook.example:443", now.Add(500*time.Millisecond)) {
		t.Fatal("bucket did not refill at 2/s")
	}
}

func TestPushHostKey(t *testing.T) {
	t.Parallel()
	if got := pushHostKey("https://hook.example:8443/a", "pc-1"); got != "hook.example:8443" {
		t.Errorf("pushHostKey = %q, want hook.example:8443", got)
	}
	if got := pushHostKey("https://hook.example/a", "pc-1"); got != "hook.example" {
		t.Errorf("pushHostKey = %q, want hook.example", got)
	}
	// An unparseable URL falls back to the config id: the bucket still bounds it.
	if got := pushHostKey(":://bad url", "pc-9"); got != "pc-9" {
		t.Errorf("pushHostKey fallback = %q, want pc-9", got)
	}
}

func TestPushBackoff(t *testing.T) {
	t.Parallel()
	// A fixed schedule is indexed by attempt-2 and clamped to its last entry.
	sched := []time.Duration{100 * time.Millisecond, 250 * time.Millisecond}
	if got := pushBackoff(sched, 2); got != 100*time.Millisecond {
		t.Errorf("attempt 2 = %v, want 100ms", got)
	}
	if got := pushBackoff(sched, 3); got != 250*time.Millisecond {
		t.Errorf("attempt 3 = %v, want 250ms", got)
	}
	if got := pushBackoff(sched, 9); got != 250*time.Millisecond {
		t.Errorf("attempt 9 = %v, want the clamped last entry 250ms", got)
	}
	// The computed schedule doubles from one second, capped at thirty.
	if got := pushBackoff(nil, 2); got != time.Second {
		t.Errorf("computed attempt 2 = %v, want 1s", got)
	}
	if got := pushBackoff(nil, 3); got != 2*time.Second {
		t.Errorf("computed attempt 3 = %v, want 2s", got)
	}
	if got := pushBackoff(nil, 6); got != 16*time.Second {
		t.Errorf("computed attempt 6 = %v, want 16s", got)
	}
	if got := pushBackoff(nil, 20); got != pushBackoffCap {
		t.Errorf("computed attempt 20 = %v, want the cap %v", got, pushBackoffCap)
	}
}

func TestSleepCtxCancels(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if sleepCtx(ctx, time.Hour) {
		t.Fatal("sleepCtx ignored cancellation")
	}
	if !sleepCtx(context.Background(), time.Millisecond) {
		t.Fatal("sleepCtx did not wait out a short delay")
	}
}

// A config deleted between attempts stops the next one, and the delivery still finishes once with
// the attempt already sent counted as its failure.
func TestPushConfigDeleteStopsRetries(t *testing.T) {
	t.Parallel()
	rcv := newPushRecv(t, http.StatusServiceUnavailable)
	st := newPushStore()
	st.add(pushConfig("pc-1", "td-1", rcv.url("/hook")))
	// The reload before attempt 1 still sees the row, so attempt 1 goes out; the reload before
	// attempt 2 finds it gone. One delivery is driven by one worker, so the plain counter needs
	// no lock.
	gets := 0
	st.mu.Lock()
	st.onGet = func(string) {
		gets++
		if gets >= 2 {
			st.delete("pc-1")
		}
	}
	st.mu.Unlock()
	h := newPushHarness(t, st, rcv)

	h.d.Enqueue("created", pushTodo("td-1", "reviews", "pending"))
	dl := h.wait(t)
	// Attempt 1's reload runs before onGet removes the row, so attempt 1 still goes out; attempt 2's
	// reload finds nothing and stops the delivery with attempt 1's 503 as its last result.
	if dl.Delivered || dl.Attempts != 1 || dl.Result != PushResult5xx {
		t.Fatalf("delivery = %+v, want failed after attempt 1's 503", dl)
	}
	if n := len(rcv.got()); n != 1 {
		t.Errorf("receiver saw %d requests, want only attempt 1", n)
	}
	out := h.logLines()
	if !bytes.Contains([]byte(out), []byte("config deleted")) {
		t.Errorf("early stop not logged as config deleted:\n%s", out)
	}
}

// Every config of a task becomes its own delivery job, all riding the same transition sequence
// number, so one config's retries never delay a sibling's first attempt.
func TestPushMultiConfigFanout(t *testing.T) {
	t.Parallel()
	rcv := newPushRecv(t)
	st := newPushStore()
	st.add(pushConfig("pc-1", "td-1", rcv.url("/a")))
	st.add(pushConfig("pc-2", "td-1", rcv.url("/b")))
	h := newPushHarness(t, st, rcv)

	h.d.Enqueue("created", pushTodo("td-1", "reviews", "pending"))
	dl1, dl2 := h.wait(t), h.wait(t)
	h.quiet(t)
	if dl1.ConfigID == dl2.ConfigID {
		t.Fatalf("both deliveries came from %q, want two distinct configs", dl1.ConfigID)
	}
	reqs := rcv.got()
	if len(reqs) != 2 {
		t.Fatalf("requests = %d, want 2 (one per config)", len(reqs))
	}
	for _, r := range reqs {
		if got := r.header.Get("X-Switchboard-Sequence"); got != "1" {
			t.Errorf("X-Switchboard-Sequence = %q, want 1 (one transition, one sequence)", got)
		}
	}
}

// Graceful shutdown: cancelling the lifecycle context lets every worker return, Stopped closes, and
// a post-shutdown Enqueue is shed as "stopped" rather than landing in a queue nobody drains.
func TestPushGracefulShutdown(t *testing.T) {
	t.Parallel()
	rcv := newPushRecv(t)
	rcv.slow(150 * time.Millisecond)
	st := newPushStore()
	st.add(pushConfig("pc-1", "td-1", rcv.url("/hook")))
	h := newPushHarness(t, st, rcv)

	h.d.Enqueue("created", pushTodo("td-1", "reviews", "pending"))
	if dl := h.wait(t); !dl.Delivered {
		t.Fatalf("delivery = %+v, want delivered", dl)
	}
	h.cancel()
	select {
	case <-h.stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return within 10s of cancellation")
	}
	// A transition arriving after shutdown is shed as "stopped", counted, and never queued.
	drops := make(chan string, 4)
	h.d2() // no-op guard kept explicit below
	_ = drops
	h2dropped := h.d.Dropped()
	h.d.Enqueue("claimed", pushTodo("td-1", "reviews", "claimed"))
	if h.d.Dropped() != h2dropped+1 {
		t.Errorf("Dropped = %d, want %d (the post-shutdown enqueue is shed)", h.d.Dropped(), h2dropped+1)
	}
	out := h.logLines()
	if !bytes.Contains([]byte(out), []byte("reason=stopped")) {
		t.Errorf("post-shutdown drop not logged as stopped:\n%s", out)
	}
}

// d2 is a no-op kept so the shutdown test reads explicitly; it exists only to keep the call site
// obvious without changing behaviour.
func (h *pushHarness) d2() {}

// Queue overflow sheds the excess transition, counted and logged with the task id, never blocking
// the commit path.
func TestPushQueueFullDrop(t *testing.T) {
	t.Parallel()
	rcv := newPushRecv(t)
	st := newPushStore()
	st.add(pushConfig("pc-1", "td-1", rcv.url("/hook")))
	drops := make(chan string, 8)
	// The receiver is on 127.0.0.1, so the guard carries the same loopback exemption the harness
	// validator does; without it the attempt would be refused before it ever dialled.
	qAllow, err := push.ParseCIDRList("127.0.0.1/32")
	if err != nil {
		t.Fatal(err)
	}
	d := NewPushDispatcher(PushDispatcherOptions{
		Store:       st,
		Validator:   push.New(push.WithAllowCIDRs(qAllow...), push.WithResolver(&pushMapResolver{m: map[string]string{"example.com": "127.0.0.1"}})),
		QueueSize:   1,
		Workers:     1,
		TLSConfig:   rcv.tlsConfig(),
		MaxAttempts: 1,
		OnDrop:      func(r string) { drops <- r },
	})
	// Not running yet: the queue holds one notice, and the second is dropped before any match.
	d.Enqueue("created", pushTodo("td-1", "reviews", "pending"))
	d.Enqueue("claimed", pushTodo("td-1", "reviews", "claimed"))
	if d.Dropped() != 1 {
		t.Fatalf("Dropped = %d, want 1 (the queue holds one)", d.Dropped())
	}
	select {
	case r := <-drops:
		if r != "queue_full" {
			t.Errorf("drop reason = %q, want queue_full", r)
		}
	case <-time.After(time.Second):
		t.Fatal("no drop observed")
	}
	notes, _ := newPushCountMetrics().snapshot() // sanity: a fresh counter starts empty
	if len(notes) != 0 {
		t.Errorf("fresh metrics = %v, want empty", notes)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stopped := make(chan struct{})
	go func() { d.Run(ctx); close(stopped) }()
	// The queued notice is dispatched and delivered; once the receiver holds it, cancelling the
	// lifecycle context lets every worker return and Run close stopped. Run returns only when ctx
	// is done, so cancelling here — not in t.Cleanup, which runs after the body — is what keeps
	// the wait below from deadlocking.
	deadline := time.Now().Add(10 * time.Second)
	for len(rcv.got()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return within 10s of cancellation")
	}
	if n := len(rcv.got()); n != 1 {
		t.Errorf("receiver saw %d requests, want 1 (the queued notice)", n)
	}
}
