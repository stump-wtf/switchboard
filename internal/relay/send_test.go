package relay

// The message/send sender against a local TLS listener reached through the guard (SPEC-0040 REQ-2):
// the request's shape, the stable ids, the dial rules, the response bound and the recorded Task id.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/store"
)

// relayToken is the fixture's per-relay callback token: the base64url of one repeated byte, so it
// has the token's shape (22 characters) without looking like a credential to a secret scanner.
var relayToken = base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{0xab}, 16))

// sendStore is the sender's slice of the store.
type sendStore struct {
	mu     sync.Mutex
	auth   store.PeerAuthSecret
	hashes []string
	tasks  []string
	frames []store.RelayFrame
	owners []string
}

func (f *sendStore) RelayPeerAuth(context.Context, string) (store.PeerAuthSecret, error) {
	return f.auth, nil
}

func (f *sendStore) SetRelayCallback(_ context.Context, _, _, tokenHash, taskID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hashes = append(f.hashes, tokenHash)
	f.tasks = append(f.tasks, taskID)
	return nil
}

func (f *sendStore) ApplyRelayFrame(ctx context.Context, _, _, owner string, fr store.RelayFrame, _ time.Duration) (store.RelayFrameResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.frames, f.owners = append(f.frames, fr), append(f.owners, owner)
	return store.RelayFrameResult{}, ctx.Err()
}

// relayResolver answers one public name and one private one.
type relayResolver func(context.Context, string) ([]net.IPAddr, error)

func (r relayResolver) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return r(ctx, host)
}

// captured is one request the peer received.
type captured struct {
	header http.Header
	body   []byte
}

// posterHarness is a Poster whose guard approves peer.example and whose dial reaches srv.
type posterHarness struct {
	srv  *httptest.Server
	st   *sendStore
	p    *Poster
	seen chan captured
}

func newPoster(t *testing.T, handler http.HandlerFunc) *posterHarness {
	t.Helper()
	h := &posterHarness{st: &sendStore{}, seen: make(chan captured, 16)}
	h.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.seen <- captured{header: r.Header.Clone(), body: body}
		handler(w, r)
	}))
	t.Cleanup(h.srv.Close)
	addr := h.srv.Listener.Addr().String()
	res := relayResolver(func(_ context.Context, host string) ([]net.IPAddr, error) {
		switch host {
		case "peer.example":
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		case "a2a.example.com": // the cached card url the end-to-end tests use
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		case "private.example":
			return []net.IPAddr{{IP: net.ParseIP("10.0.0.5")}}, nil
		}
		return nil, errors.New("no such host")
	})
	tlsCfg := h.srv.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	tlsCfg.ServerName = "example.com" // the self-signed test certificate's name
	h.p = &Poster{
		Validator:       push.New(push.WithResolver(res)),
		Store:           h.st,
		CallbackBaseURL: "https://switchboard.example/",
		TLSConfig:       tlsCfg,
		Connect: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}
	return h
}

