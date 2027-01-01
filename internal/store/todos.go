package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ErrConflict is returned when a state transition loses a race (e.g. claim an already-claimed todo).
var ErrConflict = errors.New("store: conflict")

// querier is the subset of pgx shared by *pgxpool.Pool and pgx.Tx, so the raw-SQL helpers can run
// either directly on the pool or inside a transaction (e.g. the atomic event+todo insert). ADR-0002.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Todo is a durable work-item (ADR-0007). States: pending → claimed → done|failed.
// EndpointID pins every agent-facing todo to exactly one vended MCP endpoint for its entire
// lifecycle (ADR-0022): the endpoint's owning human is the todo's tenant, and every agent-facing
// query predicates on it so queue-name collisions across endpoints can never leak work across
// tenants. EndpointID is always set — todos.endpoint_id is NOT NULL and there is no system-todo
// exception. Friend approvals, which once motivated a nullable owner, are not todos at all: the
// request is durable in friend_edges and the Board renders pending approvals from that edge.
type Todo struct {
	ID             string
	EndpointID     string // always set — the owning endpoint, NOT NULL in the schema (ADR-0022)
	Queue          string
	Source         string
	Kind           string
	Title          string
	Payload        []byte // raw JSON (jsonb)
	EventID        *int64 // originating inbound event, when webhook-born (links Board feed rows)
	IdempotencyKey string
	Assignee       string
	State          string
	Owner          string
	LeaseExpiresAt *time.Time
	Attempt        int
	MaxAttempts    int
	Result         []byte
	CreatedAt      time.Time
	ClaimedAt      *time.Time
	CompletedAt    *time.Time
	NextRetryAt    *time.Time // scheduled backoff re-queue for a failed-below-cap todo; nil = dead-lettered/none
	// RoutingTrace is how the delivery that minted this todo was routed (routing.Trace JSON), nil for
	// todos that did not come through the routing stage. Governing: SPEC-0020 REQ "Routing Trace"
	// (every todo explains itself).
	RoutingTrace []byte
	// WorkOrder is the switchboard-authored work order (routing.WorkOrder JSON) when a work_order
	// routing action minted this todo, nil otherwise. Governing: ADR-0025, SPEC-0020 REQ "Work Orders".
	WorkOrder []byte
	// Quarantine (SPEC-0026 REQ-6, REQ-7): why the delivery was held (untrusted_actor, rule_fault or
	// rule_action; kept after release as history), the structured detail (actor verdict, fault), and
	// who released it and when. All empty for a todo that was never held.
	QuarantineReason string
	QuarantineDetail []byte
	ReleasedBy       string
	ReleasedAt       *time.Time
	// IssueRef is the tracker issue this todo was minted from, canonicalized "owner/repo#number", and
	// "" for every todo that did not come from a forge issue delivery. It is what an issue-dependency
	// hold is keyed by (migration 0036, todo_blockers.go).
	IssueRef string
	// A2ATaskID is the id of the peer's A2A Task for this todo, read from the 2xx its message/send
	// answered ("" when never relayed or the peer answered none). The callback token is not here:
	// only its hash is stored, and it resolves through RelayTodoByToken. Governing: SPEC-0040
	// REQ-2, REQ-3.
	A2ATaskID string
	// FinalAttempt is the attempt a dead-letter transition closed, set only on the Todo that
	// transition returns and hands to the transition hook; nil everywhere else.
	// Governing: SPEC-0034 REQ-15 "Dead-Letter Context for Notifications".
	FinalAttempt *FinalAttempt
}

// DeadLetter reports whether the todo is a dead letter: failed with no scheduled retry, so nothing
// will re-queue it (FailTodo at the attempt cap, the reaper at the cap, revocation). This is the one
// place the rule lives; every read that reports it calls this rather than re-deriving it from
// attempt and max_attempts. Governing: SPEC-0034 REQ-8 (`dead_letter`), issue #214.
func (t Todo) DeadLetter() bool { return t.State == "failed" && t.NextRetryAt == nil }

const todoCols = `id, endpoint_id::text, queue, COALESCE(source,''), COALESCE(kind,''), title, payload, event_id,
	COALESCE(idempotency_key,''), COALESCE(assignee,''), state, COALESCE(owner,''),
	lease_expires_at, attempt, max_attempts, result, created_at, claimed_at, completed_at,
	next_retry_at, routing_trace, work_order,
	COALESCE(quarantine_reason,''), quarantine_detail, COALESCE(released_by,''), released_at,
	COALESCE(issue_ref,''), COALESCE(a2a_task_id,'')`

// scanTodo scans a todoCols row. extra receives any columns a query returns after todoCols (the
// claim paths' lease-takeover flag).
func scanTodo(row pgx.Row, extra ...any) (Todo, error) {
	var t Todo
	var endpointID *string
	err := row.Scan(append([]any{&t.ID, &endpointID, &t.Queue, &t.Source, &t.Kind, &t.Title, &t.Payload, &t.EventID,
		&t.IdempotencyKey, &t.Assignee, &t.State, &t.Owner, &t.LeaseExpiresAt, &t.Attempt,
		&t.MaxAttempts, &t.Result, &t.CreatedAt, &t.ClaimedAt, &t.CompletedAt, &t.NextRetryAt, &t.RoutingTrace,
		&t.WorkOrder, &t.QuarantineReason, &t.QuarantineDetail, &t.ReleasedBy, &t.ReleasedAt, &t.IssueRef, &t.A2ATaskID}, extra...)...)
	if endpointID != nil {
		t.EndpointID = *endpointID
	}
	return t, err
}

// Retry backoff schedule (SPEC-0003 REQ "Bounded Retries via max_attempts", scheduled backoff): a
// fail below the attempt cap parks the todo in `failed` with next_retry_at = now() + backoff, where
// the backoff doubles per attempt from a 30s base and caps at 15m — attempt 1 → 30s, 2 → 1m,
// 3 → 2m, 4 → 4m, 5 → 8m, 6+ → 15m (cap). The SQL in FailTodo mirrors retryBackoff exactly (same
// base/cap constants, same power-of-two curve) so the Go function is the documented, testable spec
// of the schedule.
const (
	retryBackoffBase = 30 * time.Second
	retryBackoffCap  = 15 * time.Minute
)

// retryBackoff returns the scheduled delay before the given (1-based, just-failed) attempt is
// re-queued. Out-of-range attempts clamp to the base; the doubling curve caps at retryBackoffCap.
func retryBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	d := retryBackoffBase
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= retryBackoffCap {
			return retryBackoffCap
		}
	}
	return d
}

// endpointScope validates a tenant-scope endpoint id before it reaches SQL. Every endpoint-scoped
// query compares `endpoint_id = $n` — a uuid column — against a Go string, so an empty or
// malformed id would surface as a Postgres "invalid input syntax for type uuid" (SQLSTATE 22P02)
// rather than a clean miss. That is both a poor error and an information leak in its own right: it
// distinguishes "you asked with a broken scope" from "no such row" on a path whose entire purpose
// is to make those indistinguishable. Guarding here returns ErrNotFound for mutation/single-row
// reads and an empty result for list reads, which is exactly what a scope owning nothing looks
// like. Governing: ADR-0022, SPEC-0003 REQ "Endpoint Ownership (Tenant Isolation)".
func endpointScope(endpointID string) error {
	if endpointID == "" {
		return ErrNotFound
	}
	if _, err := uuid.Parse(endpointID); err != nil {
		return ErrNotFound
	}
	return nil
}

// CreateTodoParams are the inputs to CreateTodo.
type CreateTodoParams struct {
	EndpointID     string // the owning vended endpoint; pins this todo to its tenant (ADR-0022)
	Queue          string
	Source         string
	Kind           string
	Title          string
	Payload        []byte
	EventID        *int64
	IdempotencyKey string
	Assignee       string
	RoutingTrace   []byte // routing.Trace JSON when the todo came through the routing stage (SPEC-0020)
	// OnceKey, when set on a routed delivery, claims (webhook, key) in routing_once so the delivery
	// mints its todos only if no earlier delivery already claimed the key (ADR-0025).
	OnceKey   string
	WorkOrder []byte // routing.WorkOrder JSON stored on each minted todo (ADR-0025)
	// QuarantineReason, when set, holds the delivery: exactly one todo on the single target (the
	// webhook's owner endpoint), on the quarantine queue, with QuarantineDetail. Governing:
	// SPEC-0026 REQ-6.
	QuarantineReason string
	QuarantineDetail []byte
	// IssueRef and Blockers together mint a held todo: IssueRef is the canonical "owner/repo#number"
	// the todo is about, and Blockers are the tracker issues that keep it waiting. With any blockers
	// the row is inserted in the `blocked` state (never `pending`), so no doorbell, ready hook or wake
	// fires for it, and a second delivery for the same issue folds into the item already waiting
	// instead of minting another. Empty Blockers means no hold: the row is minted `pending` as before.
	// Governing: stump.wtf/switchboard#583, todo_blockers.go.
	IssueRef string
	Blockers []BlockerRef
	// origin overrides Source as the created counter's source label, for callers whose Source is
	// free text (a friend handoff stores the persona name). Metrics-only: never persisted, never
	// shown, and unexported so only store code can set it. See todoMetricSource.
	origin string
}

// todoMetricSources is the bounded set of origins switchboard_todos_created_total labels by name: the
// webhook source types (internal/sourcekind's selectable rows), the operator push API, the dev helper,
// and friend handoffs. Anything else reports as "__other__" (the literal internal/metrics uses; this
// package must not import it), so a caller-chosen string can never become a label value. A selectable
// source type added to that table but not here fails internal/mcp's
// TestWebhookSourceTypesAreMetricSources rather than silently counting as "__other__".
// Governing: SPEC-0023 REQ-3 "Lifecycle counters", REQ-5 "Cardinality".
var todoMetricSources = map[string]bool{
	"gitea": true, "github": true, "stripe": true, "slack": true, "cairn": true, "generic": true,
	"telemetry": true,
	"operator":  true, "dev": true, "friend": true,
}

// IsMetricSource reports whether source is a todo origin the created counter labels by name rather
// than as "__other__". Exported for internal/mcp's drift test: store cannot import mcp, so the check
// that every accepted webhook source type is on the list lives on the importing side.
// Governing: SPEC-0023 REQ-5 "Cardinality", ADR-0028.
func IsMetricSource(source string) bool { return todoMetricSources[source] }

// todoMetricSource maps a creation's params to its bounded source label.
func todoMetricSource(p CreateTodoParams) string {
	src := p.Source
	if p.origin != "" {
		src = p.origin
	}
	if IsMetricSource(src) {
		return src
	}
	return "__other__"
}

// CreateTodo inserts a todo, deduping on (endpoint_id, idempotency_key) among LIVE rows — pending,
// claimed, or a parked retry (failed with an open next_retry_at window); only `done` and true
// dead-letters leave dedup. The bool reports whether a new row was created (false = an existing
// live todo already covers it). ADR-0007; SPEC-0003 REQ "Idempotent Enqueue and Dedup",
// SPEC-0003 REQ "Per-Endpoint Idempotency and Dedup" (ADR-0022: dedup is per-endpoint).
func (s *Store) CreateTodo(ctx context.Context, p CreateTodoParams) (Todo, bool, error) {
	t, created, err := createTodo(ctx, s.pool, p)
	if err == nil && created {
		// Governing: SPEC-0004 REQ "In-Database Wakeups via LISTEN/NOTIFY". Best-effort nudge so an
		// idle worker/UI wakes without polling. The durable queue is the source of truth, so a lost
		// NOTIFY costs only latency, never work — hence the error here is deliberately ignored.
		s.notifyTodoReady(ctx, t.EndpointID, t.Queue)
		s.fireTodoHook("created", t)
		// Governing: SPEC-0023 REQ-3 "Lifecycle counters", ADR-0028. Counted after commit and only
		// for a new row, the hooks' gate: an idempotency dedup is not a creation.
		s.metricsOrNop().TodoCreated(t.Queue, todoMetricSource(p))
	}
	return t, created, err
}

