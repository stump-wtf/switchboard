package server

// The presence audit trail (SPEC-0022 REQ "Presence Error Handling and Audit"; issue #470),
// asserted once for every writer against PostgreSQL:
//
//   - the agent's clock_out (#464's self verb, over the real MCP transport),
//   - the operator's PUT /presence (#468's route, through the real router),
//   - the shift (#466's evaluator, which nobody triggers).
//
// Each records who made the change and when on the endpoint row, and emits the one structured
// line — "endpoint presence changed" — with the slug, the old and new EFFECTIVE presence, the
// source and `until`. And nothing any presence writer logs carries the endpoint's credential.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
)

// auditLog is what one test recorded from the writers it drove.
type auditLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *auditLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *auditLog) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// assertAuditLine checks that the change emitted the one audit line, with the slug, the old and
// new effective presence, the source and `until`.
func assertAuditLine(t *testing.T, logs, slug, from, to, source string) {
	t.Helper()
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, "msg=\"endpoint presence changed\"") &&
			strings.Contains(l, "slug="+slug+" ") && strings.Contains(l, "from="+from+" ") &&
			strings.Contains(l, "to="+to+" ") && strings.Contains(l, "source="+source+" ") &&
			strings.Contains(l, "until=") {
			return
		}
	}
	t.Fatalf("no audit line for %s going %s → %s by %s with slug, from, to, source and until among:\n%s",
		slug, from, to, source, logs)
}

// assertNoCredential fails if any logged record carries a credential or any part of its body. The
// comparison is on the value; the value is never printed.
//
// Governing: SPEC-0022 REQ "Presence Error Handling and Audit" — no presence operation may log a
// credential.
func assertNoCredential(t *testing.T, logs string, tokens ...string) {
	t.Helper()
	// The fixed type prefix is public; eight characters of the random body identify a token.
	const least = 8
	for _, token := range tokens {
		body := token
		if i := strings.IndexByte(token, '_'); i >= 0 && i < len(token)-least {
			body = token[i+1:]
		}
		for n := len(body); n >= least; n-- {
			for i := 0; i+n <= len(body); i++ {
				if strings.Contains(logs, body[i:i+n]) {
					// The offending line is not printed: it would print the credential.
					t.Fatalf("a log line carries %d characters of an endpoint's credential", n)
				}
			}
		}
	}
}

// auditRow is who and when the endpoint row says last changed its presence.
func auditRow(t *testing.T, ctx context.Context, st *store.Store, ep string) (string, time.Time) {
	t.Helper()
	row, err := st.EndpointPresence(ctx, ep)
	if err != nil {
		t.Fatalf("read the presence row: %v", err)
	}
	if row.ChangedAt == nil {
		t.Fatalf("presence_changed_at was never stamped (by %q)", row.ChangedBy)
	}
	return row.ChangedBy, *row.ChangedAt
}

// Every writer records who and when on the row and emits the one audit line.
//
// Governing: SPEC-0022 REQ "Presence Error Handling and Audit".
func TestPresenceAuditTrailCoversTheAgentTheOperatorAndTheShift(t *testing.T) {
	ctx, f, a := newDigestFixture(t, digestInstanceOpt{record: true})

	// 1. The agent's own verb: clock_out over the real MCP transport. The write notifies this
	// instance, whose evaluator claims the transition.
	if out := rawToolCall(t, ctx, a, f, "clock_out", map[string]any{}); !strings.Contains(out, `"presence":"out"`) {
		t.Fatalf("clock_out: %s", out)
	}
	_ = a.waitLog(t, "msg=\"endpoint presence changed\"")
	if by, at := auditRow(t, ctx, a.st, f.ep); by != "agent" || at.After(time.Now()) || time.Since(at) > time.Minute {
		t.Fatalf("after clock_out the row says changed by %q at %v, want the agent just now", by, at)
	}
	assertAuditLine(t, a.logs.String(), f.slug, "in", "out", "agent")
	assertNoCredential(t, a.logs.String(), f.token)

	// 2. The operator's route, through the real router and OAuth guard. A second endpoint with a
	// real credential, so the guard has something to look for.
	sink := &auditLog{}
	routerLogSink = sink
	t.Cleanup(func() { routerLogSink = nil })
	op := newPresenceFixture(t, "audit")
	token, hash, prefix, err := cred.Mint()
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	ag, err := op.st.CreateAgent(op.ctx, op.human.ID, "audit-mine", "")
	if err != nil {
		t.Fatalf("create agent: %v", err)
	}
	mine, err := op.st.CreateEndpoint(op.ctx, ag.ID, hash, prefix, "audit-mine-ab12cd34", []string{"reviews"}, []string{"list_todos"})
	if err != nil {
		t.Fatalf("vend the audited endpoint: %v", err)
	}
	if code, doc := presenceCall(t, op, http.MethodPut, mine.Slug, "/presence", op.bearer,
		map[string]any{"presence": "out", "until": nil}); code != http.StatusOK {
		t.Fatalf("operator clock out: %d %v", code, doc)
	}
	// The route's instance has no evaluator running in this harness; the periodic one is what
	// records the transition on the row. Run it as the server does.
	evalOp := newPresenceEvaluator(op.st, slog.New(slog.NewTextHandler(sink, nil)), nil)
	evalOp.sweep(op.ctx)
	if by, at := auditRow(t, op.ctx, op.st, mine.ID); by != "operator:"+op.human.ID || at.IsZero() {
		t.Fatalf("after the operator's write the row says changed by %q at %v, want operator:<human_id> now", by, at)
	}
	assertAuditLine(t, sink.text(), mine.Slug, "in", "out", "operator:"+op.human.ID)

	// 3. The shift: nobody triggers it. A window that is over for the day puts the endpoint out
	// as soon as the evaluator looks, and the row says the shift did it.
	if _, err := op.st.ClearEndpointOverride(op.ctx, mine.ID); err != nil {
		t.Fatalf("clear: %v", err)
	}
	evalOp.sweep(op.ctx)
	if code, doc := presenceCall(t, op, http.MethodPut, mine.Slug, "/shift", op.bearer,
		map[string]any{"shift": "Mon-Sun 00:00-00:01"}); code != http.StatusOK {
		t.Fatalf("set shift: %d %v", code, doc)
	}
	evalOp.sweep(op.ctx)
	if by, at := auditRow(t, op.ctx, op.st, mine.ID); by != "shift" || at.IsZero() {
		t.Fatalf("after the shift put the endpoint out the row says changed by %q at %v, want shift now", by, at)
	}
	assertAuditLine(t, sink.text(), mine.Slug, "in", "out", "shift")
	assertNoCredential(t, sink.text(), token)
}

