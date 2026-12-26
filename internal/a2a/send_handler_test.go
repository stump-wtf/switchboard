package a2a

// Tests for the message/send handler (SPEC-0018 #60). The fake stands in for *store.Store across
// both interfaces the A2A surface uses — the endpoint-credential resolution the auth middleware
// needs and the create_for backend + push-config storage the handler rides — so the full HTTP
// handshake runs everywhere, including CI runners without a database.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/store"
)

// sendFake implements a2a.EndpointStore and SendStore in one type: the credential maps the auth
// middleware resolves, and the create_for call ledger + push-config ledger the handler writes.
// CreateForFriend mirrors the store's dedup posture: a repeated idempotency key replays the
// existing todo (created=false), an empty key always mints a fresh row.
type sendFake struct {
	mu          sync.Mutex
	byHash      map[string]store.AuthEndpoint
	byOAuthHash map[string]store.AuthEndpoint
	touches     int

	calls  []store.CreateForFriendParams
	pushes []storedPush
	byKey  map[string]store.Todo
	seq    int

	// Push-config CRUD ledger (SPEC-0019): todos keyed by id for the endpoint-scoped GetTodo,
	// configs in registration order (ListPushConfigs reverses them newest-first, matching the
	// store), and the personas the capability gate resolves.
	todos    map[string]store.Todo
	configs  []store.PushConfig
	personas map[string]store.Persona
	cfgSeq   int
}

type storedPush struct {
	EndpointID string
	TaskID     string
	URL        string
	Token      string
	Auth       []byte
}

func newSendFake() *sendFake {
	return &sendFake{
		byHash:      map[string]store.AuthEndpoint{},
		byOAuthHash: map[string]store.AuthEndpoint{},
		byKey:       map[string]store.Todo{},
		todos:       map[string]store.Todo{},
		personas:    map[string]store.Persona{},
	}
}

func (f *sendFake) EndpointByCredHash(_ context.Context, hash string) (store.AuthEndpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ep, ok := f.byHash[hash]
	if !ok {
		return store.AuthEndpoint{}, store.ErrNotFound
	}
	return ep, nil
}

func (f *sendFake) EndpointByOAuthToken(_ context.Context, hash string) (store.AuthEndpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ep, ok := f.byOAuthHash[hash]
	if !ok {
		return store.AuthEndpoint{}, store.ErrNotFound
	}
	return ep, nil
}

func (f *sendFake) TouchEndpoint(_ context.Context, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.touches++
	return nil
}

func (f *sendFake) CreateForFriend(_ context.Context, p store.CreateForFriendParams) (store.Todo, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, p)
	if p.IdempotencyKey != "" {
		if existing, ok := f.byKey[p.IdempotencyKey]; ok {
			return existing, false, nil
		}
	}
	f.seq++
	t := store.Todo{
		ID:         fmt.Sprintf("todo-%d", f.seq),
		EndpointID: p.EndpointID,
		Queue:      p.Queue,
		Kind:       p.Intent,
		Title:      p.Title,
		Payload:    p.Payload,
		State:      "pending",
		CreatedAt:  time.Now().UTC(),
	}
	f.todos[t.ID] = t
	if p.IdempotencyKey != "" {
		f.byKey[p.IdempotencyKey] = t
	}
	return t, true, nil
}

// GetTodo mirrors the store's endpoint scoping: a todo is returned only when it exists AND is
// pinned to the calling endpoint, so a todo under another endpoint is ErrNotFound — the
// indistinguishable miss the real store produces.
func (f *sendFake) GetTodo(_ context.Context, endpointID, id string) (store.Todo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.todos[id]
	if !ok || t.EndpointID != endpointID {
		return store.Todo{}, store.ErrNotFound
	}
	return t, nil
}

func (f *sendFake) CreatePushConfig(_ context.Context, endpointID, taskID, url, token string, auth []byte) (store.PushConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cfgSeq++
	c := store.PushConfig{
		ID:             fmt.Sprintf("pc-%d", f.cfgSeq),
		TaskID:         taskID,
		URL:            url,
		Authentication: auth,
		CreatedAt:      time.Now().UTC(),
	}
	if token != "" {
		c.Token = &token
	}
	f.configs = append(f.configs, c)
	f.pushes = append(f.pushes, storedPush{EndpointID: endpointID, TaskID: taskID, URL: url, Token: token, Auth: auth})
	return c, nil
}

