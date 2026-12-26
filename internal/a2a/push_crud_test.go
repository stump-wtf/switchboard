package a2a

// Tests for the four PushNotificationConfig CRUD handlers (SPEC-0019). The sendFake stands in for
// *store.Store across the whole slice the surface uses — endpoint-credential resolution, the
// create_for backend, the endpoint-scoped todo get-by-id, the push-config storage, and the persona
// lookup the capability gate reads — so the full HTTP handshake runs everywhere, including CI
// runners without a database.

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/persona"
	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/store"
)

// pushOn is the capability derivation the CRUD tests install to open the gate: it advertises push
// notifications the way the shared derivation will once the delivery story's worker is wired.
func pushOn([]string) persona.Capabilities {
	return persona.Capabilities{PushNotifications: true}
}

// vendPush mints a static sbk_ credential bound to a slug/scope, optionally scoped to a persona,
// mirroring vendSend so the CRUD tests exercise the same credential shape.
func vendPush(t *testing.T, f *sendFake, slug string, queues, verbs []string, personaID string) string {
	t.Helper()
	token, hash, _, err := cred.Mint()
	if err != nil {
		t.Fatalf("mint credential: %v", err)
	}
	f.byHash[hash] = store.AuthEndpoint{
		ID: "ep-" + slug, AgentID: "ag-1", AgentName: "test-agent", OwnerHumanID: "h-1",
		Slug: slug, ScopeQueues: queues, ScopeVerbs: verbs, PersonaID: personaID,
	}
	return token
}

// newPushServer mounts the A2A surface with the SendMessage handler and the four push-config CRUD
// handlers registered exactly as internal/server wires them. The limiter goes to the push-config
// handlers; the send handler gets a fresh default bucket of its own, matching production's
// dedicated-instance wiring. A nil derive leaves the gate on the shared persona derivation.
func newPushServer(t *testing.T, f *sendFake, guard *push.Validator, limiter *SendLimiter, derive func([]string) persona.Capabilities) *httptest.Server {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := New(f, log)
	h.Register(MethodSendMessage, NewSendMessageHandler(f, log, guard, NewSendLimiter(1, 20)))
	pushCRUD := NewPushCRUD(f, log, guard, limiter)
	if derive != nil {
		pushCRUD.derive = derive
	}
	h.Register(MethodTaskPushConfigSet, pushCRUD.Set)
	h.Register(MethodTaskPushConfigGet, pushCRUD.Get)
	h.Register(MethodTaskPushConfigList, pushCRUD.List)
	h.Register(MethodTaskPushConfigDelete, pushCRUD.Delete)
	r := chi.NewRouter()
	r.Mount("/a2a", h.Routes())
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	return ts
}

// decodePushContainer round-trips a result member through JSON into the v0.3.0 container shape.
func decodePushContainer(t *testing.T, result any) TaskPushNotificationConfig {
	t.Helper()
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var out TaskPushNotificationConfig
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal task push notification config: %v", err)
	}
	return out
}

// decodePushContainerList round-trips a result member through JSON into the list shape. A nil
// result distinguishes a wire null from an empty array.
func decodePushContainerList(t *testing.T, result any) []TaskPushNotificationConfig {
	t.Helper()
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var out []TaskPushNotificationConfig
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal task push notification config list: %v", err)
	}
	return out
}

// jsonEqual reports semantic JSON equivalence between two raw JSON documents: both are decoded
// into generic values and compared, so object key order — which the test's map round-trip does not
// preserve — never affects the verdict.
func jsonEqual(t *testing.T, a, b json.RawMessage) bool {
	t.Helper()
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		t.Fatalf("unmarshal json a: %v", err)
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		t.Fatalf("unmarshal json b: %v", err)
	}
	return reflect.DeepEqual(av, bv)
}