// No presence operation logs a credential: the self verbs (a set, a read, a refused call, an
// invalid argument) and the evaluator run with recording loggers, and nothing they emit carries
// any part of the endpoint's token.
//
// Governing: SPEC-0022 REQ "Presence Error Handling and Audit"; Security Requirements.
func TestNoPresenceOperationLogsACredential(t *testing.T) {
	ctx, f, a := newDigestFixture(t, digestInstanceOpt{record: true})
	for _, call := range []struct {
		verb string
		args map[string]any
	}{
		{"clock_out", map[string]any{}},
		{"clock_in", map[string]any{"for": "2h"}},
		{"presence", map[string]any{}},
		{"clock_out", map[string]any{"endpoint": f.slug}}, // refused: a self verb names nothing
		{"clock_in", map[string]any{"for": "9h"}},         // refused: over the cap
	} {
		// The result is not under test here; the log is. Each write's own evaluation is waited
		// out before the next, so the test has a change whose attribution it can check.
		_ = rawToolCall(t, ctx, a, f, call.verb, call.args)
		if call.verb == "clock_out" && len(call.args) == 0 {
			// The first write's change is claimed before the next: two writes inside one
			// evaluation's latency collapse to "nothing changed" (evaluateOneBy).
			_ = a.waitLog(t, "from=in to=out")
			a.waitIdle(t)
		}
	}
	a.eval.sweep(ctx)
	assertNoCredential(t, a.logs.String(), f.token)
	// The verbs did run: one of them changed the endpoint's presence.
	if by, _ := auditRow(t, ctx, a.st, f.ep); by != "agent" {
		t.Fatalf("no verb changed the endpoint's presence (row says %q), so nothing was under test", by)
	}
}

// waitIdle blocks until the instance's evaluator has finished the evaluation a just-seen audit
// line came from. A notification that arrives while one is in flight is evaluated once that one
// is over (evaluateOneBy), so the test waits for the audit line of each write before the next.
func (a *digestInstance) waitIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		a.eval.mu.Lock()
		busy := len(a.eval.rushing)
		a.eval.mu.Unlock()
		if busy == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the evaluator did not go idle within 10s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// rawToolCall calls one tool on a fresh authenticated session of the fixture's endpoint and returns
// the result's text, or "" when the call failed at the transport.
func rawToolCall(t *testing.T, ctx context.Context, a *digestInstance, f *digestFixture, verb string, args map[string]any) string {
	t.Helper()
	post := func(body, session string) (string, string) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.base, strings.NewReader(body))
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer "+f.token)
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		return resp.Header.Get("Mcp-Session-Id"), readRPC(t, resp)
	}
	session, _ := post(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"audit","version":"0"}}}`, "")
	if session == "" {
		t.Fatal("initialize response missing Mcp-Session-Id")
	}
	post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, session)
	argsJSON, _ := json.Marshal(args)
	_, out := post(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"`+verb+`","arguments":`+string(argsJSON)+`}}`, session)
	return out
}

