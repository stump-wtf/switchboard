// LISTEN todo_ready — the in-database wakeup loop.
//
// Governing: SPEC-0004 REQ "In-Database Wakeups via LISTEN/NOTIFY". The store emits
// pg_notify('todo_ready', '<endpoint_id>:<queue>') after every durably committed enqueue/re-surface
// (store.notifyTodoReady); this loop is the consumer that turns those notifications into wakeups:
// the web SSE hub refreshes its count regions and the MCP channel doorbell re-rings for
// push-eligible pending todos. Without it the wakeup chain depends entirely on same-process store
// hooks — work enqueued by another process (a second switchboard instance, manual SQL) would sit
// silent until an agent polls. Delivery stays best-effort end to end: the durable queue is the
// ledger, so a missed notification costs latency, never work.
package server

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/stump-wtf/switchboard/internal/store"
)

const (
	// listenChannel is the store's enqueue-wakeup NOTIFY channel; the payload is
	// "<endpoint_id>:<queue>" (store.TodoReadyPayload).
	listenChannel = "todo_ready"
	// listenBackoffMin/Max bound the reconnect backoff after the LISTEN connection drops:
	// exponential from 1s, capped at 30s, reset after any healthy (listening) connection.
	listenBackoffMin = time.Second
	listenBackoffMax = 30 * time.Second
	// nudgeTimeout bounds the store read behind one notification-driven doorbell nudge.
	nudgeTimeout = 3 * time.Second
	// nudgeBatch caps how many pending todos one notification re-rings; anything beyond stays
	// recoverable by pull (list_todos) and by the next notification.
	nudgeBatch = 16
	// doorbellGateTTL is how long a todo id suppresses duplicate doorbells. Long enough to
	// absorb the same-process double-fire (store hook + this loop observing one commit), short
	// enough that a reaper re-surface minutes later rings again.
	doorbellGateTTL = time.Minute
)

// listenTodoReady holds one dedicated LISTEN connection and invokes onReady(payload) for every
// todo_ready notification. Context-managed: it exits when ctx is cancelled (graceful shutdown,
// mirroring the reaper/pruner) and reconnects with capped exponential backoff when the connection
// drops, because a dead listener would silently degrade every cross-process wakeup for the life
// of the process. Governing: SPEC-0004 REQ "In-Database Wakeups via LISTEN/NOTIFY".
func listenTodoReady(ctx context.Context, dsn string, log *slog.Logger, onReady func(ctx context.Context, payload string)) {
	listenNotify(ctx, dsn, listenChannel, log, onReady)
}

// presenceChannel is the store's presence channel (store's presenceNotifyQueue): every endpoint
// presence write sends the endpoint id on it.
const presenceChannel = "endpoint_presence"

// listenEndpointPresence is listenTodoReady for the presence channel. A presence write sends the
// bare endpoint id: the callback refreshes this instance's cached copy of that endpoint's inputs,
// on ANY instance, which is what bounds a cross-instance presence change to seconds (SPEC-0022
// REQ-5 "Held Doorbells": 5 seconds from the broadcast); the periodic re-read in
// presenceRefresher is the bound when a notification is lost. A claimed transition sends
// "<id>|<to>|<changed_at>|<reason>" instead (store.PresenceTransitionPayload), which the callback
// answers with a refresh and, for a return, this instance's clock-in digest (presence_evaluator.go).
func listenEndpointPresence(ctx context.Context, dsn string, log *slog.Logger, onChanged func(ctx context.Context, payload string)) {
	listenNotify(ctx, dsn, presenceChannel, log, onChanged)
}

// presenceRefreshInterval is how often each instance re-reads its endpoints' presence inputs. Well
// inside SPEC-0022's 30-second fallback bound, so a change made the instant after one tick is still
// observed with margin; one small indexed query per tick, nothing per session.
const presenceRefreshInterval = 10 * time.Second

// presenceRefresher re-reads the presence cache on a timer: the safety net for a presence write
// whose notification this instance never received (connection down between LISTEN and the NOTIFY, a
// dropped packet). Context-managed like the reaper. Governing: SPEC-0022 REQ-5 "Held Doorbells".
func presenceRefresher(ctx context.Context, log *slog.Logger, refresh func(ctx context.Context), interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			rctx, cancel := context.WithTimeout(ctx, nudgeTimeout)
			refresh(rctx)
			cancel()
		}
	}
}

