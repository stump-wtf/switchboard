package server

// The clock-in digest across instances (SPEC-0022 REQ "Clock-In Digest", issue #466). Two
// complete instances — each its own connection pool, store, MCP handler, presence listener and
// evaluator — share one database and each host a streaming session for the SAME endpoint. A
// presence write on one of them is seen by both, both evaluate, exactly one claims, only the
// claimant broadcasts, and each instance's session receives exactly one digest.
//
// Skips without SWITCHBOARD_TEST_DATABASE_URL; LISTEN needs a live connection.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/db"
	"github.com/stump-wtf/switchboard/internal/mcp"
	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
	"github.com/stump-wtf/switchboard/internal/testdb"
)

const digestTestDB = "switchboard_test_presence_digest"

// digestInstance is one switchboard process: its own pool, store, handler with one streaming
// session, presence listener and evaluator.
// frame is one decoded notifications/claude/channel notification from a session's stream.
type frame struct {
	Method string `json:"method"`
	Params struct {
		Content string            `json:"content"`
		Meta    map[string]string `json:"meta"`
	} `json:"params"`
}

// digestFixture is the shared endpoint both instances host a session for.
type digestFixture struct {
	dsn   string
	ep    string
	slug  string
	token string
}

func newDigestFixture(t *testing.T, opts ...digestInstanceOpt) (context.Context, *digestFixture, *digestInstance) {
	t.Helper()
	dsn := os.Getenv("SWITCHBOARD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SWITCHBOARD_TEST_DATABASE_URL to run the digest tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	t.Cleanup(cancel)
	if err := testdb.Create(ctx, dsn, digestTestDB); err != nil {
		t.Fatalf("create digest test database: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse test dsn: %v", err)
	}
	u.Path = "/" + digestTestDB
	dsn = u.String()
	pool, err := db.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE humans, agents, endpoints, todos, events RESTART IDENTITY CASCADE`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	st := store.New(pool)
	hu, err := st.UpsertHuman(ctx, "https://id.example.com", "digest|two-instances", "Digest Two", "digest@example.test")
	if err != nil {
		t.Fatalf("human: %v", err)
	}
	ag, err := st.CreateAgent(ctx, hu.ID, "digest-two", "")
	if err != nil {
		t.Fatalf("agent: %v", err)
	}
	token, hash, prefix, err := cred.Mint()
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	slug := "digest-two-77777777"
	ep, err := st.CreateEndpoint(ctx, ag.ID, hash, prefix, slug, []string{"reviews"}, []string{"list_todos", "claim"})
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	f := &digestFixture{dsn: dsn, ep: ep.ID, slug: slug, token: token}
	return ctx, f, newDigestInstance(t, ctx, f, opts...)
}

// newDigestInstance starts one more process against the fixture's database, with a session
// holding an open notification stream for the fixture's endpoint.
type digestInstance struct {
	pool   *pgxpool.Pool
	st     *store.Store
	h      *mcp.Handler
	eval   *presenceEvaluator
	frames <-chan frame
	// logs is everything this instance logged, when the test asked for a recording logger.
	logs *lockedBuffer
	// base is the instance's MCP URL for the fixture's endpoint.
	base string
}

// digestInstanceOpt is how a test shapes an instance before it serves: `configure` tweaks the
// test server (a write timeout makes the stream's writes really fail), `record` keeps the log.
type digestInstanceOpt struct {
	configure func(*http.Server)
	record    bool
	// keepAlive overrides the stream's keep-alive comment gap (default 15s). A test that games the
	// socket's write deadline needs the two to cooperate: a tick that fires after the deadline has
	// passed fails, and the failed tick is what takes the connection — and with it the session —
	// down, so the gap has to be wide enough that no tick lands between the deadline passing and
	// the write the test is about.
	keepAlive time.Duration
}

// lockedBuffer is a goroutine-safe bytes.Buffer for a recording slog handler.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// waitLog blocks until want appears in the instance's recorded log, or fails the test.
func (in *digestInstance) waitLog(t *testing.T, want string) string {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if out := in.logs.String(); strings.Contains(out, want) {
			return out
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %q in the instance's log; got:\n%s", want, in.logs.String())
	return ""
}

func newDigestInstance(t *testing.T, ctx context.Context, f *digestFixture, opts ...digestInstanceOpt) *digestInstance {
	t.Helper()
	pool, err := db.Connect(ctx, f.dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	st := store.New(pool)
	var log *slog.Logger
	var lb *lockedBuffer
	if len(opts) > 0 && opts[0].record {
		lb = &lockedBuffer{}
		log = slog.New(slog.NewTextHandler(lb, nil))
	} else {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	h := mcp.New(st, log)
	t.Cleanup(h.Close)
	r := chi.NewRouter()
	r.Mount("/mcp", h.Routes())
	// Unstarted, so an option's server configuration lands before the first request reads it.
	ts := httptest.NewUnstartedServer(r)
	for _, o := range opts {
		if o.configure != nil {
			o.configure(ts.Config)
		}
		if o.keepAlive > 0 {
			h.SetStreamKeepAlive(o.keepAlive)
		}
	}
	ts.Start()
	t.Cleanup(ts.Close)

	eval := newPresenceEvaluator(st, log, h.DeliverDigest)
	lctx, lcancel := context.WithCancel(ctx)
	t.Cleanup(lcancel)
	go listenEndpointPresence(lctx, f.dsn, log, func(nctx context.Context, payload string) {
		onPresenceNotification(nctx, payload, h, eval)
	})

	// The session: initialize over plain HTTP, then the hanging GET that is the stream.
	base := ts.URL + "/mcp/" + f.slug
	init := func() string {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base,
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"raw","version":"0"}}}`))
		if err != nil {
			t.Fatalf("build initialize: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+f.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("initialize: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("initialize status = %d", resp.StatusCode)
		}
		return resp.Header.Get("Mcp-Session-Id")
	}
	sessionID := init()
	if sessionID == "" {
		t.Fatal("initialize response missing Mcp-Session-Id")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base, nil)
	if err != nil {
		t.Fatalf("build stream: %v", err)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Mcp-Session-Id", sessionID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		t.Fatalf("stream status = %d", resp.StatusCode)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	frames := make(chan frame, 32)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		var data strings.Builder
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "data:"):
				data.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
			case line == "":
				if data.Len() > 0 {
					var fr frame
					if json.Unmarshal([]byte(data.String()), &fr) == nil {
						frames <- fr
					}
					data.Reset()
				}
			}
		}
	}()
	// The session must be registered (its request is in flight, so it counts as streaming) and
	// its presence loaded before anything is written. A digest written before the transport has
	// registered the stream would fail and, being at-most-once, never be retried — so the test
	// settles before it starts rather than racing that registration.
	deadline := time.Now().Add(60 * time.Second)
	for !slices.Contains(h.Receivers(), f.ep) {
		if time.Now().After(deadline) {
			t.Fatal("the session never registered on this instance")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(250 * time.Millisecond)
	return &digestInstance{pool: pool, st: st, h: h, eval: eval, frames: frames, logs: lb, base: base}
}

// transitionWatcher counts the transition broadcasts on endpoint_presence for the endpoint, on a
// connection of its own: who claimed, and how many times.
type transitionWatcher struct {
	mu    sync.Mutex
	got   []string
	ready chan struct{}
}

func watchTransitions(t *testing.T, ctx context.Context, dsn, ep string) *transitionWatcher {
	t.Helper()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if _, err := conn.Exec(ctx, `LISTEN endpoint_presence`); err != nil {
		t.Fatalf("listen: %v", err)
	}
	w := &transitionWatcher{ready: make(chan struct{}, 64)}
	// The connection is used by one goroutine only: it is closed after that goroutine has left,
	// never from under it.
	wctx, wcancel := context.WithCancel(ctx)
	done := make(chan struct{})
	t.Cleanup(func() {
		wcancel()
		<-done
		closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	})
	go func() {
		defer close(done)
		for {
			n, err := conn.WaitForNotification(wctx)
			if err != nil {
				return
			}
			id, tr, ok := store.ParsePresenceTransitionPayload(n.Payload)
			if !ok || id != ep || tr == nil {
				continue // a presence write's own notification, or another endpoint's
			}
			w.mu.Lock()
			w.got = append(w.got, tr.To)
			w.mu.Unlock()
			w.ready <- struct{}{}
		}
	}()
	return w
}

func (w *transitionWatcher) transitions() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.got...)
}

