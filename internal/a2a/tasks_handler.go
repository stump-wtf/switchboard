// Governing: ADR-0021 (A2A task-delegation transport), SPEC-0018 REQ "GetTask and ListTasks",
// REQ "CancelTask Is Idempotent", REQ "Error Handling Standards".
//
// The read-and-cancel half of the A2A task surface: tasks/get, tasks/list, and tasks/cancel, all
// projecting the same store.Todo rows message/send creates. The three handlers are thin
// translators — they enforce the endpoint's queue scope at the boundary and ride the store's todo
// primitives (GetTodo, ListTodosA2A, CancelTodo), so an A2A read and an MCP read see the same rows
// under the same tenant isolation (ADR-0022), and a cancel is the store's CancelTodo transition
// with the committed-transition hook doing the worker-signaling it always has.
package a2a

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/stump-wtf/switchboard/internal/store"
)

// Method names for the read-and-cancel half of the A2A surface, matching the keys the foundation's
// methods map stubs before these handlers are registered over them.
const (
	MethodGetTask    = "tasks/get"
	MethodListTasks  = "tasks/list"
	MethodCancelTask = "tasks/cancel"
)

// TaskStore is the slice of the store the read-and-cancel handlers need; *store.Store satisfies it.
// GetTodo is the endpoint-scoped single-row read, ListTodosA2A the cursor-paginated listing, and
// CancelTodo the terminal-cancel transition — the same primitives MCP's list_todos and the relay's
// cancel frame ride.
type TaskStore interface {
	GetTodo(ctx context.Context, endpointID, id string) (store.Todo, error)
	ListTodosA2A(ctx context.Context, endpointID string, queues []string, state string, after *store.TodoCursor, limit int) ([]store.Todo, int, error)
	CancelTodo(ctx context.Context, id string, result []byte) (store.Todo, error)
}

// GetTaskParams is the params of tasks/get (A2A's TaskQueryParams): the task id, the history bound,
// and optional request metadata.
type GetTaskParams struct {
	ID            string          `json:"id"`
	HistoryLength *int            `json:"historyLength,omitempty"`
	Metadata      json.RawMessage `json:"metadata,omitempty"`
}

// ListTasksParams is the params of tasks/list (A2A's ListTasksRequest): the contextId (queue) and
// status filters, the page size and opaque page token, the per-task history bound, and optional
// request metadata.
type ListTasksParams struct {
	ContextID     string          `json:"contextId,omitempty"`
	Status        string          `json:"status,omitempty"`
	PageSize      *int            `json:"pageSize,omitempty"`
	PageToken     string          `json:"pageToken,omitempty"`
	HistoryLength *int            `json:"historyLength,omitempty"`
	Metadata      json.RawMessage `json:"metadata,omitempty"`
}

// ListTasksResult is the result of tasks/list (A2A's ListTasksResponse): the page of tasks, the
// token for the next page (empty on the final page), the page size used, and the total number of
// tasks matching the filters before pagination.
type ListTasksResult struct {
	Tasks         []Task `json:"tasks"`
	NextPageToken string `json:"nextPageToken"`
	PageSize      int    `json:"pageSize"`
	TotalSize     int    `json:"totalSize"`
}

// CancelTaskParams is the params of tasks/cancel (A2A's TaskIdParams): the task id and optional
// request metadata.
type CancelTaskParams struct {
	ID       string          `json:"id"`
	Metadata json.RawMessage `json:"metadata,omitempty"`
}

