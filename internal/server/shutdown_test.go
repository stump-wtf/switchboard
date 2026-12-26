package server

// Run's shutdown, driven through Run itself: the real listener, router, stores and workers, with
// the lifecycle context cancelled the way SIGTERM cancels it in cmd/switchboard. main exits the
// moment Run returns, so "Run has returned" stands for "the process is gone" throughout: whatever
// is still being served at that point is what a deploy would cut off.
//
// Skipped without SWITCHBOARD_TEST_DATABASE_URL, like every DB-backed suite here.

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/config"
	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/store"
)

// promptShutdown is how long a shutdown with nothing left to answer may take. It sits well under
// the grace period, so a stream that holds Run until the grace runs out fails, and far above what
// closing idle workers costs on a loaded CI runner.
const promptShutdown = 4 * time.Second

// runningServer is one live Run.
type runningServer struct {
	base     string
	client   *http.Client
	stop     context.CancelFunc // what SIGTERM does
	returned chan error         // receives Run's result, once
}

// startRun starts Run against the package's test database on a free port and waits until it
// answers. The database must already be provisioned (newDBRouter).
func startRun(t *testing.T) *runningServer {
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
	addr := probe.Addr().String()
	_ = probe.Close()

	ctx, cancel := context.WithCancel(context.Background())
	s := &runningServer{
		base: "http://" + addr,
		// One connection per request. A pooling client can dial a spare it never uses, and Shutdown
		// waits up to 5 seconds for a new connection to send its first request, so a test would
		// sometimes time that instead. The 100-continue wait never gives up early on a slow runner.
		client:   &http.Client{Transport: &http.Transport{DisableKeepAlives: true, ExpectContinueTimeout: time.Minute}},
		stop:     cancel,
		returned: make(chan error, 1),
	}
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		s.returned <- Run(ctx, config.Config{
			Addr: addr, BaseURL: s.base, DatabaseURL: u.String(), A2AEnabled: true,
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()
	t.Cleanup(func() {
		cancel()
		<-exited // the next test truncates the database Run is using
	})

	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		resp, err := s.client.Get(s.base + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return s
			}
		}
		select {
		case err := <-s.returned:
			t.Fatalf("Run returned before it served anything: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("server never became healthy: %v", err)
		}
	}
}

// waitReturned waits up to d for Run to return cleanly.
func (s *runningServer) waitReturned(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case err := <-s.returned:
		if err != nil {
			t.Errorf("Run returned %v, want nil", err)
		}
	case <-time.After(d):
		t.Errorf("Run had not returned %s after the shutdown began", d)
	}
}

