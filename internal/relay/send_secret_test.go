package relay

// The peer's secret, its card url and the relay's callback token appear nowhere but where each
// belongs (SPEC-0040 REQ-8): the secret is only ever in the auth header, the url is never in an
// error or a log line, and the token is never outside the callback url in the request body. This
// runs the real Poster through the real worker with a log buffer over the failure paths, where a
// cause's text would most easily leak (the #656 review's test, now committed).

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/store"
)

// secretLog runs one relay through a worker that logs into a buffer and returns what was logged
// plus the delivery.
func runLogged(t *testing.T, h *posterHarness) (Delivery, string) {
	t.Helper()
	var logs bytes.Buffer
	w := New(Options{Sender: h.p, Log: slog.New(slog.NewTextHandler(&logs, nil)), QueueSize: 4, Workers: 1,
		AttemptTimeout: 2 * time.Second, Backoff: []time.Duration{time.Millisecond, time.Millisecond}})
	ctx, cancel := context.WithCancel(context.Background())
	go w.Run(ctx)
	t.Cleanup(w.Stop)
	cancel()
	d := w.Deliver(context.Background(), relayFor("https://peer.example/a2a"))
	return d, logs.String()
}

// assertAbsent fails when any of the three values appears in text.
func assertAbsent(t *testing.T, label, text string, values ...string) {
	t.Helper()
	for _, v := range values {
		if strings.Contains(text, v) {
			t.Errorf("%s contains %q", label, v)
		}
	}
}

func TestPosterSecretAppearsOnlyInTheAuthHeader(t *testing.T) {
	const (
		secret = "peer-fixture-value-0001"
		url    = "https://peer.example/a2a"
	)
	drop := func(w http.ResponseWriter, _ *http.Request) { panic(http.ErrAbortHandler) } // the connection closes mid-attempt
	cases := []struct {
		name    string
		auth    store.PeerAuthSecret
		server  http.HandlerFunc
		refused bool // the descriptor is refused before any dial
	}{
		{"bearer and a dropped connection", store.PeerAuthSecret{Scheme: "bearer", Secret: secret}, drop, false},
		{"bearer and a 500 echoing the secret", store.PeerAuthSecret{Scheme: "bearer", Secret: secret},
			func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"denied for ` + secret + `"}`))
			}, false},
		// Refused before any dial, so nothing is captured and the attempt is not retried.
		{"bearer secret with a line break", store.PeerAuthSecret{Scheme: "bearer", Secret: secret + "\r\nx"}, okHandler, true},
		{"api key with an invalid header name", store.PeerAuthSecret{Scheme: "api_key", Header: "bad header", Secret: secret}, okHandler, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newPoster(t, tc.server)
			h.st.auth = tc.auth
			d, logs := runLogged(t, h)
			if d.Delivered {
				t.Fatal("the relay was delivered")
			}
			errText := ""
			if d.Err != nil {
				errText = d.Err.Error()
			}
			assertAbsent(t, "Delivery.Err", errText, secret, url, relayToken)
			assertAbsent(t, "worker log", logs, secret, url, relayToken)
			select {
			case got := <-h.seen:
				assertAbsent(t, "request body", string(got.body), secret, url)
				assertAbsent(t, "auth header", got.header.Get("Authorization")+got.header.Get("X-API-Key")+got.header.Get("X-Peer-Key"), url, relayToken)
				if !strings.Contains(got.header.Get("Authorization")+got.header.Get("X-API-Key"), secret) {
					t.Error("the secret is not in the auth header")
				}
				if !strings.Contains(string(got.body), relayToken) {
					t.Error("the callback token is not in the request's push config")
				}
			default:
				if tc.refused {
					return // refused before the dial, as intended
				}
				t.Fatal("no request reached the peer")
			}
		})
	}
}