// CreateEventTodo records an accepted delivery and enqueues its todo in ONE transaction, so a failure
// enqueuing the todo can never orphan a persisted event row (and vice-versa). The event id is linked
// onto the todo. On success it returns the event id, the todo, and whether a NEW todo was created
// (false = idempotent duplicate). Governing: SPEC-0002/0004 REQ atomic ingestion — event and todo
// commit together or not at all.
//
// A delivery with no webhook and no explicit owner is owned by its one target endpoint, exactly as
// an operator push records it, so it never lands owner-less (and invisible) by omission.
// Governing: ADR-0038, SPEC-0033 REQ "Owner-Scoped History Reads".
func (s *Store) CreateEventTodo(ctx context.Context, e EventInput, p CreateTodoParams) (int64, Todo, bool, error) {
	if e.EndpointID == "" && e.WebhookID == "" {
		e.EndpointID = p.EndpointID
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, Todo{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once committed; rolls back on any early return

	ev, inserted, err := insertEvent(ctx, tx, e)
	if err != nil {
		return 0, Todo{}, false, err
	}
	p.EventID = &ev.ID
	t, created, err := createTodo(ctx, tx, p)
	if err != nil {
		return 0, Todo{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, Todo{}, false, err
	}
	// Hooks fire only after the durable commit, event before todo, mirroring the Board's
	// lifecycle order (the committed event precedes its todo_created lane movement).
	// Governing: SPEC-0015 REQ "Patch Panel Board".
	if inserted {
		s.fireEventHook(ev)
	}
	if created {
		s.notifyTodoReady(ctx, t.EndpointID, t.Queue)
		s.fireTodoHook("created", t)
		s.metricsOrNop().TodoCreated(t.Queue, todoMetricSource(p)) // Governing: SPEC-0023 REQ-3, ADR-0028
		// Sender gate (SPEC-0011): only a todo whose delivery event passed per-source
		// verification is eligible for a channel push. Plain CreateTodo (no event, e.g. the dev
		// helper) never rings the doorbell — those todos degrade to pull, losing nothing.
		// EXCEPTION (ADR-0023, the basics): a token-trust SELF-MANAGED webhook is authenticated
		// by its unguessable ingest URL (SPEC-0006 — the URL is the credential), so its
		// deliveries ring the doorbell like verified ones do; an anonymous delivery never
		// reaches this path with a token trust mode.
		if e.Verified || e.TrustMode == "token" {
			s.fireDoorbell(t)
			s.fireReady(t, ReadyCreated) // SPEC-0024 REQ-6: same gate, same commit
		}
	}
	return ev.ID, t, created, nil
}

// eventTodos returns every todo a delivery event minted, as already-existing (New=false) rows.
func eventTodos(ctx context.Context, q querier, eventID int64) ([]CreatedTodo, error) {
	rows, err := q.Query(ctx, `SELECT `+todoCols+` FROM todos WHERE event_id = $1 ORDER BY created_at, id`, eventID)
	if err != nil {
		return nil, fmt.Errorf("store: event todos: %w", err)
	}
	defer rows.Close()
	var out []CreatedTodo
	for rows.Next() {
		t, err := scanTodo(rows)
		if err != nil {
			return nil, fmt.Errorf("store: event todos scan: %w", err)
		}
		out = append(out, CreatedTodo{Todo: t, New: false})
	}
	return out, rows.Err()
}

// CreatedTodo pairs a fanned-out todo with whether THIS delivery actually minted it. New is false
// when the row came back from the idempotent-redelivery path — createTodo returned a pre-existing
// live row (pending, claimed, or a parked retry) instead of inserting. Callers need this per-todo,
// not as an aggregate count: a delivery routed to A and B may be new for A and a redelivery for B,
// and only A may ring hooks or the doorbell. Governing: ADR-0022, SPEC-0003 REQ "Per-Endpoint
// Idempotency and Dedup".
type CreatedTodo struct {
	Todo Todo
	New  bool
}

// CreateEventTodos records an accepted delivery and fans it out into N todos — one per target
// endpoint — in ONE transaction, so a failure enqueuing any todo can never orphan a persisted
// event row or leave a partial fan-out (SPEC-0002/0004 atomic ingestion generalized to N targets;
// ADR-0022 deterministic route fan-out). The event id is linked onto every todo. Each target
// endpoint gets its own todo with an independently-namespaced idempotency key (per-target dedup),
// so the same delivery routed to A and B produces two todos that each dedup independently across
// redeliveries.
//
// On success it returns the event id and the N results in target order, each carrying its own New
// flag. Hooks and the doorbell fire ONLY for genuinely new rows: fireTodoHook is NOT covered by the
// server's doorbellGate, so firing "created" on an idempotent redelivery would push a spurious
// lifecycle frame to the operator Board for work that did not actually appear.
// Governing: ADR-0022, SPEC-0001 REQ "Deterministic Route Fan-Out (Token-Free)".
func (s *Store) CreateEventTodos(ctx context.Context, e EventInput, targetEndpointIDs []string, p CreateTodoParams) (int64, []CreatedTodo, error) {
	id, out, _, err := s.CreateRoutedEventTodos(ctx, e, false, targetEndpointIDs, p)
	return id, out, err
}

// CreateRoutedEventTodos is CreateIntakeEventTodos with a drop flag: drop true records the delivery
// as dropped unless e.Disposition already names a withheld outcome. The returned bool reports that
// the delivery was withheld (dropped or faulted, now or by its original delivery), so no todo was
// minted. Governing: SPEC-0020 REQ "Drop Action Semantics", design "Drop semantics: spend the dedup
// slot, keep the receipt"; ADR-0024.
func (s *Store) CreateRoutedEventTodos(ctx context.Context, e EventInput, drop bool, targetEndpointIDs []string, p CreateTodoParams) (int64, []CreatedTodo, bool, error) {
	if drop && e.Disposition == "" {
		e.Disposition = DispositionDropped
	}
	id, out, disp, err := s.CreateIntakeEventTodos(ctx, e, targetEndpointIDs, p)
	return id, out, withheld(disp), err
}

// Event dispositions (events.disposition, migration 0022). Governing: SPEC-0026 "Disposition".
const (
	DispositionRouted      = "routed"
	DispositionDropped     = "dropped"
	DispositionFaulted     = "faulted"
	DispositionQuarantined = "quarantined"
)

// withheld reports whether a disposition records the delivery without minting work.
func withheld(disposition string) bool {
	return disposition == DispositionDropped || disposition == DispositionFaulted
}

// eventHeld reports whether a delivery was held on the quarantine queue: some todo of the event
// carries a quarantine reason, whether it is still waiting, was released or was discarded.
func eventHeld(ctx context.Context, q querier, eventID int64) (bool, error) {
	var held bool
	if err := q.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM todos WHERE event_id = $1 AND quarantine_reason IS NOT NULL)`, eventID,
	).Scan(&held); err != nil {
		return false, fmt.Errorf("store: read prior quarantine: %w", err)
	}
	return held, nil
}

// CreateIntakeEventTodos records a verified delivery with the outcome intake decided for it,
// e.Disposition (empty means routed), and mints its todos when that outcome is routed. It returns
// the disposition that actually applies, which is the one on the event row. For a redelivery that is
// always the disposition the ORIGINAL delivery recorded.
//
// A dropped or faulted delivery is recorded (with its trace, spending its
// (endpoint_id, source, external_id) dedup slot) and commits with no todo, no todo hook and no
// doorbell. A fault spends the slot
// exactly as a drop does (SPEC-0026 REQ-1). The stickiness keeps the dedup contract independent of
// routing: a producer redelivering a withheld event after the owner edited the rules does not get it
// re-processed into work.
// Governing: SPEC-0020 REQ "Drop Action Semantics"; SPEC-0026 REQ-1 "Faults Stop Evaluation";
// ADR-0024, ADR-0031.
func (s *Store) CreateIntakeEventTodos(ctx context.Context, e EventInput, targetEndpointIDs []string, p CreateTodoParams) (int64, []CreatedTodo, string, error) {
	r, err := s.RecordIntake(ctx, e, targetEndpointIDs, p)
	return r.EventID, r.Todos, r.Disposition, err
}

// IntakeResult is what recording one delivery did.
type IntakeResult struct {
	EventID int64
	Todos   []CreatedTodo
	// Disposition is the outcome recorded on the event row, which is the one that applies. For a
	// redelivery that is always the ORIGINAL delivery's: a withheld original stays withheld, and a
	// routed original stays routed (reporting its existing todos) even when today's rules would
	// withhold it.
	Disposition string
	// Inserted reports that this call recorded the event. It is false for a redelivery, so a caller
	// counts and logs an outcome once per delivery rather than once per retry.
	Inserted bool
}

// RecordIntake is CreateIntakeEventTodos with the whole result, including whether this call
// recorded the event. See CreateIntakeEventTodos for the semantics.
// Governing: SPEC-0026 REQ-1 (each faulted delivery counted and logged once).
func (s *Store) RecordIntake(ctx context.Context, e EventInput, targetEndpointIDs []string, p CreateTodoParams) (IntakeResult, error) {
	if e.Disposition == "" {
		e.Disposition = DispositionRouted
	}
	disp := e.Disposition
	quarantine := p.QuarantineReason != ""
	switch {
	case quarantine:
		// Quarantine is exactly one todo on the owner endpoint, whatever the fan-out (SPEC-0026
		// REQ-6), and only for the dispositions that hold a delivery.
		if len(targetEndpointIDs) != 1 || (disp != DispositionQuarantined && disp != DispositionFaulted) {
			return IntakeResult{}, fmt.Errorf("store: quarantine needs exactly the owner endpoint and a quarantined or faulted disposition")
		}
		p.Queue, p.OnceKey, p.WorkOrder = QueueQuarantine, "", nil
	case disp != DispositionRouted && !withheld(disp):
		return IntakeResult{}, fmt.Errorf("store: unsupported intake disposition %q", disp)
	case !withheld(disp) && len(targetEndpointIDs) == 0:
		return IntakeResult{}, fmt.Errorf("store: CreateEventTodos requires at least one target endpoint")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return IntakeResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once committed; rolls back on any early return

	ev, inserted, err := insertEvent(ctx, tx, e)
	if err != nil {
		return IntakeResult{}, err
	}
	if !inserted {
		// The first intake outcome recorded for a delivery is the one that applies to every
		// redelivery of it, and owns its dedup slot. A withheld original stays withheld. A routed
		// original stays routed even when today's rules would withhold or hold it: its todos already
		// exist, so they are reported as the idempotent redelivery they are, and nothing claims a
		// fault, a drop or a hold the event row does not record. A redelivery of a held one collapses
		// onto the todo it already has (quarantined, or wherever a release moved it), and mints
		// nothing new, whatever today's rules say.
		// Governing: SPEC-0020 REQ "Drop Action Semantics"; SPEC-0026 REQ-1, REQ-6.
		var prior string
		if err := tx.QueryRow(ctx, `SELECT disposition FROM events WHERE id = $1`, ev.ID).Scan(&prior); err != nil {
			return IntakeResult{}, fmt.Errorf("store: read prior disposition: %w", err)
		}
		held, err := eventHeld(ctx, tx, ev.ID)
		if err != nil {
			return IntakeResult{}, err
		}
		switch {
		case held, !withheld(prior) && (withheld(disp) || quarantine):
			out, err := eventTodos(ctx, tx, ev.ID)
			if err != nil {
				return IntakeResult{}, err
			}
			if err := tx.Commit(ctx); err != nil {
				return IntakeResult{}, err
			}
			return IntakeResult{EventID: ev.ID, Todos: out, Disposition: prior}, nil
		case withheld(prior):
			// Whatever today's outcome is (routed, withheld, or held on quarantine), a delivery
			// first recorded as dropped or faulted stays exactly that: a redelivery never turns
			// it into work or into a quarantine item. This includes a delivery that faulted before
			// the quarantine queue existed and faults again now.
			disp, quarantine = prior, false
		}
	}
	if quarantine {
		p.EventID = &ev.ID
		p.EndpointID = targetEndpointIDs[0]
		t, wasNew, err := createTodo(ctx, tx, p)
		if err != nil {
			return IntakeResult{}, fmt.Errorf("store: quarantine: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return IntakeResult{}, err
		}
		if inserted {
			s.fireEventHook(ev)
		}
		if wasNew {
			// Visible to its owner (the Board's queue lists, the Quarantine view), but never a
			// wakeup, a doorbell or a notify hook: nothing tool-bearing is told it exists.
			s.fireTodoHook("created", t)
			s.metricsOrNop().TodoCreated(t.Queue, todoMetricSource(p))
			s.metricsOrNop().QuarantineHeld(p.QuarantineReason) // Governing: SPEC-0026 REQ-11
		}
		return IntakeResult{EventID: ev.ID, Todos: []CreatedTodo{{Todo: t, New: wasNew}}, Disposition: disp, Inserted: inserted}, nil
	}
	if withheld(disp) {
		if err := tx.Commit(ctx); err != nil {
			return IntakeResult{}, err
		}
		if inserted {
			s.fireEventHook(ev)
		}
		return IntakeResult{EventID: ev.ID, Disposition: disp, Inserted: inserted}, nil
	}
	if p.OnceKey != "" {
		// At-most-once work orders (ADR-0025). The first delivery to claim (webhook, key) mints the
		// todos; every later DIFFERENT delivery about the same subject routed to the same queue — a
		// relabel, an edit, a second webhook event — records its event and mints nothing. A
		// redelivery of the claiming delivery itself reports the todos it already minted, and never
		// re-mints them, even after they are done. The conflict update is a no-op that lets RETURNING
		// hand back the claiming event either way.
		if e.WebhookID == "" {
			return IntakeResult{}, fmt.Errorf("store: a once key needs the delivery's webhook")
		}
		// A redelivery must claim with the key its ORIGINAL delivery claimed, recorded in the
		// event's routing trace — never the freshly-evaluated one. Between the two arrivals the
		// owner may have edited the rules: claiming the new (subject, queue) key would burn it
		// with zero todos minted there, and every later legitimate delivery for that subject and
		// lane would report as a repeat forever. A redelivery of a delivery that never claimed
		// (once was off, or the original routed to a queue without once) skips the claim entirely:
		// a rule edit must not let an old delivery newly mint at-most-once work.
		claimKey := p.OnceKey
		if !inserted {
			var stored string
			if err := tx.QueryRow(ctx,
				`SELECT COALESCE(routing_trace->>'once_key', '') FROM events WHERE id = $1`, ev.ID,
			).Scan(&stored); err != nil {
				return IntakeResult{}, fmt.Errorf("store: read prior once key: %w", err)
			}
			if stored == "" {
				stored = p.OnceKey
				p.OnceKey = ""
			}
			claimKey = stored
		}
		if p.OnceKey != "" {
			var claimedBy *int64
			if err := tx.QueryRow(ctx, `
				INSERT INTO routing_once (webhook_id, once_key, event_id) VALUES ($1, $2, $3)
				ON CONFLICT (webhook_id, once_key) DO UPDATE SET once_key = EXCLUDED.once_key
				RETURNING event_id`, e.WebhookID, claimKey, ev.ID).Scan(&claimedBy); err != nil {
				return IntakeResult{}, fmt.Errorf("store: claim once key: %w", err)
			}
			switch {
			case claimedBy == nil || *claimedBy != ev.ID:
				if inserted {
					if _, err := tx.Exec(ctx, `UPDATE events
						SET routing_trace = COALESCE(routing_trace, '{}'::jsonb) || '{"once":"repeat"}'::jsonb
						WHERE id = $1`, ev.ID); err != nil {
						return IntakeResult{}, fmt.Errorf("store: mark once repeat: %w", err)
					}
				}
				if err := tx.Commit(ctx); err != nil {
					return IntakeResult{}, err
				}
				if inserted {
					s.fireEventHook(ev)
				}
				return IntakeResult{EventID: ev.ID, Disposition: DispositionRouted, Inserted: inserted}, nil
			case !inserted:
				out, err := eventTodos(ctx, tx, ev.ID)
				if err != nil {
					return IntakeResult{}, err
				}
				if err := tx.Commit(ctx); err != nil {
					return IntakeResult{}, err
				}
				return IntakeResult{EventID: ev.ID, Todos: out, Disposition: DispositionRouted}, nil
			}
		}
		// A redelivery whose original delivery never claimed (p.OnceKey cleared above) falls
		// through to the per-target path, which idempotently re-reports its existing todos —
		// exactly as it did before the once action existed.
	}
	p.EventID = &ev.ID
	out := make([]CreatedTodo, 0, len(targetEndpointIDs))
	for _, epID := range targetEndpointIDs {
		// Each target dedups independently WITHOUT rewriting the key: the dedup namespace is the
		// composite index (endpoint_id, idempotency_key) (0012), so endpoint_id already separates
		// two targets of the same delivery. Prefixing the key with the endpoint id as well would be
		// redundant — and actively harmful, because the stored value is a correlation key, not an
		// opaque token: the ingest layer sets the event's external_id and each todo's
		// idempotency_key to the SAME string, and three consumers join on that equality
		// (queue_view.go's dedup_count subquery, board.go's deduped flag, and live.go's rxCardID,
		// which retires the Board's ephemeral "received" card). A prefixed key matches none of
		// them, so the dedup badge silently reads 0 and the received card sticks forever.
		// Governing: ADR-0022, SPEC-0003 REQ "Per-Endpoint Idempotency and Dedup".
		tp := p
		tp.EndpointID = epID
		t, wasNew, err := createTodo(ctx, tx, tp)
		if err != nil {
			return IntakeResult{}, err
		}
		out = append(out, CreatedTodo{Todo: t, New: wasNew})
	}
	if err := tx.Commit(ctx); err != nil {
		return IntakeResult{}, err
	}
	// Hooks fire only after the durable commit, event before todos, mirroring the Board's
	// lifecycle order. Governing: SPEC-0015 REQ "Patch Panel Board".
	if inserted {
		s.fireEventHook(ev)
	}
	for _, ct := range out {
		// Skip redeliveries entirely. The doorbellGate (internal/server) would absorb a duplicate
		// doorbell, but it does not gate fireTodoHook — an unconditional fire would emit a
		// "created" SSE frame to the Board on every redelivery of an already-live todo.
		if !ct.New {
			continue
		}
		s.fireTodoHook("created", ct.Todo)
		s.metricsOrNop().TodoCreated(ct.Todo.Queue, todoMetricSource(p)) // Governing: SPEC-0023 REQ-3, ADR-0028
		s.notifyTodoReady(ctx, ct.Todo.EndpointID, ct.Todo.Queue)
		// Sender gate (SPEC-0011): only a todo whose delivery event passed per-source verification
		// is eligible for a channel push. EXCEPTION (ADR-0023, the basics): a token-trust
		// SELF-MANAGED webhook is authenticated by its unguessable ingest URL (SPEC-0006 — the
		// URL is the credential), so its deliveries ring the doorbell like verified ones; an
		// anonymous (open) source never reaches this path carrying a token trust mode.
		if e.Verified || e.TrustMode == "token" {
			s.fireDoorbell(ct.Todo)
			s.fireReady(ct.Todo, ReadyCreated) // SPEC-0024 REQ-6: same gate, same commit
		}
	}
	return IntakeResult{EventID: ev.ID, Todos: out, Disposition: DispositionRouted, Inserted: inserted}, nil
}

// createTodo is the querier-based core of CreateTodo: it runs on either the pool or a transaction and
// performs no LISTEN/NOTIFY (the caller nudges only after a durable commit).
//
// The ON CONFLICT clause mirrors the idx_todos_dedupe partial-index predicate (0012): a LIVE row is
// anything not `done` and not a true dead-letter — a parked retry (`failed` with an open
// next_retry_at window, SPEC-0003 scheduled backoff) still holds its dedup slot, so a redelivery
// during the backoff collapses onto it instead of minting a duplicate active todo (which the
// re-queue transition would then collide with, SQLSTATE 23505). The dedup key is
// (endpoint_id, idempotency_key) per ADR-0022: two endpoints that share an idempotency key each
// retain their own todo, while redelivery to one endpoint collapses.
func createTodo(ctx context.Context, q querier, p CreateTodoParams) (Todo, bool, error) {
	id := "td_" + uuid.NewString()
	// Every todo is owned by exactly one endpoint — todos.endpoint_id is NOT NULL (0012) and there
	// is no sentinel or system-todo escape hatch (ADR-0022). Reject an empty EndpointID here rather
	// than letting it reach the INSERT, so a caller that forgets to set it gets a named error
	// instead of an opaque 23502 not-null violation.
	if p.EndpointID == "" {
		return Todo{}, false, fmt.Errorf("store: createTodo requires a non-empty EndpointID")
	}
	// A delivery whose issue names open blockers mints a hold, not work: its own insert path, because
	// a hold folds into the item already waiting for that issue instead of the idempotency fold a
	// redelivery of the same delivery gets. Governing: stump.wtf/switchboard#583.
	if len(p.Blockers) > 0 {
		return insertHeldTodo(ctx, q, p)
	}
	row := q.QueryRow(ctx, `
		INSERT INTO todos (id, endpoint_id, queue, source, kind, title, payload, event_id, idempotency_key, assignee, routing_trace, work_order,
			quarantine_reason, quarantine_detail, issue_ref)
		VALUES ($1, $2, $3, NULLIF($4,''), NULLIF($5,''), $6, $7, $8, NULLIF($9,''), NULLIF($10,''), $11, $12, NULLIF($13,''), $14, NULLIF($15,''))
		ON CONFLICT (endpoint_id, idempotency_key)
			WHERE idempotency_key IS NOT NULL AND state <> 'done'
				AND (state <> 'failed' OR next_retry_at IS NOT NULL)
			DO NOTHING
		RETURNING `+todoCols,
		id, p.EndpointID, p.Queue, p.Source, p.Kind, p.Title, p.Payload, p.EventID, p.IdempotencyKey, p.Assignee, p.RoutingTrace, p.WorkOrder,
		p.QuarantineReason, p.QuarantineDetail, p.IssueRef)
	t, err := scanTodo(row)
	if err == nil {
		return t, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, false, err
	}
	// Conflict: return the existing live todo (pending/claimed, or a parked retry). Scoped to the
	// same endpoint, mirroring the (endpoint_id, idempotency_key) dedup key — a colliding key under
	// a DIFFERENT endpoint is a different tenant's row and must never be returned here.
	row = q.QueryRow(ctx, `SELECT `+todoCols+` FROM todos
		WHERE idempotency_key = $2 AND state <> 'done'
			AND (state <> 'failed' OR next_retry_at IS NOT NULL)
			AND endpoint_id = $1
		ORDER BY created_at LIMIT 1`, p.EndpointID, p.IdempotencyKey)
	t, err = scanTodo(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, false, ErrNotFound
	}
	return t, false, err
}

// TodoReadyPayload builds the todo_ready NOTIFY payload: "<endpoint_id>:<queue>". The endpoint id
// leads because it is a uuid and therefore colon-free, so the listener can split on the FIRST
// colon and recover a queue name that itself contains colons.
//
// The payload carries the endpoint id — not just the queue — so the LISTEN loop can scope its
// follow-up read to the one tenant whose work actually became ready. With a queue-only payload the
// listener had no choice but to read EVERY endpoint's pending todos on that queue and then rely on
// the per-session doorbell filter to discard the rest: the tenant separation held, but the read did
// not, and the shared nudgeBatch cap meant one busy endpoint could crowd every other endpoint's
// todos out of the same wakeup. Governing: ADR-0022, SPEC-0003 REQ "Endpoint Ownership (Tenant
// Isolation)", SPEC-0004 REQ "In-Database Wakeups via LISTEN/NOTIFY".
func TodoReadyPayload(endpointID, queue string) string { return endpointID + ":" + queue }

// notifyTodoReady emits a best-effort LISTEN/NOTIFY wakeup on the todo_ready channel carrying the
// owning endpoint id and queue name. Correctness never depends on delivery (SPEC-0004): errors are
// swallowed by design.
func (s *Store) notifyTodoReady(ctx context.Context, endpointID, queue string) {
	if queue == QueueQuarantine {
		return // nothing waits on quarantine; a wakeup would only tell a listener it exists (SPEC-0026 REQ-6)
	}
	// pg_notify is used (not a literal NOTIFY) so the channel payload is passed as a bound
	// parameter rather than interpolated into SQL text (Parameterized Queries Only).
	_, _ = s.pool.Exec(ctx, `SELECT pg_notify('todo_ready', $1)`, TodoReadyPayload(endpointID, queue))
}

// ClaimTodo atomically claims a specific todo for owner, setting a lease. A todo is claimable when
// it is pending, OR when its lease has expired (crash recovery, so a stopped reaper can't strand
// it) with attempts remaining, OR when its scheduled retry backoff has elapsed (so a hot worker
// need not wait for the retry scheduler's next tick — a failed todo whose next_retry_at is still in
// the future stays unclaimable). ADR-0007 claim / SPEC-0003 lease recovery + Bounded Retries.
// endpointID is the tenant scope (ADR-0022): the UPDATE is constrained to a row owned by this
// endpoint so a caller authenticated to endpoint A can never claim a todo owned by endpoint B.
// Returns ErrConflict if the todo exists but is not claimable (live claim / wrong assignee /
// exhausted / backoff pending / wrong tenant), ErrNotFound if absent.
func (s *Store) ClaimTodo(ctx context.Context, endpointID, id, owner string, ttl time.Duration) (Todo, error) {
	t, _, err := s.ClaimTodoWith(ctx, endpointID, id, owner, ClaimOpts{TTL: ttl})
	return t, err
}

// ClaimTodoWith is ClaimTodo with the attempt inputs (claimant, MCP session, lease-token hash). The
// claim opens the todo's new attempt in the same statement, closing a lapsed lease's attempt first
// when it takes one over (SPEC-0034 REQ-2, REQ-3). After the commit it reads the attempts before
// the new one into ClaimedAttempt.Prior (REQ-7, fillPrior).
func (s *Store) ClaimTodoWith(ctx context.Context, endpointID, id, owner string, o ClaimOpts) (Todo, ClaimedAttempt, error) {
	if err := endpointScope(endpointID); err != nil {
		return Todo{}, ClaimedAttempt{}, err
	}
	// The candidate CTE locks the row with a plain FOR UPDATE (waiting, as the bare UPDATE did) so
	// its prior state can ride into RETURNING — see countClaim.
	var takeover bool
	var ca ClaimedAttempt
	var closedOld bool
	row := s.pool.QueryRow(ctx, `
		WITH cand AS (
			SELECT id AS cand_id, state AS prior_state, attempts_total AS prior_total FROM todos
			WHERE id=$2 AND endpoint_id=$1 AND queue <> 'quarantine' AND (assignee IS NULL OR assignee=$3)
				AND (state='pending'
					OR (state='claimed' AND lease_expires_at < now() AND attempt < max_attempts)
					OR (state='failed' AND next_retry_at IS NOT NULL AND next_retry_at <= now()
						AND attempt < max_attempts))
				AND `+relayA2AClaimGuard+`
				-- A paused queue hands out nothing (ADR-0048): the rows stay pending and the pause
				-- is read in the same statement that locks the candidate, so no claim races a pause.
				AND NOT EXISTS (SELECT 1 FROM queue_pause qp WHERE qp.queue = todos.queue)
			FOR UPDATE
		)`+claimTail, append([]any{endpointID, id}, claimArgs(owner, o, "endpoint", endpointID)...)...)
	t, err := scanTodo(row, &takeover, &ca.Seq, &ca.AttemptsTotal, &closedOld)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, ClaimedAttempt{}, s.classifyMiss(ctx, endpointID, id)
	}
	if err != nil {
		return Todo{}, ClaimedAttempt{}, fmt.Errorf("store: claim %s: %w", id, err)
	}
	s.fireTodoHook("claimed", t)
	s.countClaim(t, takeover, closedOld)
	s.fillPrior(ctx, endpointID, t.ID, &ca)
	return t, ca, nil
}

// countClaim increments the claim counters for a committed claim: one lease expiry first when the
// claim took over a lapsed lease, then the claim and its attempt bucket.
//
// Why takeover is a lease expiry: a claim may take over a claimed row whose lease has lapsed (the
// `state='claimed' AND lease_expires_at < now()` arm of the claim predicate), recovering the work
// before the reaper ever runs. The first worker may still be doing that work, so it is the same
// duplicate-work signal the reaper reports, and missing it would miss exactly the fast-reclaim
// case. RETURNING sees only the new row, so each claim path selects its candidate in a CTE that
// locks it and carries its prior state into RETURNING. Only that column is new: the predicate,
// ordering and locking (FOR UPDATE, or FOR UPDATE SKIP LOCKED for ClaimNext) are the bare UPDATE's.
// It is portable to any supported Postgres, unlike RETURNING OLD (18+). The reaper and a taker
// cannot both count one lapse: whichever locks the row first changes it, and the other's predicate
// no longer matches.
// Governing: SPEC-0023 REQ-3 "Lifecycle counters", ADR-0028.
//
// closedOld reports that the takeover closed the lapsed lease's attempt as lease_expired, which is
// the same event the lease-expiry counter just counted (SPEC-0034 REQ-14: one each).
func (s *Store) countClaim(t Todo, takeover, closedOld bool) {
	m := s.metricsOrNop()
	if takeover {
		m.LeaseExpired(t.Queue)
	}
	if closedOld {
		s.countAttemptClosed(t.Queue, "lease_expired")
	}
	m.TodoClaimed(t.Queue, t.Attempt)
}

// ClaimNext claims the oldest claimable todo across the allowed queues using FOR UPDATE SKIP LOCKED
// (ADR-0002), so concurrent workers never collide. A todo is claimable when it is pending, when its
// lease has expired with attempts remaining, or when its scheduled retry backoff has elapsed — the
// scan recovers expired leases and due retries directly, so a stopped reaper/scheduler can never
// strand work (SPEC-0003). A failed todo whose backoff has not elapsed is skipped. endpointID is
// the tenant scope (ADR-0022): the scan is constrained to rows owned by this endpoint. Returns
// ErrNotFound when no work is available.
func (s *Store) ClaimNext(ctx context.Context, endpointID string, queues []string, owner string, ttl time.Duration) (Todo, error) {
	t, _, err := s.ClaimNextWith(ctx, endpointID, queues, owner, ClaimOpts{TTL: ttl})
	return t, err
}

// ClaimNextWith is ClaimNext with the attempt inputs; see ClaimTodoWith.
func (s *Store) ClaimNextWith(ctx context.Context, endpointID string, queues []string, owner string, o ClaimOpts) (Todo, ClaimedAttempt, error) {
	if err := endpointScope(endpointID); err != nil {
		return Todo{}, ClaimedAttempt{}, err
	}
	// The pick moved from a WHERE sub-select into a CTE so its prior state reaches RETURNING (lease
	// takeover, see countClaim); predicate, order and SKIP LOCKED are unchanged.
	var takeover bool
	var ca ClaimedAttempt
	var closedOld bool
	// cand is MATERIALIZED explicitly: claimTail reads it three times, which already forces one
	// evaluation, but a LIMIT ... SKIP LOCKED pick must never depend on that (see RingOnAttach).
	row := s.pool.QueryRow(ctx, `
		WITH cand AS MATERIALIZED (
			SELECT id AS cand_id, state AS prior_state, attempts_total AS prior_total FROM todos
			WHERE endpoint_id=$1 AND queue = ANY($2) AND queue <> 'quarantine' AND (assignee IS NULL OR assignee=$3)
				AND (state='pending'
					OR (state='claimed' AND lease_expires_at < now() AND attempt < max_attempts)
					OR (state='failed' AND next_retry_at IS NOT NULL AND next_retry_at <= now()
						AND attempt < max_attempts))
				AND `+relayA2AClaimGuard+`
				-- A paused queue hands out nothing (ADR-0048): claim_next finds no candidate while
				-- paused, and the read is inside the locking pick, so a pause cannot be raced past.
				AND NOT EXISTS (SELECT 1 FROM queue_pause qp WHERE qp.queue = todos.queue)
			ORDER BY created_at
			FOR UPDATE SKIP LOCKED
			LIMIT 1
		)`+claimTail, append([]any{endpointID, queues}, claimArgs(owner, o, "endpoint", endpointID)...)...)
	t, err := scanTodo(row, &takeover, &ca.Seq, &ca.AttemptsTotal, &closedOld)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, ClaimedAttempt{}, ErrNotFound
	}
	if err != nil {
		return Todo{}, ClaimedAttempt{}, fmt.Errorf("store: claim next: %w", err)
	}
	s.fireTodoHook("claimed", t)
	s.countClaim(t, takeover, closedOld)
	s.fillPrior(ctx, endpointID, t.ID, &ca)
	return t, ca, nil
}

// heartbeatTail stamps the open attempt with the heartbeat and the new lease expiry in the same
// statement as the todos update in `upd` (SPEC-0034 REQ-4), then returns the todo.
const heartbeatTail = `,
		hb AS (
			UPDATE todo_attempts a SET last_heartbeat_at = now(), lease_expires_at = upd.lease_expires_at
			FROM upd WHERE a.todo_id = upd.id AND a.ended_at IS NULL
		)
		SELECT ` + todoCols + ` FROM upd`

// HeartbeatTodo extends the visibility lease on a claimed todo (SQS ChangeMessageVisibility). Only
// the current lease owner may heartbeat (guarded by state='claimed' AND owner); it does not consume
// an attempt or change claimed_at. endpointID is the tenant scope (ADR-0022). Returns ErrConflict if
// the todo exists but is not a live claim owned by owner, ErrNotFound if absent. The open attempt's
// last_heartbeat_at and lease_expires_at move in the same statement (SPEC-0034 REQ-4). Governing:
// SPEC-0003 REQ "Visibility Window, Lease, Heartbeat".
func (s *Store) HeartbeatTodo(ctx context.Context, endpointID, id, owner string, ttl time.Duration) (Todo, error) {
	return s.HeartbeatTodoWith(ctx, endpointID, id, owner, ttl, nil)
}

// HeartbeatTodoWith is HeartbeatTodo with the lease-token fence: tokenHash is the SHA-256 of the
// token the caller presented, nil for none, and a mismatch with the open attempt is ErrConflict.
// Governing: SPEC-0034 REQ-6 "Lease Token Fence", REQ-19.
func (s *Store) HeartbeatTodoWith(ctx context.Context, endpointID, id, owner string, ttl time.Duration, tokenHash []byte) (Todo, error) {
	t, err := heartbeatTodoQ(ctx, s.pool, endpointID, id, owner, ttl, tokenHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, s.classifyMiss(ctx, endpointID, id)
	}
	return t, err
}

// heartbeatTodoQ is HeartbeatTodoWith on q, so a caller holding the row in a transaction (the relay
// callback, relay_frame.go) can extend the lease it is about to decide under.
func heartbeatTodoQ(ctx context.Context, q querier, endpointID, id, owner string, ttl time.Duration, tokenHash []byte) (Todo, error) {
	if err := endpointScope(endpointID); err != nil {
		return Todo{}, err
	}
	row := q.QueryRow(ctx, `
		WITH upd AS (
			UPDATE todos SET lease_expires_at=now()+$3::interval, updated_at=now()
			WHERE id=$2 AND endpoint_id=$1 AND queue <> 'quarantine' AND state='claimed' AND owner=$4`+leaseFence("$5")+`
			RETURNING todos.*
		)`+heartbeatTail, endpointID, id, ttl.String(), owner, tokenHash)
	return scanTodo(row)
}

// CompleteTodo acks a claimed todo owned by owner. endpointID is the tenant scope (ADR-0022).
// ADR-0007 complete.
func (s *Store) CompleteTodo(ctx context.Context, endpointID, id, owner string, result []byte) (Todo, error) {
	return s.CompleteTodoWith(ctx, endpointID, id, owner, Report{Result: result})
}

// CompleteTodoWith is CompleteTodo with the attempt report: the open attempt closes
// completed/done with the report's summary and artifact (SPEC-0034 REQ-3), and r.TokenHash must
// match the attempt's lease-token fence (REQ-6).
func (s *Store) CompleteTodoWith(ctx context.Context, endpointID, id, owner string, r Report) (Todo, error) {
	t, closed, err := completeTodoQ(ctx, s.pool, endpointID, id, owner, r)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, s.classifyMiss(ctx, endpointID, id)
	}
	if err != nil {
		return t, err
	}
	afterComplete(s, t, closed)
	return t, nil
}

// completeTodoQ is CompleteTodoWith's statement on q. It performs the transition and closes the
// open attempt, and returns whether it did; what the transition owes once it is committed — the
// counter, the transition hook, the finished counter — is afterComplete, which the caller runs
// after its transaction commits. The statement is unchanged.
func completeTodoQ(ctx context.Context, q querier, endpointID, id, owner string, r Report) (Todo, bool, error) {
	if err := endpointScope(endpointID); err != nil {
		return Todo{}, false, err
	}
	summary, truncated, artifact := reportArgs(r)
	row := q.QueryRow(ctx, `
		WITH upd AS (
			UPDATE todos SET state='done', result=$4, completed_at=now(), updated_at=now()
			WHERE id=$2 AND endpoint_id=$1 AND queue <> 'quarantine' AND state='claimed' AND owner=$3`+leaseFence("$8")+`
			RETURNING todos.*
		),
		`+closedArm("completed", "'done'", "NULLIF($5::text, '')", "$6::boolean", "NULLIF($7::text, '')")+`
		`+closedSelect, endpointID, id, owner, r.Result, summary, truncated, artifact, r.TokenHash)
	var closed bool
	t, err := scanTodo(row, &closed)
	return t, closed && err == nil, err
}

// afterComplete runs what a committed complete owes.
func afterComplete(s *Store, t Todo, closed bool) {
	if closed {
		s.countAttemptClosed(t.Queue, "completed")
	}
	s.fireTodoHook("done", t)
	s.metricsOrNop().TodoFinished(t.Queue, "complete") // Governing: SPEC-0023 REQ-3, ADR-0028
}

// FailTodo fails a claimed todo. Below the attempt cap it schedules a retry with exponential
// backoff — the todo parks in `failed` with next_retry_at = now() + retryBackoff(attempt) (30s
// base, doubling, 15m cap) and re-enters `pending` only when the backoff elapses (retry scheduler,
// or the claim scan once due). At the cap it dead-letters (`failed` with next_retry_at NULL). The
// owner is kept on the failed row so the UI can show which agent it failed under; the re-queue
// clears it. endpointID is the tenant scope (ADR-0022). Governing: SPEC-0003 REQ "Bounded Retries
// via max_attempts" (scheduled backoff); ADR-0007 fail.
func (s *Store) FailTodo(ctx context.Context, endpointID, id, owner string, result []byte) (Todo, error) {
	return s.FailTodoWith(ctx, endpointID, id, owner, Report{Result: result})
}

// FailTodoWith is FailTodo with the attempt report: the open attempt closes failed, with
// disposition retry_scheduled below the cap and dead_lettered at it (SPEC-0034 REQ-3), and
// r.TokenHash must match the attempt's lease-token fence (REQ-6).
func (s *Store) FailTodoWith(ctx context.Context, endpointID, id, owner string, r Report) (Todo, error) {
	t, f, pushEligible, err := failTodoQ(ctx, s.pool, endpointID, id, owner, r)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, s.classifyMiss(ctx, endpointID, id)
	}
	if err != nil {
		return t, err
	}
	afterFail(s, t, f, pushEligible)
	return t, nil
}

// failTodoQ is FailTodoWith's statement on q; afterFail is what a committed fail owes. See
// completeTodoQ.
func failTodoQ(ctx context.Context, q querier, endpointID, id, owner string, r Report) (Todo, finalScan, bool, error) {
	if err := endpointScope(endpointID); err != nil {
		return Todo{}, finalScan{}, false, err
	}
	summary, truncated, artifact := reportArgs(r)
	row := q.QueryRow(ctx, `
		WITH upd AS (
			UPDATE todos SET
				state = 'failed',
				next_retry_at = CASE WHEN attempt >= max_attempts THEN NULL
					ELSE now() + make_interval(secs =>
						LEAST($5::float8 * power(2, GREATEST(attempt, 1) - 1), $6::float8)) END,
				lease_expires_at = NULL, result = $4, updated_at = now()
			WHERE id=$2 AND endpoint_id=$1 AND queue <> 'quarantine' AND state='claimed' AND owner=$3`+leaseFence("$10")+`
			RETURNING todos.*
		),
		`+closedArm("failed", failDisposition, "NULLIF($7::text, '')", "$8::boolean", "NULLIF($9::text, '')")+`
		`+closedSelectFinal, endpointID, id, owner, r.Result,
		retryBackoffBase.Seconds(), retryBackoffCap.Seconds(), summary, truncated, artifact, r.TokenHash)
	var f finalScan
	var pushEligible bool
	t, err := scanTodo(row, append(f.dest(), &pushEligible)...)
	if err != nil {
		return Todo{}, finalScan{}, false, err
	}
	f.attach(&t) // at the cap, the hook payload carries the final attempt (SPEC-0034 REQ-15)
	return t, f, pushEligible, nil
}

// afterFail runs what a committed fail owes.
func afterFail(s *Store, t Todo, f finalScan, pushEligible bool) {
	if f.closed {
		s.countAttemptClosed(t.Queue, "failed")
	}
	// Both outcomes commit as 'failed'; the hook payload's NextRetryAt distinguishes a
	// scheduled retry (countdown UI) from a dead-letter (retry is manual-only).
	s.fireTodoHook(t.State, t)
	s.fireDeadLettered(t, DeadLetteredExhausted, pushEligible) // issue #588
	s.metricsOrNop().TodoFinished(t.Queue, "fail")             // Governing: SPEC-0023 REQ-3, ADR-0028
}

// RequeueDueRetries re-queues failed todos whose scheduled retry backoff has elapsed — the
// background retry scheduler that runs alongside the lease reaper (server.go).
//
// DELIBERATELY NOT endpoint-scoped. It is a system-wide maintenance sweep on a timer, with no
// authenticated endpoint context to scope TO: no caller, no credential, no tenant. It reads no
// todo out to anyone and moves each row only within its own lifecycle (failed → pending), so it
// cannot leak or transfer work across tenants — the per-row wakeup it emits is already scoped by
// the row's own endpoint_id. Scoping it would mean either inventing a tenant or iterating every
// endpoint to reproduce the same set, trading a correct sweep for a slower identical one. The
// tenant boundary is enforced where work is READ and CLAIMED, not where it ages. SPEC-0003 REQ
// "Endpoint Ownership (Tenant Isolation)" is amended to state this exemption explicitly.
// Governing: ADR-0022, SPEC-0003 REQ "Endpoint Ownership (Tenant Isolation)" (background-sweep
// exemption), REQ "Bounded Retries via max_attempts".
//
// Each re-queued row
// returns to `pending` with owner/lease/next_retry_at cleared, fires the transition hook (the UI's
// re-surface flash), and nudges idle workers via the todo_ready wakeup (SPEC-0004; best-effort,
// correctness never depends on delivery). Returns the number of todos re-queued.
// Governing: SPEC-0003 REQ "Bounded Retries via max_attempts" (scheduled backoff).
func (s *Store) RequeueDueRetries(ctx context.Context) (int64, error) {
	rows, err := s.pool.Query(ctx, `
		WITH upd AS (
			UPDATE todos SET state='pending', owner=NULL, lease_expires_at=NULL, next_retry_at=NULL,
				updated_at=now()
			WHERE state='failed' AND queue <> 'quarantine' AND next_retry_at IS NOT NULL AND next_retry_at <= now()
				RETURNING *
		)
		SELECT `+todoCols+`, `+movedPushEligible+` FROM upd`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var requeued []Todo
	var eligible []bool
	for rows.Next() {
		var pushEligible bool
		t, err := scanTodo(rows, &pushEligible)
		if err != nil {
			return 0, err
		}
		requeued = append(requeued, t)
		eligible = append(eligible, pushEligible)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	s.fireRequeued(requeued, eligible)
	// One wakeup per (endpoint, queue), not per queue: the todo_ready payload is now endpoint-scoped
	// (TodoReadyPayload), so collapsing on queue alone would emit a single notification naming
	// whichever endpoint happened to come first and silently strand every other tenant re-queued in
	// the same sweep. Governing: ADR-0022, SPEC-0004 REQ "In-Database Wakeups via LISTEN/NOTIFY".
	// The re-queue hook runs for every row before any wakeup is sent, so the server's doorbell gate
	// has forgotten these ids by the time the todo_ready notification reaches the LISTEN loop.
	// Governing: SPEC-0034 REQ-16.
	if fn := s.requeuedHook.Load(); fn != nil {
		for _, t := range requeued {
			(*fn)(t)
		}
	}
	nudged := map[string]bool{}
	for _, t := range requeued {
		s.fireTodoHook(t.State, t)
		k := TodoReadyPayload(t.EndpointID, t.Queue)
		if !nudged[k] {
			nudged[k] = true
			s.notifyTodoReady(ctx, t.EndpointID, t.Queue)
		}
	}
	return int64(len(requeued)), nil
}

// movedPushEligible re-applies the SPEC-0011 sender gate to the rows a requeue statement's `upd`
// CTE moved: the todo's delivery event exists and either verified or arrived on a token-trust
// self-managed webhook. The requeue UPDATEs carry no gate of their own, so without this an
// unverified todo that someone claimed by id and abandoned would reach the notify-hook dispatcher
// on its way back to pending. Governing: SPEC-0024 REQ-6 ("Requeue re-applies the sender gate"), design.md "Fire from
// the existing doorbell hook, plus the requeue paths".
const movedPushEligible = `EXISTS (SELECT 1 FROM events ev WHERE ev.id = upd.event_id AND (ev.verified OR ev.trust_mode = 'token'))`

// reapedSelect is closedSelectFinal as the reaper names it: the same columns, because a reap that
// hits the cap dead-letters and announces exactly like a fail that hits the cap, and a reap below the
// cap hands the ready hook only rows that re-entered pending AND pass the gate.
const reapedSelect = closedSelectFinal

// fireRequeued tells the ready hook about every moved row that landed back in pending and passes
// the sender gate. A reaped row that dead-lettered (failed) is not ready and fires nothing.
func (s *Store) fireRequeued(moved []Todo, eligible []bool) {
	for i, t := range moved {
		if t.State == "pending" && eligible[i] {
			s.fireReady(t, ReadyRequeued)
		}
	}
}

// TodoRequeuedHook observes each todo the retry scheduler re-queued, after the commit and before
// the todo_ready wakeup for it is sent. The server uses it to clear the todo from its doorbell gate:
// the gate suppresses a second ring of one id for a minute, so an attempt that failed within about
// thirty seconds of its first ring would otherwise re-queue unrung and wait for the doorbell
// heartbeat, stalling a relay consumer's next attempt. Same contract as the other hooks: never
// block, never authoritative. Governing: SPEC-0034 REQ-16 "Re-Queue Wake-Up Interface".
type TodoRequeuedHook func(t Todo)

// SetTodoRequeuedHook registers fn to observe re-queued retries. Safe to call concurrently with
// store use; passing nil clears the hook.
func (s *Store) SetTodoRequeuedHook(fn TodoRequeuedHook) {
	if fn == nil {
		s.requeuedHook.Store(nil)
		return
	}
	s.requeuedHook.Store(&fn)
}

// RetryTodo re-enqueues a failed todo immediately: the explicit agent "Retry now" that re-queues a
// dead-letter (SPEC-0003 lifecycle: failed → pending) and doubles as the manual override of a
// scheduled backoff (the retry window is discarded, next_retry_at cleared). It resets the attempt
// budget and clears owner/lease/result so the todo gets a fresh set of tries. endpointID is the
// tenant scope (ADR-0022): re-queueing another endpoint's dead-letter would resurrect that tenant's
// work, so the UPDATE is constrained to a row this endpoint owns. The operator path is
// RetryTodoAnyEndpoint. Returns ErrConflict if the todo exists within this endpoint but is not
// failed (terminal states are otherwise final), ErrNotFound if absent or foreign.
func (s *Store) RetryTodo(ctx context.Context, endpointID, id string) (Todo, error) {
	if err := endpointScope(endpointID); err != nil {
		return Todo{}, err
	}
	row := s.pool.QueryRow(ctx, `
		UPDATE todos SET state='pending', owner=NULL, lease_expires_at=NULL, attempt=0,
			result=NULL, claimed_at=NULL, completed_at=NULL, next_retry_at=NULL, updated_at=now()
		WHERE id=$2 AND endpoint_id=$1 AND queue <> 'quarantine' AND state='failed'
		RETURNING `+todoCols, endpointID, id)
	t, err := scanTodo(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, s.classifyMiss(ctx, endpointID, id)
	}
	if err == nil {
		s.fireTodoHook("pending", t)
	}
	return t, err
}

// operatorOwns is the tenant predicate the OperatorOwned mutations below carry. It is a correlated
// EXISTS rather than a join because these are UPDATEs on `todos` and the predicate has to constrain
// the row being written, not a projection of it.
//
// These are the paths that used to be named …AnyEndpoint, and the old name described the old
// behaviour exactly: the doc said "the operator can see and act on every todo regardless of
// tenant". That was true when Switchboard had one operator. With six it meant any signed-in human
// could claim, complete, fail, retry or release anyone else's work from the Board. The rename is
// part of the fix — the name is what made the call sites look correct.
//
// The agent-facing siblings (ClaimTodo, CompleteTodo, …) are unchanged: they take an endpointID and
// were always scoped. Only the human-session paths were open.
// Governing: SPEC-0007 REQ "Human as Accountable Principal"; ADR-0022.
const operatorOwns = `
			AND EXISTS (SELECT 1 FROM endpoints ep
			              JOIN agents ag ON ag.id = ep.agent_id
			             WHERE ep.id = todos.endpoint_id AND ag.owner_human_id = `

// RetryTodoOperatorOwned is the OPERATOR-ONLY variant of RetryTodo (the Board's "Retry now" action,
// authenticated by the human session rather than an endpoint credential). The agent path MUST use
// RetryTodo. Governing: ADR-0022, SPEC-0003 lifecycle failed → pending.
func (s *Store) RetryTodoOperatorOwned(ctx context.Context, ownerHumanID, id string) (Todo, error) {
	row := s.pool.QueryRow(ctx, `
		UPDATE todos SET state='pending', owner=NULL, lease_expires_at=NULL, attempt=0,
			result=NULL, claimed_at=NULL, completed_at=NULL, next_retry_at=NULL, updated_at=now()
		WHERE id=$1 AND queue <> 'quarantine' AND state='failed'`+operatorOwns+`$2)
		RETURNING `+todoCols, id, ownerHumanID)
	t, err := scanTodo(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, s.classifyMissForHuman(ctx, ownerHumanID, id)
	}
	if err == nil {
		s.fireTodoHook("pending", t)
	}
	return t, err
}

// ReleaseTodo returns a claimed todo to pending immediately — the "Release" action, which hands
// work back to the queue without waiting for the lease to expire. Only the current lease owner may
// release; it clears owner and lease but does NOT consume or reset attempts (unlike fail/retry).
// endpointID is the tenant scope (ADR-0022): the owner check alone is not a tenant boundary (owner
// is a free-form string), so the UPDATE is additionally constrained to a row this endpoint owns.
// The operator path is ReleaseTodoOperatorOwned. Returns ErrConflict if the todo exists within this
// endpoint but is not a live claim owned by owner, ErrNotFound if absent or foreign.
// Governing: SPEC-0013 REQ "Todo Detail Drawer" (Release), SPEC-0003 lease semantics.
func (s *Store) ReleaseTodo(ctx context.Context, endpointID, id, owner string) (Todo, error) {
	return s.ReleaseTodoWith(ctx, endpointID, id, owner, Report{})
}

// ReleaseTodoWith is ReleaseTodo with the attempt report: the open attempt closes
// released/requeued with the report's summary and artifact (SPEC-0034 REQ-3, REQ-9), and
// r.TokenHash must match the attempt's lease-token fence (REQ-6). A release has no result, so
// r.Result is ignored.
func (s *Store) ReleaseTodoWith(ctx context.Context, endpointID, id, owner string, r Report) (Todo, error) {
	if err := endpointScope(endpointID); err != nil {
		return Todo{}, err
	}
	summary, truncated, artifact := reportArgs(r)
	row := s.pool.QueryRow(ctx, `
		WITH upd AS (
			UPDATE todos SET state='pending', owner=NULL, lease_expires_at=NULL, updated_at=now()
			WHERE id=$2 AND endpoint_id=$1 AND queue <> 'quarantine' AND state='claimed' AND owner=$3`+leaseFence("$7")+`
			RETURNING todos.*
		),
		`+closedArm("released", "'requeued'", "NULLIF($4::text, '')", "$5::boolean", "NULLIF($6::text, '')")+`
		`+closedSelect, endpointID, id, owner, summary, truncated, artifact, r.TokenHash)
	var closed bool
	t, err := scanTodo(row, &closed)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, s.classifyMiss(ctx, endpointID, id)
	}
	if err == nil && closed {
		s.countAttemptClosed(t.Queue, "released")
	}
	if err == nil {
		s.fireTodoHook("pending", t)
	}
	return t, err
}

// ReleaseTodoOperatorOwned is the OPERATOR-ONLY variant of ReleaseTodo (the Board's Release action,
// authenticated by the human session rather than an endpoint credential). The agent path MUST use
// ReleaseTodo. Governing: ADR-0022, SPEC-0013 REQ "Todo Detail Drawer" (Release).
func (s *Store) ReleaseTodoOperatorOwned(ctx context.Context, ownerHumanID, id, owner string) (Todo, error) {
	row := s.pool.QueryRow(ctx, `
		WITH upd AS (
			UPDATE todos SET state='pending', owner=NULL, lease_expires_at=NULL, updated_at=now()
			WHERE id=$1 AND queue <> 'quarantine' AND state='claimed' AND owner=$2`+operatorOwns+`$3)
			RETURNING todos.*
		),
		`+closedArmUnreported("released", "'requeued'")+`
		`+closedSelect, id, owner, ownerHumanID)
	var closed bool
	t, err := scanTodo(row, &closed)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, s.classifyMissForHuman(ctx, ownerHumanID, id)
	}
	if err == nil && closed {
		s.countAttemptClosed(t.Queue, "released")
	}
	if err == nil {
		s.fireTodoHook("pending", t)
	}
	return t, err
}

// ListTodos returns todos in the allowed queues for one endpoint, optionally filtered by state,
// newest first. endpointID is the tenant scope (ADR-0022): only todos pinned to this endpoint are
// returned, regardless of queue-name collisions across endpoints.
func (s *Store) ListTodos(ctx context.Context, endpointID string, queues []string, state string, limit int) ([]Todo, error) {
	// An absent or malformed scope owns nothing, which is exactly an empty list — not a uuid cast
	// error (endpointScope).
	if err := endpointScope(endpointID); err != nil {
		return nil, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `SELECT `+todoCols+` FROM todos
		WHERE endpoint_id = $1 AND queue = ANY($2) AND queue <> 'quarantine' AND ($3 = '' OR state = $3)
		ORDER BY created_at DESC LIMIT $4`, endpointID, queues, state, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Todo
	for rows.Next() {
		t, err := scanTodo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// PendingDoorbellTodos returns pending todos for one endpoint on queue that are eligible for a
// channel push under the SPEC-0011 sender gate: only todos whose delivery event exists AND passed
// per-source verification, oldest first (the claim-scan order), capped at limit. endpointID is the
// tenant scope (ADR-0022). The todo_ready LISTEN loop (internal/server/listen.go) uses it to
// re-ring the MCP doorbell for work enqueued outside this process's store hooks — the gate lives in
// SQL so the wakeup path can never push an unverified or event-less todo the HTTP path would have
// withheld. Governing: SPEC-0004 REQ "In-Database Wakeups via LISTEN/NOTIFY", SPEC-0011 REQ
// "Sender Gate and Injection Safety", SPEC-0003 REQ "Endpoint Ownership (Tenant Isolation)".
func (s *Store) PendingDoorbellTodos(ctx context.Context, endpointID, queue string, limit int) ([]Todo, error) {
	// An absent or malformed scope owns nothing (endpointScope) — no todos, no doorbell.
	if err := endpointScope(endpointID); err != nil {
		return nil, nil
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `SELECT `+todoCols+` FROM todos
		WHERE endpoint_id = $1 AND queue = $2 AND queue <> 'quarantine' AND state = 'pending' AND event_id IS NOT NULL
		  AND EXISTS (SELECT 1 FROM events e WHERE e.id = todos.event_id AND e.verified)
		  -- A paused queue rings nothing (ADR-0048); the resume's notify runs after the pause row is
		  -- deleted, so the backlog rings then.
		  AND NOT EXISTS (SELECT 1 FROM queue_pause qp WHERE qp.queue = todos.queue)
		ORDER BY created_at LIMIT $3`, endpointID, queue, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Todo
	for rows.Next() {
		t, err := scanTodo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// PendingDoorbellTodosByQueue is the cross-endpoint LEGACY-PAYLOAD variant used by the LISTEN loop
// only when a todo_ready notification carries a bare queue name with no endpoint id — a
// notification emitted by an older process mid-deploy, or by hand from psql. The current payload is
// endpoint-scoped (TodoReadyPayload) and the listener prefers PendingDoorbellTodos, which reads one
// tenant's rows; this fallback reads every endpoint's push-eligible rows on the queue and leans on
// the doorbell publisher (PublishTodoReady) for per-session endpoint scoping. That is correct but
// unscoped and subject to the shared batch cap, so it is deliberately the fallback, not the path.
// Governing: SPEC-0004 REQ "In-Database Wakeups via LISTEN/NOTIFY", SPEC-0011 REQ "Sender Gate
// and Injection Safety", ADR-0022.
func (s *Store) PendingDoorbellTodosByQueue(ctx context.Context, queue string, limit int) ([]Todo, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.pool.Query(ctx, `SELECT `+todoCols+` FROM todos
		WHERE queue = $1 AND queue <> 'quarantine' AND state = 'pending' AND event_id IS NOT NULL
		  AND EXISTS (SELECT 1 FROM events e WHERE e.id = todos.event_id AND e.verified)
		  AND NOT EXISTS (SELECT 1 FROM queue_pause qp WHERE qp.queue = todos.queue) -- ADR-0048
		ORDER BY created_at LIMIT $2`, queue, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Todo
	for rows.Next() {
		t, err := scanTodo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetTodo returns one todo by id. endpointID is the tenant scope (ADR-0022): a todo pinned to
// another endpoint is not visible through this lookup.
func (s *Store) GetTodo(ctx context.Context, endpointID, id string) (Todo, error) {
	if err := endpointScope(endpointID); err != nil {
		return Todo{}, err
	}
	row := s.pool.QueryRow(ctx, `SELECT `+todoCols+` FROM todos WHERE id = $1 AND endpoint_id = $2 AND queue <> 'quarantine'`, id, endpointID)
	t, err := scanTodo(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, ErrNotFound
	}
	return t, err
}

// GetTodoOperatorOwned returns one todo by id from the Board, scoped to the human who owns it.
// Another human's todo is ErrNotFound, not a permission error — see GetTodoItem for why the
// distinction is load-bearing. The agent-facing path MUST use GetTodo, which enforces the endpoint
// scope. Governing: ADR-0022; SPEC-0007 REQ "Human as Accountable Principal".
func (s *Store) GetTodoOperatorOwned(ctx context.Context, ownerHumanID, id string) (Todo, error) {
	row := s.pool.QueryRow(ctx, `SELECT `+todoCols+` FROM todos WHERE id = $1`+operatorOwns+`$2)`, id, ownerHumanID)
	t, err := scanTodo(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, ErrNotFound
	}
	return t, err
}

// ClaimTodoOperatorOwned is the OPERATOR-ONLY variant of ClaimTodo that resolves the endpoint from
// the todo row instead of requiring it up front (the Board's Claim action is authenticated by the
// human session, not by an endpoint credential). The agent path MUST use ClaimTodo. Governing:
// ADR-0022, SPEC-0003 claim-under-lease semantics.
func (s *Store) ClaimTodoOperatorOwned(ctx context.Context, ownerHumanID, id, owner string, ttl time.Duration) (Todo, error) {
	// Same candidate-CTE shape as ClaimTodo, so a Board takeover of a lapsed lease counts too
	// (countClaim).
	// The Board's claim opens an attempt with claimer_kind 'owner' and no claimer endpoint: a signed-in
	// human, not an endpoint credential, holds it (SPEC-0034 REQ-1, REQ-2).
	var takeover bool
	var ca ClaimedAttempt
	var closedOld bool
	row := s.pool.QueryRow(ctx, `
		WITH cand AS (
			SELECT id AS cand_id, state AS prior_state, attempts_total AS prior_total FROM todos
			WHERE id=$2 AND queue <> 'quarantine' AND (assignee IS NULL OR assignee=$3)
				AND (state='pending'
					OR (state='claimed' AND lease_expires_at < now() AND attempt < max_attempts)
					OR (state='failed' AND next_retry_at IS NOT NULL AND next_retry_at <= now()
						AND attempt < max_attempts))
					AND `+relayA2AClaimGuard+` `+operatorOwns+`$1)
			FOR UPDATE
		)`+claimTail, append([]any{ownerHumanID, id}, claimArgs(owner, ClaimOpts{TTL: ttl}, "owner", "")...)...)
	t, err := scanTodo(row, &takeover, &ca.Seq, &ca.AttemptsTotal, &closedOld)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, s.classifyMissForHuman(ctx, ownerHumanID, id)
	}
	if err != nil {
		return Todo{}, fmt.Errorf("store: board claim %s: %w", id, err)
	}
	s.fireTodoHook("claimed", t)
	s.countClaim(t, takeover, closedOld)
	return t, nil
}

// CompleteTodoOperatorOwned is the OPERATOR-ONLY variant of CompleteTodo. The agent path MUST use
// CompleteTodo. Governing: ADR-0022, ADR-0007 complete.
func (s *Store) CompleteTodoOperatorOwned(ctx context.Context, ownerHumanID, id, owner string, result []byte) (Todo, error) {
	row := s.pool.QueryRow(ctx, `
		WITH upd AS (
			UPDATE todos SET state='done', result=$3, completed_at=now(), updated_at=now()
			WHERE id=$1 AND queue <> 'quarantine' AND state='claimed' AND owner=$2`+operatorOwns+`$4)
			RETURNING todos.*
		),
		`+closedArmUnreported("completed", "'done'")+`
		`+closedSelect, id, owner, result, ownerHumanID)
	var closed bool
	t, err := scanTodo(row, &closed)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, s.classifyMissForHuman(ctx, ownerHumanID, id)
	}
	if err == nil && closed {
		s.countAttemptClosed(t.Queue, "completed")
	}
	if err == nil {
		s.fireTodoHook("done", t)
		s.metricsOrNop().TodoFinished(t.Queue, "complete") // Governing: SPEC-0023 REQ-3, ADR-0028
	}
	return t, err
}

// FailTodoOperatorOwned is the OPERATOR-ONLY variant of FailTodo. The agent path MUST use FailTodo.
// Governing: ADR-0022, SPEC-0003 fail.
func (s *Store) FailTodoOperatorOwned(ctx context.Context, ownerHumanID, id, owner string, result []byte) (Todo, error) {
	row := s.pool.QueryRow(ctx, `
		WITH upd AS (
			UPDATE todos SET
				state = 'failed',
				next_retry_at = CASE WHEN attempt >= max_attempts THEN NULL
					ELSE now() + make_interval(secs =>
						LEAST($4::float8 * power(2, GREATEST(attempt, 1) - 1), $5::float8)) END,
				lease_expires_at = NULL, result = $3, updated_at = now()
			WHERE id=$1 AND queue <> 'quarantine' AND state='claimed' AND owner=$2`+operatorOwns+`$6)
			RETURNING todos.*
		),
		`+closedArmUnreported("failed", failDisposition)+`
		`+closedSelectFinal, id, owner, result,
		retryBackoffBase.Seconds(), retryBackoffCap.Seconds(), ownerHumanID)
	var f finalScan
	var pushEligible bool
	t, err := scanTodo(row, append(f.dest(), &pushEligible)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, s.classifyMissForHuman(ctx, ownerHumanID, id)
	}
	f.attach(&t) // at the cap, the hook payload carries the final attempt (SPEC-0034 REQ-15)
	if err == nil && f.closed {
		s.countAttemptClosed(t.Queue, "failed")
	}
	if err == nil {
		s.fireTodoHook(t.State, t)
		s.fireDeadLettered(t, DeadLetteredExhausted, pushEligible) // issue #588
		s.metricsOrNop().TodoFinished(t.Queue, "fail")             // Governing: SPEC-0023 REQ-3, ADR-0028
	}
	return t, err
}

// HeartbeatTodoOperatorOwned is the OPERATOR-ONLY variant of HeartbeatTodo. The agent path MUST use
// HeartbeatTodo. Governing: ADR-0022, SPEC-0003 heartbeat.
func (s *Store) HeartbeatTodoOperatorOwned(ctx context.Context, ownerHumanID, id, owner string, ttl time.Duration) (Todo, error) {
	row := s.pool.QueryRow(ctx, `
		WITH upd AS (
			UPDATE todos SET lease_expires_at=now()+$3::interval, updated_at=now()
			WHERE id=$1 AND queue <> 'quarantine' AND state='claimed' AND owner=$2`+operatorOwns+`$4)
			RETURNING todos.*
		)`+heartbeatTail, id, owner, ttl.String(), ownerHumanID)
	t, err := scanTodo(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return Todo{}, s.classifyMissForHuman(ctx, ownerHumanID, id)
	}
	return t, err
}

// ReapExpired requeues (or dead-letters) todos whose lease has expired — crash safety (ADR-0002 reaper).
//
// DELIBERATELY NOT endpoint-scoped, for the same reason as RequeueDueRetries: a timer-driven
// system sweep has no authenticated endpoint context, returns no todo to any caller, and moves
// each row only within its own lifecycle. Scoping it would make crash recovery depend on someone
// being logged in. SPEC-0003 REQ "Endpoint Ownership (Tenant Isolation)" is amended to exempt
// background sweeps explicitly. Governing: ADR-0022, SPEC-0003 (background-sweep exemption).
//
// Returns the number of todos reaped. Each reaped row fires the transition hook with its committed
// outcome (pending = re-surfaced, failed = dead-lettered) so the UI can announce reaper re-surfaces.
// Governing: SPEC-0013 REQ "Live Updates and Toasts" (reaper re-surface is visible).
func (s *Store) ReapExpired(ctx context.Context) (int64, error) {
	return s.reapExpiredAndInterrupted(ctx,
		`state='claimed' AND queue <> 'quarantine' AND lease_expires_at < now()`)
}

// ReapExpiredSkippingRelayA2A is the production reaper's ordinary sweep after A2A reconciliation.
// Relay claims with a stored task id are handled by ReconcileExpired instead; leaving them out of
// this sweep closes the window where a claim could expire between listing and reaping without ever
// being queried. Other claims retain the ordinary crash-safety behavior.
func (s *Store) ReapExpiredSkippingRelayA2A(ctx context.Context) (int64, error) {
	return s.reapExpiredAndInterrupted(ctx, `state='claimed' AND queue <> 'quarantine'
		AND lease_expires_at < now()
		AND (owner IS DISTINCT FROM 'relay' OR COALESCE(a2a_task_id, '') = '')`)
}

func (s *Store) reapExpiredAndInterrupted(ctx context.Context, predicate string, args ...any) (int64, error) {
	n, err := s.reapExpired(ctx, predicate, args...)
	if err != nil {
		return 0, err
	}
	// The interrupt half of the same crash-safety duty: a row paused on the client keeps its owner and
	// lease on purpose, so the lease predicate never sees it and a holder that dies mid-interrupt would
	// otherwise park the todo forever (ADR-0046). It rides this sweep rather than its own tick so crash
	// recovery stays one mechanism with one interval and one log line.
	interrupted, err := s.ReapInterrupted(ctx)
	if err != nil {
		return n, err
	}
	return n + interrupted, nil
}

// reapExpired applies the ordinary lease transition to rows matching predicate. The predicate is
// private to the store's reaper paths; callers provide values separately as query arguments.
func (s *Store) reapExpired(ctx context.Context, predicate string, args ...any) (int64, error) {
	// The reaped rows' open attempts close reaped in the same statement: requeued below the cap,
	// dead_lettered at it (SPEC-0034 REQ-3). The sweep reads no attempt out (REQ-10).
	rows, err := s.pool.Query(ctx, `
		WITH upd AS (
			UPDATE todos SET
				state = CASE WHEN attempt >= max_attempts THEN 'failed' ELSE 'pending' END,
				owner = NULL, lease_expires_at = NULL,
				a2a_task_id = NULL, relay_token_hash = NULL, updated_at = now()
			WHERE `+predicate+`
			RETURNING todos.*
		),
		`+closedArmUnreported("reaped", `CASE WHEN upd.state = 'failed' THEN 'dead_lettered' ELSE 'requeued' END`)+`
		`+reapedSelect, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var reaped []Todo
	var closed []bool
	var eligible []bool
	for rows.Next() {
		var f finalScan
		var pushEligible bool
		t, err := scanTodo(rows, append(f.dest(), &pushEligible)...)
		if err != nil {
			return 0, err
		}
		f.attach(&t) // a reap at the cap carries its final attempt (SPEC-0034 REQ-15)
		reaped = append(reaped, t)
		closed = append(closed, f.closed)
		eligible = append(eligible, pushEligible)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	s.fireRequeued(reaped, eligible)
	// One lease expiry per reaped row, requeued or dead-lettered alike (SPEC-0023 REQ-3). A
	// dead-letter here deliberately does NOT also count TodoFinished(outcome="fail"): that counter
	// is claimant-reported outcomes, and nobody reported this one. Lease expiry is its own signal, and
	// counting it twice would inflate the failure rate with the very stall it already measures.
	// Each reaped attempt close is counted beside its lease expiry, one each (SPEC-0034 REQ-14).
	// Governing: SPEC-0023 REQ-3 "Lifecycle counters", ADR-0028.
	for i, t := range reaped {
		s.fireTodoHook(t.State, t)
		s.fireDeadLettered(t, DeadLetteredLease, eligible[i]) // issue #588: a reap at the cap is a dead letter
		s.metricsOrNop().LeaseExpired(t.Queue)
		if closed[i] {
			s.countAttemptClosed(t.Queue, "reaped")
		}
	}
	return int64(len(reaped)), nil
}

// classifyMiss distinguishes "todo absent" (ErrNotFound) from "todo present but not in the expected
// state / not owned" (ErrConflict) after a conditional UPDATE affected no rows.
//
// The existence probe is TENANT-SCOPED: endpointID narrows it to rows the caller owns, so a todo
// belonging to a different endpoint classifies as ErrNotFound, exactly like an id that was never
// minted. Probing globally made this function a cross-tenant existence oracle — endpoint B could
// call ClaimTodo with a guessed id and read the returned error to learn whether endpoint A owned
// it (ErrConflict = "exists", ErrNotFound = "does not"), leaking the membership of A's id space
// through a path that correctly refused to return the row itself.
//
// The OPERATOR paths must not use this one. They used to: the carve-out here said an empty
// endpointID meant "an operator twin, which legitimately sees every tenant and wants the global
// probe", which was true of a single-operator instance and false the moment there were six. It
// left every Board action a cross-tenant existence oracle even after the UPDATE itself was
// scoped — the row was correctly refused and the error still confirmed it existed. They use
// classifyMissForHuman instead.
//
// The global probe still has callers: the A2A state primitives in todos_a2a.go (CancelTodo,
// RejectTodo and the two interrupt transitions). Those are not a live leak today — nothing outside
// the store package calls them yet, they are built ahead of the A2A handler — but they MUST take a
// tenant scope before that handler lands, or they reintroduce this oracle on a new surface. Tracked
// on #176.
// Governing: ADR-0022, SPEC-0003 REQ "Endpoint Ownership (Tenant Isolation)".
func (s *Store) classifyMiss(ctx context.Context, endpointID, id string) error {
	var exists bool
	var err error
	if endpointID == "" {
		err = s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM todos WHERE id=$1 AND queue <> 'quarantine')`, id).Scan(&exists)
	} else {
		err = s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM todos WHERE id=$1 AND endpoint_id=$2 AND queue <> 'quarantine')`, id, endpointID).Scan(&exists)
	}
	if err != nil {
		return err
	}
	if exists {
		return ErrConflict
	}
	return ErrNotFound
}

// classifyMissForHuman is classifyMiss for the operator (human-session) paths: same
// present-but-wrong-state vs absent distinction, with the existence probe narrowed to the todos
// that human owns.
//
// Scoping the probe is not belt-and-braces on top of the scoped UPDATE — it is the half that
// closes the oracle. A scoped UPDATE alone still answers "conflict" for another tenant's live
// todo, and "conflict" vs "not found" is exactly the one bit an attacker needs to enumerate
// another tenant's ids. Governing: SPEC-0007 REQ "Human as Accountable Principal"; ADR-0022.
func (s *Store) classifyMissForHuman(ctx context.Context, ownerHumanID, id string) error {
	var exists bool
	if err := s.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM todos t
		                JOIN endpoints ep ON ep.id = t.endpoint_id
		                JOIN agents    ag ON ag.id = ep.agent_id AND ag.owner_human_id = $2
		               WHERE t.id = $1)`, id, ownerHumanID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return ErrConflict
	}
	return ErrNotFound
}

