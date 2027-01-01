package relay

// Reading the task a relay already created. This is deliberately a separate operation from Send:
// a task query has no callback token to register and must never turn a 2xx without a Task into a
// delivery. The transport is shared with Send so the same SSRF, authentication and dial pinning
// rules apply to both.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/stump-wtf/switchboard/internal/a2a"
)

// TaskGetter is the task-read operation the lease reconciler needs. *Poster satisfies it.
type TaskGetter interface {
	GetTask(ctx context.Context, r Relay, taskID string) (a2a.Task, error)
}

// GetTask asks the peer for the task identified by taskID, using the wire dialect named by the
// peer's card. The response is parsed as JSON-RPC, not as a delivery acknowledgement.
func (s *Poster) GetTask(ctx context.Context, r Relay, taskID string) (a2a.Task, error) {
	if s == nil || s.Validator == nil || s.Store == nil {
		return a2a.Task{}, ErrRetryable
	}
	if taskID == "" || len(taskID) > 256 {
		return a2a.Task{}, fmt.Errorf("%w: invalid stored task id", ErrPermanent)
	}
	historyLength := 0
	method := a2a.MethodGetTask
	if a2a.IsV10(r.ProtocolVersion) {
		method = a2a.MethodGetTaskV10
	}
	requestID := r.MessageID
	if requestID == "" {
		requestID = "relay-task-get-" + r.TodoID + "-" + taskID
	}
	body := a2a.TaskGetRequest{
		JSONRPC: "2.0",
		ID:      requestID,
		Method:  method,
		Params: a2a.TaskQueryParams{
			ID:            taskID,
			HistoryLength: &historyLength,
			Tenant:        r.Tenant,
		},
	}
	// A query is bounded by its caller as well as by the HTTP context. Keep a deadline here so a
	// direct caller cannot leave a reaper waiting on a peer indefinitely.
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	status, response, err := s.postJSON(qctx, r, body, false)
	if err != nil {
		return a2a.Task{}, err
	}
	if status < 200 || status >= 300 {
		return a2a.Task{}, fmt.Errorf("%w: task get HTTP status %d", ErrRetryable, status)
	}
	task, err := a2a.ReadTaskAnswer(response)
	if err != nil {
		var rpcErr *a2a.TaskGetError
		if errors.As(err, &rpcErr) {
			return a2a.Task{}, &RPCError{Class: ErrRPC, Code: rpcErr.Code}
		}
		return a2a.Task{}, fmt.Errorf("%w: task get response", ErrRetryable)
	}
	if task.ID != taskID {
		return a2a.Task{}, fmt.Errorf("%w: task get returned a different task", ErrRetryable)
	}
	return task, nil
}
