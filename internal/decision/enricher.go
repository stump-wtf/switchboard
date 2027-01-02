package decision

// The enricher: the ready-hook branch that runs decision-model enrichment (the A2A relay's
// sibling, internal/relay/trigger.go — same committed-transition seam, same never-block contract,
// same fixed claimant identity). When a todo entering `pending` is a forge issue or pull-request
// opened/edited item and its source's service adapter is enabled, the enricher claims the todo,
// asks the configured decision provider, hands the resulting actions to the adapter, and closes
// the todo with a result that says exactly what happened — the labels applied, or the reason
// nothing was. Every other todo passes through untouched: no claim, no call, no completion.
//
// Error policy, matching how switchboard handles delivery-processing errors:
//   - A decision call that fails (endpoint down, malformed answer) fails the todo (FailTodo), so
//     the store's bounded retry/backoff machinery re-runs it like any worker's failed attempt —
//     the todo is never lost, and a dead-letter is as visible as any other.
//   - A label-application failure after a successful decision completes the todo with a result
//     naming the failure: the classification is known and recorded, and the todo's ledger entry
//     explains why the labels are missing, so an operator (or the pm-intake consumer reading the
//     result) can act rather than wonder.
//   - A forge connection that is not configured is a skip, not an error: the todo completes with
//     the reason, exactly as a low-confidence answer does.
//
// Governing: ADR-0060 (one trigger, many wakes), ADR-0007 (claim/lease/retry — the store's own
// machinery is the retry policy), ADR-0025 (the state is untrusted text; it classifies only).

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

	"github.com/stump-wtf/switchboard/internal/store"
)

// Claimant is the owner the enricher claims under, exactly as the relay's RelayClaimant works:
// a fixed label the completion path can name, whatever instance claimed the todo.
const Claimant = "decision"

// Staging defaults, sized like the relay's deliberately: a staged todo is one claim away from
// being known to need no enrichment at all.
const (
	DefaultStageSize   = 256
	DefaultStageWorker = 2
)

// labelPlan is what a decision turns into: the label actions to apply and, per question, why a
// label was not. Skipped is ordered by question id so a result is stable for a given answer set.
type labelPlan struct {
	Actions []Action
	Skipped []skip
}

// skip is one question that produced no label, and why.
type skip struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// EnricherStore is the slice of the store the enricher needs. *store.Store satisfies it; tests
// substitute a fake.
type EnricherStore interface {
	// ClaimTodo takes the todo under the enricher's claimant, exactly as a worker's claim does.
	ClaimTodo(ctx context.Context, endpointID, id, owner string, ttl time.Duration) (store.Todo, error)
	// CompleteTodo closes the todo with its result, owner-fenced to the claimant.
	CompleteTodo(ctx context.Context, endpointID, id, owner string, result []byte) (store.Todo, error)
	// FailTodo records a processing failure, scheduling the store's bounded retry.
	FailTodo(ctx context.Context, endpointID, id, owner string, result []byte) (store.Todo, error)
	// ProviderReadConnection opens the todo's webhook's forge connection (the credential
	// plumbing the reconcile pass and dependency reads already use).
	ProviderReadConnection(ctx context.Context, webhookID string) (store.ProviderConnection, error)
}

// Options configure an Enricher. Store, Provider and Adapters are required; the rest default.
type Options struct {
	Store EnricherStore
	// Provider is the selected decision provider (by config name).
	Provider Provider
	// Adapters maps a forge source name to the adapter factory that builds its service adapter
	// from a todo's forge connection (base URL, credential). A todo whose source has no entry
	// passes through untouched. The seam is independent of the provider: any provider drives
	// every enabled adapter, and tests substitute stub factories here without a provider.
	Adapters map[string]AdapterFactory
	// Threshold is the probability floor a kind/size/risk answer must meet for its label.
	Threshold float64
	// MaxStateLen bounds the decision state (title+body) handed to the provider; 0 means
	// DefaultMaxStateLen.
	MaxStateLen int
	// StageSize is the staging queue's capacity; StageWorkers is how many staged todos are
	// enriched at once.
	StageSize    int
	StageWorkers int
	Log          *slog.Logger
}

