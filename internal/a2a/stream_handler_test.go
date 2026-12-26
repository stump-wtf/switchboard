package a2a

// Tests for the A2A streaming surface (SPEC-0018 #62): message/stream and tasks/resubscribe. The
// fake stands in for *store.Store across both interfaces the A2A surface uses — the
// endpoint-credential resolution the auth middleware needs and the create_for / push-config /
// GetTodo backend the handlers ride — so the full HTTP handshake and SSE framing run everywhere,
// including CI runners without a database. Transitions are driven through the StreamHub directly
// (hub.Observe), which is exactly what the server's chained transition hook does in production.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/switchboard/internal/push"
)

// discardLog is a logger that swallows everything, for the StreamHub instances the streaming tests
// build directly.
func discardLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newStreamServer mounts the A2A surface with the SendMessage handler and both streaming handlers
// registered exactly as internal/server wires them, sharing one StreamHub and one task-creation
// limiter.
func newStreamServer(t *testing.T, f *sendFake, guard *push.Validator, limiter *SendLimiter, hub *StreamHub) *httptest.Server {
	t.Helper()
	log := discardLog()
	h := New(f, log)
	h.Register(MethodSendMessage, NewSendMessageHandler(f, log, guard, limiter))
	h.Register(MethodMessageStream, NewSendStreamingHandler(f, log, guard, limiter, hub))
	h.Register(MethodSubscribeToTask, NewSubscribeToTaskHandler(f, log, hub))
	r := chi.NewRouter()
	r.Mount("/a2a", h.Routes())
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	return ts
}

// streamCall POSTs a JSON-RPC request and returns the live HTTP response so the caller can read SSE
// frames from its body. Unlike rpcCall it does not close the body: a streaming response stays open
// until the task reaches a terminal state or the caller disconnects, and the caller owns it.
func streamCall(t *testing.T, url, token, method string, params any) *http.Response {
	t.Helper()
	body := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method}
	if params != nil {
		body["params"] = params
	}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	return resp
}

// sseFrame is one decoded SSE event frame: the event name and the single-line JSON-RPC envelope the
// handler wrote as its data payload.
type sseFrame struct {
	event string
	env   rpcResponse
}

// readSSEFrame reads the next SSE event frame from the stream, skipping the initial retry frame and
// any keep-alive comments. It blocks until a frame arrives or the stream ends.
func readSSEFrame(t *testing.T, br *bufio.Reader) sseFrame {
	t.Helper()
	for {
		var (
			event     string
			dataLines []string
			haveField bool
		)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				if err == io.EOF && haveField {
					break // stream ended mid-frame; process what we have
				}
				t.Fatalf("read sse line: %v", err)
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				if haveField {
					break // blank line terminates the frame
				}
				continue
			}
			haveField = true
			switch {
			case strings.HasPrefix(line, ":"):
				// keep-alive comment — skip
			case strings.HasPrefix(line, "event:"):
				event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				dataLines = append(dataLines, strings.TrimPrefix(line, "data:"))
			}
			// retry: and any other field are ignored
		}
		if len(dataLines) == 0 {
			continue // retry-only frame: skip and read the next one
		}
		var env rpcResponse
		joined := strings.Join(dataLines, "\n")
		if err := json.Unmarshal([]byte(joined), &env); err != nil {
			t.Fatalf("decode sse data %q: %v", joined, err)
		}
		return sseFrame{event: event, env: env}
	}
}

// decodeFrameResult re-marshals a frame's result member into out, the same round-trip decodeTask
// uses for the non-streaming surface.
func decodeFrameResult(t *testing.T, f sseFrame, out any) {
	t.Helper()
	raw, err := json.Marshal(f.env.Result)
	if err != nil {
		t.Fatalf("marshal frame result: %v", err)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		t.Fatalf("unmarshal frame result: %v", err)
	}
}

