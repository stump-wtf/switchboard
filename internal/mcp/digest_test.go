package mcp

// The clock-in digest on one instance (SPEC-0022 REQ "Clock-In Digest", issue #466): one frame
// per transition to one streaming session, counts and queue names only, marked only after a
// successful write, and never re-delivered. Assertions are on what the session's stream received.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"net/http/httptest"

	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
)

// digestFakeStore is the presence fake plus the digest's count and mark. It stands for the rows:
// summary is what the backlog holds, and every mark is recorded with the ids it was scoped to.
type digestFakeStore struct {
	*presenceFakeStore

	mu         sync.Mutex
	summary    map[string][]store.DigestTodo
	marks      [][]string
	markAt     []time.Time
	summaryErr error
	markErr    error

	// surfaced stands for last_ringed_at: when each todo was last surfaced, which in the fake is
	// only by a digest's mark. The reconnect digest counts only what is older than its window, or
	// never surfaced (digest_reconnect_test.go).
	surfaced    map[string]time.Time
	reconnectN  int // reads of the reconnect summary
	surfacedErr error

	// reconnectStarted/reconnectGate hold the next reconnect backlog read in flight
	// (blockReconnectRead): the read closes reconnectStarted and waits for reconnectGate, without
	// holding f.mu so the test can still set a backlog. Test-only barrier, no wall-clock wait.
	reconnectStarted chan struct{}
	reconnectGate    chan struct{}

	// clock is the fake's database clock, which the real mark stamps with (store.MarkDigestRung).
	// A harness on an injected time sets it, so `surfaced` reads on the same clock as the window.
	clock func() time.Time
}

// PendingReconnectTodosSummary is the store's rule: the backlog less every todo surfaced since
// the window's start. Never surfaced always counts.
func (f *digestFakeStore) PendingReconnectTodosSummary(_ context.Context, endpointID string, since time.Time) ([]store.DigestTodo, error) {
	f.mu.Lock()
	f.reconnectN++
	started, gate := f.reconnectStarted, f.reconnectGate
	f.reconnectStarted = nil
	f.mu.Unlock()
	if started != nil {
		close(started)
	}
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.surfacedErr != nil {
		return nil, f.surfacedErr
	}
	var out []store.DigestTodo
	for _, d := range f.summary[endpointID] {
		if at, ok := f.surfaced[d.ID]; !ok || at.Before(since) {
			out = append(out, d)
		}
	}
	return out, nil
}

// reconnectReads is how many times the reconnect summary was read.
func (f *digestFakeStore) reconnectReads() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reconnectN
}

// blockReconnectRead holds the next reconnect backlog read in flight: it closes the returned
// started channel on entry and blocks until release is called. Test-only barrier.
func (f *digestFakeStore) blockReconnectRead() (started <-chan struct{}, release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	start := make(chan struct{})
	gate := make(chan struct{})
	f.reconnectStarted = start
	f.reconnectGate = gate
	var once sync.Once
	return start, func() { once.Do(func() { close(gate) }) }
}

func newDigestFakeStore() *digestFakeStore {
	return &digestFakeStore{presenceFakeStore: newPresenceFakeStore(), summary: map[string][]store.DigestTodo{},
		surfaced: map[string]time.Time{}}
}

func (f *digestFakeStore) PendingDoorbellTodosSummary(_ context.Context, endpointID string) ([]store.DigestTodo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.summaryErr != nil {
		return nil, f.summaryErr
	}
	return append([]store.DigestTodo(nil), f.summary[endpointID]...), nil
}

func (f *digestFakeStore) MarkDigestRung(_ context.Context, _ string, ids []string) (int64, error) {
	at := time.Now() // the database clock the real mark stamps with
	if f.clock != nil {
		at = f.clock()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.markErr != nil {
		return 0, f.markErr
	}
	f.marks = append(f.marks, append([]string(nil), ids...))
	f.markAt = append(f.markAt, at)
	for _, id := range ids {
		f.surfaced[id] = at
	}
	return int64(len(ids)), nil
}

func (f *digestFakeStore) markCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.marks)
}

