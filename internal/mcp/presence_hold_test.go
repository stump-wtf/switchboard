package mcp

// Held doorbells (SPEC-0022 REQ-5 "Held Doorbells", ADR-0027, issue #465): while an endpoint is
// out, a session with an open stream receives NO notifications/claude/channel, the sweep's receiver
// list leaves the endpoint out (so its todos are never selected or charged), and every pull and
// lease verb answers exactly as it does when the endpoint is in. Assertions are made on the client
// side — what the session's stream received — not on a server log line.

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
)

// presenceFakeStore is the fakeStore plus the presence read the cache refreshes through. It stands
// for the database: setPresence is "a presence write, on this or another instance".
type presenceFakeStore struct {
	*fakeStore
	pmu    sync.Mutex
	inputs map[string]presence.Inputs
}

func newPresenceFakeStore() *presenceFakeStore {
	return &presenceFakeStore{fakeStore: newFakeStore(), inputs: map[string]presence.Inputs{}}
}

// EndpointPresenceInputs mirrors store.Store.EndpointPresenceInputs: only the ids asked for.
func (f *presenceFakeStore) EndpointPresenceInputs(_ context.Context, ids []string) (map[string]presence.Inputs, error) {
	f.pmu.Lock()
	defer f.pmu.Unlock()
	out := make(map[string]presence.Inputs, len(ids))
	for _, id := range ids {
		if in, ok := f.inputs[id]; ok {
			out[id] = in
		}
	}
	return out, nil
}

func (f *presenceFakeStore) setPresence(endpointID string, in presence.Inputs) {
	f.pmu.Lock()
	defer f.pmu.Unlock()
	f.inputs[endpointID] = in
}