// sendParams builds a message/stream params body with a single text part.
func sendParams(messageID, contextID, text string) SendParams {
	return SendParams{
		Message: Message{
			Role: RoleUser, MessageID: messageID, ContextID: contextID,
			Parts: []Part{{Kind: "text", Text: text}},
		},
	}
}

// TestSendStreamingMessageStreamsFullLifecycle is the story's core for message/stream: an
// authorized call creates the todo through CreateForFriend and answers with an SSE stream whose
// first frame is the Task in its initial state, then a status-update per committed transition, an
// artifact-update when a transition carries a result, and a close once the task is terminal.
func TestSendStreamingMessageStreamsFullLifecycle(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-a-11111111", []string{"reviews"}, []string{"create_for", "streaming"})
	hub := NewStreamHub(discardLog())
	ts := newStreamServer(t, f, publicGuard(), NewSendLimiter(100, 200), hub)

	resp := streamCall(t, ts.URL+"/a2a/agent-a-11111111/", token, MethodMessageStream, sendParams("msg-1", "reviews", "Fix the failing build"))
	defer func() { _ = resp.Body.Close() }()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}
	br := bufio.NewReader(resp.Body)

	// First frame: the Task in its initial (submitted) state, emitted immediately.
	initial := readSSEFrame(t, br)
	if initial.event != taskEventName {
		t.Fatalf("first frame event = %q, want %q", initial.event, taskEventName)
	}
	var task Task
	decodeFrameResult(t, initial, &task)
	if task.ID != "todo-1" {
		t.Errorf("task id = %q, want todo-1", task.ID)
	}
	if task.Status.State != TaskStateSubmitted {
		t.Errorf("initial state = %q, want %q", task.Status.State, TaskStateSubmitted)
	}

	// A claimed transition projects a working status-update.
	claimed := f.Transition("todo-1", "claimed", nil)
	hub.Observe("claimed", claimed)
	working := readSSEFrame(t, br)
	if working.event != statusEventName {
		t.Fatalf("claimed frame event = %q, want %q", working.event, statusEventName)
	}
	var workingUpdate TaskStatusUpdateEvent
	decodeFrameResult(t, working, &workingUpdate)
	if workingUpdate.Status.State != TaskStateWorking {
		t.Errorf("claimed state = %q, want %q", workingUpdate.Status.State, TaskStateWorking)
	}
	if workingUpdate.Final {
		t.Error("claimed update final = true, want false")
	}

	// A done transition carrying a result projects an artifact-update then a final status-update.
	done := f.Transition("todo-1", "done", json.RawMessage(`{"ok":true}`))
	hub.Observe("done", done)
	artifact := readSSEFrame(t, br)
	if artifact.event != artifactEventName {
		t.Fatalf("done frame event = %q, want %q", artifact.event, artifactEventName)
	}
	var artifactUpdate TaskArtifactUpdateEvent
	decodeFrameResult(t, artifact, &artifactUpdate)
	if len(artifactUpdate.Artifact.Parts) != 1 || artifactUpdate.Artifact.Parts[0].Kind != "data" {
		t.Fatalf("artifact parts = %+v, want one data part", artifactUpdate.Artifact.Parts)
	}
	if !artifactUpdate.LastChunk {
		t.Error("artifact lastChunk = false, want true")
	}
	finalFrame := readSSEFrame(t, br)
	if finalFrame.event != statusEventName {
		t.Fatalf("final frame event = %q, want %q", finalFrame.event, statusEventName)
	}
	var finalUpdate TaskStatusUpdateEvent
	decodeFrameResult(t, finalFrame, &finalUpdate)
	if finalUpdate.Status.State != TaskStateCompleted {
		t.Errorf("final state = %q, want %q", finalUpdate.Status.State, TaskStateCompleted)
	}
	if !finalUpdate.Final {
		t.Error("final update final = false, want true")
	}

	// The task-creation call ledger recorded the create_for path.
	f.mu.Lock()
	calls := len(f.calls)
	f.mu.Unlock()
	if calls != 1 {
		t.Errorf("CreateForFriend calls = %d, want 1", calls)
	}
}

