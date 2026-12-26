package server

// The committed-transition fan-out, driven through Run itself. Three consumers ride the one store
// hook (the web board's live events, the A2A task streams and the A2A push deliveries), and each is
// wired at a different point in Run, so only the real wiring can show that a later one did not
// displace an earlier one: every consumer's own suite hands it transitions directly.
//
// Skipped without SWITCHBOARD_TEST_DATABASE_URL, like every DB-backed suite here.
//
// @joestump 12/25/2026 - Added with the fix for A2A streams that never got past their first frame.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/config"
	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/store"
)

// serveRun runs Run with cfg on a free port, against the package's test database (which newDBRouter
// must already have provisioned), until the test ends. It returns the base URL once that answers.
func serveRun(t *testing.T, cfg config.Config) string {
	t.Helper()
	u, err := url.Parse(os.Getenv("SWITCHBOARD_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("parse test dsn: %v", err)
	}
	u.Path = "/switchboard_test_server"
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("find a free port: %v", err)
	}
	cfg.Addr = probe.Addr().String()
	_ = probe.Close()
	cfg.BaseURL, cfg.DatabaseURL = "http://"+cfg.Addr, u.String()

	ctx, cancel := context.WithCancel(context.Background())
	exited := make(chan error, 1)
	go func() { exited <- Run(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil))) }()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		select {
		case err := <-exited:
			cancel()
			t.Fatalf("Run returned before it served anything: %v", err)
		default:
		}
		resp, err := http.Get(cfg.BaseURL + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("Run never became healthy: %v", err)
		}
	}
	t.Cleanup(func() {
		cancel()
		<-exited // the next test truncates the database Run is using
	})
	return cfg.BaseURL
}

// TestRunFansEachTransitionOutToEveryConsumer: a todo claimed and then completed over MCP reaches
// the owner's board, an open tasks/resubscribe stream and the task's push webhook, both times, and
// the completion ends the stream.
// Governing: SPEC-0012 REQ "Live Updates via SSE", SPEC-0018 REQ "Streaming via SendStreamingMessage
// and SubscribeToTask", SPEC-0019 REQ "Authenticated, Retried Delivery".
func TestRunFansEachTransitionOutToEveryConsumer(t *testing.T) {
	const token = "sbk_transition_fanout_token"
	_, st, ctx := newDBRouter(t) // provisions and truncates the database; its router is not used
	human, session := mintSession(t, st, ctx, "transition-fanout", "Fan Out", "fanout@example.com")
	ag, err := st.CreateAgent(ctx, human.ID, "worker", "")
	if err != nil {
		t.Fatalf("create agent: %v", err)
	}
	ep, err := st.CreateEndpoint(ctx, ag.ID, cred.Hash(token), "sbk_fan0", "worker-fanout", []string{"reviews"},
		[]string{"claim", "complete", "streaming"})
	if err != nil {
		t.Fatalf("vend endpoint: %v", err)
	}
	todo, _, err := st.CreateTodo(ctx, store.CreateTodoParams{
		EndpointID: ep.ID, Queue: "reviews", Source: "github", Kind: "push", Title: "watched", IdempotencyKey: "fanout",
	})
	if err != nil {
		t.Fatalf("seed todo: %v", err)
	}
	pushed := make(chan []byte, 8)
	receiver := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		pushed <- body
	}))
	t.Cleanup(receiver.Close)
	if _, err := st.CreatePushConfig(ctx, ep.ID, todo.ID, receiver.URL, "", nil); err != nil {
		t.Fatalf("create push config: %v", err)
	}

	// The receiver is on loopback over plain http, which the SSRF guard refuses unless told otherwise.
	base := serveRun(t, config.Config{A2AEnabled: true, PushAllowHTTP: true, NotifyHookAllowCIDRs: "127.0.0.1/32"})

	streamCtx, closeStreams := context.WithCancel(ctx)
	t.Cleanup(closeStreams)
	boardReq, err := http.NewRequestWithContext(streamCtx, http.MethodGet, base+"/events", nil)
	if err != nil {
		t.Fatalf("build /events request: %v", err)
	}
	boardReq.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
	board := followSSE(t, http.DefaultClient, boardReq)

	taskReq, err := http.NewRequestWithContext(streamCtx, http.MethodPost, base+"/a2a/"+ep.Slug+"/",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tasks/resubscribe","params":{"id":"`+todo.ID+`"}}`))
	if err != nil {
		t.Fatalf("build tasks/resubscribe request: %v", err)
	}
	taskReq.Header.Set("Authorization", "Bearer "+token)
	taskReq.Header.Set("Content-Type", "application/json")
	task := followSSE(t, http.DefaultClient, taskReq)
	task.await("task") // the current state; the stream is subscribed before it is sent

	worker := mcpSessionOver(t, ctx, base+"/mcp/"+ep.Slug, token)
	for _, step := range []struct {
		verb  string
		args  map[string]any
		frame string        // the board's event
		state a2a.TaskState // what the A2A consumers are told
		final bool
	}{
		{"claim", map[string]any{"id": todo.ID}, "todo_claimed", a2a.TaskStateWorking, false},
		{"complete", map[string]any{"id": todo.ID, "result": map[string]any{"ok": true}}, "todo_completed", a2a.TaskStateCompleted, true},
	} {
		res, err := worker.CallTool(ctx, &sdk.CallToolParams{Name: step.verb, Arguments: step.args})
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %+v", step.verb, err, res)
		}
		// One subtest per consumer, so a displaced one is named and the others still report.
		t.Run(step.verb+"/web board", func(t *testing.T) {
			board.t = t
			board.await(step.frame)
		})
		t.Run(step.verb+"/a2a stream", func(t *testing.T) {
			task.t = t
			var got struct {
				Result a2a.TaskStatusUpdateEvent `json:"result"`
			}
			frame := task.await("status-update")
			if err := json.Unmarshal([]byte(frame.Data), &got); err != nil {
				t.Fatalf("decode %s: %v", frame.Data, err)
			}
			if got.Result.TaskID != todo.ID || got.Result.Status.State != step.state || got.Result.Final != step.final {
				t.Errorf("status-update = %s, want task %s %s with final=%v", frame.Data, todo.ID, step.state, step.final)
			}
			if !step.final {
				return
			}
			select {
			case f, open := <-task.ch:
				if open {
					t.Errorf("frame after the final one: %+v", f)
				}
			case <-time.After(10 * time.Second):
				t.Error("the stream stayed open after its final event")
			}
		})
		t.Run(step.verb+"/a2a push", func(t *testing.T) {
			select {
			case body := <-pushed:
				var got struct {
					Status a2a.TaskStatus `json:"status"`
				}
				if err := json.Unmarshal(body, &got); err != nil || got.Status.State != step.state {
					t.Errorf("push body = %s (%v), want state %s", body, err, step.state)
				}
			case <-time.After(10 * time.Second):
				t.Error("no push delivery arrived")
			}
		})
	}
}
