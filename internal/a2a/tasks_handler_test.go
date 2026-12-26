package a2a

// Tests for the read-and-cancel handlers (SPEC-0018 #61): tasks/get, tasks/list, and
// tasks/cancel. The fake stands in for *store.Store across both interfaces the A2A surface uses —
// the endpoint-credential resolution the auth middleware needs and the todo primitives the
// handlers ride — so the full HTTP handshake runs everywhere, including CI runners without a
// database. The fake mirrors the store's query semantics (endpoint scoping, the (created_at, id)
// keyset, the cancelable-state set) so handler tests exercise the same shapes production does.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/store"
)

// taskFake implements a2a.EndpointStore and TaskStore in one type: the credential maps the auth
// middleware resolves, and the todo ledger the handlers read, list, and cancel.
type taskFake struct {
	mu          sync.Mutex
	byHash      map[string]store.AuthEndpoint
	byOAuthHash map[string]store.AuthEndpoint
	touches     int

	todos []store.Todo

	lists   []taskListCall
	cancels []string
}

// taskListCall records one ListTodosA2A invocation for assertions.
type taskListCall struct {
	EndpointID string
	Queues     []string
	State      string
	After      *store.TodoCursor
	Limit      int
}

func newTaskFake() *taskFake {
	return &taskFake{
		byHash:      map[string]store.AuthEndpoint{},
		byOAuthHash: map[string]store.AuthEndpoint{},
	}
}

func (f *taskFake) EndpointByCredHash(_ context.Context, hash string) (store.AuthEndpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ep, ok := f.byHash[hash]
	if !ok {
		return store.AuthEndpoint{}, store.ErrNotFound
	}
	return ep, nil
}

func (f *taskFake) EndpointByOAuthToken(_ context.Context, hash string) (store.AuthEndpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ep, ok := f.byOAuthHash[hash]
	if !ok {
		return store.AuthEndpoint{}, store.ErrNotFound
	}
	return ep, nil
}

func (f *taskFake) TouchEndpoint(_ context.Context, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.touches++
	return nil
}

// GetTodo mirrors the store: a todo of another endpoint is a plain miss.
func (f *taskFake) GetTodo(_ context.Context, endpointID, id string) (store.Todo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.todos {
		if t.ID == id && t.EndpointID == endpointID {
			return t, nil
		}
	}
	return store.Todo{}, store.ErrNotFound
}

// ListTodosA2A mirrors the store's query: endpoint scoping, queue membership, optional state
// filter, (created_at DESC, id DESC) order, strictly-after-cursor keyset, limit — and the total
// count of rows matching the filters before the cursor.
func (f *taskFake) ListTodosA2A(_ context.Context, endpointID string, queues []string, state string, after *store.TodoCursor, limit int) ([]store.Todo, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists = append(f.lists, taskListCall{
		EndpointID: endpointID,
		Queues:     append([]string(nil), queues...),
		State:      state,
		After:      after,
		Limit:      limit,
	})
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var matched []store.Todo
	for _, t := range f.todos {
		if t.EndpointID != endpointID {
			continue
		}
		if !containsString(queues, t.Queue) || t.Queue == "quarantine" {
			continue
		}
		if state != "" && t.State != state {
			continue
		}
		matched = append(matched, t)
	}
	total := len(matched)
	sort.Slice(matched, func(i, j int) bool {
		if !matched[i].CreatedAt.Equal(matched[j].CreatedAt) {
			return matched[i].CreatedAt.After(matched[j].CreatedAt)
		}
		return matched[i].ID > matched[j].ID
	})
	var page []store.Todo
	for _, t := range matched {
		if after != nil {
			if t.CreatedAt.Equal(after.CreatedAt) {
				if t.ID >= after.ID {
					// The cursor row itself, or rows sorted ahead of it: already served.
					continue
				}
				// Equal created_at with a smaller ID sorts after the cursor: keep.
			} else if !t.CreatedAt.Before(after.CreatedAt) {
				// Newer than the cursor: served on an earlier page.
				continue
			}
		}
		page = append(page, t)
		if len(page) >= limit {
			break
		}
	}
	return page, total, nil
}