// TestPushConfigCRUDRoundTrip is the story's core: set registers a config for a task, get reads it
// back by id and as the task's current config, list reads them all newest-first, and delete
// removes one — with the write attributed to the calling endpoint on the store's audit param.
func TestPushConfigCRUDRoundTrip(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-crud-11111111", []string{"reviews"}, []string{"create_for"})
	ts := newPushServer(t, f, publicGuard(), NewSendLimiter(10, 20), pushOn)
	url := ts.URL + "/a2a/agent-crud-11111111/"

	// Create the task through message/send — the real creation path — then register against it.
	_, resp := rpcCall(t, url, token, "message/send", SendParams{
		Message: Message{Role: RoleUser, MessageID: "msg-crud", ContextID: "reviews", Parts: []Part{{Kind: "text", Text: "Fix the build"}}},
	})
	if resp.Error != nil {
		t.Fatalf("message/send: %+v", resp.Error)
	}
	task := decodeTask(t, resp.Result)

	// set: register a config carrying a url, a token, and an authentication descriptor.
	setParams := TaskPushNotificationConfig{
		TaskID: task.ID,
		PushNotificationConfig: PushNotificationConfig{
			URL:            "https://hooks.example/first",
			Token:          "correlate-me",
			Authentication: json.RawMessage(`{"schemes":["Bearer"],"credentials":"peer-token"}`),
		},
	}
	status, resp := rpcCall(t, url, token, MethodTaskPushConfigSet, setParams)
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("set: status = %d, resp = %+v, want 200 and no error", status, resp)
	}
	got := decodePushContainer(t, resp.Result)
	if got.TaskID != task.ID {
		t.Errorf("set task id = %q, want %q", got.TaskID, task.ID)
	}
	if got.PushNotificationConfig.ID == "" {
		t.Fatalf("set returned no server-assigned config id: %+v", got.PushNotificationConfig)
	}
	if got.PushNotificationConfig.URL != "https://hooks.example/first" || got.PushNotificationConfig.Token != "correlate-me" {
		t.Errorf("set config = %+v, want the url and token verbatim", got.PushNotificationConfig)
	}
	if !jsonEqual(t, got.PushNotificationConfig.Authentication, json.RawMessage(`{"schemes":["Bearer"],"credentials":"peer-token"}`)) {
		t.Errorf("set auth descriptor = %s, want it carried through untouched", got.PushNotificationConfig.Authentication)
	}
	cfgID := got.PushNotificationConfig.ID

	// Create passes the endpoint id as the endpointID param the store records on the audit row.
	f.mu.Lock()
	if len(f.pushes) != 1 || f.pushes[0].EndpointID != "ep-agent-crud-11111111" {
		t.Fatalf("push ledger = %+v, want one write attributed to ep-agent-crud-11111111", f.pushes)
	}
	f.mu.Unlock()

	// get by config id returns that exact config.
	_, resp = rpcCall(t, url, token, MethodTaskPushConfigGet, map[string]any{"id": task.ID, "pushNotificationConfigId": cfgID})
	if resp.Error != nil {
		t.Fatalf("get by id: %+v", resp.Error)
	}
	got = decodePushContainer(t, resp.Result)
	if got.PushNotificationConfig.ID != cfgID {
		t.Errorf("get by id returned %q, want %q", got.PushNotificationConfig.ID, cfgID)
	}

	// Register a second config, then get without a config id: the task's current config, the most
	// recently registered one.
	_, resp = rpcCall(t, url, token, MethodTaskPushConfigSet, TaskPushNotificationConfig{
		TaskID:                 task.ID,
		PushNotificationConfig: PushNotificationConfig{URL: "https://hooks.example/second"},
	})
	if resp.Error != nil {
		t.Fatalf("second set: %+v", resp.Error)
	}
	secondCfg := decodePushContainer(t, resp.Result)
	_, resp = rpcCall(t, url, token, MethodTaskPushConfigGet, map[string]any{"id": task.ID})
	if resp.Error != nil {
		t.Fatalf("get current: %+v", resp.Error)
	}
	got = decodePushContainer(t, resp.Result)
	if got.PushNotificationConfig.ID != secondCfg.PushNotificationConfig.ID {
		t.Errorf("get current returned %q, want the most recent %q", got.PushNotificationConfig.ID, secondCfg.PushNotificationConfig.ID)
	}
	// The optional members omit when the caller supplied none.
	if got.PushNotificationConfig.Token != "" {
		t.Errorf("get current token = %q, want empty", got.PushNotificationConfig.Token)
	}
	if len(got.PushNotificationConfig.Authentication) != 0 {
		t.Errorf("get current auth = %s, want omitted", got.PushNotificationConfig.Authentication)
	}

	// list: both configs, newest first.
	_, resp = rpcCall(t, url, token, MethodTaskPushConfigList, map[string]any{"id": task.ID})
	if resp.Error != nil {
		t.Fatalf("list: %+v", resp.Error)
	}
	list := decodePushContainerList(t, resp.Result)
	if len(list) != 2 {
		t.Fatalf("list returned %d configs, want 2", len(list))
	}
	if list[0].PushNotificationConfig.ID != secondCfg.PushNotificationConfig.ID ||
		list[1].PushNotificationConfig.ID != cfgID {
		t.Errorf("list order = [%s %s], want newest first", list[0].PushNotificationConfig.ID, list[1].PushNotificationConfig.ID)
	}

	// delete removes the first config; the result is the JSON literal null.
	_, resp = rpcCall(t, url, token, MethodTaskPushConfigDelete, map[string]any{"id": task.ID, "pushNotificationConfigId": cfgID})
	if resp.Error != nil {
		t.Fatalf("delete: %+v", resp.Error)
	}
	if resp.Result != nil {
		t.Errorf("delete result = %+v, want null", resp.Result)
	}

	// The deleted config is gone; the survivor remains.
	_, resp = rpcCall(t, url, token, MethodTaskPushConfigGet, map[string]any{"id": task.ID, "pushNotificationConfigId": cfgID})
	if resp.Error == nil || resp.Error.Code != CodeTaskNotFound {
		t.Fatalf("get deleted config: %+v, want the task-not-found code", resp.Error)
	}
	_, resp = rpcCall(t, url, token, MethodTaskPushConfigGet, map[string]any{"id": task.ID, "pushNotificationConfigId": secondCfg.PushNotificationConfig.ID})
	if resp.Error != nil {
		t.Fatalf("get survivor: %+v", resp.Error)
	}
}