// EventInput is the input to InsertEvent.
type EventInput struct {
	Source       string
	Family       string
	EventType    string
	ExternalID   string
	TrustMode    string
	Verified     bool
	VerifyDetail string
	ContentType  string
	Headers      []byte // sanitized JSON
	Payload      []byte
	SourceIP     string
	// WebhookID is the self-managed webhook the delivery arrived on ("" for other receivers), and
	// RoutingTrace how the routing stage decided it (nil when the delivery was not routed). Both are
	// written with the row so history can never show a delivery without its route.
	// Governing: SPEC-0020 REQ "Routing Trace", REQ "Drop Action Semantics".
	WebhookID    string
	RoutingTrace []byte
	// EndpointID is the endpoint that OWNS the delivery: the resolved webhook's endpoint for a
	// self-managed delivery, the target endpoint for an operator push. It is written once and kept
	// when the webhook is later deleted; every history read filters on it, and it is part of the
	// dedup key so one owner's delivery is never answered with another's event. Left empty with a
	// WebhookID set, it is resolved from the webhook; left empty without one, the event has no
	// owner and no agent can ever read it. Governing: ADR-0038, SPEC-0033 REQ "Owner-Scoped History
	// Reads", REQ "Closing the Audited Surfaces" (F14).
	EndpointID string
	// Disposition is the intake outcome (DispositionRouted and friends); empty records routed.
	// Governing: SPEC-0026 REQ-1.
	Disposition string
}