// waitSeen blocks until the endpoint's presence_seen is want.
func waitSeen(t *testing.T, ctx context.Context, st *store.Store, ep, want string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		p, err := st.EndpointPresence(ctx, ep)
		if err == nil && p.Seen == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("presence_seen = %q (%v) after 60s, want %q", p.Seen, err, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// expectDigestFrame waits for one digest and checks it; expectQuiet asserts nothing else arrives.
func expectDigestFrame(t *testing.T, name string, frames <-chan frame, pending string) {
	t.Helper()
	select {
	case fr := <-frames:
		m := fr.Params.Meta
		if fr.Method != "notifications/claude/channel" || m["kind"] != "digest" || m["pending"] != pending || m["reason"] != "clock_in" {
			t.Fatalf("%s received %+v, want a clock_in digest for %s todos", name, fr, pending)
		}
		if _, has := m["todo_id"]; has {
			t.Fatalf("%s received a digest naming a todo: %v", name, m)
		}
	case <-time.After(60 * time.Second):
		t.Fatalf("%s: no digest arrived", name)
	}
}

func expectQuiet(t *testing.T, name string, frames <-chan frame) {
	t.Helper()
	select {
	case fr := <-frames:
		t.Fatalf("%s received a second frame for the transition: %+v", name, fr)
	case <-time.After(1500 * time.Millisecond):
	}
}

// SPEC-0022 scenarios "Two instances see the same transition" and "Two instances host sessions
// for one transition": two instances race the same out→in transition. Exactly one claims it, only
// the claimant broadcasts (one transition broadcast per change on the channel), and no session
// receives two digests: each instance delivers one to its own session and neither hears a second.
func TestTwoInstancesRaceOneTransitionAndEachSessionGetsOneDigest(t *testing.T) {
	ctx, f, a := newDigestFixture(t)
	b := newDigestInstance(t, ctx, f)
	w := watchTransitions(t, ctx, f.dsn, f.ep)

	// The endpoint is out — a write on instance A, seen and evaluated by both.
	if _, err := a.st.SetEndpointOverride(ctx, f.ep, store.Override{Presence: presence.Out, By: store.PresenceByAgent}); err != nil {
		t.Fatalf("clock out: %v", err)
	}
	waitSeen(t, ctx, a.st, f.ep, presence.Out)
	expectQuiet(t, "A while out", a.frames)
	expectQuiet(t, "B while out", b.frames)

	// Three todos land while it is out.
	ids := seedDigestBacklog(t, ctx, a.st, f.ep, 3)

	// Clock in — on instance B this time. Both instances evaluate the same instant; one claims.
	if _, err := b.st.ClearEndpointOverride(ctx, f.ep); err != nil {
		t.Fatalf("clock in: %v", err)
	}
	waitSeen(t, ctx, b.st, f.ep, presence.In)
	expectDigestFrame(t, "instance A", a.frames, "3")
	expectDigestFrame(t, "instance B", b.frames, "3")
	expectQuiet(t, "instance A", a.frames)
	expectQuiet(t, "instance B", b.frames)

	// One broadcast per change, sent by the claimant alone: a departure and a return, however
	// many instances evaluated them.
	time.Sleep(300 * time.Millisecond)
	if got := w.transitions(); len(got) != 2 || got[0] != presence.Out || got[1] != presence.In {
		t.Fatalf("transition broadcasts = %v, want exactly [out in]", got)
	}

	// Counted, then marked: the digest spent no ring on the three held todos and moved
	// last_ringed_at on each, so the sweep waits a backoff from the digest. The mark follows the
	// write on the instance that delivered, so like the frame it is waited for, not read at a
	// fixed instant: on a loaded runner it had not landed 3s after the frame (train run 23819).
	//
	// @joestump-agent 12/25/2026 - Waited for the mark instead of reading it once, 3s after
	//   the frames.
	for _, id := range ids {
		waitDigestMarked(t, ctx, a.pool, id)
	}

	// Decided once: a later evaluation on either instance re-delivers nothing.
	a.eval.sweep(ctx)
	b.eval.sweep(ctx)
	expectQuiet(t, "instance A after a sweep", a.frames)
	expectQuiet(t, "instance B after a sweep", b.frames)
}

// waitDigestMarked blocks until the digest's mark is on one todo: no ring spent (ring_attempts 0)
// and last_ringed_at set. A ring spent is final and fails at once. The mark is the instance's last
// step after the write succeeded, so a todo whose frame arrived can still be unmarked for a
// moment; that is what is waited for.
func waitDigestMarked(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		var attempts int
		var rung *time.Time
		err := pool.QueryRow(ctx, `SELECT ring_attempts, last_ringed_at FROM todos WHERE id = $1`, id).Scan(&attempts, &rung)
		if err == nil {
			if attempts != 0 {
				t.Fatalf("%s after the digest: attempts = %d rung = %v, want 0 and the digest time", id, attempts, rung)
			}
			if rung != nil {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s after the digest: attempts = %d rung = %v (%v), want 0 and the digest time", id, attempts, rung, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// seedDigestBacklog puts n verified, push-eligible todos on the endpoint's queue, oldest first.
func seedDigestBacklog(t *testing.T, ctx context.Context, st *store.Store, ep string, n int) []string {
	t.Helper()
	var ids []string
	for i := 0; i < n; i++ {
		_, out, err := st.CreateEventTodos(ctx, store.EventInput{
			Source: "test-source", Family: "webhook", EventType: "ping",
			ExternalID: "digest-two-" + time.Now().Format("150405.000000000") + "-" + strings.Repeat("a", i+1),
			TrustMode:  "signed", Verified: true,
		}, []string{ep}, store.CreateTodoParams{Queue: "reviews", Title: "held while out", Source: "test"})
		if err != nil || len(out) != 1 {
			t.Fatalf("seed todo %d: %v (%d rows)", i, err, len(out))
		}
		ids = append(ids, out[0].Todo.ID)
	}
	return ids
}
