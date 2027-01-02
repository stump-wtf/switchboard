package decision

// The decider runner: the ready-hook branch that consumes what rules routed to a decider. A todo
// on the queue routing.DeciderQueue(name) — minted by a rule's {"decider": "name"} action, stored,
// deduped and retried by the ordinary intake machinery — is claimed under a fixed claimant
// identity, asked the decider's provider, its configured actions executed through the decider's
// service adapters, and closed with a result that records what each action did. Every other todo
// passes through untouched: the runner branches on the queue prefix and nothing else, so a decider
// only ever sees the deliveries a rule explicitly sent it (nothing is enriched implicitly).
//
// Error policy, matching how switchboard handles delivery-processing errors:
//   - A decision call that fails (endpoint down, malformed answer) fails the todo (FailTodo), so
//     the store's bounded retry/backoff machinery re-runs it like any worker's failed attempt —
//     the delivery is never lost, and a dead letter is as visible as any other.
//   - An action that fails is recorded on the result and does NOT stop the others: each action
//     runs whatever the earlier ones did, and the row explains each one. Only when every action
//     errored does the completion carry the failure summary.
//
// Per-decider WRITE credentials: each action's service is handed the credential the decider named
// for it — an environment token resolved at startup, never a literal in configuration and never
// the webhook's read-only provider token. Two deciders driving the same service with different
// credentials is the point. The forge ADDRESS the adapter dials still comes from the delivery's
// webhook's provider-read connection, because that is where the item lives.
//
// Governing: ADR-0060 (one trigger, many wakes), ADR-0007 (claim/lease/retry — the store's own
// machinery is the retry policy), ADR-0052 (the per-webhook connection whose address the adapters
// dial), ADR-0063 (the read credential's remit — writes run on the decider's own credential),
// ADR-0025 (the state is untrusted text; it classifies only).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stump-wtf/switchboard/internal/routing"
	"github.com/stump-wtf/switchboard/internal/store"
)

// Claimant is the owner the runner claims under, exactly as the relay's RelayClaimant works: a
// fixed label the completion path can name, whatever instance claimed the todo.
const Claimant = "decider"

// Staging defaults, sized like the relay's deliberately: a staged todo is one claim away from
// being known to need no decider at all.
const (
	DefaultStageSize   = 256
	DefaultStageWorker = 2
)

// DefaultThreshold is the label probability floor a decider leaves unset.
const DefaultThreshold = 0.8

// DefaultMaxStateLen bounds the decision state a decider leaves unset.
const DefaultMaxStateLen = 4000

// todoResult is what the runner writes to the todo's result column: the decision's answers and
// per-action outcomes, so a replay or a pm-intake consumer reads what each action did off the row
// it already reads.
type todoResult struct {
	Type     string            `json:"type"`
	Decider  string            `json:"decider"`
	Provider string            `json:"provider"`
	Forge    string            `json:"forge,omitempty"`
	Repo     string            `json:"repo,omitempty"`
	Number   int64             `json:"number,omitempty"`
	Event    string            `json:"event,omitempty"`
	Action   string            `json:"event_action,omitempty"`
	Answers  map[string]string `json:"answers,omitempty"`
	Actions  []actionOutcome   `json:"actions"`
	// Error is set when the run could not complete its actions: every action errored, no forge
	// connection exists, or the delivery is not a forge item — the classification is recorded and
	// the failure explains what did not happen.
	Error string `json:"error,omitempty"`
}

// RunnerStore is the slice of the store the runner needs. *store.Store satisfies it; tests
// substitute a fake.
type RunnerStore interface {
	// ClaimTodo takes the todo under the runner's claimant, exactly as a worker's claim does.
	ClaimTodo(ctx context.Context, endpointID, id, owner string, ttl time.Duration) (store.Todo, error)
	// CompleteTodo closes the todo with its result, owner-fenced to the claimant.
	CompleteTodo(ctx context.Context, endpointID, id, owner string, result []byte) (store.Todo, error)
	// FailTodo records a processing failure, scheduling the store's bounded retry.
	FailTodo(ctx context.Context, endpointID, id, owner string, result []byte) (store.Todo, error)
	// ProviderReadConnection opens the todo's webhook's forge connection (the credential
	// plumbing the reconcile pass and dependency reads already use).
	ProviderReadConnection(ctx context.Context, webhookID string) (store.ProviderConnection, error)
}