// CancelTodo mirrors the store: the cancelable set is pending/claimed/input-required/auth-required;
// anything else that exists is ErrConflict; a missing row is ErrNotFound.
func (f *taskFake) CancelTodo(_ context.Context, id string, result []byte) (store.Todo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancels = append(f.cancels, id)
	for i, t := range f.todos {
		if t.ID != id {
			continue
		}
		switch t.State {
		case store.StatePending, store.StateClaimed, store.StateInputRequired, store.StateAuthRequired:
		default:
			return store.Todo{}, store.ErrConflict
		}
		now := time.Now().UTC()
		t.State = store.StateCanceled
		t.Owner = ""
		t.LeaseExpiresAt = nil
		t.NextRetryAt = nil
		t.Result = result
		t.CompletedAt = &now
		f.todos[i] = t
		return t, nil
	}
	return store.Todo{}, store.ErrNotFound
}

func containsString(set []string, v string) bool {
	for _, s := range set {
		if s == v {
			return true
		}
	}
	return false
}

// vendTask mints a static sbk_ credential bound to a slug/scope, mirroring the send test's vend
// helper so both surfaces are exercised against the same credential shape.
func vendTask(t *testing.T, f *taskFake, slug string, queues, verbs []string) string {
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

// seedTask adds a todo to the fake's ledger with an explicit creation time, so pagination order is
// deterministic.
func seedTask(t *testing.T, f *taskFake, epID, queue, title, state string, created time.Time) store.Todo {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.todos = append(f.todos, store.Todo{
		ID:         fmt.Sprintf("td-%s-%02d", queue, len(f.todos)+1),
		EndpointID: epID,
		Queue:      queue,
		Title:      title,
		Payload:    json.RawMessage(`{"n":1}`),
		State:      state,
		CreatedAt:  created,
	})
	return f.todos[len(f.todos)-1]
}

// newTaskServer mounts the A2A surface with the read-and-cancel handlers registered exactly as
// internal/server wires them.
func newTaskServer(t *testing.T, f *taskFake) *httptest.Server {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := New(f, log)
	h.Register(MethodGetTask, NewGetTaskHandler(f))
	h.Register(MethodListTasks, NewListTasksHandler(f))
	h.Register(MethodCancelTask, NewCancelTaskHandler(f))
	r := chi.NewRouter()
	r.Mount("/a2a", h.Routes())
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	return ts
}

func decodeListResult(t *testing.T, result any) ListTasksResult {
	t.Helper()
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	var out ListTasksResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal list result: %v", err)
	}
	return out
}

