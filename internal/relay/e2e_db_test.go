package relay

// End to end over the real store: the store's ready hook hands a verified delivery's todo to the
// trigger, which claims it on the peer's behalf and hands the worker one relay. These are the
// acceptance criteria of issue #647. Skips without SWITCHBOARD_TEST_DATABASE_URL; CI provides it.
//
// Governing: SPEC-0040 REQ-1 (every scenario), ADR-0060 "Confirmation".

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/db"
	"github.com/stump-wtf/switchboard/internal/store"
	"github.com/stump-wtf/switchboard/internal/testdb"
)

func e2ePool(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	dsn := os.Getenv("SWITCHBOARD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SWITCHBOARD_TEST_DATABASE_URL to run the relay end-to-end test")
	}
	ctx := context.Background()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	const testDB = "switchboard_test_relay"
	if u.Path != "/"+testDB {
		// Governing: issue #543 — create is serialized across concurrently running packages.
		if err := testdb.Create(ctx, dsn, testDB); err != nil {
			t.Fatalf("create test database: %v", err)
		}
		u.Path = "/" + testDB
	}
	pool, err := db.Connect(ctx, u.String())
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
	return pool, ctx
}

// e2eEndpoint vends an endpoint for a fresh human and agent. With peer set it is made an A2A peer:
// the transport marker, and a cached card whose `url` is the work intake.
func e2eEndpoint(t *testing.T, ctx context.Context, st *store.Store, label string, peer bool) (humanID, agentID, endpointID string) {
	t.Helper()
	h, err := st.UpsertHuman(ctx, "https://id.example.com", "e2e|"+label, label, label+"@example.test")
	if err != nil {
		t.Fatalf("human: %v", err)
	}
	ag, err := st.CreateAgent(ctx, h.ID, label, "")
	if err != nil {
		t.Fatalf("agent: %v", err)
	}
	_, hash, prefix, err := cred.Mint()
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	ep, err := st.CreateEndpoint(ctx, ag.ID, hash, prefix, label+"-12345678", []string{"inbox"}, []string{"list_todos"})
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	if peer {
		if _, err := st.SetEndpointTransportForHuman(ctx, ep.ID, h.ID, store.TransportA2A); err != nil {
			t.Fatalf("transport: %v", err)
		}
		card, _ := json.Marshal(map[string]any{"name": label, "url": cardURL})
		if err := st.ReplaceAgentCardCache(ctx, ag.ID, h.ID, store.AgentCardCache{Card: card, SourceURL: "https://a2a.example.com/.well-known/agent-card.json", FetchedAt: time.Now()}); err != nil {
			t.Fatalf("card cache: %v", err)
		}
	}
	return h.ID, ag.ID, ep.ID
}

// e2eRelay is a trigger over the real store whose sender records every message/send.
type e2eRelay struct {
	tr     *Trigger
	st     *store.Store
	sends  atomic.Int64
	relays chan Relay
}

// relayWait is how long a test waits for a relay it expects. Generous for a loaded CI runner,
// where a relay's store round trips (peer read, presence, claim) can take seconds.
const relayWait = 20 * time.Second

// e2eStart subscribes a trigger to st's ready hook, beside whatever is already there.
func e2eStart(t *testing.T, st *store.Store, send func(context.Context, Relay, int) (int, error)) *e2eRelay {
	t.Helper()
	return e2eStartClock(t, st, send, nil)
}