// TestRunAnswersInFlightRequestBeforeReturning: a request being served when the shutdown begins
// gets its whole answer, and Run does not return until it has. The request is a real one, an OAuth
// client registration whose body arrives slowly, and it needs the database after its body is in, so
// it also proves the pool outlives the requests using it.
func TestRunAnswersInFlightRequestBeforeReturning(t *testing.T) {
	newDBRouter(t) // provisions and truncates the database; its router is not used
	s := startRun(t)

	// The server sends 100 Continue when the handler starts reading the body, so this fires exactly
	// when the request is inside the handler, not merely sent.
	serving := make(chan struct{})
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
		Got100Continue: func() { close(serving) },
	})
	body, feed := io.Pipe()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.base+"/oauth/register", body)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Expect", "100-continue")

	type answer struct {
		status int
		body   []byte
		err    error
	}
	answered := make(chan answer, 1)
	go func() {
		resp, err := s.client.Do(req)
		if err != nil {
			answered <- answer{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		answered <- answer{status: resp.StatusCode, body: b, err: err}
	}()
	select {
	case <-serving:
	case a := <-answered:
		t.Fatalf("request ended before its body was sent: %d %s %v", a.status, a.body, a.err)
	case <-time.After(10 * time.Second):
		t.Fatal("the handler never started reading the request")
	}

	s.stop()
	select {
	case err := <-s.returned:
		s.returned <- err // for waitReturned below
		t.Error("Run returned while a request was still being served: the process would have exited and cut it off")
	case <-time.After(time.Second): // the request is simply this slow
	}

	if _, err := io.WriteString(feed, `{"client_name":"slow","redirect_uris":["http://127.0.0.1/callback"]}`); err != nil {
		t.Errorf("send the rest of the body: %v", err)
	}
	_ = feed.Close()
	select {
	case a := <-answered:
		if a.err != nil {
			t.Errorf("in-flight request got no answer: %v", a.err)
			break
		}
		var reg struct {
			ClientID string `json:"client_id"`
		}
		if err := json.Unmarshal(a.body, &reg); a.status != http.StatusCreated || err != nil || reg.ClientID == "" {
			t.Errorf("in-flight request answered %d %q, want 201 with a client_id", a.status, a.body)
		}
	case <-time.After(10 * time.Second):
		t.Error("in-flight request was never answered")
	}
	s.waitReturned(t, promptShutdown)
}

// TestOpenStreamDoesNotHoldUpShutdown: each long-lived stream the server offers is ended when the
// shutdown begins, so it costs a deploy nothing. The end is a clean one (the chunked body is
// terminated), which is what tells a client to reconnect rather than report a broken response.
// Governing: SPEC-0014 REQ "Concurrency Safety", SPEC-0018 REQ "Concurrency Safety", SPEC-0012 REQ
// "Live Updates via SSE".
func TestOpenStreamDoesNotHoldUpShutdown(t *testing.T) {
	const token = "sbk_shutdown_stream_token"
	_, st, ctx := newDBRouter(t)
	human, session := mintSession(t, st, ctx, "shutdown-stream", "Stream Watcher", "stream@example.com")
	ag, err := st.CreateAgent(ctx, human.ID, "streamer", "")
	if err != nil {
		t.Fatalf("create agent: %v", err)
	}
	ep, err := st.CreateEndpoint(ctx, ag.ID, cred.Hash(token), "sbk_shut", "streamer-shutdown", []string{"reviews"}, []string{"claim", "streaming"})
	if err != nil {
		t.Fatalf("vend endpoint: %v", err)
	}
	todo, _, err := st.CreateTodo(ctx, store.CreateTodoParams{
		EndpointID: ep.ID, Queue: "reviews", Source: "github", Kind: "push", Title: "watched", IdempotencyKey: "shutdown-stream",
	})
	if err != nil {
		t.Fatalf("seed todo: %v", err)
	}

	agentReq := func(t *testing.T, method, url, body string) *http.Request {
		t.Helper()
		req, err := http.NewRequest(method, url, strings.NewReader(body))
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json, text/event-stream")
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		return req
	}
	for _, tc := range []struct {
		name string
		open func(t *testing.T, s *runningServer) *http.Request
	}{
		{"web events", func(t *testing.T, s *runningServer) *http.Request {
			req, err := http.NewRequest(http.MethodGet, s.base+"/events", nil)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: session})
			return req
		}},
		{"mcp notifications", func(t *testing.T, s *runningServer) *http.Request {
			mcpURL := s.base + "/mcp/" + ep.Slug
			resp, err := s.client.Do(agentReq(t, http.MethodPost, mcpURL,
				`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"raw","version":"0"}}}`))
			if err != nil {
				t.Fatalf("initialize: %v", err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			req := agentReq(t, http.MethodGet, mcpURL, "")
			req.Header.Set("Mcp-Session-Id", resp.Header.Get("Mcp-Session-Id"))
			return req
		}},
		{"a2a task updates", func(t *testing.T, s *runningServer) *http.Request {
			return agentReq(t, http.MethodPost, s.base+"/a2a/"+ep.Slug+"/",
				`{"jsonrpc":"2.0","id":1,"method":"tasks/resubscribe","params":{"id":"`+todo.ID+`"}}`)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := startRun(t)
			resp, err := s.client.Do(tc.open(t, s))
			if err != nil {
				t.Fatalf("open stream: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if ct := resp.Header.Get("Content-Type"); resp.StatusCode != http.StatusOK || !strings.HasPrefix(ct, "text/event-stream") {
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
				t.Fatalf("open stream: %d %s %s", resp.StatusCode, ct, b)
			}
			ended := make(chan error, 1)
			go func() {
				_, err := io.Copy(io.Discard, resp.Body)
				ended <- err
			}()
			select {
			case err := <-ended:
				t.Fatalf("stream ended on its own before the shutdown: %v", err)
			case <-time.After(200 * time.Millisecond):
			}

			s.stop()
			s.waitReturned(t, promptShutdown)
			select {
			case err := <-ended:
				if err != nil {
					t.Errorf("stream was cut off, not ended: %v", err)
				}
			case <-time.After(time.Second):
				t.Error("the shutdown did not end the stream")
			}
		})
	}
}

// TestServeClosesWhatOutlastsTheGrace: a request that never finishes cannot hold a stop past its
// limit. serve gives up on it, closes its connection, and still reports a clean stop, so Run goes on
// to join its workers.
func TestServeClosesWhatOutlastsTheGrace(t *testing.T) {
	serving, abandoned := make(chan struct{}), make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(serving)
		<-r.Context().Done() // ends only when the connection does
		close(abandoned)
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const grace = 100 * time.Millisecond
	stopped := make(chan error, 1)
	go func() { stopped <- serve(ctx, srv, ln, grace, slog.New(slog.NewTextHandler(io.Discard, nil))) }()

	answered := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String())
		if err == nil {
			_ = resp.Body.Close()
		}
		answered <- err
	}()
	<-serving
	began := time.Now()
	cancel()
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("serve = %v, want nil", err)
		}
		if waited := time.Since(began); waited < grace {
			t.Errorf("serve gave up after %s, before the %s grace", waited, grace)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve is still waiting long after its grace")
	}
	<-abandoned
	if err := <-answered; err == nil {
		t.Error("the abandoned request was answered; it should have been cut off")
	}
}

// TestServeReportsAListenerFailure: a server that stops on its own is an error, not a shutdown.
func TestServeReportsAListenerFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	_ = ln.Close()
	if err := serve(context.Background(), &http.Server{}, ln, time.Second, slog.New(slog.NewTextHandler(io.Discard, nil))); err == nil {
		t.Error("serve on a closed listener returned nil")
	}
}
