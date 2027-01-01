package relay

// The callback route end to end over the real store: a frame moves the relay-held todo through the
// store's own transitions, with its audit row in the same transaction. These are the acceptance
// criteria of issue #649. Skips without SWITCHBOARD_TEST_DATABASE_URL; CI provides it.
//
// Governing: SPEC-0040 REQ-3 (every scenario), REQ-10, ADR-0060 "Confirmation".

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/store"
)

// sameTime compares two optional timestamps.
func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// testLogWriter routes the route's log lines into the test log, so a failed frame shows its cause.
type testLogWriter struct{ t *testing.T }

func (w testLogWriter) Write(p []byte) (int, error) {
	w.t.Log(string(p))
	return len(p), nil
}

// callbackE2E is a relayed todo with its callback route: the todo is claimed by the relay and its
// token hash is recorded, exactly as the sender records it before the first dial.
type callbackE2E struct {
	t     *testing.T
	ctx   context.Context
	pool  *pgxpool.Pool
	st    *store.Store
	e     *e2eRelay
	peer  string
	td    store.Todo
	token string
	cb    *Callback
}

// relayedTodo creates a verified delivery's todo on a peer endpoint, waits for its relay, and
// records the relay's token on the todo as the sender would.
func relayedTodo(t *testing.T) *callbackE2E {
	t.Helper()
	p, ctx := e2ePool(t)
	st := store.New(p)
	_, _, peer := e2eEndpoint(t, ctx, st, "callback", true)
	e := e2eStart(t, st, nil)
	td := create(t, ctx, st, peer, "cb-1", true)
	r := e.waitRelay(t)
	if r.Token == "" {
		t.Fatal("the relay carries no callback token")
	}
	if err := st.SetRelayCallback(ctx, peer, td.ID, cred.Hash(r.Token), "task-7"); err != nil {
		t.Fatalf("record callback: %v", err)
	}
	return &callbackE2E{t: t, ctx: ctx, pool: p, st: st, e: e, peer: peer, td: todoState(t, ctx, st, peer, td.ID),
		token: r.Token, cb: NewCallback(CallbackOptions{Store: st, Log: slog.New(slog.NewTextHandler(testLogWriter{t}, nil))})}
}

// post sends one frame to the route and returns the recorder.
func (c *callbackE2E) post(body string) *httptest.ResponseRecorder {
	c.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/"+c.token, strings.NewReader(body))
	w := httptest.NewRecorder()
	c.cb.Routes().ServeHTTP(w, req)
	return w
}

func (c *callbackE2E) todo() store.Todo {
	c.t.Helper()
	return todoState(c.t, c.ctx, c.st, c.peer, c.td.ID)
}

// interruptedAt reads the todo's interrupt stamp, which store.Todo does not carry.
func (c *callbackE2E) interruptedAt() *time.Time {
	c.t.Helper()
	var at *time.Time
	if err := c.pool.QueryRow(c.ctx, `SELECT interrupted_at FROM todos WHERE id=$1`, c.td.ID).Scan(&at); err != nil {
		c.t.Fatalf("read interrupted_at: %v", err)
	}
	return at
}

// frames is the todo's audit trail, oldest first: outcome, state, artifacts.
func (c *callbackE2E) frames() [][3]string {
	c.t.Helper()
	rows, err := c.pool.Query(c.ctx, `SELECT outcome, state, artifacts::text FROM todo_relay_frames
		WHERE todo_id=$1 ORDER BY id`, c.td.ID)
	if err != nil {
		c.t.Fatalf("read frames: %v", err)
	}
	defer rows.Close()
	var out [][3]string
	for rows.Next() {
		var f [3]string
		if err := rows.Scan(&f[0], &f[1], &f[2]); err != nil {
			c.t.Fatalf("scan frame: %v", err)
		}
		out = append(out, f)
	}
	return out
}

const completedFrame = `{"kind":"task","id":"task-7","contextId":"inbox","status":{"state":"completed"},
	"artifacts":[{"artifactId":"a1","name":"diff","parts":[{"kind":"text","text":"the fix"},{"kind":"data","data":{"files":["a.go"]}}]}]}`