// e2eStartClock is e2eStart with the trigger's clock injected, for the presence hold and the
// backlog (SPEC-0040 REQ-6): a test decides "Saturday" rather than waiting for it.
func e2eStartClock(t *testing.T, st *store.Store, send func(context.Context, Relay, int) (int, error), now func() time.Time, queue ...int) *e2eRelay {
	t.Helper()
	queueSize := 16
	if len(queue) > 0 {
		queueSize = queue[0]
	}
	e := &e2eRelay{st: st, relays: make(chan Relay, 64)}
	w := New(Options{
		Sender: &fakeSender{fn: func(ctx context.Context, r Relay, attempt int) (int, error) {
			e.sends.Add(1)
			e.relays <- r
			if send != nil {
				return send(ctx, r, attempt)
			}
			return 200, nil
		}},
		QueueSize: queueSize, Workers: 2, AttemptTimeout: time.Second, Backoff: []time.Duration{5 * time.Millisecond, 5 * time.Millisecond},
	})
	e.tr = NewTrigger(TriggerOptions{Store: st, Worker: w, ClaimTTL: 2 * time.Second, Now: now})
	st.AddTodoReadyHook(e.tr.OnTodoReady)
	go e.tr.Run(context.Background())
	t.Cleanup(e.tr.Stop)
	return e
}

func (e *e2eRelay) waitRelay(t *testing.T) Relay {
	t.Helper()
	select {
	case r := <-e.relays:
		return r
	case <-time.After(relayWait):
		t.Fatal("no relay was sent")
		return Relay{}
	}
}

// assertNoRelay asserts nothing is sent for a moment.
func (e *e2eRelay) assertNoRelay(t *testing.T) {
	t.Helper()
	select {
	case r := <-e.relays:
		t.Fatalf("unexpected relay for todo %s carrying %T", r.TodoID, r.Work)
	case <-time.After(300 * time.Millisecond):
	}
}

// create records a delivery that mints one todo on endpointID, verified or not.
func create(t *testing.T, ctx context.Context, st *store.Store, endpointID, key string, verified bool) store.Todo {
	t.Helper()
	_, td, _, err := st.CreateEventTodo(ctx,
		store.EventInput{Source: "gitea", Family: "webhook", EventType: "issues", ExternalID: key,
			TrustMode: "signed", Verified: verified, Payload: []byte(`{"body":"issue body"}`)},
		store.CreateTodoParams{EndpointID: endpointID, Queue: "inbox", Source: "gitea", Kind: "issue", Title: "issue " + key,
			Payload: []byte(`{"body":"issue body"}`), IdempotencyKey: key})
	if err != nil {
		t.Fatalf("create %s: %v", key, err)
	}
	return td
}

func todoState(t *testing.T, ctx context.Context, st *store.Store, endpointID, id string) store.Todo {
	t.Helper()
	td, err := st.GetTodo(ctx, endpointID, id)
	if err != nil {
		t.Fatalf("get todo: %v", err)
	}
	return td
}