// InsertEvent records an accepted delivery, deduping on (endpoint_id, source, external_id). Returns the event id
// (existing id on a duplicate delivery). Newly inserted events fire the event hook.
func (s *Store) InsertEvent(ctx context.Context, e EventInput) (int64, error) {
	ev, inserted, err := insertEvent(ctx, s.pool, e)
	if err != nil {
		return 0, err
	}
	if inserted {
		s.fireEventHook(ev)
	}
	return ev.ID, nil
}

// insertEvent is the querier-based core of InsertEvent, runnable on the pool or inside a
// transaction. The returned bool reports whether a NEW row was inserted (false = duplicate
// delivery, existing row returned). The EventSummary carries the fields the Board feed renders.
func insertEvent(ctx context.Context, q querier, e EventInput) (EventSummary, bool, error) {
	ev := EventSummary{Source: e.Source, EventType: e.EventType, TrustMode: e.TrustMode}
	if e.EndpointID == "" && e.WebhookID != "" {
		// The owner of a webhook delivery is the webhook's endpoint by definition; resolve it here
		// so no caller can record a webhook delivery without one.
		if err := q.QueryRow(ctx, `SELECT endpoint_id::text FROM endpoint_webhooks WHERE id = $1::uuid`,
			e.WebhookID).Scan(&e.EndpointID); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return EventSummary{}, false, fmt.Errorf("store: resolve event owner: %w", err)
		}
	}
	disposition := e.Disposition
	if disposition == "" {
		disposition = DispositionRouted
	}
	err := q.QueryRow(ctx, `
		INSERT INTO events (source, family, event_type, external_id, trust_mode, verified, verify_detail,
			content_type, headers, payload, payload_size, source_ip, webhook_id, routing_trace, disposition, endpoint_id)
		VALUES ($1,$2,NULLIF($3,''),NULLIF($4,''),$5,$6,NULLIF($7,''),NULLIF($8,''),$9,$10,$11,NULLIF($12,'')::inet,
			NULLIF($13,'')::uuid, $14, $15, NULLIF($16,'')::uuid)
		ON CONFLICT (endpoint_id, source, external_id) WHERE external_id IS NOT NULL DO NOTHING
		RETURNING id, received_at`,
		e.Source, e.Family, e.EventType, e.ExternalID, e.TrustMode, e.Verified, e.VerifyDetail,
		e.ContentType, e.Headers, e.Payload, len(e.Payload), e.SourceIP, e.WebhookID, e.RoutingTrace,
		disposition, e.EndpointID).Scan(&ev.ID, &ev.ReceivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// Duplicate delivery — fetch the existing row, and only within the same owner (F14).
		if err2 := q.QueryRow(ctx, `
			SELECT id, received_at FROM events
			WHERE endpoint_id IS NOT DISTINCT FROM NULLIF($3,'')::uuid AND source = $1 AND external_id = $2`,
			e.Source, e.ExternalID, e.EndpointID,
		).Scan(&ev.ID, &ev.ReceivedAt); err2 != nil {
			return EventSummary{}, false, err2
		}
		return ev, false, nil
	}
	if err != nil {
		return EventSummary{}, false, err
	}
	return ev, true, nil
}