// TestPushConfigCrossScopeRejection pins the boundary: a task under another endpoint is
// indistinguishable from one that does not exist (the store's endpoint-scoped GetTodo posture, the
// way GetTask rejects), and a task whose queue sits outside the endpoint's scope is forbidden,
// mirroring message/send's boundary check.
func TestPushConfigCrossScopeRejection(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	tokenA := vendSend(t, f, "agent-scope-a-11111111", []string{"reviews"}, []string{"create_for"})
	tokenB := vendSend(t, f, "agent-scope-b-22222222", []string{"ops"}, []string{"create_for"})
	ts := newPushServer(t, f, publicGuard(), NewSendLimiter(10, 20), pushOn)
	urlA := ts.URL + "/a2a/agent-scope-a-11111111/"
	urlB := ts.URL + "/a2a/agent-scope-b-22222222/"

	// Endpoint A creates a task in its own queue.
	_, resp := rpcCall(t, urlA, tokenA, "message/send", SendParams{
		Message: Message{Role: RoleUser, MessageID: "msg-a", ContextID: "reviews", Parts: []Part{{Kind: "text", Text: "x"}}},
	})
	if resp.Error != nil {
		t.Fatalf("message/send: %+v", resp.Error)
	}
	task := decodeTask(t, resp.Result)

	// Endpoint B misses A's task on every method — task-not-found, leaking no config detail.
	_, resp = rpcCall(t, urlB, tokenB, MethodTaskPushConfigSet, TaskPushNotificationConfig{
		TaskID:                 task.ID,
		PushNotificationConfig: PushNotificationConfig{URL: "https://hooks.example/b"},
	})
	if resp.Error == nil || resp.Error.Code != CodeTaskNotFound {
		t.Fatalf("B set on A's task: %+v, want the task-not-found code", resp.Error)
	}
	_, resp = rpcCall(t, urlB, tokenB, MethodTaskPushConfigGet, map[string]any{"id": task.ID})
	if resp.Error == nil || resp.Error.Code != CodeTaskNotFound {
		t.Fatalf("B get on A's task: %+v, want the task-not-found code", resp.Error)
	}
	_, resp = rpcCall(t, urlB, tokenB, MethodTaskPushConfigList, map[string]any{"id": task.ID})
	if resp.Error == nil || resp.Error.Code != CodeTaskNotFound {
		t.Fatalf("B list on A's task: %+v, want the task-not-found code", resp.Error)
	}
	_, resp = rpcCall(t, urlB, tokenB, MethodTaskPushConfigDelete, map[string]any{"id": task.ID, "pushNotificationConfigId": "pc-1"})
	if resp.Error == nil || resp.Error.Code != CodeTaskNotFound {
		t.Fatalf("B delete on A's task: %+v, want the task-not-found code", resp.Error)
	}

	// A task under A whose queue sits outside A's scope is forbidden, mirroring message/send.
	f.mu.Lock()
	f.todos["todo-foreign"] = store.Todo{
		ID: "todo-foreign", EndpointID: "ep-agent-scope-a-11111111", Queue: "ops",
		State: "pending", CreatedAt: time.Now().UTC(),
	}
	f.mu.Unlock()

	_, resp = rpcCall(t, urlA, tokenA, MethodTaskPushConfigGet, map[string]any{"id": "todo-foreign"})
	if resp.Error == nil || resp.Error.Code != CodeInvalidRequest {
		t.Fatalf("get out-of-scope-queue task: %+v, want the invalid-request code", resp.Error)
	}
	if !strings.Contains(resp.Error.Message, "forbidden") {
		t.Errorf("message = %q, want it to name the forbidden condition", resp.Error.Message)
	}
}

