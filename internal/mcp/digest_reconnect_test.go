package mcp

// The reconnect digest on one instance (SPEC-0022 REQ "Clock-In Digest", issue #467): the
// endpoint's first open stream here gets one digest with reason "reconnect", at most once per
// endpoint per instance per 10 minutes, only while the endpoint is in, and never for a backlog a
// clock-in digest already summarized. The clock is injected; no assertion waits on wall time
// beyond the frame arriving.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"

	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
)

var nightOff = time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)

// recordingConn stands for a session's stream: every digest the pump writes is kept, in order,
// and every write succeeds.
type recordingConn struct {
	mu   sync.Mutex
	msgs []*jsonrpc.Request
}

func (c *recordingConn) Write(_ context.Context, m jsonrpc.Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.msgs = append(c.msgs, m.(*jsonrpc.Request))
	return nil
}

// The rest of the Connection interface, unused by the pump.
func (c *recordingConn) Read(context.Context) (jsonrpc.Message, error) {
	return nil, errors.New("recordingConn: no reads")
}
func (c *recordingConn) Close() error      { return nil }
func (c *recordingConn) SessionID() string { return "sess-recording" }

// frames is what the stream received, decoded.
func (c *recordingConn) frames(t *testing.T) []notification {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]notification, 0, len(c.msgs))
	for _, m := range c.msgs {
		// Params carries the SDK's own decoding; re-encode it first so it is read as plain JSON.
		raw, err := json.Marshal(m.Params)
		if err != nil {
			t.Fatalf("re-encode frame: %v", err)
		}
		n := notification{Method: m.Method}
		if err := json.Unmarshal(raw, &n.Params); err != nil {
			t.Fatalf("decode frame: %v", err)
		}
		out = append(out, n)
	}
	return out
}

// reconnectHarness is one instance: a handler on an injected clock, and hand-built streaming
// sessions with a live pump, so a stream can open and drop exactly when a test says.
type reconnectHarness struct {
	t    *testing.T
	h    *Handler
	f    *digestFakeStore
	conn *recordingConn
	now  atomic.Int64
	live map[*mcpSession]bool
	mu   sync.Mutex
}

func newReconnectHarness(t *testing.T, f *digestFakeStore, at time.Time) *reconnectHarness {
	t.Helper()
	r := &reconnectHarness{t: t, f: f, conn: &recordingConn{}, live: map[*mcpSession]bool{}}
	r.now.Store(at.UnixNano())
	r.h = New(f, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.h.now = func() time.Time { return time.Unix(0, r.now.Load()) }
	f.clock = r.h.now
	t.Cleanup(func() {
		r.mu.Lock()
		for s := range r.live {
			delete(r.h.sessions, s.id)
			close(s.doorbells)
		}
		r.live = map[*mcpSession]bool{}
		r.mu.Unlock()
		r.h.Close()
	})
	return r
}

// attach opens a stream on a new session of the endpoint: registered, streaming, pump running.
func (r *reconnectHarness) attach(id, endpointID string) *mcpSession {
	r.t.Helper()
	s := &mcpSession{id: id, endpointID: endpointID, slug: "agent-a-11111111",
		queues:    map[string]bool{"reviews": true},
		doorbells: make(chan store.Todo, doorbellBuffer), digests: make(chan digestDelivery, digestBuffer),
		conn: r.conn}
	s.streams.Add(1)
	r.h.mu.Lock()
	r.h.sessions[id] = s
	r.h.wg.Add(1)
	r.h.mu.Unlock()
	go r.h.pump(s)
	r.mu.Lock()
	r.live[s] = true
	r.mu.Unlock()
	return s
}

// drop ends the session's stream, as a crashed client does: unregistered first, so no later
// digest can be queued on it, then its pump is allowed to exit.
func (r *reconnectHarness) drop(s *mcpSession) {
	r.t.Helper()
	r.h.mu.Lock()
	delete(r.h.sessions, s.id)
	r.h.mu.Unlock()
	s.streams.Store(0)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.live[s] {
		delete(r.live, s)
		close(s.doorbells)
	}
}

func (r *reconnectHarness) at() time.Time { return time.Unix(0, r.now.Load()) }

// advance moves the injected clock; the handler's gate and marks read it, never the wall clock.
func (r *reconnectHarness) advance(d time.Duration) { r.now.Add(int64(d)) }

// frames is everything every stream of this instance received so far.
func (r *reconnectHarness) frames() []notification { return r.conn.frames(r.t) }

// waitFrames blocks until the instance has written n frames, or fails.
func (r *reconnectHarness) waitFrames(n int) []notification {
	r.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := r.frames(); len(got) >= n {
			return got
		}
		time.Sleep(2 * time.Millisecond)
	}
	r.t.Fatalf("the stream received %d frame(s), want %d", len(r.frames()), n)
	return nil
}