// Doorbell heartbeat
//
// A doorbell is a hint and the queue is the ledger (ADR-0013) — but under push-only delivery that
// promise was only half true. A push that arrived while every worker was mid-turn, or was dropped
// by a transport fault, or landed during a restart, was never repeated, so the todo sat pending
// forever with nothing to surface it again. Fifty rows accumulated exactly that way, every one of
// them work somebody asked for.
//
// This is the other half: pending rows that nobody claimed get rung again, on a widening interval,
// a bounded number of times.
//
// @joestump-agent 09/06/2026 - Added after the push path was fixed and the backlog it had already
// created turned out to have no way to drain itself.

// ringBackoff is the delay before the Nth re-ring of an unclaimed todo (1-based: attempt 1 has
// already happened at creation). It widens so a todo nobody wants costs a handful of pushes rather
// than one per sweep forever, and stops entirely at ringMaxAttempts.
//
// Chosen against how these consumers actually behave: a worker mid-turn on a PR review is busy for
// minutes, not seconds, so the first retry waits long enough to outlast an ordinary turn instead of
// arriving while the same worker is still head-down.
func ringBackoff(attempt int) time.Duration {
	switch {
	case attempt <= 1:
		return 5 * time.Minute
	case attempt == 2:
		return 20 * time.Minute
	case attempt == 3:
		return time.Hour
	default:
		return 6 * time.Hour
	}
}