// The relay-held claim closes only to the relay. The MCP verbs act as `agent:<agent_id>`, the owner
// the peer's own credential resolves to, so a session that holds that credential — the widest
// principal there is on the peer's endpoint — can neither complete, fail, heartbeat nor release
// the relay's claim, nor take it over while its lease is live; each is ErrConflict and the todo is
// untouched. A session's own verbs were always fenced by owner, so this widens nothing a session
// could do: it adds an owner no credential resolves to.
func TestE2ERelayHeldClaimIsClosedOnlyToTheRelay(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	_, agentID, peer := e2eEndpoint(t, ctx, st, "peer", true)
	e := e2eStart(t, st, nil)

	td := create(t, ctx, st, peer, "e2e-1", true)
	e.waitRelay(t)
	held := todoState(t, ctx, st, peer, td.ID)
	if held.State != "claimed" || held.Owner != RelayClaimant || held.LeaseExpiresAt == nil || !held.LeaseExpiresAt.After(time.Now()) {
		t.Fatalf("todo is %s/%q with lease %v, want claimed by the relay under a live lease", held.State, held.Owner, held.LeaseExpiresAt)
	}
	session := "agent:" + agentID
	checks := map[string]func() error{
		"complete":  func() error { _, err := st.CompleteTodoWith(ctx, peer, td.ID, session, store.Report{}); return err },
		"fail":      func() error { _, err := st.FailTodoWith(ctx, peer, td.ID, session, store.Report{}); return err },
		"heartbeat": func() error { _, err := st.HeartbeatTodo(ctx, peer, td.ID, session, time.Minute); return err },
		"release":   func() error { _, err := st.ReleaseTodo(ctx, peer, td.ID, session); return err },
		"claim":     func() error { _, err := st.ClaimTodo(ctx, peer, td.ID, session, time.Minute); return err },
	}
	for verb, check := range checks {
		if err := check(); !errors.Is(err, store.ErrConflict) {
			t.Errorf("%s on the relay's claim = %v, want ErrConflict", verb, err)
		}
	}
	// claim_next finds no work while the relay holds the only todo: it is claimed, not pending.
	if next, err := st.ClaimNext(ctx, peer, []string{"inbox"}, session, time.Minute); !errors.Is(err, store.ErrNotFound) || next.ID != "" {
		t.Fatalf("claim_next under the relay's claim = %v, %s; want ErrNotFound", err, next.ID)
	}
	// The relay itself can still extend and give back the claim it holds.
	if _, err := e.tr.HeartbeatClaim(ctx, peer, td.ID); err != nil {
		t.Fatalf("relay heartbeat: %v", err)
	}
	if _, err := st.ReleaseTodo(ctx, peer, td.ID, RelayClaimant); err != nil {
		t.Fatalf("relay release: %v", err)
	}
	if back := todoState(t, ctx, st, peer, td.ID); back.State != "pending" || back.Owner != "" {
		t.Fatalf("todo is %s/%q, want pending with no owner", back.State, back.Owner)
	}
	next, err := st.ClaimNext(ctx, peer, []string{"inbox"}, session, time.Minute)
	if err != nil || next.ID != td.ID {
		t.Fatalf("claim_next after release = %v, %s; want the todo", err, next.ID)
	}
	if e.sends.Load() != 1 {
		t.Fatalf("sends = %d, want 1", e.sends.Load())
	}
}

// Acceptance: "A verified delivery to an a2a endpoint produces one relay; the same delivery to an
// mcp endpoint produces none and rings the doorbell as before." Plus the relay-held claim.
func TestE2EVerifiedDeliveryToPeerRelaysOnce(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	_, agentID, peer := e2eEndpoint(t, ctx, st, "peer", true)
	_, _, mcp := e2eEndpoint(t, ctx, st, "mcp", false)
	e := e2eStart(t, st, nil)
	var doorbells atomic.Int64
	st.SetTodoDoorbellHook(func(store.Todo) { doorbells.Add(1) })

	td := create(t, ctx, st, peer, "e2e-1", true)
	r := e.waitRelay(t)
	if r.PeerID != agentID || r.EndpointID != peer || r.TodoID != td.ID || r.URL != cardURL {
		t.Fatalf("relay = %+v", r)
	}
	wi := r.Work.(WorkItem)
	var payload map[string]string
	if err := json.Unmarshal(wi.Payload, &payload); err != nil || wi.Attempt != 1 || payload["body"] != "issue body" || wi.Title != "issue e2e-1" {
		t.Fatalf("work item = %+v (payload %v)", wi, err)
	}
	held := todoState(t, ctx, st, peer, td.ID)
	if held.State != "claimed" || held.Owner != RelayClaimant {
		t.Fatalf("a relayed todo is %s/%q, want claimed by the relay", held.State, held.Owner)
	}

	// The same delivery to an mcp endpoint: no relay, the doorbell rung.
	create(t, ctx, st, mcp, "e2e-mcp", true)
	e.assertNoRelay(t)
	if e.sends.Load() != 1 || doorbells.Load() != 2 {
		t.Fatalf("sends = %d (want 1), doorbells = %d (want 2)", e.sends.Load(), doorbells.Load())
	}
}