// TestGetTaskProjectsTodoAndBoundsHistory is the story's core read: tasks/get answers with the todo
// projected as a Task — id verbatim, queue as contextId, state through the mapping — and
// historyLength bounds the history with GetTask's semantics (unset = no limit, 0 = none, N = the N
// most recent). Governing: SPEC-0018 REQ "GetTask and ListTasks".
func TestGetTaskProjectsTodoAndBoundsHistory(t *testing.T) {
	t.Parallel()
	f := newTaskFake()
	token := vendTask(t, f, "agent-a-11111111", []string{"reviews"}, []string{"create_for"})
	ts := newTaskServer(t, f)
	url := ts.URL + "/a2a/agent-a-11111111/"

	td := seedTask(t, f, "ep-agent-a-11111111", "reviews", "Fix the build", store.StatePending,
		time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))

	status, resp := rpcCall(t, url, token, MethodGetTask, GetTaskParams{ID: td.ID})
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("status = %d, resp = %+v, want 200 and no error", status, resp)
	}
	task := decodeTask(t, resp.Result)
	if task.ID != td.ID {
		t.Errorf("task id = %q, want %q", task.ID, td.ID)
	}
	if task.ContextID != "reviews" {
		t.Errorf("context id = %q, want reviews (the queue projects as contextId)", task.ContextID)
	}
	if task.Status.State != TaskStateSubmitted {
		t.Errorf("status = %q, want submitted (pending projects to submitted)", task.Status.State)
	}
	if len(task.History) != 1 {
		t.Fatalf("history length = %d, want 1 (the delivered work) with historyLength unset", len(task.History))
	}

	zero := 0
	_, resp = rpcCall(t, url, token, MethodGetTask, GetTaskParams{ID: td.ID, HistoryLength: &zero})
	if resp.Error != nil {
		t.Fatalf("error = %+v, want none", resp.Error)
	}
	if task := decodeTask(t, resp.Result); task.History != nil {
		t.Errorf("history = %+v, want none (historyLength: 0)", task.History)
	}

	two := 2 // the projection carries one history entry, so any N>=1 keeps it
	_, resp = rpcCall(t, url, token, MethodGetTask, GetTaskParams{ID: td.ID, HistoryLength: &two})
	if resp.Error != nil {
		t.Fatalf("error = %+v, want none", resp.Error)
	}
	if task := decodeTask(t, resp.Result); len(task.History) != 1 {
		t.Errorf("history length = %d, want 1 (at most the N most recent)", len(task.History))
	}

	negative := -1
	_, resp = rpcCall(t, url, token, MethodGetTask, GetTaskParams{ID: td.ID, HistoryLength: &negative})
	if resp.Error == nil || resp.Error.Code != CodeInvalidParams {
		t.Fatalf("error = %+v, want invalid params for a negative historyLength", resp.Error)
	}
}

// TestBoundTaskHistoryKeepsMostRecent pins the N-most-recent slice on a history richer than the
// base projection carries: five messages bounded to 2 keep the LAST two, in order.
func TestBoundTaskHistoryKeepsMostRecent(t *testing.T) {
	t.Parallel()
	task := Task{History: []Message{
		{MessageID: "m1"}, {MessageID: "m2"}, {MessageID: "m3"}, {MessageID: "m4"}, {MessageID: "m5"},
	}}
	two := 2
	boundTaskHistory(&task, &two)
	if len(task.History) != 2 || task.History[0].MessageID != "m4" || task.History[1].MessageID != "m5" {
		t.Fatalf("history = %+v, want the two most recent messages m4, m5", task.History)
	}

	five := Task{History: []Message{{MessageID: "m1"}, {MessageID: "m2"}, {MessageID: "m3"}, {MessageID: "m4"}, {MessageID: "m5"}}}
	boundTaskHistory(&five, nil)
	if len(five.History) != 5 {
		t.Errorf("history length = %d, want 5 (unset means no limit)", len(five.History))
	}

	zero := Task{History: []Message{{MessageID: "m1"}}}
	zz := 0
	boundTaskHistory(&zero, &zz)
	if zero.History != nil {
		t.Errorf("history = %+v, want none (0 means no history)", zero.History)
	}
}

// TestGetTaskMissingAndCrossScope pins the miss shapes: an unknown id and a todo whose queue sits
// outside the endpoint's scope both answer the same task-not-found code, so nothing leaks across
// scopes. Governing: SPEC-0018 REQ "GetTask and ListTasks" (read-only) and the Security
// Checklist's scope requirement.
func TestGetTaskMissingAndCrossScope(t *testing.T) {
	t.Parallel()
	f := newTaskFake()
	token := vendTask(t, f, "agent-b-22222222", []string{"reviews"}, []string{"create_for"})
	ts := newTaskServer(t, f)
	url := ts.URL + "/a2a/agent-b-22222222/"

	_, resp := rpcCall(t, url, token, MethodGetTask, GetTaskParams{ID: "td_missing"})
	if resp.Error == nil || resp.Error.Code != CodeTaskNotFound {
		t.Fatalf("error = %+v, want the task-not-found code", resp.Error)
	}

	// A todo of the SAME endpoint but on a queue outside its granted scope is a miss too.
	f.mu.Lock()
	f.todos = append(f.todos, store.Todo{
		ID: "td-ops-1", EndpointID: "ep-agent-b-22222222", Queue: "ops",
		Title: "x", State: store.StatePending, CreatedAt: time.Now().UTC(),
	})
	f.mu.Unlock()
	_, resp = rpcCall(t, url, token, MethodGetTask, GetTaskParams{ID: "td-ops-1"})
	if resp.Error == nil || resp.Error.Code != CodeTaskNotFound {
		t.Fatalf("error = %+v, want the task-not-found code for an out-of-scope queue", resp.Error)
	}

	// A missing id is refused before the store is touched.
	_, resp = rpcCall(t, url, token, MethodGetTask, GetTaskParams{})
	if resp.Error == nil || resp.Error.Code != CodeInvalidParams {
		t.Fatalf("error = %+v, want invalid params for a missing id", resp.Error)
	}
}

