package a2a

import "testing"

func TestNormalizeTaskStateAcceptsBothDialects(t *testing.T) {
	for input, want := range map[string]TaskState{
		"working":                   TaskStateWorking,
		"TASK_STATE_WORKING":        TaskStateWorking,
		" submitted ":               TaskStateSubmitted,
		"TASK_STATE_COMPLETED":      TaskStateCompleted,
		"canceled":                  TaskStateCanceled,
		"TASK_STATE_CANCELLED":      TaskStateCanceled,
		"input-required":            TaskStateInputRequired,
		"TASK_STATE_INPUT_REQUIRED": TaskStateInputRequired,
		"not-a-state":               TaskStateUnknown,
	} {
		if got := NormalizeTaskState(TaskState(input)); got != want {
			t.Errorf("NormalizeTaskState(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestReadTaskAnswerAcceptsDirectAndWrappedTasks(t *testing.T) {
	for name, body := range map[string]string{
		"direct":  `{"jsonrpc":"2.0","id":"1","result":{"id":"task-1","status":{"state":"working"}}}`,
		"wrapped": `{"jsonrpc":"2.0","id":"1","result":{"task":{"id":"task-1","status":{"state":"TASK_STATE_COMPLETED"}}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			task, err := ReadTaskAnswer([]byte(body))
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if task.ID != "task-1" || task.Status.State == TaskStateUnknown {
				t.Fatalf("task = %+v", task)
			}
		})
	}
}

func TestReadTaskAnswerRejectsUnusableAnswers(t *testing.T) {
	for name, body := range map[string]string{
		"empty":       ``,
		"malformed":   `{`,
		"no result":   `{"jsonrpc":"2.0","id":"1"}`,
		"wrong shape": `{"jsonrpc":"2.0","id":"1","result":{"id":"task-1"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := ReadTaskAnswer([]byte(body)); err == nil {
				t.Fatal("expected an error, got a task")
			}
		})
	}
	if _, err := ReadTaskAnswer([]byte(`{"jsonrpc":"2.0","id":"1","error":{"code":-32001,"message":"no"}}`)); err == nil {
		t.Fatal("expected a JSON-RPC error")
	} else if getErr, ok := err.(*TaskGetError); !ok || getErr.Code != -32001 {
		t.Fatalf("error = %#v", err)
	}
}