// Acceptance: "An unverified delivery, a deduped redelivery and a heartbeat re-ring each produce no
// relay." They never reach the ready hook, so nothing is claimed either.
func TestE2EGatedDeliveriesRelayNothing(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	_, _, peer := e2eEndpoint(t, ctx, st, "peer", true)
	e := e2eStart(t, st, nil)

	create(t, ctx, st, peer, "e2e-unverified", false)
	td := create(t, ctx, st, peer, "e2e-verified", true)
	e.waitRelay(t)
	create(t, ctx, st, peer, "e2e-verified", true) // redelivery: dedups onto the live todo
	// The heartbeat re-ring of everything pending, as the reaper does it each tick.
	if _, err := st.RingUnclaimed(ctx, nil); err != nil {
		t.Fatalf("ring: %v", err)
	}
	e.assertNoRelay(t)
	if e.sends.Load() != 1 {
		t.Fatalf("sends = %d, want 1", e.sends.Load())
	}
	if held := todoState(t, ctx, st, peer, td.ID); held.Owner != RelayClaimant {
		t.Fatalf("the relay's claim was disturbed: %s/%q", held.State, held.Owner)
	}
	if un := todoState(t, ctx, st, peer, todoIDByKey(t, ctx, pool, "e2e-unverified")); un.State != "pending" || un.Owner != "" {
		t.Fatalf("an unverified todo is %s/%q, want unclaimed pending", un.State, un.Owner)
	}
}

func todoIDByKey(t *testing.T, ctx context.Context, pool *pgxpool.Pool, key string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM todos WHERE idempotency_key = $1`, key).Scan(&id); err != nil {
		t.Fatalf("todo by key: %v", err)
	}
	return id
}

// Acceptance: "Lease expiry re-queues the todo and produces a second relay carrying attempt >= 1."
func TestE2ELeaseExpiryReFiresWithAttempt(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	_, _, peer := e2eEndpoint(t, ctx, st, "peer", true)
	e := e2eStart(t, st, nil)

	td := create(t, ctx, st, peer, "e2e-1", true)
	first := e.waitRelay(t)
	// The peer accepted the relay and died without calling back: its lease lapses, the reaper
	// returns the todo to pending, and the requeue re-fires the relay.
	if _, err := pool.Exec(ctx, `UPDATE todos SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, td.ID); err != nil {
		t.Fatalf("age lease: %v", err)
	}
	if _, err := st.ReapExpired(ctx); err != nil {
		t.Fatalf("reap: %v", err)
	}
	second := e.waitRelay(t)
	if first.MessageID == "" || second.MessageID == "" || first.MessageID == second.MessageID {
		t.Fatalf("message ids %q and %q: each relay is its own", first.MessageID, second.MessageID)
	}
	if a, b := first.Work.(WorkItem).Attempt, second.Work.(WorkItem).Attempt; a != 1 || b < 2 {
		t.Fatalf("attempts = %d then %d, want 1 then >= 2", a, b)
	}
	if held := todoState(t, ctx, st, peer, td.ID); held.State != "claimed" || held.Owner != RelayClaimant {
		t.Fatalf("re-fired todo is %s/%q, want claimed by the relay again", held.State, held.Owner)
	}
	if e.sends.Load() != 2 {
		t.Fatalf("sends = %d, want 2", e.sends.Load())
	}
}