// NewGetTaskHandler builds the tasks/get method handler: the current projected state of one todo,
// read-only. historyLength bounds the projected history with the same semantics
// message/send's configuration.historyLength uses (unset = no limit, 0 = none, N = the N most
// recent); a negative value is refused before the store is touched.
func NewGetTaskHandler(st TaskStore) methodHandler {
	return func(w http.ResponseWriter, r *http.Request, ep store.AuthEndpoint, req rpcRequest) (any, error) {
		ctx := r.Context()
		p, err := decodeTaskParams[GetTaskParams](req.Params)
		if err != nil {
			return nil, err
		}
		id := strings.TrimSpace(p.ID)
		if id == "" {
			return nil, &RPCError{Code: CodeInvalidParams, Message: "tasks/get requires an id"}
		}
		if p.HistoryLength != nil && *p.HistoryLength < 0 {
			return nil, &RPCError{Code: CodeInvalidParams, Message: "historyLength must not be negative"}
		}
		todo, err := st.GetTodo(ctx, ep.ID, id)
		if err != nil {
			return nil, mapTaskStoreErr(MethodGetTask, err)
		}
		// A todo outside the endpoint's granted queues is not visible: answering the same
		// task-not-found a missing id gets (rather than a distinct forbidden) keeps the
		// cross-scope answer identical to a miss, so nothing leaks across scopes.
		if !hasScopeList(ep.ScopeQueues, todo.Queue) {
			return nil, fmt.Errorf("%s: todo %s: %w", MethodGetTask, id, ErrTaskNotFound)
		}
		task := TaskFromTodo(todo)
		boundTaskHistory(&task, p.HistoryLength)
		return task, nil
	}
}

// NewListTasksHandler builds the tasks/list method handler: the endpoint's todos across its
// granted queues, newest first, filtered by status (an A2A TaskState) and contextId (the todo's
// queue) and paged by an opaque cursor over the (created_at, id) keyset. Cursor pagination is what
// keeps the walk stable under concurrent inserts: the token carries the last row's position, so
// following it never skips or repeats a row — a row inserted mid-walk either sorts ahead of the
// cursor (and is simply not re-served on the current walk) or, sharing created_at, is
// disambiguated by the id tiebreak. Each task's history is bounded by historyLength with GetTask's
// semantics. Read-only: it mutates nothing.
func NewListTasksHandler(st TaskStore) methodHandler {
	return func(w http.ResponseWriter, r *http.Request, ep store.AuthEndpoint, req rpcRequest) (any, error) {
		ctx := r.Context()
		p, err := decodeTaskParams[ListTasksParams](req.Params)
		if err != nil {
			return nil, err
		}
		if p.HistoryLength != nil && *p.HistoryLength < 0 {
			return nil, &RPCError{Code: CodeInvalidParams, Message: "historyLength must not be negative"}
		}
		// The A2A page-size contract: unset defaults to 50, the bounds are 1 and 100.
		pageSize := 50
		if p.PageSize != nil {
			pageSize = *p.PageSize
			if pageSize < 1 || pageSize > 100 {
				return nil, &RPCError{Code: CodeInvalidParams, Message: "pageSize must be between 1 and 100"}
			}
		}
		state := ""
		if s := strings.TrimSpace(p.Status); s != "" {
			mapped, ok := todoStateFromTaskState(TaskState(s))
			if !ok {
				return nil, &RPCError{Code: CodeInvalidParams, Message: "status is not a valid task state: " + s}
			}
			state = mapped
		}
		// The contextId filter is the queue filter: an explicit contextId must sit inside the
		// endpoint's scope, mirroring message/send's boundary check, and then narrows the
		// listing to that one queue.
		queues := ep.ScopeQueues
		if ctxID := strings.TrimSpace(p.ContextID); ctxID != "" {
			if !hasScopeList(ep.ScopeQueues, ctxID) {
				return nil, &RPCError{Code: CodeInvalidRequest, Message: "forbidden: queue " + ctxID + " is not in this endpoint's scope"}
			}
			queues = []string{ctxID}
		}
		var after *store.TodoCursor
		if tok := strings.TrimSpace(p.PageToken); tok != "" {
			c, err := decodeListPageToken(tok)
			if err != nil {
				return nil, &RPCError{Code: CodeInvalidParams, Message: "pageToken is not valid: " + err.Error()}
			}
			after = &c
		}
		// Fetch one row past the page so "is there a next page?" is answered by a fact — the
		// extra row — rather than by guessing from a full page.
		todos, total, err := st.ListTodosA2A(ctx, ep.ID, queues, state, after, pageSize+1)
		if err != nil {
			return nil, fmt.Errorf("%s: store: %w", MethodListTasks, err)
		}
		next := ""
		if len(todos) > pageSize {
			todos = todos[:pageSize]
			last := todos[pageSize-1]
			tok, err := encodeListPageToken(store.TodoCursor{CreatedAt: last.CreatedAt, ID: last.ID})
			if err != nil {
				return nil, fmt.Errorf("%s: encode page token: %w", MethodListTasks, err)
			}
			next = tok
		}
		tasks := make([]Task, 0, len(todos))
		for _, todo := range todos {
			task := TaskFromTodo(todo)
			boundTaskHistory(&task, p.HistoryLength)
			tasks = append(tasks, task)
		}
		return ListTasksResult{
			Tasks:         tasks,
			NextPageToken: next,
			PageSize:      pageSize,
			TotalSize:     total,
		}, nil
	}
}