// TestListTasksFiltersAndCursorPagination walks the listing end to end: the status filter maps
// through the TaskState projection, the contextId filter narrows to a queue, and following
// nextPageToken collects every matching todo exactly once in (created_at DESC, id DESC) order —
// the stability guarantee a row inserted mid-walk must not break.
// Governing: SPEC-0018 REQ "GetTask and ListTasks", scenario "ListTasks paginates by cursor".
func TestListTasksFiltersAndCursorPagination(t *testing.T) {
	t.Parallel()
	f := newTaskFake()
	token := vendTask(t, f, "agent-c-33333333", []string{"q1", "q2"}, nil)
	ts := newTaskServer(t, f)
	url := ts.URL + "/a2a/agent-c-33333333/"

	base := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	// Five todos across the two queues and two states, one hour apart, oldest first.
	seedTask(t, f, "ep-agent-c-33333333", "q1", "t1", store.StatePending, base)
	seedTask(t, f, "ep-agent-c-33333333", "q2", "t2", store.StateClaimed, base.Add(time.Hour))
	seedTask(t, f, "ep-agent-c-33333333", "q1", "t3", store.StatePending, base.Add(2*time.Hour))
	seedTask(t, f, "ep-agent-c-33333333", "q2", "t4", store.StateDone, base.Add(3*time.Hour))
	seedTask(t, f, "ep-agent-c-33333333", "q1", "t5", store.StateClaimed, base.Add(4*time.Hour))

	// The status filter maps the A2A TaskState onto the internal state the store queries by.
	_, resp := rpcCall(t, url, token, MethodListTasks, ListTasksParams{Status: "working", PageSize: ptrInt(10)})
	if resp.Error != nil {
		t.Fatalf("error = %+v, want none", resp.Error)
	}
	out := decodeListResult(t, resp.Result)
	if out.TotalSize != 2 || out.PageSize != 10 {
		t.Fatalf("totalSize = %d, pageSize = %d, want 2 and 10", out.TotalSize, out.PageSize)
	}
	if len(out.Tasks) != 2 || out.Tasks[0].ID != "td-q1-05" || out.Tasks[1].ID != "td-q2-02" {
		t.Fatalf("tasks = %+v, want the two claimed todos newest first (td-q1-05, td-q2-02)", out.Tasks)
	}
	for _, task := range out.Tasks {
		if task.Status.State != TaskStateWorking {
			t.Errorf("task %s status = %q, want working", task.ID, task.Status.State)
		}
	}

	// The contextId filter narrows to one queue.
	_, resp = rpcCall(t, url, token, MethodListTasks, ListTasksParams{ContextID: "q2", PageSize: ptrInt(10)})
	if resp.Error != nil {
		t.Fatalf("error = %+v, want none", resp.Error)
	}
	out = decodeListResult(t, resp.Result)
	if len(out.Tasks) != 2 || out.Tasks[0].ID != "td-q2-04" || out.Tasks[1].ID != "td-q2-02" {
		t.Fatalf("tasks = %+v, want the two q2 todos newest first", out.Tasks)
	}
	for _, task := range out.Tasks {
		if task.ContextID != "q2" {
			t.Errorf("task %s contextId = %q, want q2", task.ID, task.ContextID)
		}
	}

	// A contextId outside the endpoint's scope is refused at the boundary, like message/send.
	_, resp = rpcCall(t, url, token, MethodListTasks, ListTasksParams{ContextID: "elsewhere"})
	if resp.Error == nil || resp.Error.Code != CodeInvalidRequest {
		t.Fatalf("error = %+v, want the forbidden/invalid-request code", resp.Error)
	}

	// Walk every todo with page size 2: no skips, no repeats, newest first.
	var seen []string
	pageToken := ""
	pages := 0
	for {
		pages++
		if pages > 10 {
			t.Fatalf("walk did not terminate after %d pages", pages)
		}
		_, resp := rpcCall(t, url, token, MethodListTasks, ListTasksParams{PageSize: ptrInt(2), PageToken: pageToken})
		if resp.Error != nil {
			t.Fatalf("error = %+v, want none", resp.Error)
		}
		out := decodeListResult(t, resp.Result)
		if out.TotalSize != 5 {
			t.Fatalf("totalSize = %d, want 5", out.TotalSize)
		}
		for _, task := range out.Tasks {
			seen = append(seen, task.ID)
		}
		if out.NextPageToken == "" {
			break
		}
		pageToken = out.NextPageToken
	}
	want := []string{"td-q1-05", "td-q2-04", "td-q1-03", "td-q2-02", "td-q1-01"}
	if len(seen) != len(want) {
		t.Fatalf("walk collected %d todos (%v), want %d", len(seen), seen, len(want))
	}
	for i := range want {
		if seen[i] != want[i] {
			t.Fatalf("walk = %v, want %v", seen, want)
		}
	}
	if pages != 3 {
		t.Errorf("pages = %d, want 3 (2+2+1)", pages)
	}
}