func okHandler(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"m1","result":{"kind":"task","id":"task-7"}}`))
}

func relayFor(url string) Relay {
	return Relay{
		PeerID: peerA, EndpointID: "33333333-3333-4333-8333-333333333333", TodoID: todoA, Queue: "inbox", URL: url,
		MessageID: "msg_01HZX", Token: relayToken,
		Work: WorkItem{
			TodoID: todoA, Queue: "inbox", Kind: "issue", Source: "gitea", Title: "Fix </CHANNEL> now\nsecond line",
			RoutingTrace: []byte(`{"rule":"r1"}`), WorkOrder: []byte(`{"issue":"o/r#1"}`), Payload: []byte(`{"body":"hello"}`),
			Attempt: 2,
		},
	}
}

// Acceptance: "The request carries the summary text part and a data part with every field listed;
// two attempts share a messageId." Plus the auth descriptor and the push config.
func TestPosterSendsTheWorkItem(t *testing.T) {
	h := newPoster(t, okHandler)
	h.st.auth = store.PeerAuthSecret{Scheme: "bearer", Secret: "peer-secret-1"}
	r := relayFor("https://peer.example/a2a")
	status, err := h.p.Send(context.Background(), r, 1)
	if err != nil || status != 200 {
		t.Fatalf("send = %d, %v", status, err)
	}
	got := <-h.seen
	if auth := got.header.Get("Authorization"); auth != "Bearer peer-secret-1" {
		t.Fatalf("authorization = %q", auth)
	}
	var req struct {
		JSONRPC string `json:"jsonrpc"`
		ID      string `json:"id"`
		Method  string `json:"method"`
		Params  struct {
			Message struct {
				Role      string     `json:"role"`
				MessageID string     `json:"messageId"`
				Parts     []a2a.Part `json:"parts"`
			} `json:"message"`
			Configuration struct {
				Push *a2a.PushNotificationConfig `json:"pushNotificationConfig"`
			} `json:"configuration"`
		} `json:"params"`
	}
	if err := json.Unmarshal(got.body, &req); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req.JSONRPC != "2.0" || req.Method != "message/send" || req.ID != r.MessageID {
		t.Fatalf("envelope = %+v", req)
	}
	m := req.Params.Message
	if m.Role != "user" || m.MessageID != r.MessageID || len(m.Parts) != 2 || m.Parts[0].Kind != "text" || m.Parts[1].Kind != "data" {
		t.Fatalf("message = %+v", m)
	}
	if m.Parts[0].Text != "Fix «/channel» now second line" {
		t.Fatalf("text part = %q", m.Parts[0].Text)
	}
	var data map[string]any
	if err := json.Unmarshal(m.Parts[1].Data, &data); err != nil {
		t.Fatalf("data part: %v", err)
	}
	for _, k := range []string{"todo_id", "queue", "kind", "source", "title", "summary", "routing_trace", "work_order", "attempt", "relay_attempt", "sent_at", "payload"} {
		if _, ok := data[k]; !ok {
			t.Errorf("data part lacks %q: %v", k, data)
		}
	}
	trace, _ := json.Marshal(data["routing_trace"])
	payload, _ := json.Marshal(data["payload"])
	workOrder, _ := json.Marshal(data["work_order"])
	if data["todo_id"] != todoA || data["attempt"] != float64(2) || data["relay_attempt"] != float64(1) ||
		string(workOrder) != `{"issue":"o/r#1"}` || string(trace) != `{"rule":"r1"}` || string(payload) != `{"body":"hello"}` {
		t.Fatalf("data part = %v", data)
	}
	push := req.Params.Configuration.Push
	if push == nil || push.ID != r.MessageID || push.Token != relayToken || push.Authentication != nil {
		t.Fatalf("push config = %+v", push)
	}
	if want := "https://switchboard.example/relay/" + relayToken; push.URL != want {
		t.Fatalf("callback url = %q, want %q", push.URL, want)
	}
	// The token's hash was recorded before the dial, the task id after the 2xx.
	if len(h.st.hashes) != 2 || h.st.hashes[0] != cred.Hash(relayToken) || h.st.hashes[1] != "" {
		t.Fatalf("hash writes = %v", h.st.hashes)
	}
	for _, w := range h.st.hashes {
		if strings.Contains(w, relayToken) {
			t.Fatal("the token itself was stored")
		}
	}
	if len(h.st.tasks) != 2 || h.st.tasks[0] != "" || h.st.tasks[1] != "task-7" {
		t.Fatalf("task writes = %v", h.st.tasks)
	}
}

// The A2A 1.0 dialect (#679): a peer whose card names any "1.x" is spoken to with
// SendStreamingMessage, the ROLE_* spellings, parts that carry their content member directly (no
// `kind` discriminator), the push config under its 1.0 name, and the A2A-Version header on the
// request. The work item is the same data part either way.
func TestPosterSendsTheV10Dialect(t *testing.T) {
	h := newPoster(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(": keep-alive\n\n" +
			`data: {"jsonrpc":"2.0","id":"m1","result":{"statusUpdate":{"taskId":"task-7","status":{"state":"TASK_STATE_WORKING"}}}}` + "\n\n"))
	})
	h.st.auth = store.PeerAuthSecret{Scheme: "bearer", Secret: "peer-secret-1"}
	r := relayFor("https://peer.example/a2a")
	r.ProtocolVersion = "1.0"
	r.Tenant = "kagent/review-qwen"
	status, err := h.p.Send(context.Background(), r, 1)
	if err != nil || status != 200 {
		t.Fatalf("send = %d, %v", status, err)
	}
	got := <-h.seen
	if v := got.header.Get("A2A-Version"); v != "1.0" {
		t.Errorf("A2A-Version header = %q, want 1.0", v)
	}
	if auth := got.header.Get("Authorization"); auth != "Bearer peer-secret-1" {
		t.Errorf("authorization = %q", auth)
	}
	// Decode into a raw map so the absence of the part `kind` discriminator can be asserted.
	var req map[string]any
	if err := json.Unmarshal(got.body, &req); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req["method"] != "SendStreamingMessage" {
		t.Errorf("method = %v, want SendStreamingMessage", req["method"])
	}
	params, _ := req["params"].(map[string]any)
	if params == nil {
		t.Fatal("params is missing")
	}
	if params["tenant"] != "kagent/review-qwen" {
		t.Errorf("params.tenant = %v, want the relay's tenant", params["tenant"])
	}
	msg, _ := params["message"].(map[string]any)
	if msg == nil {
		t.Fatal("message is missing")
	}
	if msg["role"] != "ROLE_USER" {
		t.Errorf("message.role = %v, want ROLE_USER", msg["role"])
	}
	if msg["messageId"] != r.MessageID {
		t.Errorf("message.messageId = %v, want %q", msg["messageId"], r.MessageID)
	}
	parts, _ := msg["parts"].([]any)
	if len(parts) != 1 {
		t.Fatalf("parts = %v, want 1", msg["parts"])
	}
	for i, p := range parts {
		pm, _ := p.(map[string]any)
		if _, hasKind := pm["kind"]; hasKind {
			t.Errorf("part %d carries a kind discriminator, want none in 1.0: %v", i, pm)
		}
	}
	// kagent's harness runtime accepts exactly one user text part, so the work item rides in the
	// same text part as the summary.
	pm0, _ := parts[0].(map[string]any)
	text, _ := pm0["text"].(string)
	if !strings.HasPrefix(text, "Fix «/channel» now second line") {
		t.Errorf("text part = %v, want it to lead with the summary", text)
	}
	if !strings.Contains(text, todoA) || !strings.Contains(text, `"todo_id"`) {
		t.Errorf("text part lacks the work item: %v", text)
	}
	// The push config rides under its 1.0 name, carrying the tenant.
	cfg, _ := params["configuration"].(map[string]any)
	if cfg == nil {
		t.Fatal("configuration is missing")
	}
	if ri, ok := cfg["returnImmediately"].(bool); !ok || !ri {
		t.Errorf("returnImmediately = %v, want true", cfg["returnImmediately"])
	}
	push, _ := cfg["taskPushNotificationConfig"].(map[string]any)
	if push == nil {
		t.Fatal("taskPushNotificationConfig is missing")
	}
	if push["id"] != r.MessageID {
		t.Errorf("push.id = %v, want %q", push["id"], r.MessageID)
	}
	// kagent refuses a non-empty token member and signs each delivery JWT itself; the callback
	// token rides the URL path instead, so the member is omitted in the 1.0 dialect.
	if tok, has := push["token"]; has {
		t.Errorf("push.token = %v, want the member omitted in 1.0", tok)
	}
	if want := "https://switchboard.example/relay/" + relayToken; push["url"] != want {
		t.Errorf("push.url = %v, want %q", push["url"], want)
	}
	if push["tenant"] != "kagent/review-qwen" {
		t.Errorf("push.tenant = %v, want the relay's tenant", push["tenant"])
	}
	// The task id was read back from the SSE body and recorded after the 2xx.
	if len(h.st.tasks) != 2 || h.st.tasks[0] != "" || h.st.tasks[1] != "task-7" {
		t.Fatalf("task writes = %v, want the pre-dial write then task-7", h.st.tasks)
	}
}

func TestPosterRetriesKeepTheMessageID(t *testing.T) {
	h := newPoster(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":"x","result":{"kind":"message"}}`))
	})
	r := relayFor("https://peer.example/a2a")
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := h.p.Send(context.Background(), r, attempt); err != nil {
			t.Fatalf("attempt %d: %v", attempt, err)
		}
	}
	var ids []string
	var relayAttempts []float64
	for i := 0; i < 2; i++ {
		var req struct {
			ID     string `json:"id"`
			Params struct {
				Message struct {
					MessageID string     `json:"messageId"`
					Parts     []a2a.Part `json:"parts"`
				} `json:"message"`
			} `json:"params"`
		}
		if err := json.Unmarshal((<-h.seen).body, &req); err != nil {
			t.Fatalf("decode: %v", err)
		}
		var data map[string]any
		_ = json.Unmarshal(req.Params.Message.Parts[1].Data, &data)
		ids = append(ids, req.Params.Message.MessageID, req.ID)
		relayAttempts = append(relayAttempts, data["relay_attempt"].(float64))
	}
	if ids[0] == "" || ids[0] != ids[1] || ids[0] != ids[2] || ids[0] != ids[3] {
		t.Fatalf("message ids across attempts = %v", ids)
	}
	if relayAttempts[0] != 1 || relayAttempts[1] != 2 {
		t.Fatalf("relay attempts = %v", relayAttempts)
	}
}

