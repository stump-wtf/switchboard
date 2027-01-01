// Package store is the raw-SQL data-access layer over PostgreSQL (ADR-0002): a thin set of typed
// functions, no ORM. It owns humans/sessions/agents/endpoints, the durable todo queue, and events.
package store

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrNotFound is returned when a lookup matches no row.
var ErrNotFound = errors.New("store: not found")

// TodoTransitionHook observes committed todo lifecycle transitions for best-effort in-process
// fan-out (e.g. the web UI's SSE hub). verb is one of created|claimed|done|failed|pending
// (pending = a retry/requeue/reaper re-surface). Implementations MUST NOT block: delivery is
// presentation only — PostgreSQL remains the source of truth and a missed call costs nothing but a
// UI refresh. Governing: SPEC-0012 REQ "Live Updates via SSE" (best-effort presentation).
// A dead-letter transition's t carries FinalAttempt (SPEC-0034 REQ-15); consumers that do not
// render it ignore it.
type TodoTransitionHook func(verb string, t Todo)

// TodoDoorbellHook observes committed todo creations that are eligible for a channel push. The
// store applies the SPEC-0011 sender gate before firing: only todos persisted together with a
// VERIFIED delivery event ring the doorbell — per-source verification (ADR-0003) plus human
// ownership of the receiving endpoint (ADR-0008) are the "gate on the sender" the Channels
// standard requires. Implementations MUST NOT block: the push is only a doorbell, PostgreSQL
// remains the ledger, and a missed call costs latency, never work.
// Governing: SPEC-0011 REQ "Sender Gate and Injection Safety", ADR-0013.
type TodoDoorbellHook func(t Todo)

// EventHook observes newly committed inbound events (accepted deliveries) for best-effort
// in-process fan-out — the Board's live "incoming lines" feed. Duplicate deliveries (idempotent
// event dedup) do not fire. Same contract as TodoTransitionHook: never block, never authoritative.
// Governing: SPEC-0013 REQ "Board View — Live Incoming Lines".
type EventHook func(e EventSummary)

// EndpointSeenHook observes committed endpoint last-seen stamps (a vended credential just
// authenticated successfully) for best-effort in-process fan-out — the endpoint_seen typed SSE
// event. Same contract as TodoTransitionHook: never block, never authoritative.
// Governing: SPEC-0013 REQ "Live Updates and Toasts" (endpoint last-seen updates).
type EndpointSeenHook func(endpointID string, seenAt time.Time)

// SecretCipher seals and opens held secrets that switchboard must keep recoverable (it cannot hash
// a webhook signing secret it has to recompute HMACs with). It is satisfied by *cred.SecretBox.
// Decrypt returns a non-prefixed (legacy plaintext) value unchanged, so a store configured with a
// cipher still reads rows written before encryption was enabled. Governing: SPEC-0006 REQ
// "Switchboard Owns Secrets, Verification, and Idempotency".
type SecretCipher interface {
	Encrypt(plaintext string) (string, error)
	Decrypt(stored string) (string, error)
}

// Option configures a Store at construction. Kept variadic so New's signature stays stable for the
// many existing call sites that pass only a pool.
type Option func(*Store)

// WithSecretCipher enables at-rest encryption of held secrets (currently self-managed webhook signing
// secrets). Omit it (or pass nil) to keep the legacy plaintext behavior. Governing: SPEC-0006 REQ
// "Switchboard Owns Secrets, Verification, and Idempotency".
func WithSecretCipher(c SecretCipher) Option {
	return func(s *Store) { s.secretCipher = c }
}