// TestPushConfigDeleteIdempotent pins the idempotency contract: the second call for the same
// config id succeeds, and the task's list comes back empty — an empty array, never null.
func TestPushConfigDeleteIdempotent(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-del-33333333", []string{"ops"}, []string{"create_for"})
	ts := newPushServer(t, f, publicGuard(), NewSendLimiter(10, 20), pushOn)
	url := ts.URL + "/a2a/agent-del-33333333/"

	_, resp := rpcCall(t, url, token, "message/send", SendParams{
		Message: Message{Role: RoleUser, MessageID: "msg-del", Parts: []Part{{Kind: "text", Text: "x"}}},
	})
	if resp.Error != nil {
		t.Fatalf("message/send: %+v", resp.Error)
	}
	task := decodeTask(t, resp.Result)

	_, resp = rpcCall(t, url, token, MethodTaskPushConfigSet, TaskPushNotificationConfig{
		TaskID:                 task.ID,
		PushNotificationConfig: PushNotificationConfig{URL: "https://hooks.example/del"},
	})
	if resp.Error != nil {
		t.Fatalf("set: %+v", resp.Error)
	}
	cfg := decodePushContainer(t, resp.Result)
	cfgID := cfg.PushNotificationConfig.ID

	// The first delete succeeds.
	_, resp = rpcCall(t, url, token, MethodTaskPushConfigDelete, map[string]any{"id": task.ID, "pushNotificationConfigId": cfgID})
	if resp.Error != nil {
		t.Fatalf("first delete: %+v", resp.Error)
	}
	// The second delete for the same config id succeeds too — idempotent, not an error.
	_, resp = rpcCall(t, url, token, MethodTaskPushConfigDelete, map[string]any{"id": task.ID, "pushNotificationConfigId": cfgID})
	if resp.Error != nil {
		t.Fatalf("second delete must be idempotent: %+v", resp.Error)
	}
	if resp.Result != nil {
		t.Errorf("second delete result = %+v, want null", resp.Result)
	}

	// And the config is gone: the task's list comes back as an empty array.
	_, resp = rpcCall(t, url, token, MethodTaskPushConfigList, map[string]any{"id": task.ID})
	if resp.Error != nil {
		t.Fatalf("list after delete: %+v", resp.Error)
	}
	list := decodePushContainerList(t, resp.Result)
	if list == nil {
		t.Fatalf("list after delete = null, want an empty array")
	}
	if len(list) != 0 {
		t.Fatalf("list after delete = %+v, want empty", list)
	}
}

// TestPushConfigCapabilityGate pins the gate on both sides: with the shared derivation (every
// persona advertises false until the delivery worker is wired) all four methods are closed with
// PushNotificationNotSupportedError (-32003); with a derivation that advertises push notifications
// the same four calls run.
func TestPushConfigCapabilityGate(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-gate-44444444", []string{"ops"}, []string{"create_for"})
	// A nil derive leaves the gate on the shared persona.DeriveCapabilities projection.
	ts := newPushServer(t, f, publicGuard(), NewSendLimiter(10, 20), nil)
	url := ts.URL + "/a2a/agent-gate-44444444/"

	_, resp := rpcCall(t, url, token, "message/send", SendParams{
		Message: Message{Role: RoleUser, MessageID: "msg-gate", Parts: []Part{{Kind: "text", Text: "x"}}},
	})
	if resp.Error != nil {
		t.Fatalf("message/send: %+v", resp.Error)
	}
	task := decodeTask(t, resp.Result)

	methods := []struct {
		name   string
		method string
		params any
	}{
		{"set", MethodTaskPushConfigSet, TaskPushNotificationConfig{
			TaskID:                 task.ID,
			PushNotificationConfig: PushNotificationConfig{URL: "https://hooks.example/gate"},
		}},
		{"get", MethodTaskPushConfigGet, map[string]any{"id": task.ID}},
		{"list", MethodTaskPushConfigList, map[string]any{"id": task.ID}},
		{"delete", MethodTaskPushConfigDelete, map[string]any{"id": task.ID, "pushNotificationConfigId": "pc-1"}},
	}
	for _, m := range methods {
		_, resp := rpcCall(t, url, token, m.method, m.params)
		if resp.Error == nil || resp.Error.Code != CodePushNotificationNotSupported {
			t.Errorf("%s with the gate closed: %+v, want the push-not-supported code", m.name, resp.Error)
		}
	}

	// With a derivation that advertises push notifications the same four calls run.
	tsOn := newPushServer(t, f, publicGuard(), NewSendLimiter(10, 20), pushOn)
	urlOn := tsOn.URL + "/a2a/agent-gate-44444444/"
	for _, m := range methods {
		_, resp := rpcCall(t, urlOn, token, m.method, m.params)
		if resp.Error != nil {
			t.Errorf("%s with the gate open: %+v, want no error", m.name, resp.Error)
		}
	}
}