// DefaultThreshold is the probability floor when SWITCHBOARD_DECISION_THRESHOLD is unset.
const DefaultThreshold = 0.8

// DefaultMaxStateLen bounds the decision state when SWITCHBOARD_DECISION_MAX_STATE is unset.
const DefaultMaxStateLen = 4000

// result is what the enricher writes to the todo's result column: the labels applied (or the
// failure that stopped them), so a pm-intake consumer reads what happened from the row it
// already reads.
// Labels is the decision's label set — applied when Error is empty, and what Error stopped when
// it is not, so the row names both the classification and the outcome.
type result struct {
	Type     string   `json:"type"`
	Provider string   `json:"provider"`
	Adapter  string   `json:"adapter,omitempty"`
	Identity string   `json:"identity,omitempty"`
	Forge    string   `json:"forge,omitempty"`
	Repo     string   `json:"repo,omitempty"`
	Number   int64    `json:"number,omitempty"`
	Event    string   `json:"event,omitempty"`
	Action   string   `json:"action,omitempty"`
	Labels   []string `json:"labels,omitempty"`
	Skipped  []skip   `json:"skipped,omitempty"`
	// Error is set when the decision ran but its labels were not applied: the classification is
	// recorded, and the failure explains the missing labels.
	Error string `json:"error,omitempty"`
}

// Enricher is the decision-model branch at the store's ready hook.
type Enricher struct {
	opts     Options
	log      *slog.Logger
	stage    chan store.Todo
	drops    atomic.Int64
	enriched atomic.Int64
	skipped  atomic.Int64
	failed   atomic.Int64
	started  atomic.Bool
	stop     chan struct{}
	done     chan struct{}
}

// New builds an Enricher. It defaults what Options left unset and never dials anything until Run.
func New(o Options) *Enricher {
	if o.Threshold <= 0 {
		o.Threshold = DefaultThreshold
	}
	if o.MaxStateLen <= 0 {
		o.MaxStateLen = DefaultMaxStateLen
	}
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
	return &Enricher{
		opts: o, log: log,
		stage: make(chan store.Todo, o.StageSize),
		stop:  make(chan struct{}), done: make(chan struct{}),
	}
}

// OnTodoReady is the store.TodoReadyHook. It never blocks: an eligible todo is parked on the
// bounded staging queue, and a full queue drops the notice (counted) — the todo stays `pending`
// and claimable, so a lost notice costs latency, never work, exactly as the relay's staging does.
// Only reason "created" enqueues: a requeued todo is a retry the enricher itself (or a worker)
// will reach through its own path, and re-firing on every requeue would double-run a decision.
func (e *Enricher) OnTodoReady(t store.Todo, reason string) {
	if reason != store.ReadyCreated {
		return
	}
	if e.opts.Provider == nil || e.opts.Adapters == nil {
		return
	}
	if TargetFromTodo(t) == nil {
		return
	}
	if _, ok := e.opts.Adapters[t.Source]; !ok {
		return
	}
	select {
	case e.stage <- t:
	default:
		e.drops.Add(1)
		e.log.Warn("decision enrichment: staging queue full; todo left pending", "todo", t.ID, "queue", t.Queue)
	}
}

// Run starts the staging workers and returns; Stop stops them and waits. Run on an already-run
// Enricher is a no-op, so wiring it twice costs nothing.
func (e *Enricher) Run(ctx context.Context) {
	if e.started.Load() {
		return
	}
	if !e.started.CompareAndSwap(false, true) {
		return
	}
	var wg sync.WaitGroup
	for i := 0; i < e.opts.StageWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.worker()
		}()
	}
	go func() {
		<-ctx.Done()
		e.Stop()
	}()
	go func() {
		wg.Wait()
		close(e.done)
	}()
}

// Stop halts the workers and waits for them to leave. Safe to call more than once and from more
// than one goroutine (Run's context watcher may race a shutdown call): the close is guarded by
// the select, and the wait is on a channel the workers close exactly once.
func (e *Enricher) Stop() {
	select {
	case <-e.stop:
	default:
		close(e.stop)
	}
	<-e.done
}

// Dropped reports how many ready notices were shed from the staging queue.
func (e *Enricher) Dropped() int64 { return e.drops.Load() }

