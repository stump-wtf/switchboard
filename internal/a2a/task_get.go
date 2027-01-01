package a2a

// Outbound task reads are the fallback for a relay whose peer accepted the work but has not sent a
// progress frame. Push remains the normal completion path; these wire shapes let the lease reaper
// ask the same peer what happened to the task it created.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

const (
	// MethodGetTaskV10 is A2A 1.0's gRPC-transcoded name for the same query.
	MethodGetTaskV10 = "GetTask"
)

// TaskQueryParams is the params member of tasks/get and GetTask. Tenant is used by the 1.0
// supported-interface routing model and is omitted for peers that do not name one.
type TaskQueryParams struct {
	ID            string `json:"id"`
	HistoryLength *int   `json:"historyLength,omitempty"`
	Tenant        string `json:"tenant,omitempty"`
}

// TaskGetRequest is one JSON-RPC task query in either wire dialect.
type TaskGetRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      string          `json:"id"`
	Method  string          `json:"method"`
	Params  TaskQueryParams `json:"params"`
}

// TaskGetError is a JSON-RPC error returned by a task query. Its message is deliberately not
// retained: peer-provided error text is not needed to decide whether a lease may be reaped.
type TaskGetError struct {
	Code int
}

func (e *TaskGetError) Error() string {
	return fmt.Sprintf("a2a: task get returned JSON-RPC error %d", e.Code)
}

// NormalizeTaskState accepts both the v0.3 lower-case states and the 1.0 TASK_STATE_* wire
// spellings. The store and relay frame path use the lower-case vocabulary.
func NormalizeTaskState(state TaskState) TaskState {
	name := strings.ReplaceAll(strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(string(state))), "TASK_STATE_"), "-", "_")
	switch name {
	case "SUBMITTED":
		return TaskStateSubmitted
	case "WORKING":
		return TaskStateWorking
	case "INPUT_REQUIRED":
		return TaskStateInputRequired
	case "AUTH_REQUIRED":
		return TaskStateAuthRequired
	case "COMPLETED":
		return TaskStateCompleted
	case "FAILED":
		return TaskStateFailed
	case "CANCELED", "CANCELLED":
		return TaskStateCanceled
	case "REJECTED":
		return TaskStateRejected
	default:
		return TaskStateUnknown
	}
}

// ReadTaskAnswer decodes one tasks/get or GetTask response. A 1.0 peer may wrap the Task in a
// `task` member; accepting that shape as well as the direct result keeps the reaper compatible
// with both dialects. Malformed or empty answers are errors, never an implicit completion.
func ReadTaskAnswer(body []byte) (Task, error) {
	chunks := jsonRPCChunks(body)
	if len(chunks) == 0 {
		return Task{}, fmt.Errorf("a2a: task get returned an empty response")
	}
	for _, chunk := range chunks {
		var envelope struct {
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(chunk, &envelope); err != nil {
			continue
		}
		if rpcErr := rpcErrorOf(envelope.Error); rpcErr != nil {
			return Task{}, &TaskGetError{Code: rpcErr.Code}
		}
		if len(bytes.TrimSpace(envelope.Result)) == 0 {
			continue
		}
		if task, err := decodeTaskResult(envelope.Result); err == nil {
			return task, nil
		}
	}
	return Task{}, fmt.Errorf("a2a: task get response did not contain a valid task")
}

func decodeTaskResult(raw json.RawMessage) (Task, error) {
	var task Task
	if err := json.Unmarshal(raw, &task); err == nil && task.ID != "" && task.Status.State != "" {
		task.Status.State = NormalizeTaskState(task.Status.State)
		return task, nil
	}
	var wrapped struct {
		Task json.RawMessage `json:"task"`
	}
	if err := json.Unmarshal(raw, &wrapped); err == nil && len(wrapped.Task) > 0 {
		if err := json.Unmarshal(wrapped.Task, &task); err == nil && task.ID != "" && task.Status.State != "" {
			task.Status.State = NormalizeTaskState(task.Status.State)
			return task, nil
		}
	}
	return Task{}, fmt.Errorf("a2a: invalid task result")
}