// TestPushConfigGatePersonaResolution pins the gate's persona-resolution decision: a persona-scoped
// endpoint derives over its persona's verb subset — the identical input the well-known card
// projects — and an agent-level endpoint falls back to the verbs it vends itself.
func TestPushConfigGatePersonaResolution(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	f.mu.Lock()
	f.personas["persona-gate"] = store.Persona{
		ID: "persona-gate", OwnerHumanID: "h-1", AgentID: "ag-1", Name: "Scout",
		VerbSubset: []string{"create_for", "list_todos"}, Queues: []string{"ops"},
	}
	f.mu.Unlock()

	tokenPersona := vendPush(t, f, "agent-persona-55555555", []string{"ops"}, []string{"create_for"}, "persona-gate")
	tokenAgent := vendSend(t, f, "agent-agentlevel-66666666", []string{"ops"}, []string{"list_todos"})

	var captured [][]string
	derive := func(vs []string) persona.Capabilities {
		captured = append(captured, vs)
		return persona.Capabilities{PushNotifications: true}
	}
	ts := newPushServer(t, f, publicGuard(), NewSendLimiter(10, 20), derive)

	_, resp := rpcCall(t, ts.URL+"/a2a/agent-persona-55555555/", tokenPersona, "message/send", SendParams{
		Message: Message{Role: RoleUser, MessageID: "msg-p", Parts: []Part{{Kind: "text", Text: "x"}}},
	})
	if resp.Error != nil {
		t.Fatalf("persona message/send: %+v", resp.Error)
	}
	taskP := decodeTask(t, resp.Result)
	_, resp = rpcCall(t, ts.URL+"/a2a/agent-agentlevel-66666666/", tokenAgent, "message/send", SendParams{
		Message: Message{Role: RoleUser, MessageID: "msg-a2", Parts: []Part{{Kind: "text", Text: "x"}}},
	})
	if resp.Error != nil {
		t.Fatalf("agent-level message/send: %+v", resp.Error)
	}
	taskA := decodeTask(t, resp.Result)

	_, resp = rpcCall(t, ts.URL+"/a2a/agent-persona-55555555/", tokenPersona, MethodTaskPushConfigSet, TaskPushNotificationConfig{
		TaskID:                 taskP.ID,
		PushNotificationConfig: PushNotificationConfig{URL: "https://hooks.example/p"},
	})
	if resp.Error != nil {
		t.Fatalf("persona set: %+v", resp.Error)
	}
	_, resp = rpcCall(t, ts.URL+"/a2a/agent-agentlevel-66666666/", tokenAgent, MethodTaskPushConfigSet, TaskPushNotificationConfig{
		TaskID:                 taskA.ID,
		PushNotificationConfig: PushNotificationConfig{URL: "https://hooks.example/a"},
	})
	if resp.Error != nil {
		t.Fatalf("agent-level set: %+v", resp.Error)
	}

	if len(captured) != 2 {
		t.Fatalf("derive called %d times, want 2", len(captured))
	}
	if got := strings.Join(captured[0], ","); got != "create_for,list_todos" {
		t.Errorf("persona-scoped endpoint derived over %q, want the persona's verb subset", got)
	}
	if got := strings.Join(captured[1], ","); got != "list_todos" {
		t.Errorf("agent-level endpoint derived over %q, want the endpoint's own vended verbs", got)
	}
}

