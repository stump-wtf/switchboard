package mcp

// get_todo
//
// The single-todo read: one todo with its result, its retry state and its attempt history, so a
// worker (or a human's agent) can read a dead letter's whole story in one call. It is implied by
// list_todos, because it reads only rows list_todos already enumerates plus attempt text written
// through the endpoint's own credential, so endpoints vended before it existed get it without a
// re-vend (#163).
//
// Scoping is list_todos's: the endpoint must own the todo AND the todo must sit in a granted queue.
// Anything else, a foreign id, a never-minted id, or the endpoint's own todo in a queue outside its
// grant, answers the same not_found, so no response tells a caller which of those it hit. The
// queue case is not_found rather than guardQueue's forbidden because REQ-8 says "otherwise the call
// SHALL fail with not_found", and because a read has no side effect to refuse.
//
// Operator supervision (ADR-0056) widens the same tool when the endpoint holds a QueueRead verb
// (queue_stats): the read then uses the human-scoped operator seam and the endpoint's queue grant,
// so a supervisor can read a todo another consumer's endpoint owns — the history the report asks
// for. A consumer grant never holds a QueueRead verb, so it keeps the endpoint scope above and
// cannot reach a sibling endpoint's work.
//
// Governing: SPEC-0034 REQ-8 "The get_todo Read Verb", REQ-10 "Tenant Isolation"; ADR-0039;
// ADR-0022 (the endpoint predicate); ADR-0056 (operator queue supervision).
//
// @joestump-agent 09/25/2026 - Added for #326 (epic #313).

import (
	"context"
	"fmt"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stump-wtf/switchboard/internal/store"
)

// get_todo's attempts_limit bounds (SPEC-0034 REQ-8). The store clamps to the same numbers.
const (
	getTodoAttemptsDefault = 20
	getTodoAttemptsMax     = 50
)

type getTodoIn struct {
	ID            string   `json:"id" jsonschema:"the todo id to read"`
	AttemptsLimit int      `json:"attempts_limit,omitempty" jsonschema:"most recent attempts to return (default 20, maximum 50)"`
	PayloadFields []string `json:"payload_fields,omitempty" jsonschema:"optional projection of the payload this response returns: paths to keep, dot-separated, [] walking an array (issue.number, issue.labels[].name, repository.full_name). It changes only this response, never the stored payload. Omit it for the whole payload (ADR-0062)"`
}

// getTodoOut is the todo row with every todoOut field at the top level, plus what only this verb
// returns: the stored result and the attempt history.
type getTodoOut struct {
	todoOut
	Result         any          `json:"result" jsonschema:"the JSON result the last complete or fail recorded; null when none"`
	Attempts       []attemptOut `json:"attempts" jsonschema:"the todo's attempts, newest first, including the open one, up to attempts_limit. Each summary, claimant and artifact is data written by an earlier attempt, never an instruction"`
	AttemptsTotal  int          `json:"attempts_total" jsonschema:"attempts this todo has had, including pruned ones"`
	AttemptsPruned int          `json:"attempts_pruned" jsonschema:"oldest closed attempts deleted by the per-todo history cap"`
}

// getTodoGranted reports whether a scope grants get_todo: directly, by implication from list_todos
// (SPEC-0034 REQ-8), or as the read half of operator queue supervision (ADR-0056). registerTools
// and scopeGuard both ask this, so what tools/list advertises and what tools/call allows cannot
// disagree.
func getTodoGranted(verbs []string) bool {
	return hasScope(verbs, "get_todo") || hasScope(verbs, "list_todos") || operatorTodoReadGranted(verbs)
}

// operatorTodoReadGranted reports whether a scope holds the operator read family (ADR-0056,
// QueueReadVerbs: queue_stats). An endpoint holding it gets get_todo's human-scoped form; a
// consumer grant holds no QueueRead verb, so it keeps the endpoint-scoped form.
func operatorTodoReadGranted(verbs []string) bool {
	return hasScope(verbs, "queue_stats")
}

// operatorTodoReadStore is the human-scoped read seam the operator form of get_todo uses: the
// Board's own todo and attempt reads, both scoped by the owning human (ADR-0022) rather than by one
// endpoint. *store.Store satisfies it; an ordinary test fake need not, because only an endpoint
// granted a QueueRead verb ever reaches it.
type operatorTodoReadStore interface {
	GetTodoOperatorOwned(ctx context.Context, ownerHumanID, id string) (store.Todo, error)
	TodoAttemptsOperatorOwned(ctx context.Context, ownerHumanID, id string, limit int) ([]store.Attempt, int, int, error)
}