// Done is closed when the staging workers have all left, which Stop waits on; Run's shutdown
// waits the same way the relay's does.
func (e *Enricher) Done() <-chan struct{} { return e.done }

// worker drains the staging queue until stop.
func (e *Enricher) worker() {
	for {
		select {
		case <-e.stop:
			return
		case t := <-e.stage:
			e.enrich(t)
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

// enrich runs one staged todo through the pipeline: claim, decide, act, close.
func (e *Enricher) enrich(t store.Todo) {
	target := TargetFromTodo(t)
	if target == nil {
		return // not eligible after all (a projection may have reshaped the payload)
	}
	ctx, cancel := context.WithTimeout(context.Background(), DefaultDecideTimeout*2)
	defer cancel()

	// The claim: under the fixed claimant, with the store's default lease. ErrConflict and
	// ErrNotFound are quiet — the todo is somebody else's (a worker pulled it first, the relay
	// holds it) or gone, and neither is the enricher's to act on.
	if _, err := e.opts.Store.ClaimTodo(ctx, t.EndpointID, t.ID, Claimant, 0); err != nil {
		if !errors.Is(err, store.ErrConflict) && !errors.Is(err, store.ErrNotFound) {
			e.log.Error("decision enrichment: claim", "todo", t.ID, "err", err)
		}
		return
	}

	title, body := itemText(t)
	state := State(title, body, e.opts.MaxStateLen)
	res, err := e.opts.Provider.Decide(ctx, Input{State: state})
	if err != nil {
		// A failed decision call is a processing failure: fail the todo, so the store's bounded
		// retry/backoff re-runs it as any worker's failed attempt — never lost, never looping.
		e.failed.Add(1)
		e.log.Error("decision enrichment: provider call failed; todo failed for retry",
			"todo", t.ID, "provider", e.opts.Provider.Name(), "err", err)
		e.close(t, e.opts.Store.FailTodo, e.buildResult(target, res, nil, "decision call failed: "+err.Error()))
		return
	}

	plan := e.plan(res)
	factory, ok := e.opts.Adapters[t.Source]
	if !ok || len(plan.Actions) == 0 {
		// Nothing to act on: the decision is recorded and the todo completes with its skips —
		// the classification is the outcome, "no labels" is an answer, not an error.
		e.skipped.Add(1)
		e.close(t, e.opts.Store.CompleteTodo, e.buildResult(target, res, plan, ""))
		return
	}

	// The credential: the todo's own webhook's forge connection — the operator-provisioned,
	// at-rest-encrypted read credential the reconcile pass already dials (ADR-0052). No
	// connection configured is a skip with a reason, not a failure.
	wh := webhookID(t)
	conn, err := e.opts.Store.ProviderReadConnection(ctx, wh)
	if err != nil || conn.State != store.ProviderConnectionReady {
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			e.log.Error("decision enrichment: forge connection read", "todo", t.ID, "err", err)
		}
		e.skipped.Add(1)
		e.close(t, e.opts.Store.CompleteTodo, e.buildResult(target, res, plan, "no forge connection configured for this webhook"))
		return
	}
	baseURL, token := conn.BaseURL, conn.Token
	if repo := strings.TrimSpace(conn.Repo); repo != "" {
		target.Repo = repo // the connection's repository is the operator's statement of where this webhook's items live
	}
	acting, err := factory(baseURL, token)
	if err != nil {
		e.log.Error("decision enrichment: adapter", "todo", t.ID, "err", err)
		e.skipped.Add(1)
		e.close(t, e.opts.Store.CompleteTodo, e.buildResult(target, res, plan, "no service adapter for "+t.Source))
		return
	}

	// Act, label-only. A failure here completes the todo with the failure named: the
	// classification is recorded, and the missing labels are explained on the row.
	if err := acting.Apply(ctx, *target, plan.Actions); err != nil {
		e.log.Error("decision enrichment: label application failed; recorded on the todo",
			"todo", t.ID, "forge", t.Source, "repo", target.Repo, "number", target.Number, "err", err)
		e.close(t, e.opts.Store.CompleteTodo, e.buildResult(target, res, plan, "labels not applied: "+err.Error()))
		return
	}
	e.enriched.Add(1)
	r := e.buildResult(target, res, plan, "")
	r.Adapter = acting.Name()
	r.Identity = acting.Identity()
	e.close(t, e.opts.Store.CompleteTodo, r)
}

// close writes the todo's outcome through the given store transition, under its own bound: a
// close that hangs must not hold the worker. A write failure is logged and costs the completion,
// never the todo: the row stays claimed and the lease reaper returns it, so the ledger keeps the
// work even when the closing write is lost.
func (e *Enricher) close(t store.Todo, transition func(context.Context, string, string, string, []byte) (store.Todo, error), r result) {
	raw, err := json.Marshal(r)
	if err != nil {
		raw = []byte(`{"type":"decision-enrichment","error":"result encoding failed"}`)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := transition(ctx, t.EndpointID, t.ID, Claimant, raw); err != nil {
		e.log.Error("decision enrichment: close todo", "todo", t.ID, "err", err)
	}
}

// buildResult assembles the todo's result: the decision's labels and skips, and err's failure
// when one stopped the labels.
func (e *Enricher) buildResult(target *Target, res Result, plan *labelPlan, failure string) result {
	r := result{
		Type:     "decision-enrichment",
		Provider: e.opts.Provider.Name(),
		Forge:    target.Forge,
		Repo:     target.Repo,
		Number:   target.Number,
		Event:    target.Event,
		Action:   target.Action,
		Error:    failure,
	}
	if plan != nil {
		for _, act := range plan.Actions {
			r.Labels = append(r.Labels, act.Value)
		}
		r.Skipped = plan.Skipped
	}
	return r
}

// plan turns a decision into label actions and skips. The three scored questions are gated on
// the configured threshold (>=, so 0.80 applies and 0.79 does not); an unknown or unanswerable
// value is a skip, never a guess; safe=false applies stage/needs-human unconditionally — a
// decision that says a human must look is not something a confidence floor should suppress.
func (e *Enricher) plan(res Result) *labelPlan {
	p := &labelPlan{}
	add := func(id, prefix, value string, prob float64, valid func(string) bool) {
		if !valid(value) {
			p.Skipped = append(p.Skipped, skip{ID: id, Reason: "unknown value"})
			return
		}
		if prob < e.opts.Threshold {
			p.Skipped = append(p.Skipped, skip{ID: id, Reason: fmt.Sprintf("probability %.2f below threshold %.2f", prob, e.opts.Threshold)})
			return
		}
		p.Actions = append(p.Actions, Action{Kind: ActionLabel, Value: prefix + value})
	}
	if a := res.Answer(QuestionKind); a != nil {
		add(QuestionKind, "kind/", strings.ToLower(a.Value), a.Probability, func(v string) bool {
			return v == "bug" || v == "feature" || v == "toil" || v == "docs" || v == "story"
		})
	} else {
		p.Skipped = append(p.Skipped, skip{ID: QuestionKind, Reason: "no answer"})
	}
	if a := res.Answer(QuestionSize); a != nil {
		add(QuestionSize, "size/", strings.ToUpper(a.Value), a.Probability, func(v string) bool {
			return v == "S" || v == "M" || v == "L" || v == "XL"
		})
	} else {
		p.Skipped = append(p.Skipped, skip{ID: QuestionSize, Reason: "no answer"})
	}
	if a := res.Answer(QuestionRisk); a != nil {
		add(QuestionRisk, "risk/", strings.ToLower(a.Value), a.Probability, func(v string) bool {
			return v == "low" || v == "medium" || v == "high"
		})
	} else {
		p.Skipped = append(p.Skipped, skip{ID: QuestionRisk, Reason: "no answer"})
	}
	if a := res.Answer(QuestionSafe); a != nil {
		if strings.EqualFold(a.Value, "false") {
			p.Actions = append(p.Actions, Action{Kind: ActionLabel, Value: "stage/needs-human"})
		}
		// safe=true is the quiet answer: no label, no skip, the item needs no human.
	} else {
		p.Skipped = append(p.Skipped, skip{ID: QuestionSafe, Reason: "no answer"})
	}
	// Actions are appended in the fixed question order the request asked them in, so a result is
	// stable for a given answer set without a sort.
	return p
}