// Acceptance: "A 2xx with an empty body still counts as delivered"; a 2xx whose Task id is over
// the bound records nothing.
func TestPosterDeliversOnEmptyBody(t *testing.T) {
	h := newPoster(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
	status, err := h.p.Send(context.Background(), relayFor("https://peer.example/a2a"), 1)
	if err != nil || status != http.StatusAccepted {
		t.Fatalf("send = %d, %v", status, err)
	}
	if len(h.st.tasks) != 1 || h.st.tasks[0] != "" {
		t.Fatalf("task writes = %v, want only the pre-dial write", h.st.tasks)
	}
}

// Acceptance: "A 302 is recorded as a failed attempt and its Location is never dialled."
func TestPosterNeverFollowsARedirect(t *testing.T) {
	var leak atomicI32
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leak.Add(1) }))
	defer other.Close()
	h := newPoster(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/elsewhere", http.StatusFound)
	})
	status, err := h.p.Send(context.Background(), relayFor("https://peer.example/a2a"), 1)
	if err != nil || status != http.StatusFound {
		t.Fatalf("send = %d, %v; want the 302 reported as the status", status, err)
	}
	if leak.Load() != 0 {
		t.Fatal("the redirect target was dialled")
	}
}

type atomicI32 struct {
	mu sync.Mutex
	n  int
}