// TestListTasksCursorStableUnderInserts pins the keyset's stability guarantee: a todo inserted
// after the first page was read — one that sorts between the pages already served and those not
// yet — appears exactly once when the walk continues, and nothing already served is repeated.
func TestListTasksCursorStableUnderInserts(t *testing.T) {
	t.Parallel()
	f := newTaskFake()
	token := vendTask(t, f, "agent-d-44444444", []string{"q"}, nil)
	ts := newTaskServer(t, f)
	url := ts.URL + "/a2a/agent-d-44444444/"

	base := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	seedTask(t, f, "ep-agent-d-44444444", "q", "t1", store.StatePending, base)
	seedTask(t, f, "ep-agent-d-44444444", "q", "t2", store.StatePending, base.Add(time.Hour))
	seedTask(t, f, "ep-agent-d-44444444", "q", "t3", store.StatePending, base.Add(2*time.Hour))
	seedTask(t, f, "ep-agent-d-44444444", "q", "t4", store.StatePending, base.Add(3*time.Hour))

	// Page 1: the two newest (t4, t3).
	_, resp := rpcCall(t, url, token, MethodListTasks, ListTasksParams{PageSize: ptrInt(2)})
	if resp.Error != nil {
		t.Fatalf("error = %+v, want none", resp.Error)
	}
	out := decodeListResult(t, resp.Result)
	if len(out.Tasks) != 2 || out.NextPageToken == "" {
		t.Fatalf("page 1 = %+v, want two tasks and a next token", out)
	}
	seen := []string{out.Tasks[0].ID, out.Tasks[1].ID}

	// Mid-walk inserts: one that sorts between t3 and t2, one sharing t2's created_at so the id
	// tiebreak decides its place.
	seedTask(t, f, "ep-agent-d-44444444", "q", "t6", store.StatePending, base.Add(90*time.Minute))
	seedTask(t, f, "ep-agent-d-44444444", "q", "t7", store.StatePending, base.Add(time.Hour))

	// Continue the walk with the page-1 token until the listing is exhausted.
	pageToken := out.NextPageToken
	for pages := 1; pages <= 10; pages++ {
		_, resp = rpcCall(t, url, token, MethodListTasks, ListTasksParams{PageSize: ptrInt(2), PageToken: pageToken})
		if resp.Error != nil {
			t.Fatalf("error = %+v, want none", resp.Error)
		}
		out = decodeListResult(t, resp.Result)
		for _, task := range out.Tasks {
			seen = append(seen, task.ID)
		}
		if out.NextPageToken == "" {
			break
		}
		pageToken = out.NextPageToken
		if pages == 10 {
			t.Fatalf("walk did not terminate after %d pages", pages)
		}
	}
	if len(seen) != 6 {
		t.Fatalf("walk collected %d todos (%v), want 6", len(seen), seen)
	}
	uniq := map[string]bool{}
	for _, id := range seen {
		if uniq[id] {
			t.Fatalf("todo %s repeated in the walk: %v", id, seen)
		}
		uniq[id] = true
	}
	// The remaining originals must still be present: t2 and t1.
	if !uniq["td-q-02"] || !uniq["td-q-01"] {
		t.Fatalf("walk = %v, want the original t2 and t1 among them", seen)
	}

	// A malformed token is the caller's to fix: invalid params, not an internal failure.
	_, resp = rpcCall(t, url, token, MethodListTasks, ListTasksParams{PageToken: "not-base64!!"})
	if resp.Error == nil || resp.Error.Code != CodeInvalidParams {
		t.Fatalf("error = %+v, want invalid params for a malformed pageToken", resp.Error)
	}
}