// TestSendStreamingMessageHistoryLengthBoundsInitialFrame pins the parity with message/send:
// configuration.historyLength bounds the first frame's projected Task history the same way (0 =
// none). The projection records the delivered work as its single history entry, so historyLength=0
// empties it and an absent configuration keeps it.
func TestSendStreamingMessageHistoryLengthBoundsInitialFrame(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-hl-11111111", []string{"reviews"}, []string{"create_for", "streaming"})
	hub := NewStreamHub(discardLog())
	ts := newStreamServer(t, f, publicGuard(), NewSendLimiter(100, 200), hub)

	zero := 0
	params := sendParams("msg-hl", "reviews", "Fix the failing build")
	params.Configuration = &SendConfiguration{HistoryLength: &zero}

	resp := streamCall(t, ts.URL+"/a2a/agent-hl-11111111/", token, MethodMessageStream, params)
	defer func() { _ = resp.Body.Close() }()
	br := bufio.NewReader(resp.Body)

	initial := readSSEFrame(t, br)
	if initial.event != taskEventName {
		t.Fatalf("first frame event = %q, want %q", initial.event, taskEventName)
	}
	var task Task
	decodeFrameResult(t, initial, &task)
	if len(task.History) != 0 {
		t.Errorf("history length = %d, want 0 (bounded by configuration.historyLength)", len(task.History))
	}

	// The same projection without a configuration keeps the delivered work as its history entry.
	resp2 := streamCall(t, ts.URL+"/a2a/agent-hl-11111111/", token, MethodMessageStream, sendParams("msg-hl-2", "reviews", "Rotate the creds"))
	defer func() { _ = resp2.Body.Close() }()
	br2 := bufio.NewReader(resp2.Body)
	initial2 := readSSEFrame(t, br2)
	var task2 Task
	decodeFrameResult(t, initial2, &task2)
	if len(task2.History) != 1 {
		t.Errorf("history length = %d, want 1 (unbounded projection keeps the delivered work)", len(task2.History))
	}
}

// TestSubscribeToTaskEmitsCurrentStateThenClosesOnTerminal asserts tasks/resubscribe attaches to an
// existing task, emits its CURRENT state immediately (not the state it was created in), and streams
// until the task is terminal.
func TestSubscribeToTaskEmitsCurrentStateThenClosesOnTerminal(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-a-11111111", []string{"reviews"}, []string{"create_for", "streaming"})
	hub := NewStreamHub(discardLog())
	ts := newStreamServer(t, f, publicGuard(), NewSendLimiter(100, 200), hub)

	// Create the task first via message/send, then advance it to claimed before resubscribing.
	_, sendResp := rpcCall(t, ts.URL+"/a2a/agent-a-11111111/", token, MethodSendMessage, sendParams("msg-1", "reviews", "Fix the failing build"))
	if sendResp.Error != nil {
		t.Fatalf("message/send error = %+v, want none", sendResp.Error)
	}
	f.Transition("todo-1", "claimed", nil)

	resp := streamCall(t, ts.URL+"/a2a/agent-a-11111111/", token, MethodSubscribeToTask, ResubscribeParams{ID: "todo-1"})
	defer func() { _ = resp.Body.Close() }()
	br := bufio.NewReader(resp.Body)

	// The current state (working) is emitted immediately — not the creation-time submitted state.
	initial := readSSEFrame(t, br)
	var task Task
	decodeFrameResult(t, initial, &task)
	if task.ID != "todo-1" {
		t.Errorf("task id = %q, want todo-1", task.ID)
	}
	if task.Status.State != TaskStateWorking {
		t.Errorf("resubscribe current state = %q, want %q", task.Status.State, TaskStateWorking)
	}

	// Advancing to done delivers the result as an artifact-update, then the final status-update.
	done := f.Transition("todo-1", "done", json.RawMessage(`{"ok":true}`))
	hub.Observe("done", done)
	artifactFrame := readSSEFrame(t, br)
	if artifactFrame.event != artifactEventName {
		t.Fatalf("done artifact frame event = %q, want %q", artifactFrame.event, artifactEventName)
	}
	finalFrame := readSSEFrame(t, br)
	var finalUpdate TaskStatusUpdateEvent
	decodeFrameResult(t, finalFrame, &finalUpdate)
	if finalUpdate.Status.State != TaskStateCompleted || !finalUpdate.Final {
		t.Errorf("final = %+v, want completed+final", finalUpdate)
	}
}