// Store wraps a pgx pool.
type Store struct {
	pool *pgxpool.Pool
	// secretCipher, when set, encrypts held secrets at rest (webhook signing secrets). nil = plaintext.
	secretCipher SecretCipher
	// log, when set (WithLogger), carries security-relevant warnings about what was persisted —
	// currently the plaintext-signing-secret warning in secretwarn.go. Optional and nil-safe: the
	// store's data-access behaviour does not depend on it.
	log *slog.Logger
	// todoHooks/eventHook/endpointSeenHook are read on every transition and set (rarely) at wiring
	// time; atomic so a late registration can never race in-flight transitions. Transitions have
	// several consumers (AddTodoTransitionHook), the other two have one.
	todoHooks        atomic.Pointer[[]TodoTransitionHook]
	eventHook        atomic.Pointer[EventHook]
	endpointSeenHook atomic.Pointer[EndpointSeenHook]
	// doorbellHook is the same seam for push-eligible creations (the MCP channel doorbell).
	doorbellHook atomic.Pointer[TodoDoorbellHook]
	// readyHook observes push-eligible transitions into pending — creations AND requeues — for the
	// SPEC-0024 notify-hook dispatcher and the SPEC-0040 agent-relay trigger (SetTodoReadyHook,
	// AddTodoReadyHook).
	readyHook atomic.Pointer[[]TodoReadyHook]
	// deadLetterHook observes the transitions that dead-letter a todo, for the notify-hook
	// dispatcher (SetTodoDeadLetteredHook, issue #588).
	deadLetterHook atomic.Pointer[TodoDeadLetteredHook]
	// requeuedHook observes retries the scheduler re-queued, before their wakeup (todos.go).
	requeuedHook atomic.Pointer[TodoRequeuedHook]
	// metricsSink receives the SPEC-0023 REQ-3 lifecycle counters (metrics.go). Nil = no-op.
	metricsSink atomic.Pointer[Metrics]
}