// Acceptance: "A todo already claimed by a session through the peer's credential is not relayed
// and stays that session's."
func TestE2ESessionClaimedTodoIsNotRelayed(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	_, _, peer := e2eEndpoint(t, ctx, st, "peer", true)
	e := e2eStart(t, st, nil)

	td := create(t, ctx, st, peer, "e2e-1", true)
	e.waitRelay(t)
	// The relay's claim lapsed and the todo was re-queued, but a session pulled it with the peer's
	// credential before the trigger reached it: the hook's wake finds it the session's.
	if _, err := pool.Exec(ctx, `UPDATE todos SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, td.ID); err != nil {
		t.Fatalf("age lease: %v", err)
	}
	if _, err := st.ReapExpired(ctx); err != nil {
		t.Fatalf("reap: %v", err)
	}
	e.waitRelay(t) // the requeue re-fire
	if _, err := st.ReleaseTodo(ctx, peer, td.ID, RelayClaimant); err != nil {
		t.Fatalf("release: %v", err)
	}
	if _, err := st.ClaimTodo(ctx, peer, td.ID, "session-1", time.Minute); err != nil {
		t.Fatalf("session claim: %v", err)
	}
	e.tr.OnTodoReady(todoState(t, ctx, st, peer, td.ID), store.ReadyRequeued)
	e.assertNoRelay(t)
	if held := todoState(t, ctx, st, peer, td.ID); held.State != "claimed" || held.Owner != "session-1" {
		t.Fatalf("todo is %s/%q, want still the session's", held.State, held.Owner)
	}
	if e.sends.Load() != 2 {
		t.Fatalf("sends = %d, want the two before the session claimed", e.sends.Load())
	}
}

// Acceptance: "With two instances, one transition yields exactly one message/send." Each instance's
// store fires its own hook for the statement it performed, so only the originating instance wakes;
// and should two ever wake for one transition, the claim lets only one send.
func TestE2ETwoInstancesOneRelay(t *testing.T) {
	pool, ctx := e2ePool(t)
	instance1, instance2 := store.New(pool), store.New(pool)
	_, _, peer := e2eEndpoint(t, ctx, instance1, "peer", true)
	one := e2eStart(t, instance1, nil)
	two := e2eStart(t, instance2, nil)

	create(t, ctx, instance1, peer, "e2e-1", true)
	one.waitRelay(t)
	two.assertNoRelay(t)
	if one.sends.Load() != 1 || two.sends.Load() != 0 {
		t.Fatalf("instance 1 sent %d, instance 2 sent %d, want 1 and 0", one.sends.Load(), two.sends.Load())
	}

	// Should both ever be told about one transition, the claim still lets only one send. The hook
	// is fired by hand because the store gates an unverified delivery before any subscriber.
	td2 := create(t, ctx, instance1, peer, "e2e-2", false)
	for _, tr := range []*Trigger{one.tr, two.tr, one.tr, two.tr} {
		tr.OnTodoReady(td2, store.ReadyCreated)
	}
	// Either instance's sender may win the claim. Neither waiter may fail the test from its
	// goroutine: the loser's waiter would otherwise call Fatal five seconds later, after the test
	// has moved on, and take the whole package down as a panic.
	sent := make(chan Relay, 8)
	waitInstance := func(e *e2eRelay) {
		select {
		case r := <-e.relays:
			sent <- r
		case <-time.After(relayWait):
		}
	}
	go waitInstance(one)
	go waitInstance(two)
	// Bounded on purpose: if neither instance relayed in time, that is a failure to report, not a
	// receive to block on for the rest of the package's timeout.
	var third Relay
	select {
	case third = <-sent:
	case <-time.After(relayWait):
		t.Fatalf("neither instance relayed todo %s in %s", td2.ID, relayWait)
	}
	one.assertNoRelay(t)
	two.assertNoRelay(t)
	if n := one.sends.Load() + two.sends.Load(); n != 2 || third.TodoID != td2.ID {
		t.Fatalf("sends across instances = %d, want 2 for two transitions", n)
	}
}

// Acceptance: "After three failed attempts the todo is pending again and claim_next returns it."
func TestE2EFailedRelayReleasesTheTodo(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	_, _, peer := e2eEndpoint(t, ctx, st, "peer", true)
	var attempts atomic.Int64
	e := e2eStart(t, st, func(context.Context, Relay, int) (int, error) { attempts.Add(1); return 0, ErrRetryable })

	td := create(t, ctx, st, peer, "e2e-1", true)
	e.waitRelay(t)
	deadline := time.Now().Add(relayWait)
	for attempts.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	for time.Now().Before(deadline) {
		if got := todoState(t, ctx, st, peer, td.ID); got.State == "pending" && got.Owner == "" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	released := todoState(t, ctx, st, peer, td.ID)
	if released.State != "pending" || released.Owner != "" || released.Attempt != 0 {
		t.Fatalf("todo after a failed relay = %s/%q attempt %d, want released to pending with its attempt given back", released.State, released.Owner, released.Attempt)
	}
	next, err := st.ClaimNext(ctx, peer, []string{"inbox"}, "session-1", time.Minute)
	if err != nil || next.ID != td.ID {
		t.Fatalf("claim_next = %+v, %v; want the released todo", next, err)
	}
	// The failure is recorded on the attempt the relay opened.
	var summary string
	if err := pool.QueryRow(ctx, `SELECT summary FROM todo_attempts WHERE todo_id = $1 AND outcome = 'released'`, td.ID).Scan(&summary); err != nil {
		t.Fatalf("recorded attempt: %v", err)
	}
	if summary != "relay not delivered: network" {
		t.Fatalf("attempt summary = %q", summary)
	}
}

// End to end with the real sender (issue #648): the ready hook's relay goes out as a
// message/send carrying the work item, and the todo comes back holding the peer's Task id and a
// callback token hash that resolves to it.
func TestE2ERelayPostRecordsTheTaskAndCallback(t *testing.T) {
	pool, ctx := e2ePool(t)
	st := store.New(pool)
	_, _, peer := e2eEndpoint(t, ctx, st, "poster", true)
	h := newPoster(t, okHandler)
	h.p.Store, h.p.CallbackBaseURL = st, "https://switchboard.example"
	w := New(Options{Sender: h.p, QueueSize: 16, Workers: 1, AttemptTimeout: 2 * time.Second})
	tr := NewTrigger(TriggerOptions{Store: st, Worker: w, ClaimTTL: 2 * time.Second})
	st.AddTodoReadyHook(tr.OnTodoReady)
	go tr.Run(ctx)
	t.Cleanup(tr.Stop)

	td := create(t, ctx, st, peer, "e2e-post", true)
	got := <-h.seen
	var req struct {
		Params struct {
			Message struct {
				Parts []struct {
					Kind string          `json:"kind"`
					Data json.RawMessage `json:"data"`
				} `json:"parts"`
			} `json:"message"`
			Configuration struct {
				Push *struct {
					URL string `json:"url"`
				} `json:"pushNotificationConfig"`
			} `json:"configuration"`
		} `json:"params"`
	}
	if err := json.Unmarshal(got.body, &req); err != nil || len(req.Params.Message.Parts) != 2 {
		t.Fatalf("request = %s (%v)", got.body, err)
	}
	var data struct {
		TodoID  string `json:"todo_id"`
		Payload struct {
			Body string `json:"body"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(req.Params.Message.Parts[1].Data, &data); err != nil || data.TodoID != td.ID || data.Payload.Body != "issue body" {
		t.Fatalf("data part = %s", req.Params.Message.Parts[1].Data)
	}
	callback := req.Params.Configuration.Push.URL
	if !strings.HasPrefix(callback, "https://switchboard.example/relay/") || len(strings.TrimPrefix(callback, "https://switchboard.example/relay/")) < 22 {
		t.Fatalf("callback url has no per-relay token")
	}
	token := strings.TrimPrefix(callback, "https://switchboard.example/relay/")
	if found, err := st.RelayTodoByToken(ctx, token); err == nil {
		t.Fatalf("the token itself resolves: %+v", found.ID)
	}
	found, err := st.RelayTodoByToken(ctx, cred.Hash(token))
	if err != nil || found.ID != td.ID {
		t.Fatalf("by token hash = %s, %v", found.ID, err)
	}
	deadline := time.Now().Add(relayWait)
	for time.Now().Before(deadline) && todoState(t, ctx, st, peer, td.ID).A2ATaskID != "task-7" {
		time.Sleep(10 * time.Millisecond)
	}
	if held := todoState(t, ctx, st, peer, td.ID); held.A2ATaskID != "task-7" || held.State != "claimed" || held.Owner != RelayClaimant {
		t.Fatalf("todo after the relay = task %q, %s/%q", held.A2ATaskID, held.State, held.Owner)
	}
}