// NewCancelTaskHandler builds the tasks/cancel method handler. A live todo (pending, claimed, or an
// interrupt state) moves to the terminal canceled state in one committed UPDATE, and the store's
// committed-transition hook does the signaling a claimed worker gets — the same doorbell path every
// other lifecycle move uses. The call is idempotent (SPEC-0018 REQ "CancelTask Is Idempotent"):
// the store reports ErrConflict when the row exists but is already terminal, and the handler
// re-reads and answers with the terminal state the todo rests in, so calling cancel twice succeeds
// both times and leaves the state unchanged.
func NewCancelTaskHandler(st TaskStore) methodHandler {
	return func(w http.ResponseWriter, r *http.Request, ep store.AuthEndpoint, req rpcRequest) (any, error) {
		ctx := r.Context()
		p, err := decodeTaskParams[CancelTaskParams](req.Params)
		if err != nil {
			return nil, err
		}
		id := strings.TrimSpace(p.ID)
		if id == "" {
			return nil, &RPCError{Code: CodeInvalidParams, Message: "tasks/cancel requires an id"}
		}
		// Resolve the row through the endpoint-scoped read first: it pins the tenant (a todo of
		// another endpoint is a plain miss here) and gives the queue the scope check runs on.
		todo, err := st.GetTodo(ctx, ep.ID, id)
		if err != nil {
			return nil, mapTaskStoreErr(MethodCancelTask, err)
		}
		if !hasScopeList(ep.ScopeQueues, todo.Queue) {
			return nil, fmt.Errorf("%s: todo %s: %w", MethodCancelTask, id, ErrTaskNotFound)
		}
		canceled, err := st.CancelTodo(ctx, todo.ID, cancelAudit(p.Metadata))
		if err != nil {
			if !errors.Is(err, store.ErrConflict) {
				return nil, fmt.Errorf("%s: store: %w", MethodCancelTask, err)
			}
			// ErrConflict is the store reporting the row exists but is no longer in a
			// cancelable state — it is already terminal. Re-read it and answer with the
			// state it rests in, unchanged: the idempotent no-op the spec requires.
			cur, err := st.GetTodo(ctx, ep.ID, todo.ID)
			if err != nil {
				return nil, mapTaskStoreErr(MethodCancelTask, err)
			}
			return TaskFromTodo(cur), nil
		}
		return TaskFromTodo(canceled), nil
	}
}

// decodeTaskParams decodes a JSON-RPC params member into T. Absent params are legal — a bare
// tasks/get with an empty object — and decode to the zero value.
func decodeTaskParams[T any](params json.RawMessage) (T, error) {
	var p T
	if len(bytes.TrimSpace(params)) == 0 {
		return p, nil
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return p, &RPCError{Code: CodeInvalidParams, Message: "invalid params: " + err.Error()}
	}
	return p, nil
}