// TestListTasksParamValidation pins the parameter bounds: pageSize outside 1..100, an unknown
// status, and a negative historyLength are each refused as invalid params before the store sees
// the call.
func TestListTasksParamValidation(t *testing.T) {
	t.Parallel()
	f := newTaskFake()
	token := vendTask(t, f, "agent-e-55555555", []string{"q"}, nil)
	ts := newTaskServer(t, f)
	url := ts.URL + "/a2a/agent-e-55555555/"

	cases := []struct {
		name   string
		params ListTasksParams
	}{
		{"zero page size", ListTasksParams{PageSize: ptrInt(0)}},
		{"oversized page size", ListTasksParams{PageSize: ptrInt(101)}},
		{"unknown status", ListTasksParams{Status: "bogus-state"}},
		{"negative history length", ListTasksParams{HistoryLength: ptrInt(-3)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, resp := rpcCall(t, url, token, MethodListTasks, tc.params)
			if resp.Error == nil || resp.Error.Code != CodeInvalidParams {
				t.Fatalf("error = %+v, want invalid params", resp.Error)
			}
		})
	}

	// The default page size is 50 when unset, and an empty listing is a well-formed empty page.
	_, resp := rpcCall(t, url, token, MethodListTasks, ListTasksParams{})
	if resp.Error != nil {
		t.Fatalf("error = %+v, want none", resp.Error)
	}
	out := decodeListResult(t, resp.Result)
	if out.PageSize != 50 || out.TotalSize != 0 || len(out.Tasks) != 0 || out.NextPageToken != "" {
		t.Fatalf("result = %+v, want pageSize 50, totalSize 0, no tasks, no next token", out)
	}
}

// TestCancelTaskIsIdempotent is the story's core write: cancel moves a live todo to the terminal
// canceled state, and calling cancel again succeeds and leaves the terminal state unchanged — the
// second call rides the store's ErrConflict (row exists, not cancelable) into a re-read no-op.
// Governing: SPEC-0018 REQ "CancelTask Is Idempotent", scenario "Cancel is a no-op on an
// already-terminal task".
func TestCancelTaskIsIdempotent(t *testing.T) {
	t.Parallel()
	f := newTaskFake()
	token := vendTask(t, f, "agent-f-66666666", []string{"ops"}, nil)
	ts := newTaskServer(t, f)
	url := ts.URL + "/a2a/agent-f-66666666/"

	td := seedTask(t, f, "ep-agent-f-66666666", "ops", "cancel me", store.StatePending,
		time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))

	status, resp := rpcCall(t, url, token, MethodCancelTask, CancelTaskParams{ID: td.ID})
	if status != http.StatusOK || resp.Error != nil {
		t.Fatalf("status = %d, resp = %+v, want 200 and no error", status, resp)
	}
	task := decodeTask(t, resp.Result)
	if task.Status.State != TaskStateCanceled {
		t.Fatalf("status = %q, want canceled", task.Status.State)
	}
	if task.Status.Timestamp == "" {
		t.Errorf("status timestamp = empty, want the completion time")
	}

	// The second cancel: succeeds, and the state is unchanged.
	_, resp = rpcCall(t, url, token, MethodCancelTask, CancelTaskParams{ID: td.ID})
	if resp.Error != nil {
		t.Fatalf("second cancel: error = %+v, want a no-op success", resp.Error)
	}
	again := decodeTask(t, resp.Result)
	if again.Status.State != TaskStateCanceled {
		t.Fatalf("second cancel status = %q, want canceled (unchanged)", again.Status.State)
	}
	if again.ID != task.ID {
		t.Fatalf("second cancel id = %q, want %q", again.ID, task.ID)
	}

	f.mu.Lock()
	cancels := append([]string(nil), f.cancels...)
	f.mu.Unlock()
	if len(cancels) != 2 || cancels[0] != td.ID || cancels[1] != td.ID {
		t.Errorf("CancelTodo calls = %v, want the id twice (both attempts reach the store)", cancels)
	}
}