// TestTwoSubscribersSeeIdenticalOrderedEvents drives two concurrent subscribers of the same task
// through a lifecycle that passes through an interrupt state and back, then asserts both streams
// received the SAME sequence of events in the SAME order — the race-safe fan-out guarantee. Run
// under -race to exercise the hub's locking.
func TestTwoSubscribersSeeIdenticalOrderedEvents(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-a-11111111", []string{"reviews"}, []string{"create_for", "streaming"})
	hub := NewStreamHub(discardLog())
	ts := newStreamServer(t, f, publicGuard(), NewSendLimiter(100, 200), hub)

	// Stream A creates the task; stream B attaches to it. Both must be subscribed before any
	// transition is driven, so their sequences start from the same point.
	respA := streamCall(t, ts.URL+"/a2a/agent-a-11111111/", token, MethodMessageStream, sendParams("msg-A", "reviews", "A"))
	defer func() { _ = respA.Body.Close() }()
	brA := bufio.NewReader(respA.Body)
	initialA := readSSEFrame(t, brA)

	respB := streamCall(t, ts.URL+"/a2a/agent-a-11111111/", token, MethodSubscribeToTask, ResubscribeParams{ID: "todo-1"})
	defer func() { _ = respB.Body.Close() }()
	brB := bufio.NewReader(respB.Body)
	initialB := readSSEFrame(t, brB)

	// Drive a lifecycle through an interrupt state and back, then to done.
	transitions := []struct {
		verb   string
		state  string
		result []byte
	}{
		{"claimed", "claimed", nil},
		{"input-required", "input-required", json.RawMessage(`{"schema":"need-more"}`)},
		{"claimed", "claimed", nil},
		{"done", "done", json.RawMessage(`{"ok":true}`)},
	}
	var framesA, framesB []sseFrame
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		framesA = append(framesA, initialA)
		for range transitions {
			framesA = append(framesA, readSSEFrame(t, brA))
		}
	}()
	go func() {
		defer wg.Done()
		framesB = append(framesB, initialB)
		for range transitions {
			framesB = append(framesB, readSSEFrame(t, brB))
		}
	}()
	// Give both readers a moment to block on their streams, then drive the transitions.
	time.Sleep(50 * time.Millisecond)
	for _, tr := range transitions {
		todo := f.Transition("todo-1", tr.state, tr.result)
		hub.Observe(tr.verb, todo)
	}
	wg.Wait()

	if len(framesA) != len(framesB) {
		t.Fatalf("frame count A = %d, B = %d, want equal", len(framesA), len(framesB))
	}
	for i := range framesA {
		if framesA[i].event != framesB[i].event {
			t.Errorf("frame %d event: A = %q, B = %q", i, framesA[i].event, framesB[i].event)
		}
		aRaw, _ := json.Marshal(framesA[i].env.Result)
		bRaw, _ := json.Marshal(framesB[i].env.Result)
		if string(aRaw) != string(bRaw) {
			t.Errorf("frame %d result differs:\n  A = %s\n  B = %s", i, aRaw, bRaw)
		}
	}
	// The lifecycle must have passed through the interrupt state on both streams.
	sawInterrupt := false
	for _, fr := range framesA {
		var su TaskStatusUpdateEvent
		if fr.event == statusEventName {
			decodeFrameResult(t, fr, &su)
			if su.Status.State == TaskStateInputRequired {
				sawInterrupt = true
			}
		}
	}
	if !sawInterrupt {
		t.Error("lifecycle never passed through input-required on stream A")
	}
}

