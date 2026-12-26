// Governing: ADR-0021 (A2A task-delegation transport), SPEC-0018 REQ "Streaming via
// SendStreamingMessage and SubscribeToTask", REQ "Concurrency Safety", REQ "Task State Machine
// Extension", and the Security Requirements (authentication, rate limiting, request body size
// limits).
//
// The two streaming methods of the A2A task surface, both answering with Server-Sent Events:
//
//   - `message/stream` (SendStreamingMessage): creates the task exactly like `message/send`
//     (same create_for backend, same queue resolution, same push-config handling) and then
//     streams it — the initial Task first, then zero or more status/artifact update events.
//   - `tasks/resubscribe` (SubscribeToTask): attaches to an EXISTING task by id, emits its
//     current state immediately, and streams it until the task reaches a terminal state.
//
// Both ride the SAME committed-transition seam that feeds the Channels doorbell: the store's
// TodoTransitionHook, wired in internal/server beside the web layer's Board fan-out (see
// newA2ASurface). There is no second transition-detection path and no polling loop — every frame
// below is a projection of a transition the store already committed.
//
// SSE framing follows the house pattern in internal/web/sse.go: streaming headers, an initial
// `retry:` frame advertising the client reconnect interval, periodic keep-alive comments, and
// `event:`/`data:` frames. Each `data:` payload is a full JSON-RPC 2.0 response envelope echoing
// the request id, per the A2A JSON-RPC binding.
package a2a

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/store"
)

// Method name constants for the two streaming methods, mirroring MethodSendMessage in send.go.
const (
	// MethodMessageStream is A2A's streaming intake: one message in, an SSE stream of the
	// task it creates out.
	MethodMessageStream = "message/stream"
	// MethodSubscribeToTask attaches an SSE stream to an existing task.
	MethodSubscribeToTask = "tasks/resubscribe"
)

const (
	// streamBufferSize bounds each subscriber's channel; a slow consumer drops events, never
	// blocks the transitioning caller (the store hook contract). PostgreSQL stays authoritative,
	// so a dropped frame costs a refresh, never work — the same posture as the web SSE hub.
	streamBufferSize = 32
	// streamKeepAlive is the interval between keep-alive comments holding the connection open.
	streamKeepAlive = 15 * time.Second
	// streamRetryMS is the client reconnect interval advertised in the initial `retry:` frame,
	// mirroring the seeded settings row 'sse_retry_ms' the web SSE hub uses.
	streamRetryMS = 3000
	// maxStreamsPerEndpoint caps concurrent SSE streams per vended endpoint, bounding the
	// connection count one endpoint can pin (SPEC-0018 Security Requirements: "Streaming
	// connections MUST be capped per endpoint"). Sixteen leaves multi-tab/multi-worker headroom
	// without letting one endpoint exhaust the process's connection budget.
	maxStreamsPerEndpoint = 16
	// streamingVerb is the reserved capability token an endpoint's verb grant (ScopeVerbs) must
	// carry for that endpoint's scope to advertise the streaming capability. See
	// streamingAdvertised for the decision it encodes.
	streamingVerb = "streaming"
)

// StreamStore is the slice of the store the streaming handlers need; *store.Store satisfies it.
// CreateForFriend and CreatePushConfig are the message/stream create path (shared with
// message/send); GetTodo is the tasks/resubscribe attach path (endpoint-scoped, ADR-0022).
type StreamStore interface {
	CreateForFriend(ctx context.Context, p store.CreateForFriendParams) (store.Todo, bool, error)
	CreatePushConfig(ctx context.Context, endpointID, taskID, url, token string, auth []byte) (store.PushConfig, error)
	GetTodo(ctx context.Context, endpointID, id string) (store.Todo, error)
}

// streamEvent is one committed transition delivered to a streaming subscriber. gen is the
// per-task generation the transition carried, so a consumer (and a test) can assert that every
// subscriber of a task saw the SAME sequence in the SAME order: the hub bumps gen once per
// committed transition under its lock, and every subscriber's channel receives that one value.
type streamEvent struct {
	gen  uint64
	verb string
	todo store.Todo
}