// readRPC returns the text of a POST's JSON-RPC body, whether it came as JSON or as one SSE event.
func readRPC(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return string(b)
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	var data []string
	for sc.Scan() {
		if line := strings.TrimPrefix(sc.Text(), "data:"); line != sc.Text() {
			data = append(data, strings.TrimSpace(line))
		}
	}
	return strings.Join(data, "\n")
}

// A CLEARED override is recorded against who cleared it, through the real path: the write's
// NOTIFY names its writer, the instance's listener hands it to the evaluator, and the audit line
// says so. Before this story it said `default`, because nothing on the row says who cleared it.
// The two writers are the agent's own clock_in (clearing its clock-out) and an operator's clear
// (the store call, with its writer, that the DELETE /presence route makes). An override that ENDS on its own is found
// by the sweep and is the agent's, with `until` set and the `override_end` reason.
//
// Governing: SPEC-0022 REQ "Presence Error Handling and Audit", scenario "A cleared clock-out is
// recorded against who cleared it" (issue #470).
func TestAClearedOverrideIsAuditedAgainstWhoClearedIt(t *testing.T) {
	ctx, f, a := newDigestFixture(t, digestInstanceOpt{record: true})

	// The agent's clock_in clears its own clock-out: the return is the agent's.
	if out := rawToolCall(t, ctx, a, f, "clock_out", map[string]any{}); !strings.Contains(out, `"presence":"out"`) {
		t.Fatalf("clock_out: %s", out)
	}
	waitSeen(t, ctx, a.st, f.ep, "out")
	_ = a.waitLog(t, "msg=\"endpoint presence changed\"")
	a.waitIdle(t)
	if out := rawToolCall(t, ctx, a, f, "clock_in", map[string]any{}); !strings.Contains(out, `"presence":"in"`) {
		t.Fatalf("clock_in: %s", out)
	}
	waitSeen(t, ctx, a.st, f.ep, "in")
	logs := a.waitLog(t, "to=in")
	if by, _ := auditRow(t, ctx, a.st, f.ep); by != "agent" {
		t.Fatalf("after the agent's clock_in cleared its clock-out the row says changed by %q, want agent", by)
	}
	assertAuditLine(t, logs, f.slug, "out", "in", "agent")

	// The operator's clear: the same store calls the DELETE /presence route makes through
	// writePresenceForHuman, with the writer the route names. (The route itself is driven end to
	// end above, in TestPresenceAuditTrailCoversTheAgentTheOperatorAndTheShift.)
	human := "h1"
	actor := store.PresenceByOperator + ":" + human
	if _, err := a.st.SetEndpointOverride(ctx, f.ep, store.Override{Presence: presence.Out, By: actor}); err != nil {
		t.Fatalf("operator clock out: %v", err)
	}
	waitSeen(t, ctx, a.st, f.ep, "out")
	_ = a.waitLog(t, "source=operator:"+human)
	a.waitIdle(t)
	if _, err := a.st.ClearEndpointOverride(ctx, f.ep, actor); err != nil {
		t.Fatalf("operator clear: %v", err)
	}
	waitSeen(t, ctx, a.st, f.ep, "in")
	logs = a.waitLog(t, "to=in source=operator:"+human)
	assertAuditLine(t, logs, f.slug, "out", "in", actor)
	assertNoCredential(t, a.logs.String(), f.token)

	// An override that ends on its own: the sweep finds it, and it is still the agent's change.
	// Its end is not a wall-clock window the evaluator has to beat: a two-second one needed the
	// NOTIFY's evaluation to land inside it, and on a loaded runner it landed after, found the
	// override already over, and the endpoint never went out (train run 23819). So the override is
	// set without an end, its departure is waited for like every other, and only then is its end
	// written on the row as the instant just after that departure, which is where time passing
	// would have put it: Reason names override_end only for an end the departure preceded.
	//
	// @joestump-agent 12/25/2026 - Ended the timed override on the row after its departure was
	//   seen, instead of racing a two-second window.
	if _, err := a.st.SetEndpointOverride(ctx, f.ep, store.Override{Presence: presence.Out, By: store.PresenceByAgent}); err != nil {
		t.Fatalf("timed clock out: %v", err)
	}
	waitSeen(t, ctx, a.st, f.ep, "out")
	a.waitIdle(t)
	if _, err := a.pool.Exec(ctx, `UPDATE endpoints SET override_until = now() WHERE id = $1`, f.ep); err != nil {
		t.Fatalf("end the timed clock out: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		a.eval.sweep(ctx)
		if p, err := a.st.EndpointPresence(ctx, f.ep); err == nil && p.Seen == "in" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sweep never found the override's end")
		}
		time.Sleep(200 * time.Millisecond)
	}
	if by, _ := auditRow(t, ctx, a.st, f.ep); by != "agent" {
		t.Fatalf("after an agent's override ended the row says changed by %q, want agent", by)
	}
	assertAuditLine(t, a.logs.String(), f.slug, "out", "in", "agent")
}
