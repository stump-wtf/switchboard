package mcp

// Held doorbells (SPEC-0022 REQ-5 "Held Doorbells", ADR-0027, issue #465): while an endpoint is
// out, a session with an open stream receives NO notifications/claude/channel, the sweep's receiver
// list leaves the endpoint out (so its todos are never selected or charged), and every pull and
// lease verb answers exactly as it does when the endpoint is in. Assertions are made on the client
// side — what the session's stream received — not on a server log line.

import (
	"context"
	"io"
	"net/http/httptest"
	"log/slog"
	"sync"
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