// setBacklog is the endpoint's push-eligible pending todos, oldest first.
func (f *digestFakeStore) setBacklog(endpointID string, todos ...store.DigestTodo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.summary[endpointID] = todos
}

// backlog is n todos across two queues, with titles no digest may carry.
func backlog(n int, oldest time.Time) []store.DigestTodo {
	out := make([]store.DigestTodo, 0, n)
	for i := 0; i < n; i++ {
		queue := "reviews"
		if i%2 == 1 {
			queue = "lane-m"
		}
		out = append(out, store.DigestTodo{
			ID: "td_secret_" + strings.Repeat("x", i+1), Queue: queue, CreatedAt: oldest.Add(time.Duration(i) * time.Minute),
		})
	}
	return out
}

func aReturn(endpointID string, reason string, at time.Time) presence.Transition {
	return presence.Transition{EndpointID: endpointID, Slug: "agent-a-11111111", From: presence.Out, To: presence.In,
		ChangedBy: "shift", ChangedAt: at, Reason: reason}
}

func newDigestServer(t *testing.T, f *digestFakeStore, token string) (*Handler, <-chan notification) {
	t.Helper()
	return newDigestServerWithLog(t, f, token, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// newDigestServerWithLog is newDigestServer with the handler's log captured. It returns only
// after the stream-open hook (the reconnect digest and catch-up ring) has finished, waiting on
// the hook's signal rather than a fixed delay, so a test's backlog set after it returns is never
// read by the reconnect digest (#677).
func newDigestServerWithLog(t *testing.T, f *digestFakeStore, token string, log *slog.Logger) (*Handler, <-chan notification) {
	t.Helper()
	h := New(f, log)
	t.Cleanup(h.Close)
	opened := make(chan struct{})
	var once sync.Once
	h.mu.Lock()
	h.streamOpenHook = func(*mcpSession) { once.Do(func() { close(opened) }) }
	h.mu.Unlock()
	ts := newServerFor(t, h)
	sess := rawInitialize(t, ts.URL+"/mcp/agent-a-11111111", token)
	events, _ := sess.openStream()
	waitForStream(t, h, sess.id)
	select {
	case <-opened:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream-open hook (reconnect digest) never finished")
	}
	return h, events
}

// TestDigestFixtureWaitsForTheStreamOpenHook is the regression check for #677: newDigestServer
// must not return while the stream-open work (the reconnect digest) is still in flight, or a
// test's backlog set after it returns races the reconnect digest's read. Holding the reconnect
// read on a gate proves the fixture waits without a wall-clock sleep.
func TestDigestFixtureWaitsForTheStreamOpenHook(t *testing.T) {
	f := newDigestFakeStore()
	token := vend(t, f.fakeStore, "agent-a-11111111", []string{"reviews"}, []string{"list_todos"})
	started, release := f.blockReconnectRead()

	done := make(chan struct{})
	var events <-chan notification
	go func() {
		defer close(done)
		_, events = newDigestServer(t, f, token)
	}()

	select {
	case <-started:
	case <-done:
		t.Fatal("newDigestServer returned before the reconnect digest read the backlog")
	}
	// The reconnect digest is in flight: the fixture must still be waiting for it.
	select {
	case <-done:
		t.Fatal("newDigestServer returned before the stream-open hook finished")
	default:
	}
	f.setBacklog(harnessEndpointID, backlog(2, time.Now())...)
	release()
	<-done
	if f.markCount() != 1 {
		t.Fatalf("the reconnect digest marked %d time(s), want 1", f.markCount())
	}
	digestMeta(t, expectDigest(t, events, "the reconnect digest"), presence.ReasonReconnect, "2")
}

// newServerFor mounts a Handler built by the test.
func newServerFor(t *testing.T, h *Handler) *httptest.Server {
	t.Helper()
	r := chi.NewRouter()
	r.Mount("/mcp", h.Routes())
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	return ts
}

// digestsClosedFor reports whether the session's pump has exited and drained its digests.
func (h *Handler) digestsClosedFor(s *mcpSession) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return s.digestsClosed
}

// waitForStream blocks until the session's hanging GET is being served, which is what makes it a
// streaming session (mcpSession.streaming) and so a digest's target.
func waitForStream(t *testing.T, h *Handler, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		s := h.sessions[sessionID]
		open := s != nil && s.streaming()
		h.mu.Unlock()
		if open {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the session's notification stream never opened")
}

func expectNoDigest(t *testing.T, events <-chan notification, why string) {
	t.Helper()
	select {
	case n := <-events:
		t.Fatalf("%s: the session received a frame: %+v", why, n)
	case <-time.After(400 * time.Millisecond):
	}
}

func expectDigest(t *testing.T, events <-chan notification, why string) notification {
	t.Helper()
	select {
	case n := <-events:
		return n
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: no digest arrived", why)
		return notification{}
	}
}

// SPEC-0011 scenario "Digest carries counts, not content" and SPEC-0022 scenario "Shift start":
// seven todos across two queues yield ONE frame with kind=digest, pending=7, the sorted queue
// list, the reason, no todo_id, and no title; then the seven counted ids are marked, and the
// same transition delivered again — by the claimant's own broadcast, or by a second call —
// produces nothing.
func TestClockInDigestIsOneFrameOfCounts(t *testing.T) {
	f := newDigestFakeStore()
	token := vend(t, f.fakeStore, "agent-a-11111111", []string{"reviews", "lane-m"}, []string{"list_todos", "claim"})
	h, events := newDigestServer(t, f, token)
	todos := backlog(7, time.Now().Add(-90*time.Minute))
	f.setBacklog(harnessEndpointID, todos...)

	tr := aReturn(harnessEndpointID, presence.ReasonShiftStart, time.Now())
	// The claimant delivers on claiming and then hears its own broadcast: one frame, not two.
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); h.DeliverDigest(tr) }()
	}
	wg.Wait()

	n := expectDigest(t, events, "shift start")
	if n.Method != notificationChannel {
		t.Fatalf("method = %q", n.Method)
	}
	meta := n.Params.Meta
	if meta["kind"] != "digest" || meta["pending"] != "7" || meta["queues"] != "lane-m,reviews" || meta["reason"] != "shift_start" {
		t.Fatalf("meta = %v", meta)
	}
	if _, has := meta["todo_id"]; has {
		t.Fatalf("a digest names a todo: %v", meta)
	}
	if c := n.Params.Content; strings.Contains(c, "\n") || !strings.Contains(c, "7 todos") ||
		!strings.Contains(c, `"reviews" (4)`) || !strings.Contains(c, `"lane-m" (3)`) || !strings.Contains(c, "1h30m") {
		t.Fatalf("content = %q, want one line of counts, queue names and the oldest age", c)
	}
	for _, td := range todos {
		if strings.Contains(n.Params.Content, td.ID) {
			t.Fatalf("the digest content names todo %s", td.ID)
		}
	}
	if f.markCount() != 1 {
		t.Fatalf("marked %d times, want once", f.markCount())
	}
	if len(f.marks[0]) != 7 || f.marks[0][0] != todos[0].ID || f.marks[0][6] != todos[6].ID {
		t.Fatalf("marked %v, want exactly the seven counted ids", f.marks[0])
	}
	expectNoDigest(t, events, "after the digest")

	// At-most-once: the same transition is never delivered to this session again, however it
	// arrives; the endpoint's NEXT return is a new transition and gets its own.
	h.DeliverDigest(tr)
	expectNoDigest(t, events, "the same transition again")
	f.setBacklog(harnessEndpointID, backlog(1, time.Now())...)
	next := tr
	next.ChangedAt = tr.ChangedAt.Add(time.Minute)
	next.Reason = presence.ReasonClockIn
	h.DeliverDigest(next)
	n = expectDigest(t, events, "the next return")
	if n.Params.Meta["pending"] != "1" || n.Params.Meta["reason"] != "clock_in" {
		t.Fatalf("second digest meta = %v", n.Params.Meta)
	}
	expectNoDigest(t, events, "after the second digest")
}