// StreamHub fans committed todo transitions out to the SSE streams opened by message/stream and
// tasks/resubscribe. It is the A2A-level fan-out the store's single-slot TodoTransitionHook is
// chained into at the wiring point (internal/server): the web layer's Board publisher keeps the
// slot, and each committed transition is handed to BOTH consumers.
//
// Concurrency model (SPEC-0018 REQ "Concurrency Safety"): one mutex guards the subscriber lists
// and the per-endpoint live counts; a transition is pushed to every current subscriber of its
// task inside one lock hold, so all subscribers of a task observe the same event sequence in the
// same order. Subscriber channels are buffered and drop-on-full, never blocking the transitioning
// caller. A stream registers on open and unregisters on close (terminal state, caller disconnect
// via context cancellation, or write failure), so the hub never holds a stale subscriber.
type StreamHub struct {
	mu    sync.Mutex
	tasks map[string]*taskStream // task (todo) id -> its subscriber list
	live  map[string]int         // endpoint id -> currently open stream count
	log   *slog.Logger

	// done is closed when the server shuts down: every open stream ends, and one opened after it
	// ends once it has emitted the task's current state.
	done      chan struct{}
	closeOnce sync.Once
}

// taskStream is the subscriber list for one task, with the generation counter every transition
// carries.
type taskStream struct {
	gen  uint64
	subs []*streamSub
}

// streamSub is one open SSE stream: the channel its handler loop reads.
type streamSub struct {
	ch chan streamEvent
}

// NewStreamHub builds the fan-out hub. The per-endpoint connection cap starts at
// maxStreamsPerEndpoint.
func NewStreamHub(log *slog.Logger) *StreamHub {
	return &StreamHub{
		tasks: map[string]*taskStream{},
		live:  map[string]int{},
		log:   log,
		done:  make(chan struct{}),
	}
}

// CloseStreams ends every open task stream, for good. http.Server.Shutdown waits for a request
// without cancelling it, so a stream left open would hold the shutdown until its limit. No final
// event is sent, because the task has not finished: the caller attaches again with
// tasks/resubscribe, which starts from the current state. Safe to call more than once.
// Governing: SPEC-0018 REQ "Concurrency Safety" (graceful shutdown).
func (h *StreamHub) CloseStreams() {
	h.closeOnce.Do(func() { close(h.done) })
}

// Observe is the fan-out entry point, called once per committed transition by the transition hook
// the server chains beside the web layer's Board publisher. It pushes the transition to every
// current subscriber of t.ID inside one lock hold, so all subscribers of a task see the same
// sequence in the same order. A task nobody is streaming yet costs nothing.
func (h *StreamHub) Observe(verb string, t store.Todo) {
	h.mu.Lock()
	ts, ok := h.tasks[t.ID]
	if !ok {
		h.mu.Unlock()
		return
	}
	ts.gen++
	ev := streamEvent{gen: ts.gen, verb: verb, todo: t}
	for _, s := range ts.subs {
		select {
		case s.ch <- ev:
		default: // buffer full: drop for this subscriber — best-effort presentation
		}
	}
	h.mu.Unlock()
}

// Subscribe registers one stream for a task and returns its event channel plus an unsubscribe
// func. The unsubscribe is idempotent: it removes the subscriber, closes its channel (so the
// handler loop drains and exits), and reaps the task entry once its last subscriber leaves so the
// hub does not accumulate entries for finished tasks.
func (h *StreamHub) Subscribe(taskID string) (<-chan streamEvent, func()) {
	h.mu.Lock()
	ts, ok := h.tasks[taskID]
	if !ok {
		ts = &taskStream{}
		h.tasks[taskID] = ts
	}
	s := &streamSub{ch: make(chan streamEvent, streamBufferSize)}
	ts.subs = append(ts.subs, s)
	h.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			for i, x := range ts.subs {
				if x == s {
					ts.subs = append(ts.subs[:i], ts.subs[i+1:]...)
					break
				}
			}
			close(s.ch)
			if len(ts.subs) == 0 {
				delete(h.tasks, taskID)
			}
		})
	}
	return s.ch, unsub
}

// Acquire reserves one of an endpoint's concurrent stream slots, reporting whether the endpoint is
// under its connection cap. Release frees the slot. Together they bound the concurrent SSE
// connection count per vended endpoint (SPEC-0018 Security Requirements).
func (h *StreamHub) Acquire(endpointID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.live[endpointID] >= maxStreamsPerEndpoint {
		return false
	}
	h.live[endpointID]++
	return true
}

// Release frees one of an endpoint's stream slots. It is safe to call more times than Acquire
// succeeded (the count floors at zero), so a handler's deferred Release never underflows.
func (h *StreamHub) Release(endpointID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.live[endpointID] > 0 {
		h.live[endpointID]--
	}
}

// SubscriberCount reports how many streams are currently subscribed to a task. It is the
// observability seam the disconnect-cleanup test uses to assert a stream unregistered itself once
// its caller went away; a task nobody is streaming reports zero.
func (h *StreamHub) SubscriberCount(taskID string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ts, ok := h.tasks[taskID]; ok {
		return len(ts.subs)
	}
	return 0
}

