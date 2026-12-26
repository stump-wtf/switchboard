package relay

// The callback route over a fake store (SPEC-0040 REQ-3 and its Security Checklist): the token is
// the credential and an unknown one is the router's own 404, the body is bounded and strictly
// decoded before anything is applied, each token is throttled, and the answer names what the
// frame did. The store-backed behaviour is in callback_db_test.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/store"
)

// callbackStore is the route's slice of the store, recording what it was asked.
type callbackStore struct {
	mu       sync.Mutex
	todos    map[string]store.Todo // by token hash
	err      error                 // when set, RelayTodoByToken fails with it
	frames   []store.RelayFrame
	owner    string
	ttl      time.Duration
	outcome  store.RelayFrameOutcome
	after    string
	applyErr error
}

func (f *callbackStore) RelayTodoByToken(_ context.Context, tokenHash string) (store.Todo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return store.Todo{}, f.err
	}
	t, ok := f.todos[tokenHash]
	if !ok {
		return store.Todo{}, store.ErrNotFound
	}
	return t, nil
}

func (f *callbackStore) RelayPeer(context.Context, string) (store.RelayPeer, error) {
	return store.RelayPeer{}, store.ErrNotFound // the lease falls back to the server default
}

func (f *callbackStore) ApplyRelayFrame(_ context.Context, _, id, owner string, fr store.RelayFrame, ttl time.Duration) (store.RelayFrameResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.applyErr != nil {
		return store.RelayFrameResult{}, f.applyErr
	}
	f.frames = append(f.frames, fr)
	f.owner, f.ttl = owner, ttl
	return store.RelayFrameResult{Outcome: f.outcome, Todo: store.Todo{ID: id, State: f.after}}, nil
}

// wrongToken is a well-formed token no relay was ever given: the base64url of one repeated byte.
var wrongToken = "AAAAAAAAAAAAAAAAAAAAAAAAAA"

// callbackToken is the token one relay was given: 22 base64url characters, the shape of a
// 128-bit token, built from bytes no secret scanner mistakes for a credential.
const callbackToken = "VVVVVVVVVVVVVVVVVVVVVVU"

// callbackHarness is the route with a known token resolving to todoA, and its log buffer.
type callbackHarness struct {
	cb   *Callback
	st   *callbackStore
	logs bytes.Buffer
}

func newCallback(t *testing.T, outcome store.RelayFrameOutcome, after string) *callbackHarness {
	t.Helper()
	h := &callbackHarness{st: &callbackStore{todos: map[string]store.Todo{}, outcome: outcome, after: after}}
	h.logs.Reset()
	h.cb = NewCallback(CallbackOptions{Store: h.st, Log: slog.New(slog.NewTextHandler(&h.logs, nil))})
	h.st.todos[cred.Hash(callbackToken)] = store.Todo{ID: todoA, EndpointID: endpointA, Queue: "inbox", State: "claimed"}
	return h
}

func (h *callbackHarness) do(t *testing.T, method, path, body string, header map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.cb.Routes().ServeHTTP(w, req)
	return w
}

const workingFrame = `{"kind":"status-update","taskId":"task-7","status":{"state":"working"}}`

func TestCallbackAppliesAFrame(t *testing.T) {
	h := newCallback(t, store.RelayFrameApplied, "done")
	w := h.do(t, http.MethodPost, "/"+callbackToken, `{"kind":"task","id":"task-7","status":{"state":"completed"},
		"artifacts":[{"artifactId":"a1","parts":[{"kind":"text","text":"the diff"}]}]}`, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", w.Code, w.Body)
	}
	var got callbackResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got != (callbackResponse{Outcome: "applied", TodoState: "done"}) {
		t.Fatalf("response = %q (%v)", w.Body.String(), err)
	}
	fr := h.st.frames[0]
	if h.st.owner != RelayClaimant || h.st.ttl <= 0 {
		t.Fatalf("applied under owner %q with ttl %v, want the relay claimant and a lease", h.st.owner, h.st.ttl)
	}
	if fr.Kind != "task" || fr.State != "completed" || fr.TaskID != "task-7" || !strings.Contains(string(fr.Artifacts), `"the diff"`) {
		t.Fatalf("frame handed to the store = %+v", fr)
	}
}