const (
	// ringMaxAttempts bounds re-ringing. After this many pushes the row stays pending and visible
	// on the board but stops costing a model turn: if five doorbells over seven hours have not got
	// it picked up, a sixth is not the answer and something else is wrong.
	ringMaxAttempts = 5

	// ringSweepLimit caps how many todos one sweep re-rings. A backlog is exactly when this matters
	// — waking every worker for fifty rows at once is a token bomb, and each push costs a model
	// turn. Oldest-first ordering means a small limit still drains steadily.
	ringSweepLimit = 3
)

// RingUnclaimed returns pending todos whose doorbell is due to be repeated, marking them rung in
// the same statement so two sweeps only rarely select the same row: the lock step re-checks ids
// picked under an earlier snapshot rather than re-running the eligibility predicates at lock time,
// so a concurrent ring committing between the snapshot and the FOR UPDATE can double-ring once.
// That narrowed, best-effort exclusivity is acceptable — the system is best-effort and the
// doorbell is a hint.
//
// The sweep round-robins across endpoints: each todo is ranked within its OWN endpoint's backlog
// and the pick orders by that rank first, so every endpoint contributes its best candidate before
// any endpoint contributes its second. A single deep backlog can no longer absorb the whole budget
// and starve the endpoint someone is actually waiting on, while an endpoint alone in having work
// still gets the full budget (the higher ranks are all it has to offer).
//
// Only todos on an ACTIVE endpoint are candidates. A revoked endpoint's rows are undrainable by
// construction — the credential no longer authenticates, so no session can ever exist to receive
// the push — and because older endpoints hold the oldest rows, an unguarded sweep reaches for them
// first. Without this join the entire ring budget is spent on work nobody can ever do:
// observed in production with 1,442 pending rows across two revoked endpoints absorbing every
// sweep while live endpoints, holding the work someone had actually asked for, were never reached.
// The symptom was silent — each ring resolved to no session, so PublishTodoReady returned early
// and logged neither a delivery nor a drop.
//
// DELIBERATELY NOT endpoint-scoped, for the same reason as RequeueDueRetries: it is a system-wide
// maintenance sweep on a timer with no authenticated caller to scope to. It moves no row between
// tenants and reads nothing out to anyone — each returned row carries its own endpoint_id, and the
// publish path filters on that, so the tenant boundary is enforced where the work is delivered and
// claimed rather than where it ages.
//
// RECEIVER FILTER: receivers is the set of endpoints that, right now, could take a ring from THIS
// instance — at least one session attached here (streaming or not; the store cannot see sessions,
// so the sweep loop's registry feeds this in) AND effectively present. A ring that resolved to no
// session still charged the row, so a consumer away for five sweep cycles came back to a spent
// budget and silence: the rings went to an empty room. Only rows on a receiver are selected and
// charged now; every other row keeps its full budget for its consumer's return, where the attach
// catch-up reaches it. An empty receivers means nothing can take a ring anywhere on this instance,
// so the sweep selects nothing.
//
// Presence is filtered here as well as in the publisher (SPEC-0022 REQ-5 "Held Doorbells"): while
// an endpoint is out, PublishTodoReady drops the ring AFTER this statement has already charged the
// row, so the sweep would burn every re-ring across a night off and the todo would never be rung
// again on its agent's return. The Handler decides presence (ADR-0027) and hands over the ids; this
// query only takes the list, so the precedence rule still lives in one place.
//
// Governing: ADR-0013 (queue is the ledger, push is a hint); SPEC-0003 REQ "Endpoint Ownership
// (Tenant Isolation)" background-sweep exemption; SPEC-0011 REQ "Best-Effort Lossy Delivery",
// REQ "Doorbell Heartbeat" (receiver filter); ADR-0027, SPEC-0022 REQ-5 "Held Doorbells"
// (an absent endpoint is not a receiver).
func (s *Store) RingUnclaimed(ctx context.Context, receivers []string) ([]Todo, error) {
	if len(receivers) == 0 {
		return nil, nil
	}
	rows, err := s.pool.Query(ctx, `
		WITH ranked AS (
			SELECT t.id,
			       t.last_ringed_at,
			       t.created_at,
			       -- Rank within each endpoint's own backlog. Ordering the pick by this rank
			       -- first is what makes the sweep round-robin: every endpoint contributes its
			       -- best candidate before any endpoint contributes its second. A single
			       -- endpoint sitting on hundreds of rows can no longer absorb the whole budget
			       -- and starve the endpoint someone is actually waiting on — while an endpoint
			       -- that is alone in having work still gets the full budget, because the higher
			       -- ranks are all it has to offer.
			       row_number() OVER (
			         PARTITION BY t.endpoint_id
			         ORDER BY t.last_ringed_at NULLS FIRST, t.created_at
			       ) AS rn
			FROM todos t
			-- A revoked endpoint's credential no longer authenticates, so no session can ever
			-- receive its pushes. Its todos are undrainable by construction, and because
			-- revocation happens to old endpoints they are also the oldest rows in the table —
			-- exactly the rows a globally oldest-first sweep reaches for. Excluded at the source.
			JOIN endpoints ep ON ep.id = t.endpoint_id AND ep.state = 'active'
			WHERE t.state = 'pending' AND t.queue <> 'quarantine'
			  AND t.ring_attempts < $1
			  -- Receiver filter (SPEC-0011 REQ "Doorbell Heartbeat", SPEC-0022 REQ-5 "Held Doorbells"):
			  -- charging a row whose ring has nowhere to land spends a re-ring the consumer will need
			  -- when it returns, so a row is a candidate only for an instance that has a session
			  -- attached to its endpoint AND whose endpoint is effectively in. The caller holds the
			  -- registry and the presence cache and feeds this in; empty never reaches here.
			  AND t.endpoint_id = ANY($8::uuid[])
			  -- Sender gate (SPEC-0011): only a todo whose delivery event exists AND passed
			  -- per-source verification — or came from a token-trust self-managed webhook,
			  -- whose credential is the unguessable ingest URL (SPEC-0006) — is ever
			  -- doorbell-eligible. The gate must live in the wakeup query, not the publisher,
			  -- so it cannot be bypassed: the reaper republishes through the same path a fresh
			  -- delivery uses, and the create path deliberately withholds the doorbell from
			  -- unverified (open-trust) and event-less todos, which degrade to pull. This is
			  -- the same predicate the create path applies when deciding whether to ring (see
			  -- the CreateEventTodos gates above); PendingDoorbellTodos, the pull read, is
			  -- deliberately stricter (e.verified only) since a human-driven pull should only
			  -- surface verified deliveries.
			AND t.event_id IS NOT NULL
			  AND EXISTS (SELECT 1 FROM events ev WHERE ev.id = t.event_id AND (ev.verified OR ev.trust_mode = 'token'))
			  -- A paused queue is not re-rung (ADR-0048): the heartbeat would spend ring budget on
			  -- a backlog the consumer is forbidden to claim until resume.
			  AND NOT EXISTS (SELECT 1 FROM queue_pause qp WHERE qp.queue = t.queue)
			  AND (
			    -- Never rung by this mechanism: wait out the first backoff from creation, so a
			    -- todo whose original doorbell is still in flight is not immediately doubled.
			    (t.last_ringed_at IS NULL AND t.created_at < now() - $2::interval)
			    -- A todo marked by a digest (store.MarkDigestRung) has last_ringed_at set while
			    -- ring_attempts is still 0, so it would fall into the schedule's last step and
			    -- wait hours for its first ring. Its next ring is the first one: it waits the
			    -- first step from the digest, as from creation (SPEC-0011 REQ "Doorbell
			    -- Heartbeat"; SPEC-0022 scenario "Digest does not starve or double-ring a todo").
			    OR t.last_ringed_at < now() - (
			      CASE WHEN t.ring_attempts = 0 THEN $2::interval ELSE (
			        CASE t.ring_attempts
			          WHEN 1 THEN $3::interval
			          WHEN 2 THEN $4::interval
			          WHEN 3 THEN $5::interval
			          ELSE $6::interval
			        END )
			      END
			    )
			  )
		),
		-- Both CTEs are MATERIALIZED so each runs exactly once. Inlined as IN-subqueries they can
		-- land on the inner side of a nested loop and be rescanned per updated row; the cap then
		-- holds only because the window sort happens to replay the same ids (see RingOnAttach).
		picked AS MATERIALIZED (
			SELECT id FROM ranked
			ORDER BY rn, last_ringed_at NULLS FIRST, created_at
			LIMIT $7
		),
		-- Re-select through a plain scan so SKIP LOCKED still applies: a window function cannot
		-- be combined with FOR UPDATE, and dropping the lock would let two sweeps (or two
		-- instances) ring the same todo twice. Re-check the claim guard at lock time so a todo
		-- claimed between the pick and the lock is not rung anyway.
		locked AS MATERIALIZED (
			SELECT id AS lock_id FROM todos WHERE id IN (SELECT id FROM picked) AND state = 'pending'
			FOR UPDATE SKIP LOCKED
		)
		UPDATE todos SET ring_attempts = ring_attempts + 1, last_ringed_at = now()
		FROM locked WHERE todos.id = locked.lock_id
		RETURNING `+todoCols,
		ringMaxAttempts,
		ringBackoff(1), ringBackoff(2), ringBackoff(3), ringBackoff(4), ringBackoff(5),
		ringSweepLimit, receivers)
	if err != nil {
		return nil, fmt.Errorf("store: ring unclaimed: %w", err)
	}
	defer rows.Close()
	var out []Todo
	for rows.Next() {
		t, err := scanTodo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

const (
	// attachRingLimit caps how many todos one stream attach rings. A consumer that comes back to a
	// deep backlog gets its oldest few at once and the heartbeat sweep paces the rest — waking it
	// for fifty rows in one breath is the token bomb ringSweepLimit exists to prevent.
	attachRingLimit = 3
	// attachRingCooldown is the least time between two attach rings of the same todo. A consumer
	// that dies ON the doorbell reconnects, is rung, and dies again; the cooldown turns that loop
	// into at most one push per todo per minute, and ringMaxAttempts ends it.
	attachRingCooldown = time.Minute
)

// RingOnAttach is the catch-up ring: when a session opens its notification stream, the pending,
// doorbell-eligible todos in its scope are rung on THAT stream at once instead of waiting for the
// heartbeat sweep. The sweep exists for work nobody picked up; this exists for work that landed
// while the consumer was away — created during a restart, or pushed into a stream that had just
// dropped — which the sweep reaches only after its first backoff, three rows at a time, and never
// at all once the row's ring budget was spent ringing an empty room.
//
// Same ledger, same budget. Rows are charged exactly as the sweep charges them (ring_attempts,
// last_ringed_at), so the two mechanisms share ringMaxAttempts and a row rung here is not rung
// again by the next sweep. Same sender gate as RingUnclaimed, for the same reason: it lives in the
// query so it cannot be bypassed. Unlike the sweep this IS endpoint-scoped — the caller is an
// authenticated session and every row returned is its own (ADR-0022).
//
// Governing: ADR-0013 (queue is the ledger, push is a hint); SPEC-0011 REQ "Best-Effort Lossy
// Delivery and Degradation to Pull" (scenario "Reconnecting session is rung for waiting work").
//
// @justinabrahms 09/13/2026 - Added: a worker that restarted found nothing at its door until the
// next sweep, and nothing ever again for rows whose five rings had gone to no one.
func (s *Store) RingOnAttach(ctx context.Context, endpointID string, queues []string) ([]Todo, error) {
	if endpointScope(endpointID) != nil || len(queues) == 0 {
		return nil, nil
	}
	// The pick is a MATERIALIZED CTE joined by FROM, never `WHERE id IN (... LIMIT ... SKIP
	// LOCKED)`: as an IN-subquery the planner may put it on the inner side of a nested loop and
	// rescan it per outer row, SKIP LOCKED then drops the rows this UPDATE already changed, and each
	// rescan's LIMIT reaches further — ringing the whole backlog. MATERIALIZED runs it exactly once.
	rows, err := s.pool.Query(ctx, `
		WITH picked AS MATERIALIZED (
			SELECT t.id AS pick_id FROM todos t
			WHERE t.endpoint_id = $1
			  AND t.queue = ANY($2) AND t.queue <> 'quarantine'
			  AND t.state = 'pending'
			  AND t.ring_attempts < $3
			  -- Sender gate (SPEC-0011): the predicate RingUnclaimed applies, unchanged.
			  AND t.event_id IS NOT NULL
			  AND EXISTS (SELECT 1 FROM events ev WHERE ev.id = t.event_id AND (ev.verified OR ev.trust_mode = 'token'))
			  AND NOT EXISTS (SELECT 1 FROM queue_pause qp WHERE qp.queue = t.queue) -- ADR-0048
			  AND (t.last_ringed_at IS NULL OR t.last_ringed_at < now() - $4::interval)
			ORDER BY t.created_at
			LIMIT $5
			FOR UPDATE SKIP LOCKED
		)
		UPDATE todos SET ring_attempts = ring_attempts + 1, last_ringed_at = now()
		FROM picked WHERE todos.id = picked.pick_id
		RETURNING `+todoCols,
		endpointID, queues, ringMaxAttempts, attachRingCooldown, attachRingLimit)
	if err != nil {
		return nil, fmt.Errorf("store: ring on attach: %w", err)
	}
	defer rows.Close()
	var out []Todo
	for rows.Next() {
		t, err := scanTodo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// deadLetterEndpointTodos is the todo half of the revocation cascade, run inside the SAME
// transaction that kills the endpoint rows (RevokeEndpoint, ExpireEndpoints, RevokeFriendEdge).
//
// A revoked endpoint's credential no longer authenticates, so no session can ever claim its
// pending work again: those todos are undrainable by construction. Left pending they are not
// merely untidy — they are load-bearing garbage. They accumulate at the OLD end of the table (an
// endpoint is revoked after a life of receiving work), so every oldest-first sweep reaches for
// them first, and a doorbell that resolves to no session logs nothing at all. In production 1,442
// such rows silently absorbed the entire heartbeat budget while live endpoints holding real work
// were never rung (#169).
//
// They dead-letter rather than retry: next_retry_at stays NULL because there is no future in which
// this endpoint drains them. The result records why, so the row explains itself to whoever finds it.
// Governing: SPEC-0007 REQ "Instant, Total Revocation"; SPEC-0016 REQ "Revocation Cascade".
func deadLetterEndpointTodos(ctx context.Context, q querier, endpointIDs []string) (closedQueues []string, err error) {
	if len(endpointIDs) == 0 {
		return nil, nil
	}
	// A claimed or interrupted todo's open attempt closes revoked/dead_lettered in the same
	// statement (SPEC-0034 REQ-3); a pending todo has none.
	rows, err := q.Query(ctx, `
		WITH upd AS (
			UPDATE todos SET
				state = 'failed',
				next_retry_at = NULL,
				lease_expires_at = NULL,
				owner = NULL,
				result = jsonb_build_object(
					'error', 'endpoint_revoked',
					'detail', 'the endpoint this todo was routed to was revoked; no session can claim it'
				),
				updated_at = now(),
				completed_at = now()
			WHERE endpoint_id = ANY($1::uuid[]) AND queue <> 'quarantine' AND state IN ('pending', 'claimed', 'input-required', 'auth-required')
			RETURNING todos.*
		),
		`+closedArmUnreported("revoked", "'dead_lettered'")+`
		SELECT upd.queue FROM upd JOIN closed c ON c.todo_id = upd.id`,
		endpointIDs)
	if err != nil {
		return nil, fmt.Errorf("store: dead-letter endpoint todos: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var queue string
		if err := rows.Scan(&queue); err != nil {
			return nil, fmt.Errorf("store: dead-letter endpoint todos: %w", err)
		}
		closedQueues = append(closedQueues, queue)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: dead-letter endpoint todos: %w", err)
	}
	return closedQueues, nil
}

// countRevokedAttempts counts the attempts a committed revocation cascade closed.
func (s *Store) countRevokedAttempts(queues []string) {
	for _, q := range queues {
		s.countAttemptClosed(q, "revoked")
	}
}