// Acceptance: a `completed` frame with artifacts makes the todo `done` with them in its result; the
// same frame again leaves it `done`.
func TestE2ECallbackCompletionClosesTheTodo(t *testing.T) {
	c := relayedTodo(t)
	if c.td.State != "claimed" || c.td.Owner != RelayClaimant {
		t.Fatalf("before the frame the todo is %s/%q, want the relay's claim", c.td.State, c.td.Owner)
	}
	w := c.post(completedFrame)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"applied"`) || !strings.Contains(w.Body.String(), `"done"`) {
		t.Fatalf("first frame: %d %s", w.Code, w.Body)
	}
	td := c.todo()
	// CompleteTodo keeps the owner on the done row, as it does for any worker: it says who
	// finished the work.
	if td.State != "done" || td.Owner != RelayClaimant || td.CompletedAt == nil {
		t.Fatalf("todo is %s/%q completed %v, want done under the relay claimant", td.State, td.Owner, td.CompletedAt)
	}
	var result struct {
		State     string           `json:"state"`
		TaskID    string           `json:"task_id"`
		Artifacts []map[string]any `json:"artifacts"`
	}
	if err := json.Unmarshal(td.Result, &result); err != nil || result.State != "completed" || result.TaskID != "task-7" || len(result.Artifacts) != 1 {
		t.Fatalf("result = %s (%v), want the completed state, the task id and one artifact", td.Result, err)
	}
	if parts := result.Artifacts[0]["parts"].([]any); len(parts) != 2 {
		t.Fatalf("artifact parts = %v, want the text and the data part", parts)
	}
	// The attempt the relay's claim opened is closed completed in the same transaction.
	attempts, _, _, err := c.st.TodoAttempts(c.ctx, c.peer, c.td.ID, 10)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("attempts = %+v (%v), want one", attempts, err)
	}
	if a := attempts[0]; a.EndedAt == nil || a.Outcome != "completed" || a.Disposition != "done" {
		t.Fatalf("attempt = %+v, want closed completed/done", a)
	}
	// The same frame again: recorded, answered 200, and the todo is still the same done row.
	w = c.post(completedFrame)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"terminal"`) {
		t.Fatalf("repeat frame: %d %s, want 200 terminal", w.Code, w.Body)
	}
	if again := c.todo(); again.State != "done" || again.Result == nil || string(again.Result) != string(td.Result) || !again.CompletedAt.Equal(*td.CompletedAt) {
		t.Fatalf("the repeat mutated the todo: %s %s", again.State, again.Result)
	}
	trail := c.frames()
	if len(trail) != 2 || trail[0][0] != "applied" || trail[1][0] != "terminal" || trail[0][1] != "completed" {
		t.Fatalf("trail = %v, want applied then terminal", trail)
	}
}

// Acceptance: a `failed` frame fails the todo, retry backoff applies, and the retry re-fires the relay.
func TestE2ECallbackFailureFailsTheTodoAndTheRetryRefires(t *testing.T) {
	c := relayedTodo(t)
	w := c.post(`{"kind":"status-update","taskId":"task-7","status":{"state":"failed","message":{"role":"agent","parts":[{"kind":"text","text":"the peer could not run it"}]}},"final":true}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"applied"`) {
		t.Fatalf("failed frame: %d %s", w.Code, w.Body)
	}
	td := c.todo()
	if td.State != "failed" || td.NextRetryAt == nil || !td.NextRetryAt.After(time.Now()) {
		t.Fatalf("todo is %s with retry at %v, want failed under a scheduled backoff", td.State, td.NextRetryAt)
	}
	if len(td.Result) == 0 || !strings.Contains(string(td.Result), "the peer could not run it") {
		t.Fatalf("result = %s, want the peer's reason", td.Result)
	}
	// A second `failed` frame for the failed todo is recorded and mutates nothing.
	if w = c.post(`{"kind":"status-update","taskId":"task-7","status":{"state":"failed"},"final":true}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"terminal"`) {
		t.Fatalf("repeat failed frame: %d %s, want 200 terminal", w.Code, w.Body)
	}
	// The backoff elapses: the retry scheduler re-queues, and the ready hook re-fires the relay with
	// the attempt count.
	if _, err := c.pool.Exec(c.ctx, `UPDATE todos SET next_retry_at = now() - interval '1 second' WHERE id=$1`, td.ID); err != nil {
		t.Fatalf("age the backoff: %v", err)
	}
	if n, err := c.st.RequeueDueRetries(c.ctx); err != nil || n != 1 {
		t.Fatalf("requeue = %d, %v; want 1", n, err)
	}
	r := c.e.waitRelay(t)
	again := c.todo()
	if again.State != "claimed" || again.Owner != RelayClaimant || again.Attempt != 2 {
		t.Fatalf("after the retry the todo is %s/%q attempt %d, want reclaimed by the relay on attempt 2", again.State, again.Owner, again.Attempt)
	}
	if wi, ok := r.Work.(WorkItem); !ok || wi.Attempt != 2 || r.Token == "" || r.Token == c.token {
		t.Fatalf("the re-fired relay = %+v, want attempt 2 and a fresh token", r)
	}
	// The old relay's token still names the todo, but the relay's claim is the new one's; the
	// trail still records what the old token's frames did.
	if trail := c.frames(); len(trail) != 2 {
		t.Fatalf("trail = %v, want the two failed frames", trail)
	}
}