// TestPushConfigCreateRateLimited pins the per-endpoint token bucket on Create: the burst admits N
// registrations, the next one inside the window is throttled with the stable rate-limit code and an
// HTTP 429, and one refill second later the bucket admits again. The read methods are not throttled.
func TestPushConfigCreateRateLimited(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-rate-77777777", []string{"ops"}, []string{"create_for"})
	limiter := NewSendLimiter(1, 2)
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	clock := base
	limiter.SetClock(func() time.Time { return clock })
	ts := newPushServer(t, f, publicGuard(), limiter, pushOn)
	url := ts.URL + "/a2a/agent-rate-77777777/"

	_, resp := rpcCall(t, url, token, "message/send", SendParams{
		Message: Message{Role: RoleUser, MessageID: "msg-rate", Parts: []Part{{Kind: "text", Text: "x"}}},
	})
	if resp.Error != nil {
		t.Fatalf("message/send: %+v", resp.Error)
	}
	task := decodeTask(t, resp.Result)

	setParams := TaskPushNotificationConfig{
		TaskID:                 task.ID,
		PushNotificationConfig: PushNotificationConfig{URL: "https://hooks.example/rate"},
	}
	for i := 0; i < 2; i++ {
		status, resp := rpcCall(t, url, token, MethodTaskPushConfigSet, setParams)
		if status != http.StatusOK || resp.Error != nil {
			t.Fatalf("call %d: status = %d, resp = %+v, want 200 within burst", i, status, resp)
		}
	}
	status, resp := rpcCall(t, url, token, MethodTaskPushConfigSet, setParams)
	if status != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429 past the burst", status)
	}
	if resp.Error == nil || resp.Error.Code != CodeRateLimited {
		t.Fatalf("error = %+v, want the rate-limit code", resp.Error)
	}
	f.mu.Lock()
	pushes := len(f.pushes)
	f.mu.Unlock()
	if pushes != 2 {
		t.Errorf("push writes = %d, want 2 (the throttled call registers nothing)", pushes)
	}

	// The read methods are not throttled by the create bucket.
	_, resp = rpcCall(t, url, token, MethodTaskPushConfigList, map[string]any{"id": task.ID})
	if resp.Error != nil {
		t.Fatalf("list while throttled: %+v", resp.Error)
	}

	clock = base.Add(time.Second) // one token refills at 1 rps
	status, resp = rpcCall(t, url, token, MethodTaskPushConfigSet, setParams)
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("after refill: status = %d, resp = %+v, want 200", status, resp)
	}
}

// TestPushConfigBodyBound pins the stricter 8 KiB body bound the four methods carry inside the
// handler: a params member just under the bound decodes and registers, a params member past it is
// refused with the request-too-large shape.
func TestPushConfigBodyBound(t *testing.T) {
	t.Parallel()
	f := newSendFake()
	token := vendSend(t, f, "agent-bound-88888888", []string{"ops"}, []string{"create_for"})
	ts := newPushServer(t, f, publicGuard(), NewSendLimiter(10, 20), pushOn)
	url := ts.URL + "/a2a/agent-bound-88888888/"

	_, resp := rpcCall(t, url, token, "message/send", SendParams{
		Message: Message{Role: RoleUser, MessageID: "msg-bound", Parts: []Part{{Kind: "text", Text: "x"}}},
	})
	if resp.Error != nil {
		t.Fatalf("message/send: %+v", resp.Error)
	}
	task := decodeTask(t, resp.Result)

	// A params member just under the 8 KiB bound decodes and registers.
	fits := TaskPushNotificationConfig{
		TaskID: task.ID,
		PushNotificationConfig: PushNotificationConfig{
			URL:   "https://hooks.example/bound",
			Token: strings.Repeat("b", 7800),
		},
	}
	status, resp := rpcCall(t, url, token, MethodTaskPushConfigSet, fits)
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("under the bound: status = %d, resp = %+v, want 200", status, resp)
	}

	// A params member past the bound is refused with the request-too-large shape.
	over := TaskPushNotificationConfig{
		TaskID: task.ID,
		PushNotificationConfig: PushNotificationConfig{
			URL:   "https://hooks.example/bound",
			Token: strings.Repeat("a", 8300),
		},
	}
	_, resp = rpcCall(t, url, token, MethodTaskPushConfigSet, over)
	if resp.Error == nil || resp.Error.Code != CodeInvalidRequest {
		t.Fatalf("over the bound: %+v, want the invalid-request code", resp.Error)
	}
	if !strings.Contains(resp.Error.Message, "too large") {
		t.Errorf("message = %q, want it to name the bound", resp.Error.Message)
	}
}