// SPEC-0022 scenario "Nothing waiting": a return with an empty backlog sends nothing and marks
// nothing. A departure is never a digest.
func TestClockInDigestNeedsSomethingWaiting(t *testing.T) {
	f := newDigestFakeStore()
	token := vend(t, f.fakeStore, "agent-a-11111111", []string{"reviews"}, []string{"list_todos"})
	h, events := newDigestServer(t, f, token)

	h.DeliverDigest(aReturn(harnessEndpointID, presence.ReasonClockIn, time.Now()))
	expectNoDigest(t, events, "nothing waiting")

	tr := aReturn(harnessEndpointID, presence.ReasonClockIn, time.Now().Add(time.Second))
	tr.To = presence.Out
	f.setBacklog(harnessEndpointID, backlog(3, time.Now())...)
	h.DeliverDigest(tr)
	expectNoDigest(t, events, "a departure")
	if f.markCount() != 0 {
		t.Fatalf("marked %d times with nothing to summarize", f.markCount())
	}
}

// SPEC-0022 scenario "Transition claimed while no session can receive it": with no open stream
// here the return is recorded and dropped, nothing is marked, and opening a stream afterwards
// does not get that TRANSITION's digest later (at-most-once, not at-least-once). What the stream
// gets instead is the reconnect digest (#467, digest_reconnect_test.go), for the same backlog and
// under its own name — that is how the spec says the return is "covered by the reconnect digest
// when the first stream opens".
func TestClockInDigestWithNoOpenStreamIsDroppedNotDeferred(t *testing.T) {
	f := newDigestFakeStore()
	token := vend(t, f.fakeStore, "agent-a-11111111", []string{"reviews"}, []string{"list_todos"})
	h := New(f, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(h.Close)
	ts := newServerFor(t, h)
	// Attached, initialized, but with no notification stream.
	rawInitialize(t, ts.URL+"/mcp/agent-a-11111111", token)
	f.setBacklog(harnessEndpointID, backlog(3, time.Now())...)

	tr := aReturn(harnessEndpointID, presence.ReasonOverrideEnd, time.Now())
	h.DeliverDigest(tr)
	if f.markCount() != 0 {
		t.Fatalf("a digest nobody received marked %d times", f.markCount())
	}
	// A stream opens later: the transition's digest is not waiting for it; the reconnect one is.
	sess := rawInitialize(t, ts.URL+"/mcp/agent-a-11111111", token)
	events, _ := sess.openStream()
	waitForStream(t, h, sess.id)
	n := expectDigest(t, events, "the first stream after a dropped transition")
	digestMeta(t, n, presence.ReasonReconnect, "3")
	h.DeliverDigest(tr)
	expectNoDigest(t, events, "the transition's own digest")
}

// SPEC-0022 scenario "Digest write fails": the write to the stream fails, the failure is logged
// with endpoint and reason, the digest is dropped, and the todos keep last_ringed_at unchanged.
// The same for a session that ended before its pump took the frame.
func TestClockInDigestWriteFailureMarksNothing(t *testing.T) {
	for _, c := range []struct {
		name string
		// ended: the session's pump has exited. The digest is then refused up front rather than
		// written, and the log says so.
		ended bool
		log   string
		// want is what the line must name: the endpoint (by session or by id) and the reason.
		want []string
	}{
		{"stream rejects the write", false, "digest write failed; dropped, nothing marked", []string{"digest-agent-1234", "reason=clock_in"}},
		{"session ended before the write", true, "digest dropped: no session with an open stream", []string{"endpoint_id=ep-1", "reason=clock_in"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var buf syncBuffer
			f := newDigestFakeStore()
			f.setBacklog("ep-1", backlog(2, time.Now())...)
			h := New(f, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(h.Close)
			s := &mcpSession{
				id: "sess-digest", endpointID: "ep-1", slug: "digest-agent-1234",
				queues:    map[string]bool{"reviews": true},
				doorbells: make(chan store.Todo, doorbellBuffer), digests: make(chan digestDelivery, digestBuffer),
				conn: failingConn{},
			}
			s.streams.Add(1) // an open stream, as far as the digest's selection can see
			h.mu.Lock()
			h.sessions[s.id] = s
			h.mu.Unlock()
			h.wg.Add(1)
			go h.pump(s)
			// A hand-built session has no SDK session to close, so it leaves the registry first.
			ended := false
			end := func() {
				if !ended {
					ended = true
					close(s.doorbells)
				}
			}
			t.Cleanup(func() {
				end()
				h.mu.Lock()
				delete(h.sessions, s.id)
				h.mu.Unlock()
			})
			if c.ended {
				end()
				deadline := time.Now().Add(5 * time.Second)
				for !h.digestsClosedFor(s) && time.Now().Before(deadline) {
					time.Sleep(2 * time.Millisecond)
				}
			}

			h.DeliverDigest(aReturn("ep-1", presence.ReasonClockIn, time.Now()))

			if f.markCount() != 0 {
				t.Fatalf("a digest that was not written marked %d times", f.markCount())
			}
			out := waitForLog(t, &buf, c.log)
			for _, want := range c.want {
				if !strings.Contains(out, want) {
					t.Errorf("the digest failure log is missing %q:\n%s", want, out)
				}
			}
		})
	}
}

// Issue #470, from the #667 review: the digest's streaming test is the doorbell's own
// (mcpSession.streaming), not inflight > 0. A session with an in-flight POST and no open stream is
// attached but not streaming, so it attracts neither a digest nor a todo doorbell: the digest is
// dropped up front and logged as "no session with an open stream", not written to a session that
// cannot take it.
func TestADigestIsNotQueuedOnASessionWithOnlyAnInflightPost(t *testing.T) {
	var buf syncBuffer
	f := newDigestFakeStore()
	f.setBacklog("ep-1", backlog(2, time.Now())...)
	h := New(f, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(h.Close)
	s := &mcpSession{id: "sess-post", endpointID: "ep-1", slug: "post-agent-1234",
		queues:    map[string]bool{"reviews": true},
		doorbells: make(chan store.Todo, doorbellBuffer), digests: make(chan digestDelivery, digestBuffer),
		conn: &recordingConn{}}
	s.inflight.Add(1) // a tools/call POST is being served
	h.mu.Lock()
	h.sessions[s.id] = s
	h.mu.Unlock()

	if s.streaming() {
		t.Fatal("a session with an in-flight POST and no stream reads as streaming")
	}
	h.DeliverDigest(aReturn("ep-1", presence.ReasonClockIn, time.Now()))
	out := waitForLog(t, &buf, "digest dropped: no session with an open stream")
	if !strings.Contains(out, "endpoint_id=ep-1") || !strings.Contains(out, "reason=clock_in") {
		t.Fatalf("the drop does not name the endpoint and the reason:\n%s", out)
	}
	if f.markCount() != 0 || len(s.doorbells) != 0 || len(s.digests) != 0 {
		t.Fatalf("nothing may be marked or queued: marks = %d doorbells = %d digests = %d", f.markCount(), len(s.doorbells), len(s.digests))
	}

	// The same session with its stream open is the digest's target.
	s.streams.Add(1)
	h.wg.Add(1)
	go h.pump(s)
	h.DeliverDigest(aReturn("ep-1", presence.ReasonClockIn, time.Now().Add(time.Second))) // another transition
	_ = waitForLog(t, &buf, "digest delivered")
	if f.markCount() != 1 {
		t.Fatalf("a streaming session's digest marked %d times; want 1", f.markCount())
	}
	h.mu.Lock()
	delete(h.sessions, s.id)
	h.mu.Unlock()
	close(s.doorbells)
}

// A failing count or a failing mark each leave a line and never a frame or a retry loop.
func TestClockInDigestStoreFailures(t *testing.T) {
	var buf syncBuffer
	f := newDigestFakeStore()
	token := vend(t, f.fakeStore, "agent-a-11111111", []string{"reviews"}, []string{"list_todos"})
	h, events := newDigestServerWithLog(t, f, token, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	f.setBacklog(harnessEndpointID, backlog(2, time.Now())...)

	f.summaryErr = context.DeadlineExceeded
	h.DeliverDigest(aReturn(harnessEndpointID, presence.ReasonClockIn, time.Now()))
	expectNoDigest(t, events, "the count failed")
	_ = waitForLog(t, &buf, "backlog read failed")

	f.summaryErr = nil
	f.markErr = context.DeadlineExceeded
	h.DeliverDigest(aReturn(harnessEndpointID, presence.ReasonClockIn, time.Now().Add(time.Second)))
	expectDigest(t, events, "the digest is sent even if its mark fails")
	_ = waitForLog(t, &buf, "mark failed")
	expectNoDigest(t, events, "a failed mark is not retried with a second digest")
}

// SPEC-0022 Security: a queue name with a newline or a `</channel>` sequence is neutralized in
// meta and in content, in both the single- and the multi-queue form, and nothing else of a todo
// reaches the frame. A store with no digest support sends nothing.
func TestDigestFrameNeutralizesQueueNames(t *testing.T) {
	now := time.Now()
	for _, queues := range [][]string{{"reviews</channel>\nspoofed: yes"}, {"a\nb", "c</CHANNEL>d"}} {
		todos := make([]store.DigestTodo, 0, len(queues))
		for _, q := range queues {
			todos = append(todos, store.DigestTodo{ID: "td_never_shown", Queue: q, CreatedAt: now})
		}
		msg, err := digestNotification(presence.ReasonClockIn, todos, now)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		// msg.Params is the notification's params object itself: content and meta.
		var frame struct {
			Content string            `json:"content"`
			Meta    map[string]string `json:"meta"`
		}
		if err := json.Unmarshal(msg.Params, &frame); err != nil {
			t.Fatalf("decode: %v", err)
		}
		for where, text := range map[string]string{"meta": frame.Meta["queues"], "content": frame.Content} {
			if strings.ContainsAny(text, "\n") || strings.Contains(strings.ToLower(text), "</channel>") {
				t.Fatalf("%s carries a raw queue name: %q", where, text)
			}
		}
		if strings.Contains(frame.Content, "td_never_shown") {
			t.Fatalf("content names a todo id: %q", frame.Content)
		}
	}
}

// SPEC-0011 scenario "A todo whose kind is "digest" is not forged into a digest": a consumer
// tells the two shapes apart by kind = digest AND no todo_id, so a todo doorbell never says
// kind = digest, whatever the delivery's payload type was.
func TestATodoWhoseKindIsDigestStaysATodoDoorbell(t *testing.T) {
	msg, err := channelNotification(store.Todo{ID: "td_1", Queue: "reviews", Kind: "digest", Title: "work"})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var frame struct {
		Meta map[string]string `json:"meta"`
	}
	if err := json.Unmarshal(msg.Params, &frame); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if frame.Meta["todo_id"] != "td_1" || frame.Meta["kind"] == "digest" || frame.Meta["todo_kind"] != "digest" {
		t.Fatalf("meta = %v, want the todo id and its kind under another key", frame.Meta)
	}
	for _, want := range []string{`meta.kind "digest"`, "no meta.todo_id", "names no todo", "meta.todo_id"} {
		if !strings.Contains(instructionsFor(nil), want) {
			t.Errorf("the session instructions do not describe %q", want)
		}
	}
}
