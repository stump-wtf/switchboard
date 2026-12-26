package server

// The relay worker's post-failure hook (refreshAfterRelayFailure): the third card-refresh trigger
// of SPEC-0039 REQ "Card Cache and Refresh", driven through the real refresher, store and guarded
// fetch. It runs with no owner (the relay holds only the endpoint a delivery named), so it must
// stay bounded: one failed relay is one card fetch, a delivered relay is none, and nothing it does
// can cause another.

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/config"
	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/relay"
	"github.com/stump-wtf/switchboard/internal/store"
)

func TestRelayFailureRefreshesTheCardOnce(t *testing.T) {
	var moved, failing atomic.Bool
	var hits atomic.Int64
	// The hook logs from its own goroutine, so the sink is synchronized.
	logBuf := &syncWriter{}
	log := slog.New(slog.NewTextHandler(logBuf, nil))
	g := newPeerRig(t, nil, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		switch {
		case failing.Load():
			http.Error(w, "x", http.StatusServiceUnavailable)
		case moved.Load():
			_, _ = io.WriteString(w, strings.ReplaceAll(cardJSON(), peerHost+"/a2a/jsonrpc", peerHost+"/moved/jsonrpc"))
		default:
			record(w, nil)
		}
	})
	// The refresher Run builds: the store, and the guarded fetch with its dial step pointed at the
	// rig's card server (the same seam the router's own refresher is given).
	fetch := &a2a.CardFetcher{
		Validator: push.New(push.WithAllowHTTP(true), push.WithResolver(peerResolver{})),
		Connect: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var dl net.Dialer
			return dl.DialContext(ctx, network, strings.TrimPrefix(g.srv.URL, "http://"))
		},
	}
	hook := refreshAfterRelayFailure(newPeerRefresher(g.st, push.New(push.WithAllowHTTP(true), push.WithResolver(peerResolver{})), fetch, config.Config{}, log), log)

	var got peerReg
	decodePeer(t, apiCall(t, g.r, http.MethodPost, "/api/v1/peers", g.bearer, goodCardBody).Body.Bytes(), &got)
	ep := got.Endpoint.ID
	if hits.Load() != 1 {
		t.Fatalf("registration: %d fetches, want 1", hits.Load())
	}
	cardURL := func() (string, string) {
		p, err := g.st.A2APeerByID(g.ctx, ep)
		if err != nil {
			t.Fatalf("read peer: %v", err)
		}
		outcome := "never"
		if p.Refresh != nil {
			outcome = p.Refresh.Outcome
		}
		c, err := a2a.ProjectPeerCard(p.Card)
		if err != nil {
			t.Fatalf("project card: %v", err)
		}
		return c.URL, outcome
	}
	// The hook fetches on its own goroutine: wait for the outcome, bounded.
	await := func(want int64) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for hits.Load() < want && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if n := hits.Load(); n != want {
			t.Fatalf("%d fetches, want %d", n, want)
		}
	}

	// A delivered relay refreshes nothing.
	hook(relay.Delivery{Delivered: true, EndpointID: ep})
	time.Sleep(150 * time.Millisecond)
	if hits.Load() != 1 {
		t.Fatalf("a delivered relay fetched the card (%d fetches)", hits.Load())
	}

	// A failed relay is exactly one fetch, which picks up a card whose url moved.
	moved.Store(true)
	hook(relay.Delivery{Delivered: false, EndpointID: ep})
	await(2)
	// The fetch is counted before its card is written: wait for the write, not just the fetch.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		url, outcome := cardURL()
		if (url == "https://"+peerHost+"/moved/jsonrpc" && outcome == store.CardRefreshOK) || time.Now().After(deadline) {
			if url != "https://"+peerHost+"/moved/jsonrpc" || outcome != store.CardRefreshOK {
				t.Fatalf("after a failed relay: card %q, refresh %q", url, outcome)
			}
			break
		}
	}

	// A failed fetch records the outcome and keeps the card: still exactly one fetch per relay.
	failing.Store(true)
	hook(relay.Delivery{Delivered: false, EndpointID: ep})
	await(3)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, outcome := cardURL(); outcome == store.CardRefreshFailed || time.Now().After(deadline) {
			break
		}
	}
	if url, outcome := cardURL(); url != "https://"+peerHost+"/moved/jsonrpc" || outcome != store.CardRefreshFailed {
		t.Fatalf("after a failed fetch: card %q, refresh %q", url, outcome)
	}
	time.Sleep(150 * time.Millisecond)
	if n := hits.Load(); n != 3 {
		t.Fatalf("a failed relay caused %d fetches in total, want 3 (one per trigger)", n)
	}

	// An endpoint that is not a peer costs no fetch and logs the id only.
	hook(relay.Delivery{Delivered: false, EndpointID: "00000000-0000-0000-0000-000000000000"})
	time.Sleep(150 * time.Millisecond)
	if hits.Load() != 3 || !strings.Contains(logBuf.String(), "card refresh after delivery failure") {
		t.Fatalf("an unknown endpoint: %d fetches, log %q", hits.Load(), logBuf.String())
	}
	if strings.Contains(logBuf.String(), "peer-secret-token-7f3a") || strings.Contains(logBuf.String(), "/card") {
		t.Errorf("the hook's log carries a secret or a URL:\n%s", logBuf.String())
	}
}

// syncWriter is a log sink safe to write from the hook's goroutine and read from the test's.
type syncWriter struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *syncWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}