// streamingAdvertised reports whether an endpoint's scope advertises the A2A streaming capability.
//
// Decision: an endpoint's scope advertises streaming when its verb grant (ScopeVerbs) carries the
// reserved capability token "streaming". ScopeVerbs is the endpoint's immutable per-endpoint
// capability surface (ADR-0008: scope is fixed at vend), so gating on it keeps the check concrete
// and per-endpoint — the exact thing SPEC-0018's scenario describes ("an endpoint whose scope does
// not include streaming"). It is also the enforcement-side counterpart to the discovery-side
// capability the Agent Card will advertise: story #63 flips capabilities.streaming to true on the
// card, while this token is what actually gates the RPC. scope_verbs is a free-form text[] grant,
// so the token rides it without becoming a formal MCP drain verb.
func streamingAdvertised(ep store.AuthEndpoint) bool {
	return hasScopeList(ep.ScopeVerbs, streamingVerb)
}

// ResubscribeParams is the `params` of a tasks/resubscribe request: the task to attach to. The A2A
// binding identifies the task by `id`; switchboard's tenant is the authenticated endpoint, so no
// separate tenant member is needed (GetTodo is endpoint-scoped, ADR-0022).
type ResubscribeParams struct {
	ID       string          `json:"id"`
	Metadata json.RawMessage `json:"metadata,omitempty"`
}

// NewSendStreamingHandler builds the `message/stream` method handler. It decodes the request with
// the same params shape as `message/send`, resolves the target queue, meters task creation
// against the shared per-endpoint token bucket, creates the todo through store.CreateForFriend,
// and then streams it over SSE: the initial Task first, then status/artifact update events driven
// by the committed-transition hub until the task reaches a terminal state.
//
// A `configuration.pushNotificationConfig` the request carries is SSRF-validated through the
// shared guard BEFORE the todo is created, then stored for the task — identical to message/send.
func NewSendStreamingHandler(st StreamStore, log *slog.Logger, guard *push.Validator, limiter *SendLimiter, hub *StreamHub) methodHandler {
	return func(w http.ResponseWriter, r *http.Request, ep store.AuthEndpoint, req rpcRequest) (any, error) {
		if !streamingAdvertised(ep) {
			return nil, fmt.Errorf("message/stream: %w", ErrUnsupportedOperation)
		}
		p, err := decodeSendParams(req.Params)
		if err != nil {
			return nil, err
		}
		if p.Configuration != nil && p.Configuration.HistoryLength != nil && *p.Configuration.HistoryLength < 0 {
			return nil, &RPCError{Code: CodeInvalidParams, Message: "configuration.historyLength must not be negative"}
		}

		// Queue resolution at the boundary, mirroring message/send.
		queue := strings.TrimSpace(p.Message.ContextID)
		if queue != "" && !hasScopeList(ep.ScopeQueues, queue) {
			return nil, &RPCError{Code: CodeInvalidRequest, Message: "forbidden: queue " + queue + " is not in this endpoint's scope"}
		}
		if queue == "" {
			switch len(ep.ScopeQueues) {
			case 1:
				queue = ep.ScopeQueues[0]
			case 0:
				return nil, &RPCError{Code: CodeInvalidParams, Message: "this endpoint is scoped to no queues; the message must name its target queue via contextId"}
			default:
				return nil, &RPCError{Code: CodeInvalidParams, Message: "this endpoint is scoped to multiple queues; the message must name its target queue via contextId"}
			}
		}

		// The per-endpoint token bucket, shared with message/send: both mint work.
		if limiter != nil && !limiter.allow(ep.ID) {
			log.Warn("a2a streammessage throttled", "slug", ep.Slug, "queue", queue)
			return nil, fmt.Errorf("message/stream: endpoint %s: %w", ep.Slug, ErrRateLimited)
		}

		title, payload, err := projectMessageParts(p.Message)
		if err != nil {
			return nil, err
		}

		var pushCfg *PushNotificationConfig
		if p.Configuration != nil {
			pushCfg = p.Configuration.PushNotificationConfig
		}
		if pushCfg != nil {
			if strings.TrimSpace(pushCfg.URL) == "" {
				return nil, &RPCError{Code: CodeInvalidParams, Message: "the push notification config requires a url"}
			}
			if guard != nil {
				if err := guard.Validate(r.Context(), pushCfg.URL); err != nil {
					return nil, &RPCError{Code: CodeInvalidParams, Message: "push notification config url rejected: " + push.PublicReason(err)}
				}
			}
		}

		todo, _, err := st.CreateForFriend(r.Context(), store.CreateForFriendParams{
			EndpointID:     ep.ID,
			Queue:          queue,
			Intent:         "create_for",
			Title:          title,
			Payload:        payload,
			IdempotencyKey: p.Message.MessageID,
		})
		if err != nil {
			return nil, mapSendStoreErr(err)
		}
		if pushCfg != nil {
			if _, err := st.CreatePushConfig(r.Context(), ep.ID, todo.ID, pushCfg.URL, pushCfg.Token, pushCfg.Authentication); err != nil {
				return nil, fmt.Errorf("message/stream: store push config: %w", err)
			}
		}
		var historyLength *int
		if p.Configuration != nil {
			historyLength = p.Configuration.HistoryLength
		}
		return openTaskStream(w, r, ep, req, hub, st, todo, historyLength, log)
	}
}