// GetPushConfig mirrors the store's id+task scoping: a config is returned only when it exists AND
// belongs to the named task.
func (f *sendFake) GetPushConfig(_ context.Context, id, taskID string) (store.PushConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.configs {
		if c.ID == id && c.TaskID == taskID {
			return c, nil
		}
	}
	return store.PushConfig{}, store.ErrNotFound
}

// ListPushConfigs mirrors the store's newest-first ordering: configs are kept in registration
// order, so the list walks them backwards.
func (f *sendFake) ListPushConfigs(_ context.Context, taskID string) ([]store.PushConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]store.PushConfig, 0, len(f.configs))
	for i := len(f.configs) - 1; i >= 0; i-- {
		if f.configs[i].TaskID == taskID {
			out = append(out, f.configs[i])
		}
	}
	return out, nil
}

// DeletePushConfig mirrors the store's idempotent delete: an id that matches no row is a no-op
// success, not an error.
func (f *sendFake) DeletePushConfig(_ context.Context, _, id, taskID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.configs {
		if c.ID == id && c.TaskID == taskID {
			f.configs = append(f.configs[:i], f.configs[i+1:]...)
			return nil
		}
	}
	return nil
}

// GetPersona mirrors the store's owner scoping: a persona is returned only when it exists AND is
// owned by the calling human.
func (f *sendFake) GetPersona(_ context.Context, id, ownerHumanID string) (store.Persona, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p, ok := f.personas[id]
	if !ok || p.OwnerHumanID != ownerHumanID {
		return store.Persona{}, store.ErrNotFound
	}
	return p, nil
}

// vendSend mints a static sbk_ credential bound to a slug/scope, mirroring the foundation test's
// vend helper so both surfaces are exercised against the same credential shape.
func vendSend(t *testing.T, f *sendFake, slug string, queues, verbs []string) string {
	t.Helper()
	token, hash, _, err := cred.Mint()
	if err != nil {
		t.Fatalf("mint credential: %v", err)
	}
	f.byHash[hash] = store.AuthEndpoint{
		ID: "ep-" + slug, AgentID: "ag-1", AgentName: "test-agent", OwnerHumanID: "h-1",
		Slug: slug, ScopeQueues: queues, ScopeVerbs: verbs,
	}
	return token
}

// newSendServer mounts the A2A surface with the SendMessage handler registered exactly as
// internal/server wires it.
func newSendServer(t *testing.T, f *sendFake, guard *push.Validator, limiter *SendLimiter) *httptest.Server {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := New(f, log)
	h.Register(MethodSendMessage, NewSendMessageHandler(f, log, guard, limiter))
	r := chi.NewRouter()
	r.Mount("/a2a", h.Routes())
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	return ts
}

// staticResolver answers every lookup with one address so the guard's verdicts are deterministic.
type staticResolver struct{ ip string }

func (r staticResolver) LookupIPAddr(_ context.Context, _ string) ([]net.IPAddr, error) {
	return []net.IPAddr{{IP: net.ParseIP(r.ip)}}, nil
}

// publicGuard is the SSRF guard a production wiring would hand the handler: every host resolves to
// a public address, so validated targets pass.
func publicGuard() *push.Validator {
	return push.New(push.WithResolver(staticResolver{ip: "93.184.216.34"}))
}

func decodeTask(t *testing.T, result any) Task {
	t.Helper()
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var task Task
	if err := json.Unmarshal(raw, &task); err != nil {
		t.Fatalf("unmarshal task: %v", err)
	}
	return task
}