// newPresenceServer mounts a Handler over a store that answers the presence read, exactly as
// newTestServerHandler mounts one over the bare fakeStore.
func newPresenceServer(t *testing.T, f *presenceFakeStore) (*httptest.Server, *Handler) {
	t.Helper()
	h := New(f, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r := chi.NewRouter()
	r.Mount("/mcp", h.Routes())
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	t.Cleanup(h.Close)
	return ts, h
}

func clockOut() presence.Inputs {
	return presence.Inputs{Override: presence.Out, OverrideBy: "agent", OverrideSetAt: time.Now()}
}

// TestHeldDoorbellWhileOut is REQ-5's scenario "Todo arrives while out": a session on an endpoint
// that is out holds its stream open, todo after todo arrives, and the client receives nothing. The
// presence is loaded at session creation — no refresh was asked for — which is what makes the very
// first todo safe. Clocking in releases the next todo; clocking out again holds the one after.
func TestHeldDoorbellWhileOut(t *testing.T) {
	f := newPresenceFakeStore()
	f.setPresence(harnessEndpointID, clockOut())
	token := vend(t, f.fakeStore, "agent-a-11111111", []string{"reviews"}, []string{"list_todos", "claim"})
	ts, handler := newPresenceServer(t, f)
	sess := rawInitialize(t, ts.URL+"/mcp/agent-a-11111111", token)
	events, _ := sess.openStream()

	// The creation-time load put the endpoint in the cache, out.
	handler.mu.Lock()
	_, cached := handler.presence[harnessEndpointID]
	handler.mu.Unlock()
	if !cached {
		t.Fatal("session creation did not load the endpoint's presence")
	}

	td := store.Todo{EndpointID: harnessEndpointID, ID: "td_night_1", Queue: "reviews", Title: "landed at 02:00"}
	// Long enough for a healthy fan-out to have delivered many times over (the delivered tests
	// land within one 100ms tick); every publish below is dropped by the presence filter.
	deadline := time.Now().Add(700 * time.Millisecond)
	published := 0
	for time.Now().Before(deadline) {
		handler.PublishTodoReady(td)
		published++
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case n := <-events:
		t.Fatalf("an out endpoint's session received a doorbell: %+v", n)
	case <-time.After(300 * time.Millisecond):
	}
	if published < 20 {
		t.Fatalf("only %d publishes in the window; the assertion above proves little", published)
	}

	// Clock in on "another instance": the write plus the refresh its notification triggers.
	f.setPresence(harnessEndpointID, presence.Inputs{})
	handler.RefreshPresence(context.Background(), harnessEndpointID)
	publishUntilDelivered(t, handler, td, events)

	// And out again: the held state returns with the refreshed inputs, for a fresh todo.
	f.setPresence(harnessEndpointID, clockOut())
	handler.RefreshPresence(context.Background(), harnessEndpointID)
	for i := 0; i < 20; i++ {
		handler.PublishTodoReady(store.Todo{EndpointID: harnessEndpointID, ID: "td_night_2", Queue: "reviews"})
	}
	select {
	case n := <-events:
		if n.Params.Meta["todo_id"] != "td_night_1" {
			t.Fatalf("a doorbell got through after clocking out: %+v", n)
		}
		t.Fatal("a duplicate of the released todo is unexpected: its buffer was drained above")
	case <-time.After(300 * time.Millisecond):
	}
}

// TestPullVerbsUnchangedWhileOut is REQ-5's scenario "Pull while out": presence holds the doorbell
// and nothing else. With the endpoint out, list_todos returns the pending todo and claim_next
// claims it, exactly as when it is in.
func TestPullVerbsUnchangedWhileOut(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f := newPresenceFakeStore()
	f.setPresence(defaultTestEndpointID, clockOut())
	f.putTodo(pendingTodo("td_pull_out"))
	token := vend(t, f.fakeStore, defaultTestSlug, []string{"reviews"}, attemptVerbs)
	ts, _ := newPresenceServer(t, f)
	cs, err := connect(t, ctx, ts.URL+"/mcp/"+defaultTestSlug, token)
	if err != nil {
		t.Fatalf("initialize handshake: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })

	var listed struct {
		Todos []store.Todo `json:"todos"`
	}
	callOK(t, ctx, cs, "list_todos", map[string]any{"state": "pending"}, &listed)
	if len(listed.Todos) != 1 || listed.Todos[0].ID != "td_pull_out" {
		t.Fatalf("list_todos while out = %+v, want the one pending todo", listed.Todos)
	}
	var next claimNextOut
	callOK(t, ctx, cs, "claim_next", map[string]any{"claimant": "harness/box/fixer/run-1"}, &next)
	if next.Todo == nil || next.Todo.ID != "td_pull_out" || next.Todo.State != "claimed" {
		t.Fatalf("claim_next while out = %+v, want td_pull_out claimed", next)
	}
	var beat claimOut
	callOK(t, ctx, cs, "heartbeat", map[string]any{"id": "td_pull_out"}, &beat)
	if beat.ID != "td_pull_out" || beat.State != "claimed" {
		t.Fatalf("heartbeat while out = %+v, want td_pull_out still claimed", beat)
	}
	var done claimOut
	callOK(t, ctx, cs, "complete", map[string]any{"id": "td_pull_out", "result": map[string]any{"done": true}}, &done)
	if done.ID != "td_pull_out" || done.State != "done" {
		t.Fatalf("complete while out = %+v, want td_pull_out done", done)
	}
}

// addSession registers a bare session by hand, as the registry tests do. A stream counted on
// mcpSession.streams stands for an open notification stream.
func addSession(h *Handler, id, endpointID string, streaming bool) *mcpSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := &mcpSession{id: id, endpointID: endpointID, slug: id, queues: map[string]bool{"reviews": true},
		doorbells: make(chan store.Todo, doorbellBuffer)}
	if streaming {
		s.streams.Store(1)
	}
	h.sessions[id] = s
	return s
}

// closeSessionsOf empties the registry by hand — as the registry tests do — then shuts the
// handler down, so Close never meets a hand-built session with no SDK session behind it.
func closeSessionsOf(h *Handler) {
	h.mu.Lock()
	h.sessions = map[string]*mcpSession{}
	h.presence = map[string]presence.Inputs{}
	h.mu.Unlock()
	h.Close()
}

// TestReceiversAreAttachedAndIn: the sweep's receiver list is the attached endpoints narrowed to
// those effectively in. A streamless session still makes its endpoint a receiver, because
// PublishTodoReady falls back to it; an endpoint with no cached presence is in by default; the
// system endpoint is never a receiver.
func TestReceiversAreAttachedAndIn(t *testing.T) {
	h := New(newFakeStore(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	addSession(h, "s-out", "ep-out", true)
	addSession(h, "s-out-2", "ep-out", false)
	addSession(h, "s-idle", "ep-idle", false)
	addSession(h, "s-stream", "ep-stream", true)
	addSession(h, "s-bare", "ep-bare", false)
	addSession(h, "s-system", "", true)
	h.mu.Lock()
	h.presence["ep-out"] = clockOut()
	h.mu.Unlock()

	want := "ep-bare,ep-idle,ep-stream"
	if got := strings.Join(h.Receivers(), ","); got != want {
		t.Fatalf("Receivers() = %q, want %q", got, want)
	}
	// The registry view is presence-blind on purpose: the out endpoint is attached, just not a receiver.
	if got := strings.Join(h.AttachedEndpoints(), ","); got != "ep-bare,ep-idle,ep-out,ep-stream" {
		t.Fatalf("AttachedEndpoints() = %q, want the out endpoint still listed", got)
	}
	closeSessionsOf(h)
}

// TestReceiversFollowPresenceRefresh drives a streamless-but-attached session: its endpoint is a
// receiver while in, leaves the list on a refresh that finds it out, and returns on the next.
// Excluding it would mean no sweep ever counts its todo and its backoff silently becomes no ring.
func TestReceiversFollowPresenceRefresh(t *testing.T) {
	ctx := context.Background()
	f := newPresenceFakeStore()
	h := New(f, slog.New(slog.NewTextHandler(io.Discard, nil)))
	addSession(h, "s-idle", "ep-idle", false)
	addSession(h, "s-other", "ep-other", false)

	// No entry yet: in.
	if got := strings.Join(h.Receivers(), ","); got != "ep-idle,ep-other" {
		t.Fatalf("Receivers() before any load = %q", got)
	}

	// The periodic path: every attached endpoint, one read.
	f.setPresence("ep-idle", clockOut())
	h.RefreshPresence(ctx)
	if got := strings.Join(h.Receivers(), ","); got != "ep-other" {
		t.Fatalf("Receivers() with ep-idle out = %q, want ep-other only", got)
	}

	// The notification path: one endpoint named.
	f.setPresence("ep-idle", presence.Inputs{})
	f.setPresence("ep-other", clockOut())
	h.RefreshPresence(ctx, "ep-idle")
	// ep-other is still cached as in: a notification names ONE endpoint, and what the store now
	// says about another is the next notification's or the periodic re-read's business.
	if got := strings.Join(h.Receivers(), ","); got != "ep-idle,ep-other" {
		t.Fatalf("Receivers() after refreshing only ep-idle = %q, want ep-idle,ep-other", got)
	}
	h.RefreshPresence(ctx)
	if got := strings.Join(h.Receivers(), ","); got != "ep-idle" {
		t.Fatalf("Receivers() after the periodic re-read = %q, want ep-idle only", got)
	}

	// A store that cannot answer changes nothing.
	f.pmu.Lock()
	f.inputs = nil
	f.pmu.Unlock()
	h.RefreshPresence(ctx)
	if got := strings.Join(h.Receivers(), ","); got != "ep-idle" {
		t.Fatalf("Receivers() after an empty read = %q, want the cache left as it was", got)
	}
	closeSessionsOf(h)
}

// TestRefreshKeepsOnlyAttachedEndpoints: the cache tracks live endpoints. A notification for an
// endpoint with no session here stores nothing, so the map cannot grow with every endpoint ever
// named, and a session that left between the read and the write takes its entry with it.
func TestRefreshKeepsOnlyAttachedEndpoints(t *testing.T) {
	f := newPresenceFakeStore()
	f.setPresence("ep-elsewhere", clockOut())
	h := New(f, slog.New(slog.NewTextHandler(io.Discard, nil)))
	addSession(h, "s-1", "ep-here", true)

	h.RefreshPresence(context.Background(), "ep-elsewhere")
	h.mu.Lock()
	_, kept := h.presence["ep-elsewhere"]
	h.mu.Unlock()
	if kept {
		t.Fatal("an endpoint with no session on this instance was cached")
	}
	closeSessionsOf(h)
}

// TestConcurrentPublishAgainstPresenceFlip would catch a presence cache read or written off the
// registry mutex: four publishers fan out while the endpoint clocks out and in again and again,
// sessions come and go on the same endpoint, and each refresh writes the cache. Run under -race it
// fails on an unsynchronized map; without it, the tail proves the ordering — once out is refreshed
// and the flippers have stopped, nothing further is delivered.
func TestConcurrentPublishAgainstPresenceFlip(t *testing.T) {
	f := newPresenceFakeStore()
	h := New(f, slog.New(slog.NewTextHandler(io.Discard, nil)))
	const ep = "ep-flip"
	main := addSession(h, "s-main", ep, true)
	var delivered atomic.Int64 // counted by the drainer
	stop := make(chan struct{})
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for range main.doorbells {
			delivered.Add(1)
		}
	}()

	var published atomic.Int64
	var wg sync.WaitGroup
	stopFlip := make(chan struct{})
	wg.Add(1)
	go func() { // "another instance" writing presence, each write followed by this instance's refresh
		defer wg.Done()
		out := false
		for {
			select {
			case <-stopFlip:
				return
			default:
			}
			in := presence.Inputs{}
			if out = !out; out {
				in = clockOut()
			}
			f.setPresence(ep, in)
			h.RefreshPresence(context.Background(), ep)
		}
	}()
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			td := store.Todo{EndpointID: ep, ID: "td_race", Queue: "reviews"}
			for {
				select {
				case <-stop:
					return
				default:
					h.PublishTodoReady(td)
					published.Add(1)
				}
			}
		}()
	}
	wg.Add(1)
	go func() { // sessions arriving and leaving on the same endpoint meanwhile
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			s := addSession(h, "s-extra", ep, i%2 == 0)
			h.mu.Lock()
			delete(h.sessions, s.id)
			h.mu.Unlock()
		}
	}()
	time.Sleep(300 * time.Millisecond)
	close(stop)
	close(stopFlip)
	wg.Wait()

	if published.Load() == 0 {
		t.Fatal("nothing was published; the test proves nothing")
	}
	if n := delivered.Load(); n > published.Load() {
		t.Fatalf("%d deliveries from %d publishes", n, published.Load())
	}

	// Quiesce out, then nothing more may arrive.
	f.setPresence(ep, clockOut())
	h.RefreshPresence(context.Background(), ep)
	time.Sleep(50 * time.Millisecond) // let anything already buffered reach the drainer
	before := delivered.Load()
	for i := 0; i < 200; i++ {
		h.PublishTodoReady(store.Todo{EndpointID: ep, ID: "td_after", Queue: "reviews"})
	}
	if after := delivered.Load(); after != before {
		t.Fatalf("%d doorbells delivered after the endpoint was refreshed out", after-before)
	}
	close(main.doorbells) // every publisher has stopped
	<-drained
	closeSessionsOf(h)
}