// TestStreamClosesOnEachTerminalState table-drives the four terminal states, asserting each delivers
// its final event with final=true and then closes (nothing further arrives).
func TestStreamClosesOnEachTerminalState(t *testing.T) {
	t.Parallel()
	cases := []struct {
		verb  string
		state string
		want  TaskState
	}{
		{"done", "done", TaskStateCompleted},
		{"failed", "failed", TaskStateFailed},
		{"canceled", "canceled", TaskStateCanceled},
		{"rejected", "rejected", TaskStateRejected},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.state, func(t *testing.T) {
			t.Parallel()
			f := newSendFake()
			token := vendSend(t, f, "agent-"+tc.state, []string{"reviews"}, []string{"create_for", "streaming"})
			hub := NewStreamHub(discardLog())
			ts := newStreamServer(t, f, publicGuard(), NewSendLimiter(100, 200), hub)

			// Create one task per case via message/send, then resubscribe.
			_, sendResp := rpcCall(t, ts.URL+"/a2a/agent-"+tc.state+"/", token, MethodSendMessage, sendParams("msg-"+tc.state, "reviews", "x"))
			if sendResp.Error != nil {
				t.Fatalf("message/send error = %+v", sendResp.Error)
			}
			resp := streamCall(t, ts.URL+"/a2a/agent-"+tc.state+"/", token, MethodSubscribeToTask, ResubscribeParams{ID: "todo-1"})
			defer func() { _ = resp.Body.Close() }()
			br := bufio.NewReader(resp.Body)
			_ = readSSEFrame(t, br) // initial current-state frame

			todo := f.Transition("todo-1", tc.state, nil)
			hub.Observe(tc.verb, todo)

			finalFrame := readSSEFrame(t, br)
			var su TaskStatusUpdateEvent
			decodeFrameResult(t, finalFrame, &su)
			if su.Status.State != tc.want {
				t.Errorf("state = %q, want %q", su.Status.State, tc.want)
			}
			if !su.Final {
				t.Errorf("state %q final = false, want true", tc.state)
			}
			// After the final event the handler returns, ending the response: the next read must hit
			// EOF with no further frame.
			if _, err := br.ReadString('\n'); err == nil {
				// A byte arrived; it must be the trailing blank line or a comment, not a new event.
				// Drain any remainder and confirm no additional data frame follows.
				for {
					line, rerr := br.ReadString('\n')
					if rerr != nil {
						break
					}
					if strings.HasPrefix(strings.TrimRight(line, "\r\n"), "data:") {
						t.Errorf("unexpected data frame after terminal: %q", line)
					}
				}
			}
		})
	}
}