// Acceptance: a `working` frame for a `done` todo is recorded, answered 200, and changes nothing.
func TestE2ECallbackProgressOnATerminalTodoChangesNothing(t *testing.T) {
	c := relayedTodo(t)
	if _, err := c.st.CompleteTodo(c.ctx, c.peer, c.td.ID, RelayClaimant, []byte(`{"manual":true}`)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	done := c.todo()
	for _, body := range []string{`{"kind":"status-update","taskId":"task-7","status":{"state":"working"}}`,
		`{"kind":"artifact-update","taskId":"task-7","artifact":{"artifactId":"late","parts":[{"kind":"text","text":"too late"}]}}`} {
		w := c.post(body)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"terminal"`) || !strings.Contains(w.Body.String(), `"done"`) {
			t.Fatalf("frame %s: %d %s, want 200 terminal/done", body, w.Code, w.Body)
		}
	}
	if td := c.todo(); td.State != "done" || string(td.Result) != `{"manual": true}` || !td.CompletedAt.Equal(*done.CompletedAt) || !sameTime(td.LeaseExpiresAt, done.LeaseExpiresAt) {
		t.Fatalf("a progress frame changed the done todo: %s %s lease %v", td.State, td.Result, td.LeaseExpiresAt)
	}
	if trail := c.frames(); len(trail) != 2 || trail[0][0] != "terminal" || trail[1][0] != "terminal" {
		t.Fatalf("trail = %v, want two terminal records", trail)
	}
}

// A `working` frame on the relay's live claim extends the lease and changes no state; the interrupt
// frames move the todo to their interrupt state under the same claim, and `canceled` closes it.
func TestE2ECallbackProgressInterruptAndCancel(t *testing.T) {
	c := relayedTodo(t)
	before := c.todo()
	w := c.post(`{"kind":"status-update","taskId":"task-7","status":{"state":"working"}}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"progress"`) {
		t.Fatalf("working frame: %d %s", w.Code, w.Body)
	}
	td := c.todo()
	if td.State != "claimed" || td.LeaseExpiresAt == nil || !td.LeaseExpiresAt.After(*before.LeaseExpiresAt) {
		t.Fatalf("after a working frame the todo is %s with lease %v, want claimed and a longer lease than %v", td.State, td.LeaseExpiresAt, before.LeaseExpiresAt)
	}
	for _, state := range []string{"input-required", "auth-required"} {
		w = c.post(`{"kind":"status-update","taskId":"task-7","status":{"state":"` + state + `","message":{"role":"agent","parts":[{"kind":"text","text":"need a decision"}]}},"final":true}`)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"applied"`) {
			t.Fatalf("%s frame: %d %s", state, w.Code, w.Body)
		}
		if td = c.todo(); td.State != state || td.Owner != RelayClaimant || c.interruptedAt() == nil {
			t.Fatalf("todo is %s/%q interrupted %v, want %s under the relay's claim", td.State, td.Owner, c.interruptedAt(), state)
		}
		// The same frame again is a duplicate.
		if w = c.post(`{"kind":"status-update","taskId":"task-7","status":{"state":"` + state + `"}}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"duplicate"`) {
			t.Fatalf("repeat %s frame: %d %s, want 200 duplicate", state, w.Code, w.Body)
		}
	}
	// A `working` frame while interrupted is progress, recorded, and cannot heartbeat an
	// interrupted row (ADR-0046).
	interrupted := c.todo()
	if w = c.post(`{"kind":"status-update","taskId":"task-7","status":{"state":"working"}}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"progress"`) {
		t.Fatalf("working frame while interrupted: %d %s", w.Code, w.Body)
	}
	if td = c.todo(); td.State != "auth-required" || !td.LeaseExpiresAt.Equal(*interrupted.LeaseExpiresAt) {
		t.Fatalf("a working frame changed the interrupted todo: %s lease %v", td.State, td.LeaseExpiresAt)
	}
	w = c.post(`{"kind":"status-update","taskId":"task-7","status":{"state":"canceled"}}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"applied"`) {
		t.Fatalf("canceled frame: %d %s", w.Code, w.Body)
	}
	if td = c.todo(); td.State != "canceled" || td.Owner != "" || c.interruptedAt() != nil {
		t.Fatalf("todo is %s/%q interrupted %v, want canceled with no holder", td.State, td.Owner, c.interruptedAt())
	}
}