// NewSubscribeToTaskHandler builds the `tasks/resubscribe` method handler. It resolves the task by
// id within the authenticated endpoint's scope, emits its current state immediately, and streams
// it over SSE until the task reaches a terminal state. Unlike message/stream it creates nothing —
// it attaches to work that already exists.
func NewSubscribeToTaskHandler(st StreamStore, log *slog.Logger, hub *StreamHub) methodHandler {
	return func(w http.ResponseWriter, r *http.Request, ep store.AuthEndpoint, req rpcRequest) (any, error) {
		if !streamingAdvertised(ep) {
			return nil, fmt.Errorf("tasks/resubscribe: %w", ErrUnsupportedOperation)
		}
		if len(bytes.TrimSpace(req.Params)) == 0 {
			return nil, &RPCError{Code: CodeInvalidParams, Message: "tasks/resubscribe requires params with a task id"}
		}
		var p ResubscribeParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return nil, &RPCError{Code: CodeInvalidParams, Message: "invalid params: " + err.Error()}
		}
		taskID := strings.TrimSpace(p.ID)
		if taskID == "" {
			return nil, &RPCError{Code: CodeInvalidParams, Message: "tasks/resubscribe requires params.id"}
		}
		todo, err := st.GetTodo(r.Context(), ep.ID, taskID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return nil, fmt.Errorf("tasks/resubscribe: task %s: %w", taskID, ErrTaskNotFound)
			}
			return nil, fmt.Errorf("tasks/resubscribe: get todo: %w", err)
		}
		// The task must sit in a queue this endpoint is scoped to, mirroring message/send's
		// boundary check. GetTodo is already endpoint-scoped (the tenant boundary); the queue
		// check is the grant dimension.
		if len(ep.ScopeQueues) > 0 && !hasScopeList(ep.ScopeQueues, todo.Queue) {
			return nil, &RPCError{Code: CodeInvalidRequest, Message: "forbidden: queue " + todo.Queue + " is not in this endpoint's scope"}
		}
		return openTaskStream(w, r, ep, req, hub, st, todo, nil, log)
	}
}