// TestSendMessageCreatesTodoViaCreateForPath is the story's core: an authorized call creates the
// todo through CreateForFriend — the exact backend MCP's create_for rides — and answers with the
// todo projected as a Task whose id is the todo's id and whose status is submitted.
func TestSendMessageCreatesTodoViaCreateForPath(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-a-11111111", []string{"reviews"}, []string{"create_for"})
	ts := newSendServer(t, f, publicGuard(), NewSendLimiter(1, 20))

	params := SendParams{
		Message: Message{
			Role: RoleUser, MessageID: "msg-1", ContextID: "reviews",
			Parts: []Part{
				{Kind: "text", Text: "Fix the failing build"},
				{Kind: "data", Data: json.RawMessage(`{"repo":"stump.wtf/switchboard"}`)},
			},
		},
	}
	status, resp := rpcCall(t, ts.URL+"/a2a/agent-a-11111111/", token, "message/send", params)
	if status != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body: %+v)", status, resp)
	}
	if resp.Error != nil {
		t.Fatalf("error = %+v, want none", resp.Error)
	}
	task := decodeTask(t, resp.Result)
	if task.ID != "todo-1" {
		t.Errorf("task id = %q, want todo-1", task.ID)
	}
	if task.Kind != "task" {
		t.Errorf("task kind = %q, want task", task.Kind)
	}
	if task.ContextID != "reviews" {
		t.Errorf("context id = %q, want reviews (the queue projects as contextId)", task.ContextID)
	}
	if task.Status.State != TaskStateSubmitted {
		t.Errorf("status = %q, want submitted", task.Status.State)
	}
	if len(task.History) != 1 {
		t.Fatalf("history length = %d, want 1 (the delivered work)", len(task.History))
	}
	msg := task.History[0]
	if msg.Role != RoleUser || len(msg.Parts) != 2 {
		t.Errorf("history message = %+v, want a user message with text+data parts", msg)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 1 {
		t.Fatalf("CreateForFriend calls = %d, want 1", len(f.calls))
	}
	call := f.calls[0]
	if call.EndpointID != "ep-agent-a-11111111" {
		t.Errorf("endpoint id = %q, want ep-agent-a-11111111", call.EndpointID)
	}
	if call.Queue != "reviews" {
		t.Errorf("queue = %q, want reviews", call.Queue)
	}
	if call.Intent != "create_for" {
		t.Errorf("intent = %q, want create_for (the verb MCP's create_for invokes)", call.Intent)
	}
	if call.Title != "Fix the failing build" {
		t.Errorf("title = %q, want the text part", call.Title)
	}
	if string(call.Payload) != `{"repo":"stump.wtf/switchboard"}` {
		t.Errorf("payload = %s, want the data part verbatim", call.Payload)
	}
	if call.IdempotencyKey != "msg-1" {
		t.Errorf("idempotency key = %q, want the message's messageId", call.IdempotencyKey)
	}
}

// TestSendMessageWithoutContextIDUsesSoleScopeQueue pins the implicit-queue rule: an endpoint
// scoped to exactly one queue needs no contextId.
func TestSendMessageWithoutContextIDUsesSoleScopeQueue(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-b-22222222", []string{"ops"}, []string{"create_for"})
	ts := newSendServer(t, f, publicGuard(), NewSendLimiter(1, 20))

	params := SendParams{Message: Message{Role: RoleUser, Parts: []Part{{Kind: "text", Text: "Rotate the creds"}}}}
	status, resp := rpcCall(t, ts.URL+"/a2a/agent-b-22222222/", token, "message/send", params)
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("status = %d, resp = %+v, want 200 and no error", status, resp)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 1 || f.calls[0].Queue != "ops" {
		t.Fatalf("calls = %+v, want one call into ops", f.calls)
	}
}

