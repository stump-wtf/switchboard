package server

// The digest that cannot be written (SPEC-0022 REQ "Presence Error Handling and Audit", scenario
// "Digest write fails"; issue #470). The failure here is a real one: the session's notification
// stream is open and registered, but the test server's write deadline has passed, so the
// transport's own write to the socket fails — no stubbed error return. The digest is logged with
// the endpoint and the reason and dropped, the todos it summarized keep last_ringed_at unset
// because only a written digest marks, and the heartbeat sweep can therefore reach them.

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
)

func TestDigestWriteFailureIsLoggedDroppedAndLeftForTheSweep(t *testing.T) {
	// streamWriteDeadline is how long the stream's socket accepts writes. The session opens well
	// inside it; the digest is written after it has passed. The window has to cover the whole slow
	// fixture setup — the out-transition and the backlog seed each write to the stream, and under a
	// loaded CI runner those landed tens of seconds in. The keep-alive gap has to be wide enough
	// that no tick lands between the deadline passing and the clock-in write: a tick that fires
	// after the deadline fails, and that failed tick is what takes the connection — and with it
	// the session — down, leaving the clock-in with no session to write to. 30s covers the
	// observed setup span; the 90s gap keeps the first tick past every observed clock-in, and the
	// digest write at clock-in is still the first write after the deadline has passed, which is
	// the path under test.
	const streamWriteDeadline = 30 * time.Second
	ctx, f, a := newDigestFixture(t, digestInstanceOpt{
		configure: func(cfg *http.Server) { cfg.WriteTimeout = streamWriteDeadline },
		record:    true,
		keepAlive: 90 * time.Second,
	})

	// Out, then a todo lands while out.
	if _, err := a.st.SetEndpointOverride(ctx, f.ep, store.Override{Presence: presence.Out, By: store.PresenceByAgent}); err != nil {
		t.Fatalf("clock out: %v", err)
	}
	waitSeen(t, ctx, a.st, f.ep, presence.Out)
	ids := seedDigestBacklog(t, ctx, a.st, f.ep, 2)

	// Let the socket's write deadline pass under the still-open stream.
	time.Sleep(streamWriteDeadline + 500*time.Millisecond)

	// Back in: the transition is claimed, counted, and the write to the dead socket fails.
	if _, err := a.st.ClearEndpointOverride(ctx, f.ep); err != nil {
		t.Fatalf("clock in: %v", err)
	}
	waitSeen(t, ctx, a.st, f.ep, presence.In)

	out := a.waitLog(t, "digest write failed; dropped, nothing marked")
	for _, want := range []string{"slug=" + f.slug, "endpoint_id=" + f.ep, "reason=" + presence.ReasonClockIn, "pending=2"} {
		if !strings.Contains(out, want) {
			t.Errorf("the drop's log line is missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, f.token) {
		t.Fatal("the log carries the endpoint's credential")
	}

	// Nothing was marked: only a digest actually written marks its todos.
	for _, id := range ids {
		var attempts int
		var rung *time.Time
		if err := a.pool.QueryRow(ctx, `SELECT ring_attempts, last_ringed_at FROM todos WHERE id = $1`, id).Scan(&attempts, &rung); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		if attempts != 0 || rung != nil {
			t.Fatalf("%s after a dropped digest: attempts = %d rung = %v, want 0 and never rung", id, attempts, rung)
		}
	}

	// So the sweep can retry: with the first backoff from creation elapsed, the next sweep rings
	// the unmarked todo. A digest that HAD been written would have moved last_ringed_at to the
	// digest time and kept the sweep off it for a backoff.
	if _, err := a.pool.Exec(ctx, `UPDATE todos SET created_at = now() - interval '1 day' WHERE id = ANY($1::text[])`, ids); err != nil {
		t.Fatalf("age the backlog: %v", err)
	}
	rung, err := a.st.RingUnclaimed(ctx, []string{f.ep})
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if len(rung) != len(ids) {
		t.Fatalf("the sweep rang %d of %d todos a dropped digest left unmarked", len(rung), len(ids))
	}
	for _, id := range ids {
		var attempts int
		var last *time.Time
		if err := a.pool.QueryRow(ctx, `SELECT ring_attempts, last_ringed_at FROM todos WHERE id = $1`, id).Scan(&attempts, &last); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		if attempts != 1 || last == nil {
			t.Fatalf("%s after the sweep: attempts = %d rung = %v, want 1 and the sweep's time", id, attempts, last)
		}
	}
}