// openTaskStream writes the SSE response for one task: streaming headers, the initial retry
// frame, the current state as the first event, then status/artifact update frames for every
// committed transition until the task reaches a terminal state (at which point the final event is
// delivered and the stream closes) or the caller disconnects (context cancellation). The per-endpoint
// connection cap is acquired here and released on return. st is the store the fresh re-read after
// registering rides; todo is the task read by the calling handler before it got here;
// historyLength bounds the first frame's projected history with message/send's GetTask semantics
// (nil = no bound; tasks/resubscribe carries no configuration and passes nil).
func openTaskStream(w http.ResponseWriter, r *http.Request, ep store.AuthEndpoint, req rpcRequest, hub *StreamHub, st StreamStore, todo store.Todo, historyLength *int, log *slog.Logger) (any, error) {
	if !hub.Acquire(ep.ID) {
		return nil, &RPCError{Code: CodeRateLimited, Message: fmt.Sprintf("too many concurrent streams for this endpoint (cap %d)", maxStreamsPerEndpoint)}
	}
	defer hub.Release(ep.ID)

	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, fmt.Errorf("streaming: response writer does not support flushing")
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if _, err := fmt.Fprintf(w, "retry: %d\n\n", streamRetryMS); err != nil {
		return streamWritten{}, nil
	}
	flusher.Flush()

	// Register with the hub before emitting so a transition committed while the first frame is
	// being written is still queued for this stream.
	ch, unsub := hub.Subscribe(todo.ID)
	defer unsub()

	// Re-read after registering so the first frame reflects the freshest committed state: a
	// transition that committed between the handler's read and this subscription is captured here
	// rather than silently dropped. A read failure falls back to the todo the handler already has;
	// the failure is logged, never silently swallowed. Governing: SPEC-0018 REQ "Error Handling
	// Standards" (no silent swallowing; structured logging).
	fresh, err := st.GetTodo(r.Context(), ep.ID, todo.ID)
	if err != nil {
		log.Warn("a2a stream reread failed", "slug", ep.Slug, "task", todo.ID, "err", err)
	} else {
		todo = fresh
	}

	// Emit the current state immediately (SPEC-0018: SubscribeToTask "MUST emit the current state
	// immediately"). The Task projection already carries the done-todo result as an artifact.
	task := TaskFromTodo(todo)
	// Bound the projected history exactly as message/send does, so the two surfaces agree on the
	// parameter's meaning (unset = no limit, 0 = none, N = the N most recent).
	if historyLength != nil {
		if n := *historyLength; n == 0 {
			task.History = nil
		} else if n < len(task.History) {
			task.History = task.History[len(task.History)-n:]
		}
	}
	if err := writeSSEEvent(w, flusher, taskEventName, rpcResponse{JSONRPC: "2.0", ID: echoID(req.ID), Result: task}); err != nil {
		return streamWritten{}, nil
	}

	// A task already terminal at subscribe time is finished: the current-state frame above is its
	// final event, so close the stream without waiting for a transition that will never come.
	if store.IsTerminalState(todo.State) {
		return streamWritten{}, nil
	}

	keepAlive := time.NewTicker(streamKeepAlive)
	defer keepAlive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return streamWritten{}, nil // caller disconnected; deferred cleanup unregisters
		case <-hub.done:
			return streamWritten{}, nil // the server is shutting down
		case <-keepAlive.C:
			if _, err := fmt.Fprint(w, ": keep-alive\n\n"); err != nil {
				return streamWritten{}, nil
			}
			flusher.Flush()
		case ev, ok := <-ch:
			if !ok {
				return streamWritten{}, nil // unsubscribed (last subscriber left)
			}
			// A transition carrying a result also projects an artifact update, ahead of the
			// status frame (the A2A streaming example order: task, artifactUpdate, statusUpdate).
			if len(ev.todo.Result) > 0 && json.Valid(ev.todo.Result) {
				art := TaskArtifactUpdateEvent{
					Kind:      artifactEventName,
					TaskID:    ev.todo.ID,
					ContextID: ev.todo.Queue,
					Artifact:  resultArtifact(ev.todo),
					Append:    false,
					LastChunk: true,
				}
				if err := writeSSEEvent(w, flusher, artifactEventName, rpcResponse{JSONRPC: "2.0", ID: echoID(req.ID), Result: art}); err != nil {
					return streamWritten{}, nil
				}
			}
			final := store.IsTerminalState(ev.todo.State)
			status := TaskStatusUpdateEvent{
				Kind:      statusEventName,
				TaskID:    ev.todo.ID,
				ContextID: ev.todo.Queue,
				Status: TaskStatus{
					State:     TaskStateFromTodo(ev.todo.State),
					Timestamp: statusTimestamp(ev.todo),
				},
				Final: final,
			}
			if err := writeSSEEvent(w, flusher, statusEventName, rpcResponse{JSONRPC: "2.0", ID: echoID(req.ID), Result: status}); err != nil {
				return streamWritten{}, nil
			}
			if final {
				return streamWritten{}, nil // terminal state delivered: close the stream
			}
		}
	}
}

// SSE frame event names, one per StreamResponse member the hub projects.
const (
	taskEventName     = "task"
	statusEventName   = "status-update"
	artifactEventName = "artifact-update"
)

// writeSSEEvent writes one SSE frame: an event name and a single-line JSON data payload, then
// flushes. json.Marshal emits single-line JSON (newlines inside strings are escaped), so the
// payload cannot terminate the frame early — the same guarantee the web SSE hub's sanitizer gives.
func writeSSEEvent(w http.ResponseWriter, flusher http.Flusher, name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

// resultArtifact projects a todo's result as the single output artifact TaskFromTodo uses for a
// completed todo, so the streaming artifact frame and the initial Task agree on shape.
func resultArtifact(t store.Todo) Artifact {
	return Artifact{
		ArtifactID: t.ID + "-result",
		Parts:      []Part{{Kind: "data", Data: json.RawMessage(t.Result)}},
	}
}