// A `completed` frame that follows an interrupt closes the todo: the interrupt goes back to claimed
// and the terminal transition runs on it, in one transaction.
func TestE2ECallbackCompletesAnInterruptedTodo(t *testing.T) {
	c := relayedTodo(t)
	c.post(`{"kind":"status-update","taskId":"task-7","status":{"state":"input-required"}}`)
	// The artifacts streamed before the answer are carried into the result.
	c.post(`{"kind":"artifact-update","taskId":"task-7","artifact":{"artifactId":"streamed","parts":[{"kind":"text","text":"streamed output"}]},"lastChunk":true}`)
	w := c.post(`{"kind":"status-update","taskId":"task-7","status":{"state":"completed"},"final":true}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"applied"`) {
		t.Fatalf("completed frame: %d %s", w.Code, w.Body)
	}
	td := c.todo()
	if td.State != "done" || c.interruptedAt() != nil || !strings.Contains(string(td.Result), "streamed output") {
		t.Fatalf("todo is %s interrupted %v result %s, want done with the streamed artifact", td.State, c.interruptedAt(), td.Result)
	}
}

// A frame for a todo the relay does not hold is refused and leaves the todo alone: answered 409
// and recorded while the relay's token still resolves (the claim was released), and a clean 404
// once a newer claim has cleared the token (#702).
func TestE2ECallbackFrameNotUnderTheRelayClaimIs409(t *testing.T) {
	c := relayedTodo(t)
	if _, err := c.st.ReleaseTodo(c.ctx, c.peer, c.td.ID, RelayClaimant); err != nil {
		t.Fatalf("release: %v", err)
	}
	w := c.post(completedFrame)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"not_held"`) {
		t.Fatalf("frame on a pending todo: %d %s, want 409 not_held", w.Code, w.Body)
	}
	if td := c.todo(); td.State != "pending" || td.Result != nil {
		t.Fatalf("the todo moved: %s %s", td.State, td.Result)
	}
	if trail := c.frames(); len(trail) != 1 || trail[0][0] != "not_held" {
		t.Fatalf("trail = %v, want one not_held record", trail)
	}
	// Once a session holds the todo, the relay's token cannot close it either. A new claim never
	// inherits another claim's task id or callback token (#702), so the old token no longer
	// resolves at all: the route is an unknown callback, a clean 404. The todo stays the session's.
	if _, err := c.st.ClaimTodo(c.ctx, c.peer, c.td.ID, "agent:someone", time.Minute); err != nil {
		t.Fatalf("session claim: %v", err)
	}
	if w = c.post(completedFrame); w.Code != http.StatusNotFound {
		t.Fatalf("frame on a session's claim: %d %s, want 404 (the stale token does not resolve)", w.Code, w.Body)
	}
	if td := c.todo(); td.State != "claimed" || td.Owner != "agent:someone" {
		t.Fatalf("the session's todo moved: %s/%q", td.State, td.Owner)
	}
}

// A frame's transition and its audit row commit together: when the audit insert fails the whole
// transaction rolls back and the todo is untouched (REQ-10).
func TestE2ECallbackTransitionAndAuditAreOneTransaction(t *testing.T) {
	c := relayedTodo(t)
	// Break the audit write only: the outcome CHECK refuses nothing the route sends, so the test
	// makes the table reject the insert by renaming the column it writes.
	if _, err := c.pool.Exec(c.ctx, `ALTER TABLE todo_relay_frames RENAME COLUMN outcome TO outcome_x`); err != nil {
		t.Fatalf("break the audit table: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.pool.Exec(c.ctx, `ALTER TABLE todo_relay_frames RENAME COLUMN outcome_x TO outcome`)
	})
	w := c.post(completedFrame)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d %s, want 500", w.Code, w.Body)
	}
	if td := c.todo(); td.State != "claimed" || td.Owner != RelayClaimant || td.CompletedAt != nil {
		t.Fatalf("the transition committed without its audit row: %s/%q", td.State, td.Owner)
	}
}

// The token resolves through the store, not process memory: a route built on another instance's
// store over the same database finds the todo, and a token that was never given is 404.
func TestE2ECallbackTokenResolvesThroughTheStore(t *testing.T) {
	c := relayedTodo(t)
	other := NewCallback(CallbackOptions{Store: store.New(c.pool)})
	req := httptest.NewRequest(http.MethodPost, "/"+c.token, strings.NewReader(`{"kind":"status-update","taskId":"task-7","status":{"state":"working"}}`))
	w := httptest.NewRecorder()
	other.Routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"progress"`) {
		t.Fatalf("another instance's route: %d %s", w.Code, w.Body)
	}
	req = httptest.NewRequest(http.MethodPost, "/"+wrongToken, strings.NewReader(workingFrame))
	w = httptest.NewRecorder()
	other.Routes().ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("a token no relay was given: %d, want 404", w.Code)
	}
	// A token hash left on a todo by a relay whose claim lapsed still names the todo.
	if td := c.todo(); td.State != "claimed" {
		t.Fatalf("todo is %s, want still claimed", td.State)
	}
}