// TestStreamingCapabilityGate asserts the -32004 gate: an endpoint whose scope does not carry the
// streaming verb gets UnsupportedOperation and no stream, while one that does gets the SSE stream.
func TestStreamingCapabilityGate(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	// gated lacks the streaming verb; open carries it.
	gatedToken := vendSend(t, f, "agent-gated", []string{"reviews"}, []string{"create_for"})
	openToken := vendSend(t, f, "agent-open", []string{"reviews"}, []string{"create_for", "streaming"})
	hub := NewStreamHub(discardLog())
	ts := newStreamServer(t, f, publicGuard(), NewSendLimiter(100, 200), hub)

	// message/stream against the gated endpoint: UnsupportedOperation, JSON error (no stream).
	gatedStatus, gatedResp := rpcCall(t, ts.URL+"/a2a/agent-gated/", gatedToken, MethodMessageStream, sendParams("msg-1", "reviews", "x"))
	if gatedStatus != http.StatusOK {
		t.Fatalf("gated message/stream status = %d, want 200 (JSON-RPC error in body)", gatedStatus)
	}
	if gatedResp.Error == nil || gatedResp.Error.Code != CodeUnsupportedOperation {
		t.Fatalf("gated message/stream error = %+v, want code %d", gatedResp.Error, CodeUnsupportedOperation)
	}

	// tasks/resubscribe against the gated endpoint: same gate.
	_, gatedResub := rpcCall(t, ts.URL+"/a2a/agent-gated/", gatedToken, MethodSubscribeToTask, ResubscribeParams{ID: "todo-1"})
	if gatedResub.Error == nil || gatedResub.Error.Code != CodeUnsupportedOperation {
		t.Fatalf("gated resubscribe error = %+v, want code %d", gatedResub.Error, CodeUnsupportedOperation)
	}

	// The open endpoint streams. Create a task first so resubscribe has something to attach to.
	_, openSend := rpcCall(t, ts.URL+"/a2a/agent-open/", openToken, MethodSendMessage, sendParams("msg-2", "reviews", "y"))
	if openSend.Error != nil {
		t.Fatalf("open message/send error = %+v", openSend.Error)
	}
	openTask := decodeTask(t, openSend.Result)
	openResp := streamCall(t, ts.URL+"/a2a/agent-open/", openToken, MethodSubscribeToTask, ResubscribeParams{ID: openTask.ID})
	defer func() { _ = openResp.Body.Close() }()
	if ct := openResp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("open resubscribe Content-Type = %q, want text/event-stream", ct)
	}
}

// TestStreamConnectionCapPerEndpoint opens maxStreamsPerEndpoint concurrent streams for one endpoint
// and asserts the next is rejected with the rate-limit code (HTTP 429), bounding the concurrent SSE
// connection count one endpoint can pin.
func TestStreamConnectionCapPerEndpoint(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-cap", []string{"reviews"}, []string{"create_for", "streaming"})
	hub := NewStreamHub(discardLog())
	ts := newStreamServer(t, f, publicGuard(), NewSendLimiter(100, 200), hub)

	// Create one task to attach to.
	_, sendResp := rpcCall(t, ts.URL+"/a2a/agent-cap/", token, MethodSendMessage, sendParams("msg-1", "reviews", "x"))
	if sendResp.Error != nil {
		t.Fatalf("message/send error = %+v", sendResp.Error)
	}

	// Open the cap's worth of streams; each stays open (the task is not terminal).
	var bodies []io.Closer
	for i := 0; i < maxStreamsPerEndpoint; i++ {
		resp := streamCall(t, ts.URL+"/a2a/agent-cap/", token, MethodSubscribeToTask, ResubscribeParams{ID: "todo-1"})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("stream %d status = %d, want 200", i, resp.StatusCode)
		}
		bodies = append(bodies, resp.Body)
		// Read the initial frame so the handler has fully subscribed.
		br := bufio.NewReader(resp.Body)
		if _, err := br.ReadString('\n'); err != nil {
			t.Fatalf("stream %d read: %v", i, err)
		}
	}
	t.Cleanup(func() {
		for _, b := range bodies {
			_ = b.Close()
		}
	})

	// The next stream exceeds the cap: rate-limit code, HTTP 429.
	overStatus, overResp := rpcCall(t, ts.URL+"/a2a/agent-cap/", token, MethodSubscribeToTask, ResubscribeParams{ID: "todo-1"})
	if overStatus != http.StatusTooManyRequests {
		t.Fatalf("over-cap status = %d, want 429", overStatus)
	}
	if overResp.Error == nil || overResp.Error.Code != CodeRateLimited {
		t.Fatalf("over-cap error = %+v, want code %d", overResp.Error, CodeRateLimited)
	}
}