func assertNoFrameSoon(t *testing.T, r *reconnectHarness, want int, why string) {
	t.Helper()
	time.Sleep(150 * time.Millisecond)
	if got := len(r.frames()); got != want {
		t.Fatalf("%s: %d frame(s), want %d: %+v", why, got, want, r.frames())
	}
}

func digestMeta(t *testing.T, n notification, reason, pending string) {
	t.Helper()
	if n.Method != notificationChannel || n.Params.Meta["kind"] != "digest" {
		t.Fatalf("not a digest frame: %+v", n)
	}
	if m := n.Params.Meta; m["reason"] != reason || m["pending"] != pending {
		t.Fatalf("meta = %v, want reason %s and pending %s", m, reason, pending)
	}
	if _, has := n.Params.Meta["todo_id"]; has {
		t.Fatalf("a digest names a todo: %v", n.Params.Meta)
	}
	if strings.Contains(n.Params.Content, "\n") {
		t.Fatalf("digest content is not one line: %q", n.Params.Content)
	}
	for _, id := range []string{"td_secret"} {
		if strings.Contains(n.Params.Content, id) {
			t.Fatalf("digest content names a todo: %q", n.Params.Content)
		}
	}
}

// SPEC-0022 scenario "Reconnect after a night off", end to end through the real stream: an
// endpoint with no shift and no override (in by default), 3 pending todos and no session all
// night, gets one digest with reason "reconnect" and pending "3" when a session opens its stream
// at 09:00. The frame is the clock-in digest's shape — counts and queue names, no todo id — but
// does not claim the endpoint was out. The catch-up ring runs only after the digest has marked
// its todos, which is what keeps it from ringing them one by one (scenario "Reconnect digest
// replaces individual rings").
func TestReconnectDigestAfterANightOff(t *testing.T) {
	f := newDigestFakeStore()
	h := New(f, slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(h.Close)
	h.now = func() time.Time { return nightOff }
	f.clock = h.now
	token := vend(t, f.fakeStore, "agent-a-11111111", []string{"reviews", "lane-m"}, []string{"list_todos", "claim"})
	r := chi.NewRouter()
	r.Mount("/mcp", h.Routes())
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	todos := backlog(3, nightOff.Add(-11*time.Hour))
	f.setBacklog(harnessEndpointID, todos...)
	// The catch-up ring follows the digest and finds the three todos already marked. (The fake
	// hands attach rings out regardless; the store's own cooldown is what skips a marked row,
	// asserted in store.TestMarkDigestRungKeepsTheAttachRingQuiet.)
	//
	// The ring is also this test's synchronization point: it runs on the stream-open goroutine
	// after the digest has marked, so waiting on it retires the race between the frame reaching
	// this goroutine and MarkDigestRung landing on that one. Under a contended runner the two
	// can land in either order, and checking marks without the wait reads an empty slice off a
	// scheduling coin flip.
	f.mu.Lock()
	attachRung := make(chan struct{})
	var attachOnce sync.Once
	f.onAttach = func() {
		if f.markCount() != 1 {
			t.Errorf("the catch-up ring ran before the digest marked its todos (%d marks)", f.markCount())
		}
		attachOnce.Do(func() { close(attachRung) })
	}
	f.mu.Unlock()

	sess := rawInitialize(t, ts.URL+"/mcp/agent-a-11111111", token)
	events, _ := sess.openStream()
	waitForStream(t, h, sess.id)

	n := expectDigest(t, events, "the first stream after a night off")
	digestMeta(t, n, presence.ReasonReconnect, "3")
	if m := n.Params.Meta; m["queues"] != "lane-m,reviews" {
		t.Fatalf("queues = %v", m)
	}
	if c := n.Params.Content; !strings.Contains(c, "3 todos") || strings.Contains(c, "while it was out") || !strings.Contains(c, "11h") {
		t.Fatalf("content = %q, want the waiting count and age for an endpoint that never left", c)
	}
	for _, td := range todos {
		if strings.Contains(n.Params.Content, td.ID) {
			t.Fatalf("the digest content names todo %s", td.ID)
		}
	}
	select {
	case <-attachRung:
	case <-time.After(5 * time.Second):
		t.Fatal("the catch-up ring never ran")
	}
	if f.markCount() != 1 || len(f.marks[0]) != 3 || !f.markAt[0].Equal(nightOff) {
		t.Fatalf("marks = %v at %v, want the three counted ids at the injected time", f.marks, f.markAt)
	}
	expectNoDigest(t, events, "after the reconnect digest")
}

// The trigger is the endpoint's FIRST open stream on this instance and nothing else: a second
// session opening its stream beside a streaming sibling is not a reconnect and is not even
// counted (the backlog is not read for it), and a session with no stream never is one.
func TestReconnectDigestFiresOnlyOnTheFirstOpenStream(t *testing.T) {
	f := newDigestFakeStore()
	f.setBacklog(harnessEndpointID, backlog(3, nightOff)...)
	r := newReconnectHarness(t, f, nightOff)
	sibling := r.attach("sibling", harnessEndpointID)
	r.h.reconnectDigest(r.attach("second", harnessEndpointID))
	r.drop(r.h.sessions["second"]) // its stream closed; the sibling's is the only one again
	if n := f.reconnectReads(); n != 0 {
		t.Fatalf("a session beside an open stream read the backlog %d time(s)", n)
	}
	idle := r.attach("idle", harnessEndpointID)
	idle.streams.Store(0)
	r.h.reconnectDigest(idle)
	if n := f.reconnectReads(); n != 0 {
		t.Fatalf("a session with no stream read the backlog %d time(s)", n)
	}
	r.h.reconnectDigest(sibling)
	digestMeta(t, r.waitFrames(1)[0], presence.ReasonReconnect, "3")
	// Another endpoint's open stream is not this endpoint's: its first stream still counts.
	r.attach("other", "ep-other")
	r.h.reconnectDigest(r.attach("third", harnessEndpointID))
	assertNoFrameSoon(t, r, 1, "a third session beside the sibling's open stream")
}

// SPEC-0022 scenario "Reconnect loop": an agent that crashes and reconnects, with the same todos
// still waiting, gets one reconnect digest per 10 minutes on this instance — not one per
// reconnect. A suppressed reconnect writes nothing and marks nothing, so last_ringed_at keeps the
// time of the digest that was really sent, until the window has passed and the backlog counts
// again.
func TestReconnectLoopGetsOneDigestPerTenMinutes(t *testing.T) {
	f := newDigestFakeStore()
	f.setBacklog(harnessEndpointID, backlog(3, nightOff)...)
	r := newReconnectHarness(t, f, nightOff)

	first := r.attach("s1", harnessEndpointID)
	r.h.onStreamOpen(first)
	digestMeta(t, r.waitFrames(1)[0], presence.ReasonReconnect, "3")
	sentAt := f.markAt[0]

	// Every 30 seconds, well inside the window: nothing written, nothing marked.
	for i := 1; i <= 3; i++ {
		r.drop(first)
		r.advance(30 * time.Second)
		first = r.attach("s-loop", harnessEndpointID)
		r.h.onStreamOpen(first)
	}
	r.drop(first)
	r.advance(nightOff.Add(reconnectDigestTTL - time.Second).Sub(r.at())) // one second short of 10
	first = r.attach("s-edge", harnessEndpointID)
	r.h.onStreamOpen(first)
	assertNoFrameSoon(t, r, 1, "reconnects inside the 10-minute window")
	if f.markCount() != 1 || !f.markAt[0].Equal(sentAt) {
		t.Fatalf("marks = %v at %v: a suppressed digest moved last_ringed_at", f.marks, f.markAt)
	}

	// The window over: the same backlog is told once more, and only once more.
	r.drop(first)
	r.advance(2 * time.Second)
	first = r.attach("s-next", harnessEndpointID)
	r.h.onStreamOpen(first)
	all := r.waitFrames(2)
	digestMeta(t, all[1], presence.ReasonReconnect, "3")
	if f.markCount() != 2 || !f.markAt[1].Equal(r.at()) {
		t.Fatalf("marks = %v at %v, want a second at %v", f.marks, f.markAt, r.at())
	}
	r.drop(first)
	r.advance(time.Minute)
	r.h.onStreamOpen(r.attach("s-again", harnessEndpointID))
	assertNoFrameSoon(t, r, 2, "a reconnect just after the window's digest")
}

// An endpoint that is out gets nothing on reconnect: no digest, no backlog read, and no gate
// spent — so when it comes back in, the same stream's reconnect is still the first.
func TestReconnectDigestNeedsTheEndpointIn(t *testing.T) {
	f := newDigestFakeStore()
	f.setPresence(harnessEndpointID, clockOut())
	f.setBacklog(harnessEndpointID, backlog(3, nightOff)...)
	r := newReconnectHarness(t, f, nightOff)
	s := r.attach("s1", harnessEndpointID)
	r.h.RefreshPresence(context.Background(), harnessEndpointID) // the cache loads for attached endpoints
	r.h.reconnectDigest(s)
	assertNoFrameSoon(t, r, 0, "an endpoint that is out")
	if n := f.reconnectReads(); n != 0 || f.markCount() != 0 {
		t.Fatalf("out endpoint: %d backlog read(s), %d mark(s)", n, f.markCount())
	}

	f.setPresence(harnessEndpointID, presence.Inputs{}) // in, by default
	r.h.RefreshPresence(context.Background(), harnessEndpointID)
	r.h.reconnectDigest(s)
	digestMeta(t, r.waitFrames(1)[0], presence.ReasonReconnect, "3")
}

// The whole of onStreamOpen against #669's presence gate on the catch-up ring: an attaching
// session of an out endpoint gets neither a digest nor a ring — the store is not asked for the
// backlog or for attach rows at all and no gate is taken — while an in endpoint with waiting work
// gets one digest and its attach ring is asked once, after the digest marked.
func TestOnStreamOpenWithAnOutEndpointRingsNothing(t *testing.T) {
	f := newDigestFakeStore()
	f.setPresence(harnessEndpointID, clockOut())
	f.setBacklog(harnessEndpointID, backlog(3, nightOff)...)
	r := newReconnectHarness(t, f, nightOff)
	s := r.attach("s1", harnessEndpointID)
	r.h.RefreshPresence(context.Background(), harnessEndpointID)
	r.h.onStreamOpen(s)
	assertNoFrameSoon(t, r, 0, "an out endpoint's attach")
	if n, rings, marks := f.reconnectReads(), len(f.attachCalls), f.markCount(); n != 0 || rings != 0 || marks != 0 {
		t.Fatalf("out endpoint: %d backlog read(s), %d attach ring(s), %d mark(s)", n, rings, marks)
	}

	r.drop(s)                                           // stream closed; the next attach is the first again
	f.setPresence(harnessEndpointID, presence.Inputs{}) // in, by default
	f.setBacklog(harnessEndpointID, backlog(2, nightOff)...)
	s = r.attach("s2", harnessEndpointID)
	r.h.RefreshPresence(context.Background(), harnessEndpointID)
	f.mu.Lock()
	f.onAttach = func() {
		if f.markCount() != 1 {
			t.Errorf("the catch-up ring ran before the digest marked its todos (%d marks)", f.markCount())
		}
	}
	f.mu.Unlock()
	r.h.onStreamOpen(s)
	digestMeta(t, r.waitFrames(1)[0], presence.ReasonReconnect, "2")
	if rings := len(f.attachCalls); rings != 1 {
		t.Fatalf("in endpoint: %d attach ring(s), want the one after the digest", rings)
	}
}

// The gate is per instance, as the transition rule is: two instances each hosting a reconnecting
// session of one endpoint may each send one, and neither instance's gate reaches the other. What
// keeps two instances from telling the SAME todos twice is not the gate but the durable mark:
// instance two's reconnect finds the backlog instance one just summarized and counts none of it,
// and counts only a todo that arrived since.
func TestReconnectGateIsPerInstance(t *testing.T) {
	f := newDigestFakeStore()
	f.setBacklog(harnessEndpointID, backlog(3, nightOff)...)
	one := newReconnectHarness(t, f, nightOff)
	two := newReconnectHarness(t, f, nightOff)

	one.h.onStreamOpen(one.attach("s1", harnessEndpointID))
	two.h.onStreamOpen(two.attach("s2", harnessEndpointID))
	digestMeta(t, one.waitFrames(1)[0], presence.ReasonReconnect, "3")
	assertNoFrameSoon(t, two, 0, "a second digest, on another instance, for a backlog already told")

	// A todo nobody has surfaced: instance two tells it, at the same instant instance one's gate
	// is already spent — so instance two's gate is plainly its own.
	f.setBacklog(harnessEndpointID, append(backlog(3, nightOff), store.DigestTodo{ID: "td_fresh", Queue: "reviews", CreatedAt: nightOff})...)
	two.h.onStreamOpen(two.h.sessions["s2"])
	got := two.waitFrames(1)
	digestMeta(t, got[0], presence.ReasonReconnect, "1")
	// Each refuses its own second reconnect.
	one.drop(one.h.sessions["s1"])
	two.drop(two.h.sessions["s2"])
	one.h.onStreamOpen(one.attach("s1-again", harnessEndpointID))
	two.h.onStreamOpen(two.attach("s2-again", harnessEndpointID))
	assertNoFrameSoon(t, one, 1, "instance one's second reconnect")
	assertNoFrameSoon(t, two, 1, "instance two's second reconnect")
}

// No double digest for one backlog in one window. A returning endpoint got its clock-in digest,
// which marked the three todos it summarized; its session then drops and the next one opens its
// stream a minute later. The reconnect digest counts only what the clock-in digest did not — the
// two todos that arrived since — and marks only those. The first three surface again only once the
// window has passed them.
func TestReconnectDigestDoesNotRepeatTheClockInDigest(t *testing.T) {
	f := newDigestFakeStore()
	night := backlog(3, nightOff.Add(-11*time.Hour))
	f.setBacklog(harnessEndpointID, night...)
	r := newReconnectHarness(t, f, nightOff)
	h := r.h

	first := r.attach("s1", harnessEndpointID)
	h.DeliverDigest(aReturn(harnessEndpointID, presence.ReasonShiftStart, nightOff))
	got := r.waitFrames(1)
	digestMeta(t, got[0], presence.ReasonShiftStart, "3")

	since := backlog(2, nightOff.Add(-time.Minute))
	for i := range since {
		since[i].ID = "td_later_" + since[i].ID[len("td_secret_"):] // ids the first digest never saw
	}
	f.setBacklog(harnessEndpointID, append(append([]store.DigestTodo(nil), night...), since...)...)
	r.drop(first)
	r.advance(time.Minute)
	h.onStreamOpen(r.attach("s2", harnessEndpointID))
	got = r.waitFrames(2)
	digestMeta(t, got[1], presence.ReasonReconnect, "2")
	if f.markCount() != 2 || len(f.marks[1]) != 2 || f.marks[1][0] != since[0].ID || f.marks[1][1] != since[1].ID {
		t.Fatalf("marks = %v, want the clock-in digest's three and then only the two new todos", f.marks)
	}

	// The window past both digests, nothing drained: all five are told, once.
	r.drop(h.sessions["s2"])
	r.advance(reconnectDigestTTL + time.Second)
	h.onStreamOpen(r.attach("s3", harnessEndpointID))
	got = r.waitFrames(3)
	digestMeta(t, got[2], presence.ReasonReconnect, "5")
}

// A reconnect digest that cannot be written marks nothing (the clock-in digest's rule) and keeps
// the gate: a client whose stream dies under every write is the loop the gate exists to stop, so
// the backlog is not even read for its next reconnect inside the window.
func TestReconnectDigestWriteFailureKeepsTheGate(t *testing.T) {
	f := newDigestFakeStore()
	f.setBacklog(harnessEndpointID, backlog(3, nightOff)...)
	r := newReconnectHarness(t, f, nightOff)
	dead := &mcpSession{id: "dead", endpointID: harnessEndpointID, slug: "digest-agent-1234",
		queues:    map[string]bool{"reviews": true},
		doorbells: make(chan store.Todo, doorbellBuffer), digests: make(chan digestDelivery, digestBuffer),
		conn: failingConn{}}
	dead.streams.Add(1)
	r.h.mu.Lock()
	r.h.sessions[dead.id] = dead
	r.h.wg.Add(1)
	r.h.mu.Unlock()
	go r.h.pump(dead)
	r.mu.Lock()
	r.live[dead] = true
	r.mu.Unlock()

	r.h.reconnectDigest(dead)
	deadline := time.Now().Add(5 * time.Second)
	for f.markCount() == 0 && len(r.frames()) == 0 && time.Now().Before(deadline) {
		// The failing write leaves no frame; wait for the pump to have answered instead.
		time.Sleep(20 * time.Millisecond)
	}
	// Nothing to observe but the store: the summary was read once and nothing marked.
	if f.markCount() != 0 {
		t.Fatalf("a digest nobody received marked %d time(s)", f.markCount())
	}
	r.drop(dead)
	r.advance(30 * time.Second)
	r.h.reconnectDigest(r.attach("s2", harnessEndpointID))
	assertNoFrameSoon(t, r, 0, "a reconnect just after a digest that could not be written")
	if f.markCount() != 0 {
		t.Fatalf("the gated reconnect marked %d time(s)", f.markCount())
	}
}