// RunnerOptions configure a Runner. Store, Deciders and Factories are required; the rest default.
type Options struct {
	Store RunnerStore
	// Deciders are the resolved deciders this instance runs, keyed by name.
	Deciders map[string]Spec
	// Factories build a delivery's service adapter from its forge address and the credential the
	// decider named for that adapter name. The seam is independent of the providers: any decider
	// drives any adapter, and tests substitute stubs without a provider.
	Factories map[string]AdapterFactory
	// StageSize is the staging queue's capacity; StageWorkers is how many staged todos are
	// decided at once.
	StageSize    int
	StageWorkers int
	Log          *slog.Logger
}

// Runner is the decider branch at the store's ready hook.
type Runner struct {
	opts    Options
	log     *slog.Logger
	stage   chan store.Todo
	drops   atomic.Int64
	run     atomic.Int64
	failed  atomic.Int64
	started atomic.Bool
	stop    chan struct{}
	done    chan struct{}
	// stopOnce makes Stop's close exactly-once however many goroutines race to stop the runner.
	stopOnce sync.Once
}

// New builds a Runner. It defaults what Options left unset and dials nothing until Run.
func New(o Options) *Runner {
	if o.StageSize <= 0 {
		o.StageSize = DefaultStageSize
	}
	if o.StageWorkers <= 0 {
		o.StageWorkers = DefaultStageWorker
	}
	log := o.Log
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Runner{
		opts: o, log: log,
		stage: make(chan store.Todo, o.StageSize),
		stop:  make(chan struct{}), done: make(chan struct{}),
	}
}

// OnTodoReady is the store.TodoReadyHook. It never blocks: an eligible todo is parked on the
// bounded staging queue, and a full queue drops the notice (counted) — the todo stays `pending`
// and claimable, so a lost notice costs latency, never work, exactly as the relay's staging does.
// Both "created" and "requeued" enqueue, exactly as the relay listens on both: a provider call
// that failed fails the todo, and the retry scheduler's requeue is what brings it back here —
// the at-least-once re-run is safe because the actions are idempotent (adding a label an issue
// already carries, closing a closed item). Eligibility is the queue prefix alone — the rule
// already decided what reaches this decider.
func (r *Runner) OnTodoReady(t store.Todo, reason string) {
	if reason != store.ReadyCreated && reason != store.ReadyRequeued {
		return
	}
	if _, ok := r.deciderFor(t); !ok {
		return
	}
	select {
	case r.stage <- t:
	default:
		r.drops.Add(1)
		r.log.Warn("decider: staging queue full; todo left pending", "todo", t.ID, "queue", t.Queue)
	}
}

// deciderFor resolves the decider a todo's queue names, and whether one is running here.
func (r *Runner) deciderFor(t store.Todo) (Spec, bool) {
	name, ok := deciderName(t.Queue)
	if !ok {
		return Spec{}, false
	}
	spec, ok := r.opts.Deciders[name]
	return spec, ok
}

// deciderName recovers the decider a queue names, or "" for every other queue.
func deciderName(queue string) (string, bool) {
	name, ok := strings.CutPrefix(queue, routing.DeciderQueuePrefix)
	if !ok || name == "" {
		return "", false
	}
	return name, true
}

// Run starts the staging workers and returns; Stop stops them and waits. Run on an already-run
// Runner is a no-op, so wiring it twice costs nothing.
func (r *Runner) Run(ctx context.Context) {
	if r.started.Load() || !r.started.CompareAndSwap(false, true) {
		return
	}
	var wg sync.WaitGroup
	for i := 0; i < r.opts.StageWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.worker()
		}()
	}
	go func() {
		<-ctx.Done()
		r.Stop()
	}()
	go func() {
		wg.Wait()
		close(r.done)
	}()
}

// Stop halts the workers and waits for them to leave. Safe to call more than once and from more
// than one goroutine (Run's context watcher may race a shutdown call): the close runs exactly
// once under a mutex, and the wait is on a channel the workers close exactly once.
func (r *Runner) Stop() {
	r.stopOnce.Do(func() { close(r.stop) })
	<-r.done
}

// Dropped reports how many ready notices were shed from the staging queue.
func (r *Runner) Dropped() int64 { return r.drops.Load() }

// Done is closed when the staging workers have all left, which Stop waits on; Run's shutdown
// waits the same way the relay's does.
func (r *Runner) Done() <-chan struct{} { return r.done }