func TestCallbackAnswers409ForAFrameTheClaimCannotSatisfy(t *testing.T) {
	h := newCallback(t, store.RelayFrameNotHeld, "pending")
	w := h.do(t, http.MethodPost, "/"+callbackToken, workingFrame, nil)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"not_held"`) {
		t.Fatalf("status = %d, body %s, want 409 not_held", w.Code, w.Body)
	}
}

func TestCallbackUnknownTokenIsTheRouterNotFound(t *testing.T) {
	h := newCallback(t, store.RelayFrameApplied, "done")
	// What the same router answers for a path that was never a route, body and status.
	unknown := h.do(t, http.MethodPost, "/"+wrongToken, workingFrame, nil)
	notRoute := h.do(t, http.MethodPost, "/no-such-route-anywhere", workingFrame, nil)
	if unknown.Code != http.StatusNotFound || notRoute.Code != http.StatusNotFound {
		t.Fatalf("unknown token = %d, unknown route = %d, want both 404", unknown.Code, notRoute.Code)
	}
	if unknown.Body.String() != notRoute.Body.String() {
		t.Fatalf("bodies differ: %q vs %q", unknown.Body.String(), notRoute.Body.String())
	}
	if strings.Contains(unknown.Body.String(), "token") || strings.Contains(unknown.Body.String(), "relay") {
		t.Fatalf("the 404 says what was asked for: %q", unknown.Body.String())
	}
	if n := len(h.st.frames); n != 0 {
		t.Fatalf("an unknown token applied %d frames", n)
	}
	// The peer's token, resolved or not, never reaches a log line.
	if strings.Contains(h.logs.String(), wrongToken) || strings.Contains(h.logs.String(), callbackToken) {
		t.Fatal("a log line carries a token")
	}
}

func TestCallbackStoreFailureIs500ForKnownAndUnknownTokensAlike(t *testing.T) {
	h := newCallback(t, store.RelayFrameApplied, "done")
	h.st.err = errors.New("pg: the connection is down")
	a := h.do(t, http.MethodPost, "/"+callbackToken, workingFrame, nil)
	b := h.do(t, http.MethodPost, "/"+wrongToken, workingFrame, nil)
	if a.Code != http.StatusInternalServerError || b.Code != http.StatusInternalServerError || a.Body.String() != b.Body.String() {
		t.Fatalf("known token = %d %q, unknown = %d %q; want the same 500", a.Code, a.Body, b.Code, b.Body)
	}
	if strings.Contains(h.logs.String()+a.Body.String(), "connection is down") && strings.Contains(a.Body.String(), "connection") {
		t.Fatal("the store error's text reached the response")
	}
}

func TestCallbackBoundsTheBodyBeforeApplying(t *testing.T) {
	h := newCallback(t, store.RelayFrameApplied, "done")
	oversize := `{"kind":"status-update","taskId":"task-7","status":{"state":"completed"},"padding":"` + strings.Repeat("a", relayMaxBody()+64) + `"}`
	// Declared up front by Content-Length.
	w := h.do(t, http.MethodPost, "/"+callbackToken, oversize, nil)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("declared oversize: status = %d, want 413", w.Code)
	}
	// Chunked: no Content-Length, so the bound is http.MaxBytesReader's.
	req := httptest.NewRequest(http.MethodPost, "/"+callbackToken, io.NopCloser(strings.NewReader(oversize)))
	req.ContentLength = -1
	w = httptest.NewRecorder()
	h.cb.Routes().ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked oversize: status = %d, want 413", w.Code)
	}
	if n := len(h.st.frames); n != 0 {
		t.Fatalf("an oversize body applied %d frames", n)
	}
	// Exactly at the bound is not over it: a padded valid frame of the full size is decoded.
	at := `{"kind":"status-update","taskId":"task-7","status":{"state":"working"},"metadata":"` + strings.Repeat("a", relayMaxBody()-len(`{"kind":"status-update","taskId":"task-7","status":{"state":"working"},"metadata":""}`)) + `"}`
	if w = h.do(t, http.MethodPost, "/"+callbackToken, at, nil); w.Code != http.StatusOK {
		t.Fatalf("a body of exactly the bound: status = %d, want 200", w.Code)
	}
}

// relayMaxBody returns the route's body bound.
func relayMaxBody() int { return MaxCallbackBodyBytes }

func TestCallbackRefusesWhatIsNotAFrame(t *testing.T) {
	h := newCallback(t, store.RelayFrameApplied, "done")
	for name, body := range map[string]string{
		"empty":          "",
		"not json":       "working on it",
		"two values":     workingFrame + " " + workingFrame,
		"unknown member": `{"kind":"status-update","taskId":"t","status":{"state":"working"},"extra":true}`,
		"unknown state":  `{"kind":"status-update","taskId":"t","status":{"state":"someday"}}`,
	} {
		w := h.do(t, http.MethodPost, "/"+callbackToken, body, nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", name, w.Code)
		}
		if strings.Contains(w.Body.String(), "someday") || strings.Contains(w.Body.String(), "working on it") {
			t.Fatalf("%s: the answer echoes the body: %q", name, w.Body.String())
		}
	}
	if n := len(h.st.frames); n != 0 {
		t.Fatalf("a refused body applied %d frames", n)
	}
}

func TestCallbackIsPostOnlyAndCarriesSecurityHeaders(t *testing.T) {
	h := newCallback(t, store.RelayFrameApplied, "done")
	for _, m := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		if w := h.do(t, m, "/"+callbackToken, "", nil); w.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s: status = %d, want 405", m, w.Code)
		}
	}
	w := h.do(t, http.MethodPost, "/"+callbackToken, workingFrame, nil)
	for k, want := range map[string]string{
		"Content-Security-Policy": "default-src 'none'",
		"X-Frame-Options":         "DENY",
		"X-Content-Type-Options":  "nosniff",
		"Referrer-Policy":         "strict-origin-when-cross-origin",
		"Cache-Control":           "no-store",
	} {
		if got := w.Header().Get(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
}

func TestCallbackThrottlesPerToken(t *testing.T) {
	h := newCallback(t, store.RelayFrameProgress, "claimed")
	now := time.Unix(1_700_000_000, 0)
	clock := func() time.Time { return now }
	h.cb.limiter = newFrameLimiter(1, 3, clock)
	post := func(token string) int { return h.do(t, http.MethodPost, "/"+token, workingFrame, nil).Code }
	for i := 0; i < 3; i++ {
		if c := post(callbackToken); c != http.StatusOK {
			t.Fatalf("frame %d inside the burst: status = %d", i+1, c)
		}
	}
	w := h.do(t, http.MethodPost, "/"+callbackToken, workingFrame, nil)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("status = %d Retry-After %q, want 429 with a Retry-After", w.Code, w.Header().Get("Retry-After"))
	}
	// The bucket is per token: another relay's frames are not starved by this peer's flood.
	if c := post(wrongToken); c != http.StatusNotFound { // throttled would be 429; this one reaches the lookup
		t.Fatalf("a second token under the first one's flood: status = %d, want its own 404", c)
	}
	// A wrong token is throttled by the same rule, so the throttle reveals nothing.
	for i := 0; i < 2; i++ {
		post(wrongToken)
	}
	if c := post(wrongToken); c != http.StatusTooManyRequests {
		t.Fatalf("a wrong token's flood: status = %d, want 429", c)
	}
	now = now.Add(2500 * time.Millisecond) // two tokens refilled at 1/s
	if c := post(callbackToken); c != http.StatusOK {
		t.Fatalf("after the refill: status = %d, want 200", c)
	}
	// Idle buckets are evicted, so one bucket per probed token cannot grow the map without bound.
	now = now.Add(2 * time.Minute)
	post(callbackToken)
	h.cb.limiter.mu.Lock()
	n := len(h.cb.limiter.buckets)
	h.cb.limiter.mu.Unlock()
	if n != 1 {
		t.Fatalf("buckets after eviction = %d, want 1", n)
	}
	if strconv.Itoa(int(1/h.cb.limiter.rate)+1) != h.cb.limiter.retryAfter() {
		t.Fatal("Retry-After does not follow the refill rate")
	}
}

func TestCallbackLogsIdsAndOutcomesOnly(t *testing.T) {
	h := newCallback(t, store.RelayFrameProgress, "claimed")
	const secret = "peer-fixture-value-0002"
	h.do(t, http.MethodPost, "/"+callbackToken,
		`{"kind":"status-update","taskId":"task-7","status":{"state":"working","message":{"role":"agent","parts":[{"kind":"text","text":"`+secret+`"}]}}}`, nil)
	logs := h.logs.String()
	for _, v := range []string{callbackToken, secret, cred.Hash(callbackToken)} {
		if strings.Contains(logs, v) {
			t.Fatalf("a log line carries %q", v)
		}
	}
	if !strings.Contains(logs, todoA) || !strings.Contains(logs, "progress") {
		t.Fatalf("the frame is not logged with the todo and its outcome: %q", logs)
	}
	// The message text is kept, bounded, for the audit row.
	if m := h.st.frames[0].Message; m != secret {
		t.Fatalf("status message = %q", m)
	}
	long := strings.Repeat("é", MaxStatusMessageBytes)
	h.do(t, http.MethodPost, "/"+callbackToken, `{"kind":"status-update","taskId":"t","status":{"state":"failed","message":{"role":"agent","parts":[{"kind":"text","text":"`+long+`"}]}}}`, nil)
	if m := h.st.frames[len(h.st.frames)-1].Message; len(m) > MaxStatusMessageBytes || !strings.HasPrefix(m, "éé") {
		t.Fatalf("the status message was not clipped on a rune boundary: %d bytes", len(m))
	}
}