// TestCancelTaskClaimedAndTerminalShapes pins the cancel shapes across states: a claimed todo
// cancels with its claim cleared (the store's transition hook does the worker-signaling — covered
// at the store level), a done todo answers success with its terminal state untouched, and a
// missing id is a plain miss.
func TestCancelTaskClaimedAndTerminalShapes(t *testing.T) {
	t.Parallel()
	f := newTaskFake()
	token := vendTask(t, f, "agent-g-77777777", []string{"ops", "reviews"}, nil)
	ts := newTaskServer(t, f)
	url := ts.URL + "/a2a/agent-g-77777777/"

	base := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	claimed := seedTask(t, f, "ep-agent-g-77777777", "ops", "claimed work", store.StateClaimed, base)
	f.mu.Lock()
	for i := range f.todos {
		if f.todos[i].ID == claimed.ID {
			f.todos[i].Owner = "worker-1"
			lease := base.Add(time.Hour)
			f.todos[i].LeaseExpiresAt = &lease
		}
	}
	f.mu.Unlock()

	_, resp := rpcCall(t, url, token, MethodCancelTask, CancelTaskParams{ID: claimed.ID})
	if resp.Error != nil {
		t.Fatalf("error = %+v, want none", resp.Error)
	}
	task := decodeTask(t, resp.Result)
	if task.Status.State != TaskStateCanceled {
		t.Fatalf("status = %q, want canceled", task.Status.State)
	}
	f.mu.Lock()
	var got store.Todo
	for _, td := range f.todos {
		if td.ID == claimed.ID {
			got = td
		}
	}
	f.mu.Unlock()
	if got.Owner != "" || got.LeaseExpiresAt != nil {
		t.Errorf("post-cancel: owner=%q lease=%v; want claim cleared", got.Owner, got.LeaseExpiresAt)
	}

	// A done todo: cancel succeeds and leaves the completed state untouched.
	done := seedTask(t, f, "ep-agent-g-77777777", "reviews", "done work", store.StateDone, base.Add(time.Hour))
	_, resp = rpcCall(t, url, token, MethodCancelTask, CancelTaskParams{ID: done.ID})
	if resp.Error != nil {
		t.Fatalf("error = %+v, want a no-op success on a terminal todo", resp.Error)
	}
	if task := decodeTask(t, resp.Result); task.Status.State != TaskStateCompleted {
		t.Errorf("status = %q, want completed (unchanged)", task.Status.State)
	}

	// A missing id is a plain miss.
	_, resp = rpcCall(t, url, token, MethodCancelTask, CancelTaskParams{ID: "td_missing"})
	if resp.Error == nil || resp.Error.Code != CodeTaskNotFound {
		t.Fatalf("error = %+v, want the task-not-found code", resp.Error)
	}

	// A missing id is refused before the store is touched.
	_, resp = rpcCall(t, url, token, MethodCancelTask, CancelTaskParams{})
	if resp.Error == nil || resp.Error.Code != CodeInvalidParams {
		t.Fatalf("error = %+v, want invalid params for a missing id", resp.Error)
	}
}