// worker drains the staging queue until stop.
func (r *Runner) worker() {
	for {
		select {
		case <-r.stop:
			return
		case t := <-r.stage:
			r.decide(t)
		}
	}
}

// webhookID recovers the webhook a todo was minted from: its idempotency key is
// "<webhook-id>:<delivery-or-body-hash>", and a webhook id is a UUID — colon-free, the same
// reasoning TodoReadyPayload documents for queue names. "" when the key is not that shape.
func webhookID(t store.Todo) string {
	id, _, ok := strings.Cut(t.IdempotencyKey, ":")
	if !ok || id == "" {
		return ""
	}
	return id
}

// decide runs one staged todo through its decider: claim, ask, act, close.
func (r *Runner) decide(t store.Todo) {
	spec, ok := r.deciderFor(t)
	if !ok {
		return // the decider was removed from configuration after the rule routed to it
	}
	ctx, cancel := context.WithTimeout(context.Background(), DefaultDecideTimeout*2)
	defer cancel()

	// The claim: under the fixed claimant, with the store's default lease. ErrConflict and
	// ErrNotFound are quiet — the todo is somebody else's (a worker pulled it first, the relay
	// holds it) or gone, and neither is the runner's to act on.
	if _, err := r.opts.Store.ClaimTodo(ctx, t.EndpointID, t.ID, Claimant, 0); err != nil {
		if !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrNotFound) {
			r.log.Error("decider: claim", "todo", t.ID, "err", err)
		}
		return
	}

	res := todoResult{Type: "decider", Decider: spec.Name, Provider: spec.Provider.Name()}
	target := TargetFromTodo(t)
	if target != nil {
		res.Forge, res.Repo, res.Number = target.Forge, target.Repo, target.Number
		res.Event, res.Action = target.Event, target.Action
	}

	title, body := itemText(t)
	answers, err := spec.Provider.Decide(ctx, Input{State: State(title, body, spec.MaxStateLen)})
	if err != nil {
		// A failed decision call is a processing failure: fail the todo, so the store's bounded
		// retry/backoff re-runs it as any worker's failed attempt — never lost, never looping.
		r.failed.Add(1)
		r.log.Error("decider: provider call failed; todo failed for retry",
			"todo", t.ID, "decider", spec.Name, "provider", spec.Provider.Name(), "err", err)
		res.Error = "decision call failed: " + err.Error()
		r.close(t, r.opts.Store.FailTodo, res)
		return
	}
	res.Answers = answerMap(answers)

	if target == nil {
		// A rule routed a delivery that is not a forge item; the decision is recorded and the
		// todo completes with the reason, so the row explains itself to whoever reads it.
		res.Error = "the delivery names no forge issue or pull request for the actions to act on"
		r.close(t, r.opts.Store.CompleteTodo, res)
		return
	}

	// The forge ADDRESS comes from the todo's webhook's provider-read connection — it is where
	// the item the decision classified lives. The credentials are the decider's own, WRITE-SIDE
	// ones: the read connection's token is never used to act (ADR-0063 keeps it a read
	// credential), so each action's service is handed the credential the decider named for it.
	// An unconfigured connection is recorded, not retried: it is a configuration state, and the
	// answers are already on the row.
	wh := webhookID(t)
	conn, cerr := r.opts.Store.ProviderReadConnection(ctx, wh)
	if cerr != nil || conn.State != store.ProviderConnectionReady || conn.BaseURL == "" {
		if cerr != nil && !errors.Is(cerr, store.ErrNotFound) {
			r.log.Error("decider: forge connection read", "todo", t.ID, "err", cerr)
		}
		res.Error = "no forge connection configured for this delivery's webhook"
		r.close(t, r.opts.Store.CompleteTodo, res)
		return
	}

	// Resolve and apply every configured action, INDEPENDENTLY: one failing never skips the
	// others. Each action names its own SERVICE, so the adapter is selected per action — one
	// judgment can act across multiple providers (label on Gitea AND GitHub, flag in JIRA from
	// the same decision). A service with no adapter, or one whose forge address this delivery
	// cannot name, is SKIPPED WITH A REASON on that action alone: it does not fail the delivery
	// (a jira action on a forge delivery has no ticket to act on, and that is an answer, not an
	// error).
	//
	// The repository acted on is the PAYLOAD's repository.full_name — where the item the decision
	// classified lives. The connection's provider_repo is the reconcile read's target, not a
	// statement about which repository this delivery names; overriding it would move the actions
	// to a different item wherever the two differ.
	var (
		failed  bool
		outcome []actionOutcome
	)
	for _, a := range spec.Actions {
		acts, out := spec.resolve(a, answers)
		out.Service = a.Config.Service
		if len(acts) > 0 {
			acting, reason, ok := r.adapterFor(ctx, spec, a.Config.Service, target, conn)
			if !ok {
				out.Outcome = "skipped: " + reason
				outcome = append(outcome, out)
				continue
			}
			if err := acting.Apply(ctx, *target, acts); err != nil {
				if absent, isAbsent := absentLabels(err); isAbsent {
					// A label the repository does not carry is a skip with the name, not an
					// error: the taxonomy is curated on the forge, and the decider never mints
					// gray duplicates of what it cannot find.
					out.Outcome = "skipped: " + absent
				} else {
					out.Outcome = "error: " + err.Error()
					failed = true
				}
				r.log.Error("decider: action failed; the remaining actions still run",
					"todo", t.ID, "decider", spec.Name, "action", out.Type, "service", a.Config.Service, "repo", target.Repo, "err", err)
			}
		}
		outcome = append(outcome, out)
	}
	res.Actions = outcome
	if failed {
		// The classification and every action's outcome are on the row; the error summarizes that
		// not everything happened, for a consumer that only reads the failure.
		res.Error = "one or more actions failed; see actions"
	}
	r.run.Add(1)
	r.close(t, r.opts.Store.CompleteTodo, res)
}