// TestStreamCallerDisconnectCleansUp asserts a stream unregisters from the hub once its caller
// disconnects: closing the response body cancels the request context, the handler exits via its
// context-cancellation branch, and the subscriber count drains to zero.
func TestStreamCallerDisconnectCleansUp(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-disc", []string{"reviews"}, []string{"create_for", "streaming"})
	hub := NewStreamHub(discardLog())
	ts := newStreamServer(t, f, publicGuard(), NewSendLimiter(100, 200), hub)

	// Create the task, then attach a stream and confirm it subscribed.
	_, sendResp := rpcCall(t, ts.URL+"/a2a/agent-disc/", token, MethodSendMessage, sendParams("msg-1", "reviews", "x"))
	if sendResp.Error != nil {
		t.Fatalf("message/send error = %+v", sendResp.Error)
	}
	resp := streamCall(t, ts.URL+"/a2a/agent-disc/", token, MethodSubscribeToTask, ResubscribeParams{ID: "todo-1"})
	br := bufio.NewReader(resp.Body)
	if _, err := br.ReadString('\n'); err != nil {
		t.Fatalf("read initial frame: %v", err)
	}
	if got := hub.SubscriberCount("todo-1"); got != 1 {
		t.Fatalf("subscriber count after open = %d, want 1", got)
	}

	// Disconnect: closing the body cancels the request context on the server side.
	if err := resp.Body.Close(); err != nil {
		t.Fatalf("close body: %v", err)
	}

	// Poll until the handler notices the cancellation and unregisters. The server only observes the
	// closed connection when it next touches it, so this may take a moment.
	deadline := time.Now().Add(5 * time.Second)
	for hub.SubscriberCount("todo-1") != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("subscriber count did not drain after disconnect (still %d)", hub.SubscriberCount("todo-1"))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestCloseStreamsEndsOpenAndLaterStreams: a server shutdown ends a stream that is open, and one
// opened after it (a request already past the listener) as soon as it has emitted the task's
// current state. Neither is sent a final event, because the task has not finished.
// Governing: SPEC-0018 REQ "Concurrency Safety" (graceful shutdown that unregisters the stream).
func TestCloseStreamsEndsOpenAndLaterStreams(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-a-11111111", []string{"reviews"}, []string{"create_for", "streaming"})
	hub := NewStreamHub(discardLog())
	ts := newStreamServer(t, f, publicGuard(), NewSendLimiter(100, 200), hub)
	url := ts.URL + "/a2a/agent-a-11111111/"
	if _, resp := rpcCall(t, url, token, MethodSendMessage, sendParams("msg-1", "reviews", "Fix the failing build")); resp.Error != nil {
		t.Fatalf("message/send error = %+v, want none", resp.Error)
	}
	// rest reads what follows the first frame, failing if the stream does not end.
	rest := func(name string, resp *http.Response, br *bufio.Reader) {
		t.Helper()
		hang := time.AfterFunc(5*time.Second, func() { _ = resp.Body.Close() })
		defer hang.Stop()
		tail, err := io.ReadAll(br)
		if err != nil {
			t.Errorf("%s stream did not end: %v", name, err)
		}
		if len(bytes.TrimSpace(tail)) != 0 {
			t.Errorf("%s stream sent %q after its first frame, want nothing", name, tail)
		}
	}

	open := streamCall(t, url, token, MethodSubscribeToTask, ResubscribeParams{ID: "todo-1"})
	defer func() { _ = open.Body.Close() }()
	openBody := bufio.NewReader(open.Body)
	if fr := readSSEFrame(t, openBody); fr.event != taskEventName {
		t.Fatalf("first frame = %q, want %q", fr.event, taskEventName)
	}
	hub.CloseStreams()
	hub.CloseStreams() // idempotent
	rest("open", open, openBody)

	late := streamCall(t, url, token, MethodSubscribeToTask, ResubscribeParams{ID: "todo-1"})
	defer func() { _ = late.Body.Close() }()
	lateBody := bufio.NewReader(late.Body)
	if fr := readSSEFrame(t, lateBody); fr.event != taskEventName {
		t.Fatalf("late stream's first frame = %q, want %q", fr.event, taskEventName)
	}
	rest("late", late, lateBody)
	if n := hub.SubscriberCount("todo-1"); n != 0 {
		t.Errorf("subscribers after CloseStreams = %d, want 0", n)
	}
}