func listenNotify(ctx context.Context, dsn, channel string, log *slog.Logger, onNotify func(ctx context.Context, payload string)) {
	backoff := listenBackoffMin
	for ctx.Err() == nil {
		listening, err := runListen(ctx, dsn, channel, log, onNotify)
		if ctx.Err() != nil {
			return // shutdown: the connection error (if any) is just the cancel propagating
		}
		if listening {
			backoff = listenBackoffMin // the connection was healthy; don't punish the retry
		}
		log.Warn("listener disconnected; reconnecting", "channel", channel, "err", err, "backoff", backoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > listenBackoffMax {
			backoff = listenBackoffMax
		}
	}
}

// runListen dials one connection, LISTENs, and blocks delivering notifications until the
// connection or ctx dies. The returned bool reports whether the LISTEN was established (drives
// backoff reset). The deferred Close uses a fresh context because ctx is typically already
// cancelled on the shutdown path.
func runListen(ctx context.Context, dsn, channel string, log *slog.Logger, onReady func(ctx context.Context, payload string)) (bool, error) {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return false, err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()
	if _, err := conn.Exec(ctx, "LISTEN "+channel); err != nil {
		return false, err
	}
	log.Info("listening for notifications", "channel", channel)
	for {
		n, err := conn.WaitForNotification(ctx)
		if err != nil {
			return true, err
		}
		onReady(ctx, n.Payload)
	}
}

// doorbellGate dedups MCP channel doorbells for the same todo across the two wakeup paths: the
// same-process store hook and the LISTEN loop both observe one committed enqueue, and the push
// contract wants a hint, not an echo. Entries expire after ttl so a legitimately re-surfaced todo
// (reaper, retry) rings again. Bounded by construction: expired ids are pruned on use.
type doorbellGate struct {
	mu        sync.Mutex
	ttl       time.Duration
	seen      map[string]time.Time
	lastPrune time.Time
}

func newDoorbellGate(ttl time.Duration) *doorbellGate {
	return &doorbellGate{ttl: ttl, seen: map[string]time.Time{}}
}

// first reports whether id has not been doorbelled within the TTL, recording it when so.
func (g *doorbellGate) first(id string) bool { return g.firstAt(id, time.Now()) }

func (g *doorbellGate) firstAt(id string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	// Prune at most once per TTL so the map cannot grow unboundedly with todo ids (the same
	// bounded-growth posture as the rate limiter's bucket map).
	if now.Sub(g.lastPrune) >= g.ttl {
		g.lastPrune = now
		for k, t := range g.seen {
			if now.Sub(t) > g.ttl {
				delete(g.seen, k)
			}
		}
	}
	if t, ok := g.seen[id]; ok && now.Sub(t) <= g.ttl {
		return false
	}
	g.seen[id] = now
	return true
}

// forget drops id from the gate, so its next ring passes even inside the TTL. The retry scheduler's
// re-queue calls it: a re-queued retry is a new wakeup, not an echo of the ring that announced the
// todo's creation (SPEC-0034 REQ-16).
func (g *doorbellGate) forget(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.seen, id)
}

// doorbellHookStore is the store seam wireDoorbells needs; *store.Store satisfies it.
type doorbellHookStore interface {
	SetTodoDoorbellHook(store.TodoDoorbellHook)
	SetTodoRequeuedHook(store.TodoRequeuedHook)
}

// wireDoorbells connects the store's committed-transition hooks to the doorbell gate. A verified
// creation rings through the gate, which the todo_ready LISTEN loop shares so the two wakeup paths
// never double-ring one todo; a retry re-queue clears the todo's gate entry first, so the wakeup
// that follows it rings even within a minute of the creation ring (SPEC-0034 REQ-16).
func wireDoorbells(st doorbellHookStore, gate *doorbellGate, publish func(store.Todo)) {
	st.SetTodoDoorbellHook(func(t store.Todo) {
		if gate.first(t.ID) {
			publish(t)
		}
	})
	st.SetTodoRequeuedHook(func(t store.Todo) { gate.forget(t.ID) })
}

// doorbellStore is the single store seam the notification-driven doorbell nudge needs;
// *store.Store satisfies it. Narrowed to an interface so the nudge is unit-testable without a
// database.
type doorbellStore interface {
	PendingDoorbellTodos(ctx context.Context, endpointID, queue string, limit int) ([]store.Todo, error)
	PendingDoorbellTodosByQueue(ctx context.Context, queue string, limit int) ([]store.Todo, error)
}

// nudgeDoorbells re-rings the MCP channel doorbell for push-eligible pending todos named by one
// todo_ready notification. The store applies the SPEC-0011 sender gate in SQL (verified delivery
// events only); the doorbellGate drops todos this process already pushed via the store hook, so in
// the common single-process deployment the LISTEN path adds no duplicate noise, while a todo
// enqueued elsewhere still wakes local sessions. Errors are logged and dropped — the durable queue
// is the ledger, so the todo stays claimable by pull.
//
// payload is "<endpoint_id>:<queue>" (store.TodoReadyPayload). The read is scoped to that ONE
// endpoint: a queue-only read pulled every tenant's pending rows on the queue and let the
// per-session publisher discard the rest, which held the tenant boundary but wasted the whole
// nudgeBatch budget on todos this wakeup was not about — one busy endpoint could push every other
// endpoint's todos past the cap and starve them of doorbells. A payload with no endpoint id is a
// legacy/hand-issued notification (an older process mid-deploy, or psql); it falls back to the
// cross-endpoint read so such a wakeup degrades in reach rather than being dropped.
// Governing: ADR-0022, SPEC-0003 REQ "Endpoint Ownership (Tenant Isolation)", SPEC-0004 REQ
// "In-Database Wakeups via LISTEN/NOTIFY".
func nudgeDoorbells(ctx context.Context, st doorbellStore, gate *doorbellGate, publish func(store.Todo), payload string, log *slog.Logger) {
	ctx, cancel := context.WithTimeout(ctx, nudgeTimeout)
	defer cancel()
	// Split on the FIRST colon: the endpoint id is a uuid and colon-free, so everything after it is
	// the queue name verbatim — queue names containing colons survive the round trip.
	endpointID, queue, scoped := strings.Cut(payload, ":")
	var todos []store.Todo
	var err error
	if scoped {
		todos, err = st.PendingDoorbellTodos(ctx, endpointID, queue, nudgeBatch)
	} else {
		queue = payload
		todos, err = st.PendingDoorbellTodosByQueue(ctx, queue, nudgeBatch)
	}
	if err != nil {
		if ctx.Err() == nil {
			log.Warn("todo_ready doorbell nudge", "queue", queue, "endpoint", endpointID, "err", err)
		}
		return
	}
	for _, t := range todos {
		if gate.first(t.ID) {
			publish(t)
		}
	}
}