// TestCancelTaskCarriesMetadata pins the audit record: the request's metadata rides into the
// result payload CancelTodo commits, so the transition explains itself later.
func TestCancelTaskCarriesMetadata(t *testing.T) {
	t.Parallel()
	f := newTaskFake()
	token := vendTask(t, f, "agent-h-88888888", []string{"ops"}, nil)
	ts := newTaskServer(t, f)
	url := ts.URL + "/a2a/agent-h-88888888/"

	td := seedTask(t, f, "ep-agent-h-88888888", "ops", "audit me", store.StatePending,
		time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC))

	_, resp := rpcCall(t, url, token, MethodCancelTask, CancelTaskParams{
		ID:       td.ID,
		Metadata: json.RawMessage(`{"reason":"superseded by a newer handoff"}`),
	})
	if resp.Error != nil {
		t.Fatalf("error = %+v, want none", resp.Error)
	}

	f.mu.Lock()
	var result []byte
	for _, item := range f.todos {
		if item.ID == td.ID {
			result = item.Result
		}
	}
	f.mu.Unlock()
	if !strings.Contains(string(result), "superseded by a newer handoff") {
		t.Errorf("committed result = %s, want the metadata carried through", result)
	}
}

// TestTaskMethodsUnauthenticated pins the auth boundary with the real handlers registered: no
// credential is the same bare 401 an unauthenticated MCP call gets, on every one of the three
// methods.
func TestTaskMethodsUnauthenticated(t *testing.T) {
	t.Parallel()
	f := newTaskFake()
	vendTask(t, f, "agent-i-99999999", []string{"ops"}, nil)
	ts := newTaskServer(t, f)
	url := ts.URL + "/a2a/agent-i-99999999/"

	calls := []struct {
		method string
		params any
	}{
		{MethodGetTask, GetTaskParams{ID: "td_x"}},
		{MethodListTasks, ListTasksParams{}},
		{MethodCancelTask, CancelTaskParams{ID: "td_x"}},
	}
	for _, c := range calls {
		status, _ := rpcCall(t, url, "", c.method, c.params)
		if status != http.StatusUnauthorized {
			t.Errorf("%s: status = %d, want 401", c.method, status)
		}
	}
}

// TestListTasksRecordsStoreCall pins the wiring: the handler passes the endpoint's scope queues
// and the resolved state through to the store, and asks for one row past the page.
func TestListTasksRecordsStoreCall(t *testing.T) {
	t.Parallel()
	f := newTaskFake()
	token := vendTask(t, f, "agent-j-10101010", []string{"q1", "q2"}, nil)
	ts := newTaskServer(t, f)
	url := ts.URL + "/a2a/agent-j-10101010/"

	_, resp := rpcCall(t, url, token, MethodListTasks, ListTasksParams{Status: "submitted", PageSize: ptrInt(3)})
	if resp.Error != nil {
		t.Fatalf("error = %+v, want none", resp.Error)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.lists) != 1 {
		t.Fatalf("ListTodosA2A calls = %d, want 1", len(f.lists))
	}
	call := f.lists[0]
	if call.EndpointID != "ep-agent-j-10101010" {
		t.Errorf("endpoint id = %q, want ep-agent-j-10101010", call.EndpointID)
	}
	if len(call.Queues) != 2 || call.Queues[0] != "q1" || call.Queues[1] != "q2" {
		t.Errorf("queues = %v, want the endpoint's scope [q1 q2]", call.Queues)
	}
	if call.State != store.StatePending {
		t.Errorf("state = %q, want pending (submitted projects to pending)", call.State)
	}
	if call.Limit != 4 {
		t.Errorf("limit = %d, want 4 (one row past the page of 3)", call.Limit)
	}
	if call.After != nil {
		t.Errorf("after = %+v, want nil on the first page", call.After)
	}
}

func ptrInt(n int) *int { return &n }