// boundTaskHistory applies GetTask's historyLength semantics to a projected task: unset means no
// limit (the full projected history stays), 0 means no history at all, and N keeps at most the N
// most recent messages. The caller has already refused a negative value.
func boundTaskHistory(task *Task, n *int) {
	if n == nil {
		return
	}
	if *n == 0 {
		task.History = nil
		return
	}
	if *n < len(task.History) {
		task.History = task.History[len(task.History)-*n:]
	}
}

// todoStateFromTaskState maps an A2A TaskState filter back onto the internal todo state the store
// queries by — the inverse of TaskStateFromTodo's four base mappings, with the four extension
// states passing through under their identical spelling. TaskStateUnknown is not filterable: no
// stored row projects to it.
func todoStateFromTaskState(s TaskState) (string, bool) {
	switch s {
	case TaskStateSubmitted:
		return store.StatePending, true
	case TaskStateWorking:
		return store.StateClaimed, true
	case TaskStateCompleted:
		return store.StateDone, true
	case TaskStateFailed:
		return store.StateFailed, true
	case TaskStateCanceled:
		return store.StateCanceled, true
	case TaskStateRejected:
		return store.StateRejected, true
	case TaskStateInputRequired:
		return store.StateInputRequired, true
	case TaskStateAuthRequired:
		return store.StateAuthRequired, true
	default:
		return "", false
	}
}

// listPageToken is the wire payload of the opaque page token ListTasks hands back: the keyset
// position of the last row of a page — its creation time and id — in the (created_at, id) order
// the listing walks.
type listPageToken struct {
	CreatedAt string `json:"created_at"`
	ID        string `json:"id"`
}

// encodeListPageToken packs a cursor into the opaque token a caller passes back as pageToken.
func encodeListPageToken(c store.TodoCursor) (string, error) {
	raw, err := json.Marshal(listPageToken{
		CreatedAt: c.CreatedAt.UTC().Format(time.RFC3339Nano),
		ID:        c.ID,
	})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// decodeListPageToken unpacks a caller-supplied pageToken. A malformed token is the caller's to
// fix, so the handler answers it as invalid params rather than an internal failure.
func decodeListPageToken(tok string) (store.TodoCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(tok)
	if err != nil {
		return store.TodoCursor{}, fmt.Errorf("not base64url: %w", err)
	}
	var pt listPageToken
	if err := json.Unmarshal(raw, &pt); err != nil {
		return store.TodoCursor{}, fmt.Errorf("not a list page token: %w", err)
	}
	at, err := time.Parse(time.RFC3339Nano, pt.CreatedAt)
	if err != nil {
		return store.TodoCursor{}, fmt.Errorf("bad created_at %q: %w", pt.CreatedAt, err)
	}
	return store.TodoCursor{CreatedAt: at, ID: pt.ID}, nil
}

// cancelAudit builds the result payload CancelTodo commits as the cancellation's audit record: the
// transition's origin, plus any request metadata carried through verbatim.
func cancelAudit(metadata json.RawMessage) []byte {
	audit := map[string]any{"source": "a2a", "method": MethodCancelTask}
	if md := bytes.TrimSpace(metadata); len(md) > 0 {
		audit["metadata"] = json.RawMessage(md)
	}
	raw, err := json.Marshal(audit)
	if err != nil {
		return nil
	}
	return raw
}

// mapTaskStoreErr maps a store read's outcomes onto the A2A error shape: a missing row is the
// task-not-found sentinel (the -32001 code), and anything else is an internal failure wrapped with
// the call's context so the dispatch boundary can log the chain.
func mapTaskStoreErr(method string, err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return fmt.Errorf("%s: todo lookup: %w", method, ErrTaskNotFound)
	default:
		return fmt.Errorf("%s: store: %w", method, err)
	}
}