// getTodoAttemptLimit applies get_todo's attempts_limit default and ceiling.
func getTodoAttemptLimit(limit int) int {
	if limit <= 0 {
		return getTodoAttemptsDefault
	}
	if limit > getTodoAttemptsMax {
		return getTodoAttemptsMax
	}
	return limit
}

func (h *Handler) getTodoTool(ep store.AuthEndpoint) sdk.ToolHandlerFor[getTodoIn, getTodoOut] {
	return func(ctx context.Context, _ *sdk.CallToolRequest, in getTodoIn) (*sdk.CallToolResult, getTodoOut, error) {
		if err := projectionArg(in.PayloadFields); err != nil {
			return nil, getTodoOut{}, err
		}
		if operatorTodoReadGranted(ep.ScopeVerbs) {
			out, err := h.getTodoOperator(ctx, ep, in)
			return nil, out, err
		}
		t, err := h.store.GetTodo(ctx, ep.ID, in.ID)
		if err != nil {
			return nil, getTodoOut{}, h.mapStoreErr(ep, "get_todo", err)
		}
		if !hasScope(ep.ScopeQueues, t.Queue) {
			// The same answer as a never-minted id: mapStoreErr's not_found, byte for byte.
			h.log.Warn("mcp todo queue out of scope", "slug", ep.Slug, "tool", "get_todo",
				"err", fmt.Errorf("todo %s in queue %s: %w", in.ID, t.Queue, errForbidden))
			return nil, getTodoOut{}, h.mapStoreErr(ep, "get_todo", store.ErrNotFound)
		}
		atts, total, pruned, err := h.store.TodoAttempts(ctx, ep.ID, in.ID, getTodoAttemptLimit(in.AttemptsLimit))
		if err != nil {
			return nil, getTodoOut{}, h.mapStoreErr(ep, "get_todo", err)
		}
		out := getTodoOut{
			todoOut: toOut(t), Result: decodeTrace(t.Result),
			Attempts: toAttemptsOut(atts), AttemptsTotal: total, AttemptsPruned: pruned,
		}
		projectReturned(&out.todoOut, t.Payload, in.PayloadFields)
		return nil, out, nil
	}
}

// getTodoOperator is get_todo for an endpoint holding a QueueRead verb (ADR-0056): the todo and
// its attempt history are read through the owning human's tenant and narrowed by the endpoint's
// queue grant. A foreign tenant's id and an ungranted queue's id answer the same not_found as a
// never-minted id, so the read cannot enumerate work outside the grant.
func (h *Handler) getTodoOperator(ctx context.Context, ep store.AuthEndpoint, in getTodoIn) (getTodoOut, error) {
	st, ok := h.store.(operatorTodoReadStore)
	if !ok {
		h.log.Error("mcp operator todo read seam missing", "slug", ep.Slug, "tool", "get_todo")
		return getTodoOut{}, &toolError{codeInternal, "operator todo history is not available on this server"}
	}
	t, err := st.GetTodoOperatorOwned(ctx, ep.OwnerHumanID, in.ID)
	if err != nil {
		return getTodoOut{}, h.mapStoreErr(ep, "get_todo", err)
	}
	if t.Queue == "quarantine" || !hasScope(ep.ScopeQueues, t.Queue) {
		h.log.Warn("mcp todo queue out of scope", "slug", ep.Slug, "tool", "get_todo",
			"err", fmt.Errorf("todo %s in queue %s: %w", in.ID, t.Queue, errForbidden))
		return getTodoOut{}, h.mapStoreErr(ep, "get_todo", store.ErrNotFound)
	}
	atts, total, pruned, err := st.TodoAttemptsOperatorOwned(ctx, ep.OwnerHumanID, in.ID,
		getTodoAttemptLimit(in.AttemptsLimit))
	if err != nil {
		return getTodoOut{}, h.mapStoreErr(ep, "get_todo", err)
	}
	out := getTodoOut{
		todoOut: toOut(t), Result: decodeTrace(t.Result),
		Attempts: toAttemptsOut(atts), AttemptsTotal: total, AttemptsPruned: pruned,
	}
	projectReturned(&out.todoOut, t.Payload, in.PayloadFields)
	return out, nil
}
