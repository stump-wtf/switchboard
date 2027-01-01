package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/stump-wtf/switchboard/internal/a2a"
)

func TestPosterGetTaskUsesThePeersDialect(t *testing.T) {
	for _, tc := range []struct {
		name     string
		version  string
		tenant   string
		method   string
		response string
		state    a2a.TaskState
	}{
		{
			name: "v03", method: a2a.MethodGetTask, state: a2a.TaskStateWorking,
			response: `{"jsonrpc":"2.0","id":"m","result":{"id":"task-1","status":{"state":"working"}}}`,
		},
		{
			name: "v10", version: a2a.ProtocolVersionV10, tenant: "tenant-1", method: a2a.MethodGetTaskV10, state: a2a.TaskStateCompleted,
			response: `{"jsonrpc":"2.0","id":"m","result":{"task":{"id":"task-1","status":{"state":"TASK_STATE_COMPLETED"}}}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPoster(t, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tc.response))
			})
			r := relayFor("https://peer.example/a2a")
			r.ProtocolVersion, r.Tenant = tc.version, tc.tenant
			task, err := h.p.GetTask(context.Background(), r, "task-1")
			if err != nil {
				t.Fatalf("get task: %v", err)
			}
			if task.ID != "task-1" || task.Status.State != tc.state {
				t.Fatalf("task = %+v", task)
			}
			got := <-h.seen
			var req a2a.TaskGetRequest
			if err := json.Unmarshal(got.body, &req); err != nil {
				t.Fatalf("decode request: %v", err)
			}
			if req.Method != tc.method || req.Params.ID != "task-1" || req.Params.HistoryLength == nil || *req.Params.HistoryLength != 0 {
				t.Fatalf("request = %+v", req)
			}
			if req.Params.Tenant != tc.tenant {
				t.Fatalf("tenant = %q, want %q", req.Params.Tenant, tc.tenant)
			}
			if tc.version == a2a.ProtocolVersionV10 && got.header.Get(a2a.HeaderA2AVersion) != a2a.ProtocolVersionV10 {
				t.Fatalf("version header = %q", got.header.Get(a2a.HeaderA2AVersion))
			}
			if len(h.st.hashes) != 0 {
				t.Fatalf("a task query registered a callback: %v", h.st.hashes)
			}
		})
	}
}

func TestPosterGetTaskDoesNotTurnBadAnswersIntoTasks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		rpc    bool
	}{
		{name: "empty", status: 200, body: ``},
		{name: "malformed", status: 200, body: `{`},
		{name: "wrong task", status: 200, body: `{"jsonrpc":"2.0","result":{"id":"other","status":{"state":"working"}}}`},
		{name: "http", status: 503, body: `unavailable`},
		{name: "rpc", status: 200, body: `{"jsonrpc":"2.0","error":{"code":-32001}}`, rpc: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPoster(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			_, err := h.p.GetTask(context.Background(), relayFor("https://peer.example/a2a"), "task-1")
			if err == nil {
				t.Fatal("expected an error")
			}
			if tc.rpc {
				if !errors.Is(err, ErrRPC) {
					t.Fatalf("error = %v, want ErrRPC", err)
				}
				return
			}
			if !errors.Is(err, ErrRetryable) {
				t.Fatalf("error = %v, want ErrRetryable", err)
			}
		})
	}
}