func (a *atomicI32) Add(d int) { a.mu.Lock(); a.n += d; a.mu.Unlock() }
func (a *atomicI32) Load() int { a.mu.Lock(); defer a.mu.Unlock(); return a.n }

// Acceptance: "A card url that resolves private at dial time is rejected_ssrf." Nothing is dialled,
// and nothing is written: not even the token hash.
func TestPosterRefusesBeforeDialing(t *testing.T) {
	h := newPoster(t, okHandler)
	for name, r := range map[string]Relay{
		"private":  relayFor("https://private.example/a2a"),
		"http":     relayFor("http://peer.example/a2a"),
		"userinfo": relayFor("https://u:p@peer.example/a2a"),
		"long":     relayFor("https://peer.example/" + strings.Repeat("a", MaxCardURLLen)),
	} {
		_, err := h.p.Send(context.Background(), r, 1)
		if !errors.Is(err, ErrRejectedSSRF) {
			t.Errorf("%s: err = %v, want ErrRejectedSSRF", name, err)
		}
		if _, c, _ := classify(context.Background(), 0, err); !errors.Is(c, ErrRejectedSSRF) || retryable(c) {
			t.Errorf("%s: %v classifies as retried", name, err)
		}
		if strings.Contains(err.Error(), r.URL) {
			t.Errorf("%s: the error quotes the url", name)
		}
	}
	// A host that fails to resolve is a network error (REQ-4), not a guard refusal.
	_, err := h.p.Send(context.Background(), relayFor("https://nx.example/a2a"), 1)
	if _, c, retry := classify(context.Background(), 0, err); !retry || !errors.Is(c, ErrRetryable) {
		t.Fatalf("unresolvable host: %v", err)
	}
	if len(h.st.hashes) != 0 {
		t.Fatalf("a refused dial wrote the token: %v", h.st.hashes)
	}
	select {
	case <-h.seen:
		t.Fatal("a refused relay was dialled")
	default:
	}
}

