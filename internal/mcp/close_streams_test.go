package mcp

import (
	"net/http"
	"testing"
	"time"
)

// TestCloseStreamsEndsStreamsAndKeepsSessions: the first half of a server shutdown ends the hanging
// GETs, including one that arrives after it, while the session still answers a call. Closing the
// session there instead would refuse a call that is already being served.
// Governing: SPEC-0014 REQ "Concurrency Safety".
func TestCloseStreamsEndsStreamsAndKeepsSessions(t *testing.T) {
	h, url, token, _ := newDoorbellHarness(t)
	sess := rawInitialize(t, url, token)
	_, open := sess.openStream()

	h.CloseStreams()
	h.CloseStreams() // idempotent
	waitEnded := func(name string, ended <-chan struct{}) {
		t.Helper()
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s stream stayed open after CloseStreams", name)
		}
	}
	waitEnded("open", open)

	if resp := sess.post(`{"jsonrpc":"2.0","id":2,"method":"ping"}`); resp.StatusCode != http.StatusOK {
		t.Errorf("call after CloseStreams = %d, want 200: the session must outlive its stream", resp.StatusCode)
	}
	_, late := sess.openStream()
	waitEnded("late", late)
}