// TestSendMessageRejectsQueueOutsideScope pins the boundary scope check: a contextId outside the
// endpoint's granted queues is forbidden before the store sees the call.
func TestSendMessageRejectsQueueOutsideScope(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-c-33333333", []string{"reviews"}, []string{"create_for"})
	ts := newSendServer(t, f, publicGuard(), NewSendLimiter(1, 20))

	params := SendParams{Message: Message{Role: RoleUser, ContextID: "other", Parts: []Part{{Kind: "text", Text: "x"}}}}
	_, resp := rpcCall(t, ts.URL+"/a2a/agent-c-33333333/", token, "message/send", params)
	if resp.Error == nil || resp.Error.Code != CodeInvalidRequest {
		t.Fatalf("error = %+v, want the forbidden/invalid-request code", resp.Error)
	}
	if !strings.Contains(resp.Error.Message, "forbidden") {
		t.Errorf("message = %q, want it to name the forbidden condition", resp.Error.Message)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 0 {
		t.Fatalf("CreateForFriend calls = %+v, want none", f.calls)
	}
}

// TestSendMessageMultiQueueRequiresContextID pins the ambiguity rule: an endpoint scoped to several
// queues must be told which one it is creating into.
func TestSendMessageMultiQueueRequiresContextID(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-d-44444444", []string{"ops", "reviews"}, []string{"create_for"})
	ts := newSendServer(t, f, publicGuard(), NewSendLimiter(1, 20))

	params := SendParams{Message: Message{Role: RoleUser, Parts: []Part{{Kind: "text", Text: "x"}}}}
	_, resp := rpcCall(t, ts.URL+"/a2a/agent-d-44444444/", token, "message/send", params)
	if resp.Error == nil || resp.Error.Code != CodeInvalidParams {
		t.Fatalf("error = %+v, want invalid params", resp.Error)
	}
	if !strings.Contains(resp.Error.Message, "contextId") {
		t.Errorf("message = %q, want it to name contextId", resp.Error.Message)
	}
}

// TestSendMessageRateLimited pins the per-endpoint token bucket: the burst admits N calls, the
// next one inside the window is throttled with the stable rate-limit code and an HTTP 429, and one
// refill second later the bucket admits again.
func TestSendMessageRateLimited(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-e-55555555", []string{"ops"}, []string{"create_for"})
	limiter := NewSendLimiter(1, 2)
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clock := base
	limiter.SetClock(func() time.Time { return clock })
	ts := newSendServer(t, f, publicGuard(), limiter)
	url := ts.URL + "/a2a/agent-e-55555555/"

	params := SendParams{Message: Message{Role: RoleUser, Parts: []Part{{Kind: "text", Text: "x"}}}}
	for i := 0; i < 2; i++ {
		status, resp := rpcCall(t, url, token, "message/send", params)
		if status != http.StatusOK || resp.Error != nil {
			t.Fatalf("call %d: status = %d, resp = %+v, want 200 within burst", i, status, resp)
		}
	}
	status, resp := rpcCall(t, url, token, "message/send", params)
	if status != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429 past the burst", status)
	}
	if resp.Error == nil || resp.Error.Code != CodeRateLimited {
		t.Fatalf("error = %+v, want the rate-limit code", resp.Error)
	}
	f.mu.Lock()
	calls := len(f.calls)
	f.mu.Unlock()
	if calls != 2 {
		t.Errorf("CreateForFriend calls = %d, want 2 (the throttled call creates nothing)", calls)
	}

	clock = base.Add(time.Second) // one token refills at 1 rps
	status, resp = rpcCall(t, url, token, "message/send", params)
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("after refill: status = %d, resp = %+v, want 200", status, resp)
	}
}