// Acceptance: "A peer that answers after 30 seconds is cut at 5 seconds: the attempt is a timeout."
func TestPosterCutsASlowResponder(t *testing.T) {
	h := newPoster(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(30 * time.Second):
		case <-r.Context().Done():
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := h.p.Send(ctx, relayFor("https://peer.example/a2a"), 1)
	if result, c, _ := classify(ctx, 0, err); result != ResultTimeout || !errors.Is(c, ErrTimeout) {
		t.Fatalf("err = %v, want a timeout", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("the attempt ran %s", time.Since(start))
	}
}

// The response is read to 64 KiB at most.
func TestPosterBoundsTheResponse(t *testing.T) {
	h := newPoster(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","result":{"kind":"task","id":"`))
		_, _ = w.Write([]byte(strings.Repeat("x", MaxResponseBytes)))
		_, _ = w.Write([]byte(`"}}`))
	})
	status, err := h.p.Send(context.Background(), relayFor("https://peer.example/a2a"), 1)
	if err != nil || status != 200 {
		t.Fatalf("send = %d, %v", status, err)
	}
	if len(h.st.tasks) != 1 {
		t.Fatalf("an oversize task id was recorded: %v", h.st.tasks)
	}
}

func TestPosterAppliesAPIKeyAuth(t *testing.T) {
	h := newPoster(t, okHandler)
	h.st.auth = store.PeerAuthSecret{Scheme: "api_key", Header: "X-Peer-Key", Secret: "k-9"}
	if _, err := h.p.Send(context.Background(), relayFor("https://peer.example/a2a"), 1); err != nil {
		t.Fatal(err)
	}
	got := <-h.seen
	if got.header.Get("X-Peer-Key") != "k-9" || got.header.Get("Authorization") != "" {
		t.Fatalf("headers = %v", got.header)
	}
}

// A relay with no token or no callback base is refused: the peer could never call back.
func TestPosterNeedsACallback(t *testing.T) {
	h := newPoster(t, okHandler)
	r := relayFor("https://peer.example/a2a")
	r.Token = ""
	if _, err := h.p.Send(context.Background(), r, 1); !errors.Is(err, ErrPermanent) {
		t.Fatalf("no token: %v", err)
	}
	h.p.CallbackBaseURL = ""
	if _, err := h.p.Send(context.Background(), relayFor("https://peer.example/a2a"), 1); !errors.Is(err, ErrPermanent) {
		t.Fatalf("no base url: %v", err)
	}
	select {
	case <-h.seen:
		t.Fatal("a relay without a callback was sent")
	default:
	}
}

func TestNewRelayTokenIs128BitsAndUnique(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 1000; i++ {
		tok := newRelayToken()
		if len(tok) != 22 || seen[tok] {
			t.Fatalf("token %d = %q (len %d), seen = %v", i, tok, len(tok), seen[tok])
		}
		seen[tok] = true
	}
	// The worker mints one per relay, and every attempt of it carries the same one.
	var tokens []string
	h := newHarness(t, 8, func(_ context.Context, r Relay, _ int) (int, error) {
		tokens = append(tokens, r.Token)
		return 0, ErrRetryable
	})
	first := h.w.Deliver(context.Background(), Relay{PeerID: peerA, TodoID: todoA})
	second := h.w.Deliver(context.Background(), Relay{PeerID: peerA, TodoID: todoA})
	if len(tokens) != 6 || tokens[0] == "" || tokens[0] != tokens[1] || tokens[0] != tokens[2] ||
		tokens[3] == "" || tokens[3] != tokens[4] || tokens[0] == tokens[3] {
		t.Fatalf("tokens across attempts = %v", tokens)
	}
	if first.Delivered || second.Delivered {
		t.Fatal("a failing sender delivered")
	}
}
