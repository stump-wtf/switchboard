package relay

// A 2xx that carries an error is not a delivery, and an undelivered relay is sent again
// (SPEC-0040 REQ-2, REQ-4; stump.wtf/switchboard#704).

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/store"
)

const busyBody = `{"jsonrpc":"2.0","id":"m1","error":{"code":-32004,"message":"SECRET-PEER-TEXT","data":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","metadata":{"reason":"KAGENT_SEND_NOT_ACCEPTED","retryAfterMs":"100"}}]}}`

func TestPosterReadsAnErrorInsideA200(t *testing.T) {
	for _, tc := range []struct {
		name, body, result string
		class              error
		retry              bool
	}{
		{"busy", busyBody, ResultBusy, ErrBusy, false},
		{"internal", `{"error":{"code":-32603,"message":"SECRET-PEER-TEXT"}}`, ResultRPCError, ErrRPC, true},
		{"refused", `{"error":{"code":-32602,"message":"SECRET-PEER-TEXT"}}`, ResultRPCRefused, ErrRPCRefused, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPoster(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(tc.body)) })
			status, err := h.p.Send(context.Background(), relayFor("https://peer.example/a2a"), 1)
			result, classed, retry := classify(context.Background(), status, err)
			if status != 200 || result != tc.result || !errors.Is(classed, tc.class) || retry != tc.retry {
				t.Fatalf("status %d result %q err %v retry %v, want 200 %q %v %v", status, result, classed, retry, tc.result, tc.class, tc.retry)
			}
			if strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("the peer's text reached the error: %v", err)
			}
		})
	}
}

// A streaming answer that opens a task and then fails it ends the todo as the callback would.
func TestPosterAppliesATaskThatEndedInTheAnswer(t *testing.T) {
	h := newPoster(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"result\":{\"task\":{\"id\":\"t1\",\"contextId\":\"c1\",\"status\":{\"state\":\"TASK_STATE_WORKING\"}}}}\n\n" +
			"data: {\"result\":{\"statusUpdate\":{\"taskId\":\"t1\",\"contextId\":\"c1\",\"status\":{\"state\":\"TASK_STATE_FAILED\"}}}}\n\n"))
	})
	if status, err := h.p.Send(context.Background(), relayFor("https://peer.example/a2a"), 1); status != 200 || err != nil {
		t.Fatalf("send = %d, %v", status, err)
	}
	if len(h.st.frames) != 1 || h.st.frames[0].State != "failed" || h.st.frames[0].TaskID != "t1" || h.st.owners[0] != RelayClaimant {
		t.Fatalf("frames = %+v by %v", h.st.frames, h.st.owners)
	}
}

// A busy peer gets one attempt, a deferred todo and no mark on its health.
func TestTriggerDefersABusyPeerWithoutAStrike(t *testing.T) {
	for name, answer := range map[string]struct {
		status int
		err    error
		sends  int
	}{
		"json-rpc busy": {200, &RPCError{Class: ErrBusy, Code: -32004}, 1},
		"http 429":      {429, nil, 3},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTriggerHarness(t, func(context.Context, Relay, int) (int, error) { return answer.status, answer.err })
			h.addPeer(endpointA)
			h.t.OnTodoReady(readyA2A(store.Todo{}), store.ReadyCreated)
			h.waitReleases(t, 1)
			h.st.mu.Lock()
			defer h.st.mu.Unlock()
			if len(h.st.outcomes) != 0 || !h.st.backoffs[0] || len(h.sent) != answer.sends || len(h.st.enabled) != 1 {
				t.Fatalf("outcomes %v backoffs %v sends %d, want none, [true], %d", h.st.outcomes, h.st.backoffs, len(h.sent), answer.sends)
			}
			if h.m.get(h.m.relays, OutcomeBusy) != 1 || h.m.get(h.m.relays, OutcomeFailed) != 0 {
				t.Fatalf("relays counted = %v", h.m.relays)
			}
		})
	}
}

// A message the peer can never accept fails the todo, which dead-letters at its cap.
func TestTriggerFailsARefusedMessage(t *testing.T) {
	h := newTriggerHarness(t, func(context.Context, Relay, int) (int, error) {
		return 200, &RPCError{Class: ErrRPCRefused, Code: -32602}
	})
	h.addPeer(endpointA)
	h.t.OnTodoReady(readyA2A(store.Todo{}), store.ReadyCreated)
	h.waitSent(t)
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.st.mu.Lock()
		fails, releases := append([]string(nil), h.st.fails...), len(h.st.releases)
		h.st.mu.Unlock()
		if len(fails) == 1 {
			if want := endpointA + "/" + todoA + "/" + RelayClaimant + ":relay refused: rpc_refused (-32602)"; fails[0] != want || releases != 0 {
				t.Fatalf("fails %v releases %d, want %q and none", fails, releases, want)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the refused todo was not failed")
		}
		time.Sleep(time.Millisecond)
	}
}

// The timer relays what is due, through the single relay's own path.
func TestTriggerSendsDueRelaysAgain(t *testing.T) {
	h := newTriggerHarness(t, nil, func(_ *Worker, tr *Trigger) { tr.opts.DueInterval = 2 * time.Millisecond })
	h.addPeer(endpointA)
	h.st.mu.Lock()
	h.st.due = []store.Todo{readyA2A(store.Todo{})}
	h.st.mu.Unlock()
	if r := h.waitSent(t); r.TodoID != todoA {
		t.Fatalf("re-sent %q", r.TodoID)
	}
}