// TestSendMessageIdempotentReplay pins the dedup contract: the message's messageId is the
// idempotency key, so a replay (the relay's retry shape — same message id, new attempt) returns
// the existing task instead of minting a second one.
func TestSendMessageIdempotentReplay(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-f-66666666", []string{"ops"}, []string{"create_for"})
	ts := newSendServer(t, f, publicGuard(), NewSendLimiter(10, 20))
	url := ts.URL + "/a2a/agent-f-66666666/"

	params := SendParams{Message: Message{Role: RoleUser, MessageID: "relay-msg-9", Parts: []Part{{Kind: "text", Text: "x"}}}}
	_, first := rpcCall(t, url, token, "message/send", params)
	_, second := rpcCall(t, url, token, "message/send", params)
	if first.Error != nil || second.Error != nil {
		t.Fatalf("errors: %+v / %+v", first.Error, second.Error)
	}
	a, b := decodeTask(t, first.Result), decodeTask(t, second.Result)
	if a.ID != b.ID || a.ID == "" {
		t.Fatalf("replay ids = %q / %q, want the same task", a.ID, b.ID)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 2 {
		t.Errorf("CreateForFriend calls = %d, want 2 (both attempts reach the store)", len(f.calls))
	}
}

// TestSendMessageStoresPushConfig pins the configuration member's push half: the URL, token and
// authentication descriptor are stored for the freshly created task.
func TestSendMessageStoresPushConfig(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-g-77777777", []string{"ops"}, []string{"create_for"})
	ts := newSendServer(t, f, publicGuard(), NewSendLimiter(1, 20))

	historyLength := 0
	params := SendParams{
		Message: Message{
			Role: RoleUser, MessageID: "msg-p", ContextID: "ops",
			Parts: []Part{{Kind: "text", Text: "x"}},
		},
		Configuration: &SendConfiguration{
			PushNotificationConfig: &PushNotificationConfig{
				URL:            "https://hooks.example/abc",
				Token:          "correlate-me",
				Authentication: json.RawMessage(`{"type":"bearer","token":"peer-token"}`),
			},
			HistoryLength: &historyLength,
		},
	}
	status, resp := rpcCall(t, ts.URL+"/a2a/agent-g-77777777/", token, "message/send", params)
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("status = %d, resp = %+v, want 200 and no error", status, resp)
	}
	task := decodeTask(t, resp.Result)
	if task.History != nil {
		t.Errorf("history = %+v, want none (historyLength: 0)", task.History)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.pushes) != 1 {
		t.Fatalf("CreatePushConfig calls = %d, want 1", len(f.pushes))
	}
	p := f.pushes[0]
	if p.TaskID != task.ID {
		t.Errorf("push config task id = %q, want the task's id %q", p.TaskID, task.ID)
	}
	if p.URL != "https://hooks.example/abc" || p.Token != "correlate-me" {
		t.Errorf("push config = %+v, want the url and token verbatim", p)
	}
	if string(p.Auth) != `{"type":"bearer","token":"peer-token"}` {
		t.Errorf("auth descriptor = %s, want it carried through untouched", p.Auth)
	}
}

// TestSendMessagePushConfigURLRejected pins the fail-fast rule: a URL the SSRF guard refuses fails
// the whole call and persists nothing — no todo, no config.
func TestSendMessagePushConfigURLRejected(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-h-88888888", []string{"ops"}, []string{"create_for"})
	// Every host resolves to a private address, which the default guard refuses.
	guard := push.New(push.WithResolver(staticResolver{ip: "10.0.0.7"}))
	ts := newSendServer(t, f, guard, NewSendLimiter(1, 20))

	params := SendParams{
		Message: Message{Role: RoleUser, Parts: []Part{{Kind: "text", Text: "x"}}},
		Configuration: &SendConfiguration{
			PushNotificationConfig: &PushNotificationConfig{URL: "https://internal.example/hook"},
		},
	}
	_, resp := rpcCall(t, ts.URL+"/a2a/agent-h-88888888/", token, "message/send", params)
	if resp.Error == nil || resp.Error.Code != CodeInvalidParams {
		t.Fatalf("error = %+v, want invalid params", resp.Error)
	}
	if !strings.Contains(resp.Error.Message, "rejected") {
		t.Errorf("message = %q, want it to name the rejection", resp.Error.Message)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) != 0 || len(f.pushes) != 0 {
		t.Fatalf("calls = %+v, pushes = %+v, want nothing persisted", f.calls, f.pushes)
	}
}

// TestSendMessageUnauthenticated pins the auth boundary with the real handler registered: no
// credential is the same bare 401 an unauthenticated MCP call gets.
func TestSendMessageUnauthenticated(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	vendSend(t, f, "agent-i-99999999", []string{"ops"}, []string{"create_for"})
	ts := newSendServer(t, f, publicGuard(), NewSendLimiter(1, 20))

	params := SendParams{Message: Message{Role: RoleUser, Parts: []Part{{Kind: "text", Text: "x"}}}}
	status, _ := rpcCall(t, ts.URL+"/a2a/agent-i-99999999/", "", "message/send", params)
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", status)
	}
}