// TestAnOutEndpointIsNotRungOrCalledDeaf is the whole point of #469: an endpoint that is clocked
// out, with todos waiting and a session attached, is OFF SHIFT, not deaf. Work that arrives while
// it is out is never pushed, and the catch-up ring on attach is skipped — so the session's write
// never fails, the failure counter never reaches the threshold, and the deaf-consumer warning is
// never emitted. The same endpoint clocked in is rung on attach as before. Were someone to
// reintroduce a push or an attach ring for a held endpoint, a planned night off would read as a
// fault again.
//
// Governing: ADR-0027 (failure mode 4), SPEC-0022 REQ-5 "Held Doorbells", REQ-7 "Operator Presence
// Controls" (an endpoint that is out is not shown as deaf).
func TestAnOutEndpointIsNotRungOrCalledDeaf(t *testing.T) {
	f := newPresenceFakeStore()
	f.setPresence(harnessEndpointID, clockOut())
	token := vend(t, f.fakeStore, "agent-a-11111111", []string{"reviews"}, []string{"list_todos", "claim"})
	// newPresenceServer's handler logs to Discard; this one keeps its log, because the warning's
	// ABSENCE is the assertion.
	var buf syncBuffer
	h := New(f, slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	r := chi.NewRouter()
	r.Mount("/mcp", h.Routes())
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	t.Cleanup(h.Close)

	// Pending work is waiting, far past the deaf threshold in number.
	f.mu.Lock()
	for i := 0; i < doorbellDeafThreshold+2; i++ {
		f.attachRings = append(f.attachRings, store.Todo{EndpointID: harnessEndpointID, ID: "td_held", Queue: "reviews", Title: "waited all night"})
	}
	f.mu.Unlock()

	// A streamless session — the one shape whose writes fail, and the shape the pump's warning
	// counts. Publish well past the threshold; every one is held.
	sess := rawInitialize(t, ts.URL+"/mcp/agent-a-11111111", token)
	for i := 0; i < doorbellDeafThreshold+5; i++ {
		h.PublishTodoReady(store.Todo{EndpointID: harnessEndpointID, ID: "td_night", Queue: "reviews", Title: "landed at 02:00"})
	}
	// Let any wrongly delivered doorbell drain through the pump.
	time.Sleep(300 * time.Millisecond)
	if out := buf.String(); strings.Contains(out, "doorbell undeliverable") {
		t.Fatalf("an endpoint that is clocked out was called deaf:\n%s", out)
	}

	// Attach: the catch-up ring is skipped too, and the store is never charged a ring.
	events, _ := sess.openStream()
	time.Sleep(300 * time.Millisecond)
	f.mu.Lock()
	calls := len(f.attachCalls)
	f.mu.Unlock()
	if calls != 0 {
		t.Fatalf("RingOnAttach was called %d time(s) for an endpoint that is out; its ring budget must stay whole", calls)
	}
	select {
	case n := <-events:
		t.Fatalf("an out endpoint's stream received a catch-up doorbell: %+v", n)
	case <-time.After(300 * time.Millisecond):
	}

	// Clock in: the waiting work is rung on attach exactly as before.
	f.setPresence(harnessEndpointID, presence.Inputs{})
	h.RefreshPresence(context.Background(), harnessEndpointID)
	sess = rawInitialize(t, ts.URL+"/mcp/agent-a-11111111", token)
	events, _ = sess.openStream()
	select {
	case n := <-events:
		if n.Params.Meta["todo_id"] != "td_held" {
			t.Fatalf("unexpected catch-up doorbell: %+v", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("clocking in did not release the attach ring")
	}
}