// New builds a Store over the given pool, applying any options (e.g. WithSecretCipher).
func New(pool *pgxpool.Pool, opts ...Option) *Store {
	s := &Store{pool: pool}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// AddTodoTransitionHook subscribes fn to committed todo transitions, beside the hooks already
// registered. The web board, the A2A task streams and the A2A push dispatcher all subscribe here, and
// there is deliberately no way to replace or clear the list: a setter here once let the push
// dispatcher's wiring displace the task streams without a trace. Safe to call concurrently with store
// use; a hook added after transitions have happened sees the next one only.
func (s *Store) AddTodoTransitionHook(fn TodoTransitionHook) {
	if fn == nil {
		return
	}
	for {
		old := s.todoHooks.Load()
		var fns []TodoTransitionHook
		if old != nil {
			fns = append(fns, *old...)
		}
		fns = append(fns, fn)
		if s.todoHooks.CompareAndSwap(old, &fns) {
			return
		}
	}
}

// fireTodoHook invokes every registered transition hook, in the order they were added. Called only
// after a transition has durably committed, so observers can never see a state the database does not.
func (s *Store) fireTodoHook(verb string, t Todo) {
	fns := s.todoHooks.Load()
	if fns == nil {
		return
	}
	for _, fn := range *fns {
		fn(verb, t)
	}
}

// SetEventHook registers fn to observe newly committed inbound events. Safe to call concurrently
// with store use; passing nil clears the hook.
func (s *Store) SetEventHook(fn EventHook) {
	if fn == nil {
		s.eventHook.Store(nil)
		return
	}
	s.eventHook.Store(&fn)
}

// fireEventHook invokes the registered event hook, if any. Called only after the event row has
// durably committed (post-Commit for transactional inserts).
func (s *Store) fireEventHook(e EventSummary) {
	if fn := s.eventHook.Load(); fn != nil {
		(*fn)(e)
	}
}

// SetEndpointSeenHook registers fn to observe committed endpoint last-seen stamps. Safe to call
// concurrently with store use; passing nil clears the hook.
func (s *Store) SetEndpointSeenHook(fn EndpointSeenHook) {
	if fn == nil {
		s.endpointSeenHook.Store(nil)
		return
	}
	s.endpointSeenHook.Store(&fn)
}

// fireEndpointSeenHook invokes the registered endpoint-seen hook, if any. Called only after the
// last_seen_at stamp has durably committed.
func (s *Store) fireEndpointSeenHook(endpointID string, seenAt time.Time) {
	if fn := s.endpointSeenHook.Load(); fn != nil {
		(*fn)(endpointID, seenAt)
	}
}

// SetTodoDoorbellHook registers fn to observe committed, push-eligible todo creations. Safe to
// call concurrently with store use; passing nil clears the hook.
func (s *Store) SetTodoDoorbellHook(fn TodoDoorbellHook) {
	if fn == nil {
		s.doorbellHook.Store(nil)
		return
	}
	s.doorbellHook.Store(&fn)
}

// Reasons a TodoReadyHook is told why a todo became ready (SPEC-0024 REQ-6).
//
// ReadyStalled is not a transition: the todo was already pending. It says the queue it sits in has
// held claimable work past the stall threshold with nothing claimed since the last wake, so the
// consumer is told again (ADR-0045). A consumer that only reads todo_id is unaffected; one that
// branches on reason must treat an unknown value as an ordinary wake, which is why the wake reuses
// this hook instead of a new notification type.
const (
	ReadyCreated  = "created"
	ReadyRequeued = "requeued"
	ReadyStalled  = "stalled"
	// ReadyResumed is not a transition either: the resume half of ADR-0048. A resumed queue's
	// backlog was already pending the whole pause; the resume fires this for the oldest pending row
	// so hook-driven consumers learn the queue is open again. A consumer that does not know the
	// value treats it as an ordinary wake, exactly as with ReadyStalled.
	ReadyResumed = "resumed"
)

// TodoReadyHook observes a push-eligible todo entering `pending` after its statement committed:
// reason is ReadyCreated for a new todo and ReadyRequeued when the lease reaper or the retry
// scheduler returns one to pending. It fires once per transition, on the instance whose statement
// performed it; never for a redelivery that dedups, a heartbeat re-ring or a todo leaving pending.
// ReadyStalled is the one call that is not a transition: the queue-stall sweep fires it for a todo
// that never moved, because its queue stopped making progress (ADR-0045).
// Same contract as TodoDoorbellHook: never block, never authoritative.
// Governing: SPEC-0024 REQ-6 "Trigger and Sender Gate", SPEC-0011 REQ "Sender Gate and Injection
// Safety".
type TodoReadyHook func(t Todo, reason string)

// SetTodoReadyHook registers fn as the ready hook's only subscriber, provided none is registered
// yet; nil clears every subscriber. A second setter is refused: it leaves the subscribers already
// there (the notify-hook dispatcher, the agent-relay trigger) in place and changes nothing, so no
// later wiring can silently drop a subscription. To subscribe beside another one use
// AddTodoReadyHook. It is separate from the doorbell hook so a subscriber is not subject to the
// doorbell's re-ring suppression (SPEC-0024 REQ-6).
func (s *Store) SetTodoReadyHook(fn TodoReadyHook) {
	if fn == nil {
		s.readyHook.Store(nil)
		return
	}
	fns := []TodoReadyHook{fn}
	s.readyHook.CompareAndSwap(nil, &fns)
}

// AddTodoReadyHook subscribes fn beside the hook(s) already registered, without replacing them:
// the notify-hook dispatcher and the agent-relay trigger both branch at this one seam (ADR-0060
// "One trigger, many wakes"). SetTodoReadyHook(nil) still clears every subscriber. Safe against a
// concurrent fire; adding after transitions have happened subscribes to the next one only.
func (s *Store) AddTodoReadyHook(fn TodoReadyHook) {
	if fn == nil {
		return
	}
	for {
		old := s.readyHook.Load()
		var fns []TodoReadyHook
		if old != nil {
			fns = append(append([]TodoReadyHook(nil), (*old)...), fn)
		} else {
			fns = []TodoReadyHook{fn}
		}
		if s.readyHook.CompareAndSwap(old, &fns) {
			return
		}
	}
}

func (s *Store) fireReady(t Todo, reason string) {
	// A quarantined todo never signals readiness, whatever path reaches here: the SPEC-0011 sender
	// gate is amended by SPEC-0026 REQ-6, and a held intake fires no ready hook. A release fires it
	// once the row has left the quarantine queue (ApplyQuarantineRelease).
	//
	// A `blocked` todo never signals either, for the same reason (issue #583): it is not claimable, so
	// a wake would send a worker to find nothing. ReleaseHeldTodo signals it once its blockers close.
	if t.Queue == QueueQuarantine || t.State == StateBlocked {
		return
	}
	fns := s.readyHook.Load()
	if fns == nil {
		return
	}
	// A paused queue stays quiet (ADR-0048): intake persists, but no wake reaches a consumer the
	// operator has quiesced. The stall sweep's backlog wake passes through this same gate, so a
	// pause silences the queue end to end, and the resume re-rings once the pause row is gone.
	if s.queuePausedQuiet(t.Queue) {
		return
	}
	for _, fn := range *fns {
		fn(t, reason)
	}
}

// Reasons a TodoDeadLetteredHook is told why the todo stopped for want of a person.
//
// DeadLetteredExhausted is a claimant's fail at the attempt cap; DeadLetteredLeaseExpired is the
// lease reaper reclaiming a claimed todo at the cap; DeadLetteredInterruptExpired is the same sweep
// reclaiming an interrupted wait at the cap (ADR-0046). A plain lease lapse below the cap requeues
// and fires none of these; it fires ReadyRequeued instead. The revocation cascade is deliberately
// absent: it dead-letters inside the revocation transaction, and the revoked endpoint's hooks are
// gone with it, so there is nothing left to tell.
const (
	DeadLetteredExhausted = "attempts_exhausted"
	DeadLetteredLease     = "lease_expired"
	DeadLetteredInterrupt = "interrupt_expired"
)

// TodoDeadLetteredHook observes a committed transition that left a todo dead-lettered: failed with
// no scheduled retry, so nothing surfaces it again until an operator acts. reason says which path
// got there, and t carries its FinalAttempt (SPEC-0034 REQ-15) so a notification can say what was
// tried. It fires once per dead letter, on the instance whose statement performed it, and only for
// rows that pass the same SPEC-0011 sender gate the ready hook carries: a dead letter's summary is
// sender-written text. Same contract as TodoReadyHook: never block, never authoritative.
// Governing: SPEC-0024 REQ-6 "Trigger and Sender Gate"; issue #588.
type TodoDeadLetteredHook func(t Todo, reason string)

// SetTodoDeadLetteredHook registers fn (nil clears it).
func (s *Store) SetTodoDeadLetteredHook(fn TodoDeadLetteredHook) {
	if fn == nil {
		s.deadLetterHook.Store(nil)
		return
	}
	s.deadLetterHook.Store(&fn)
}

func (s *Store) fireDeadLettered(t Todo, reason string, pushEligible bool) {
	// Only a row that actually stopped retrying is a dead letter. Every call site can reach here with
	// a row that merely failed again below the attempt cap, or with a reaped row that went back to
	// pending, and those announce nothing: the retry countdown, and the ready re-ring, are their
	// signals (issue #588).
	//
	// A dead letter is only ever announced with the sender gate applied (SPEC-0024 REQ-6): the reaper
	// sweeps carry it explicitly because their statements never had one for a row that lands in
	// failed rather than pending. Quarantine is excluded by every statement that reaches here.
	if !t.DeadLetter() || !pushEligible || t.Queue == QueueQuarantine {
		return
	}
	if fn := s.deadLetterHook.Load(); fn != nil {
		(*fn)(t, reason)
	}
}

// fireDoorbell invokes the registered doorbell hook, if any. Callers fire it only after a durable
// commit AND only when the todo's delivery event passed per-source verification (the sender gate).
func (s *Store) fireDoorbell(t Todo) {
	// A quarantined todo never rings an ordinary doorbell, whatever path reaches here: the
	// SPEC-0011 sender gate is amended by SPEC-0026 REQ-6. Classifier doorbells (REQ-8) carry no todo.
	//
	// Nor does a `blocked` one (issue #583): the work cannot start, so a ring would only burn a run on
	// an issue whose blocker has not merged. ReleaseHeldTodo rings it when the hold ends.
	if t.Queue == QueueQuarantine || t.State == StateBlocked {
		return
	}
	fn := s.doorbellHook.Load()
	if fn == nil {
		return
	}
	// A paused queue's creations persist without ringing (ADR-0048): the intake story continues,
	// the delivery story waits for resume. Same never-block contract and fail-open read as fireReady.
	if s.queuePausedQuiet(t.Queue) {
		return
	}
	(*fn)(t)
}

// ErrInvalidIdentity is returned by UpsertHuman for an empty issuer or subject: a human is keyed on
// both, and a blank issuer is what migration 0047 writes for a row of unknown provenance, which no
// login may reach.
var ErrInvalidIdentity = errors.New("store: human issuer and subject are required")

// Human is an authenticated principal: a provider subject at an issuer (Pocket ID OIDC today,
// GitHub OAuth per ADR-0026). Issuer and OIDCSubject are the key the human is upserted on
// (SPEC-0033 REQ "Closing the Audited Surfaces", scenario "Same subject at two issuers"; ADR-0038):
// the operator-form issuer (`https://id.example.com`, `github.com`) and the bare subject, so the
// same subject at two issuers is two humans. Issuer is empty only on a row migration 0047 could not
// attribute. SessionIssuer/ProviderSub are the live session's recorded provenance (SPEC-0021 REQ
// "Session Parity and Provenance"), set by SessionHuman only — blank on a session created before
// provenance existed.
type Human struct {
	ID            string
	Issuer        string
	OIDCSubject   string
	DisplayName   string
	Email         string
	CreatedAt     time.Time
	SessionIssuer string
	ProviderSub   string
}

// UpsertHuman inserts or updates a human keyed on (issuer, subject), returning the current row. An
// empty issuer or subject is ErrInvalidIdentity and writes nothing.
func (s *Store) UpsertHuman(ctx context.Context, issuer, subject, displayName, email string) (Human, error) {
	if issuer == "" || subject == "" {
		return Human{}, ErrInvalidIdentity
	}
	var h Human
	err := s.pool.QueryRow(ctx, `
		INSERT INTO humans (issuer, oidc_subject, display_name, email)
		VALUES ($1, $2, NULLIF($3, ''), NULLIF($4, ''))
		ON CONFLICT (issuer, oidc_subject) DO UPDATE
			SET display_name = COALESCE(NULLIF(EXCLUDED.display_name, ''), humans.display_name),
			    email        = COALESCE(NULLIF(EXCLUDED.email, ''), humans.email)
		RETURNING id::text, issuer, oidc_subject, COALESCE(display_name, ''), COALESCE(email, ''), created_at`,
		issuer, subject, displayName, email,
	).Scan(&h.ID, &h.Issuer, &h.OIDCSubject, &h.DisplayName, &h.Email, &h.CreatedAt)
	return h, err
}

// CountIssuerlessHumans counts the human rows migration 0047 could not attribute (an empty issuer).
// No login can reach one, so a nonzero count at startup means humans are stranded until the
// operator attributes them by hand (docs/guides/15-upgrading.md).
func (s *Store) CountIssuerlessHumans(ctx context.Context) (int, error) {
	var n int
	err := s.pool.QueryRow(ctx, `SELECT count(*) FROM humans WHERE issuer = ''`).Scan(&n)
	return n, err
}

// CreateSession records a server-side session (the caller stores the hash of the opaque cookie token)
// together with its login provenance: the trusted issuer and the provider-side subject
// (SPEC-0021 REQ "Session Parity and Provenance"), in the operator form of the human's own key
// (`https://id.example.com`, `github.com`). Both are empty for a session minted before provenance
// existed; a migration backfills nothing — provenance is recorded at establishment and only there.
func (s *Store) CreateSession(ctx context.Context, tokenHash, humanID string, ttl time.Duration, issuer, providerSub string) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO sessions (token_hash, human_id, expires_at, issuer, provider_sub) VALUES ($1, $2, now() + $3::interval, $4, $5)`,
		tokenHash, humanID, ttl.String(), issuer, providerSub,
	)
	return err
}

// SessionHuman returns the human for a live (unexpired) session, or ErrNotFound, along with the
// session's recorded provenance in SessionIssuer/ProviderSub.
func (s *Store) SessionHuman(ctx context.Context, tokenHash string) (Human, error) {
	var h Human
	err := s.pool.QueryRow(ctx, `
		SELECT h.id::text, h.issuer, h.oidc_subject, COALESCE(h.display_name, ''), COALESCE(h.email, ''), h.created_at,
		       COALESCE(s.issuer, ''), COALESCE(s.provider_sub, '')
		FROM sessions s JOIN humans h ON h.id = s.human_id
		WHERE s.token_hash = $1 AND s.expires_at > now()`,
		tokenHash,
	).Scan(&h.ID, &h.Issuer, &h.OIDCSubject, &h.DisplayName, &h.Email, &h.CreatedAt, &h.SessionIssuer, &h.ProviderSub)
	if errors.Is(err, pgx.ErrNoRows) {
		return Human{}, ErrNotFound
	}
	return h, err
}

// DeleteSession removes a session (logout / revoke).
func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.pool.Exec(ctx, `DELETE FROM sessions WHERE token_hash = $1`, tokenHash)
	return err
}