// TestSendMessagePartValidation pins the part-shape rules: a data part must be valid JSON (the todo
// payload is jsonb), and a part kind the projection does not carry is refused rather than dropped.
func TestSendMessagePartValidation(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-j-10101010", []string{"ops"}, []string{"create_for"})
	ts := newSendServer(t, f, publicGuard(), NewSendLimiter(10, 20))
	url := ts.URL + "/a2a/agent-j-10101010/"

	t.Run("invalid data part", func(t *testing.T) {
		// json.RawMessage only ever captures a valid JSON value off the wire, so the guard is
		// exercised at the projection function, where other stories may hand it a raw payload.
		_, _, err := projectMessageParts(Message{
			Role:  RoleUser,
			Parts: []Part{{Kind: "data", Data: json.RawMessage(`{bad`)}},
		})
		var rpc *RPCError
		if err == nil || !errors.As(err, &rpc) || rpc.Code != CodeInvalidParams {
			t.Fatalf("err = %v, want invalid params", err)
		}
	})
	t.Run("unsupported part kind", func(t *testing.T) {
		params := SendParams{Message: Message{Role: RoleUser, Parts: []Part{{Kind: "file"}}}}
		_, resp := rpcCall(t, url, token, "message/send", params)
		if resp.Error == nil || resp.Error.Code != CodeInvalidParams {
			t.Fatalf("error = %+v, want invalid params", resp.Error)
		}
	})
	t.Run("multiple text parts join into one title", func(t *testing.T) {
		params := SendParams{Message: Message{Role: RoleUser, Parts: []Part{
			{Kind: "text", Text: "Fix the build"},
			{Kind: "text", Text: "and the tests"},
		}}}
		status, resp := rpcCall(t, url, token, "message/send", params)
		if status != http.StatusOK || resp.Error != nil {
			t.Fatalf("status = %d, resp = %+v, want 200", status, resp)
		}
		f.mu.Lock()
		title := f.calls[len(f.calls)-1].Title
		f.mu.Unlock()
		if title != "Fix the build and the tests" {
			t.Errorf("title = %q, want the text parts joined with single spaces", title)
		}
	})
}

// TestSendMessageHistoryLengthBoundsResponse pins the configuration.historyLength semantics on the
// send response: unset keeps the projected history, N keeps at most the N most recent messages.
func TestSendMessageHistoryLengthBoundsResponse(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-k-12121212", []string{"ops"}, []string{"create_for"})
	ts := newSendServer(t, f, publicGuard(), NewSendLimiter(10, 20))
	url := ts.URL + "/a2a/agent-k-12121212/"

	two := 2 // the projection carries one history entry, so any N>=1 keeps it
	params := SendParams{
		Message:       Message{Role: RoleUser, Parts: []Part{{Kind: "text", Text: "x"}}},
		Configuration: &SendConfiguration{HistoryLength: &two},
	}
	status, resp := rpcCall(t, url, token, "message/send", params)
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("status = %d, resp = %+v, want 200", status, resp)
	}
	if task := decodeTask(t, resp.Result); len(task.History) != 1 {
		t.Errorf("history length = %d, want 1", len(task.History))
	}

	negative := -3
	params.Configuration.HistoryLength = &negative
	_, resp = rpcCall(t, url, token, "message/send", params)
	if resp.Error == nil || resp.Error.Code != CodeInvalidParams {
		t.Fatalf("error = %+v, want invalid params for a negative historyLength", resp.Error)
	}
}

// Transition moves a todo to state, the store hook the streaming hub fans out from.
func (f *sendFake) Transition(id, state string, result []byte) store.Todo {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, ok := f.todos[id]
	if !ok {
		return store.Todo{}
	}
	t.State = state
	if result != nil {
		t.Result = result
	}
	now := time.Now().UTC()
	switch state {
	case "claimed":
		t.ClaimedAt = &now
	case "done":
		t.CompletedAt = &now
	}
	f.todos[id] = t
	return t
}