// answerMap renders the answers for the result: question id -> value, so a consumer reads the
// classification without knowing the provider's wire shape.
func answerMap(res Result) map[string]string {
	if len(res.Answers) == 0 {
		return nil
	}
	m := make(map[string]string, len(res.Answers))
	for _, a := range res.Answers {
		m[a.ID] = a.Value
	}
	return m
}

// close writes the todo's outcome through the given store transition, under its own bound: a
// close that hangs must not hold the worker. A write failure is logged and costs the completion,
// never the todo: the row stays claimed and the lease reaper returns it, so the ledger keeps the
// work even when the closing write is lost.
func (r *Runner) close(t store.Todo, transition func(context.Context, string, string, string, []byte) (store.Todo, error), res todoResult) {
	raw, err := json.Marshal(res)
	if err != nil {
		raw = []byte(fmt.Sprintf(`{"type":"decider","decider":%q,"error":"result encoding failed"}`, res.Decider))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := transition(ctx, t.EndpointID, t.ID, Claimant, raw); err != nil {
		r.log.Error("decider: close todo", "todo", t.ID, "err", err)
	}
}

// adapterFor builds the adapter one action's service runs through. The service is the action's
// own declaration, never the delivery's source; the credential is the decider's write-side one
// for that service; the forge ADDRESS is the delivery's webhook connection when the service is
// the forge the item lives on — a service whose address this delivery cannot name (an action on
// a forge the webhook has no connection for) returns a skip reason, not an error, so a cross-
// provider action list degrades per action instead of failing the delivery.
func (r *Runner) adapterFor(ctx context.Context, spec Spec, service string, target *Target, conn store.ProviderConnection) (ServiceAdapter, string, bool) {
	factory, ok := r.opts.Factories[service]
	if !ok {
		return nil, "no service adapter for " + service, false
	}
	if service != target.Forge {
		// The target's forge address is the one this delivery's webhook connection names; an
		// action on a different service has no address to act through here. Skipped with the
		// reason, exactly like a provider with no adapter.
		return nil, "service " + service + " does not match the delivery's forge " + target.Forge + ", and no address is configured for it", false
	}
	cred, ok := spec.Credentials[service]
	if !ok || cred.Token == "" {
		// Validation refuses a decider whose action names a service with no credential, so this
		// is the env-var-unset-at-wiring case: loud in the log, a skip on the row.
		r.log.Error("decider: no write credential for a configured action's service", "decider", spec.Name, "service", service)
		return nil, "no write credential for " + service, false
	}
	acting, err := factory(conn.BaseURL, cred.Token)
	if err != nil {
		return nil, "service adapter not built: " + err.Error(), false
	}
	return acting, "", true
}
