package decision

// The decider runner against stubs: a fake store, a stub provider and a stub adapter factory, so
// the provider seam and the adapter seam are exercised independently of each other and of any
// network. Covers rule->decider consumption (the queue prefix and nothing else), provider
// failure retry, per-action guards and floors (the threshold boundary 0.79/0.80), N-action
// execution with one action passing and one failing (failure isolation), the needs_human and
// close actions, PER-DECIDER credentials (two deciders driving the same adapter with different
// credentials), and the untouched pass-through of every other todo.

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/routing"
	"github.com/stump-wtf/switchboard/internal/store"
)

// fakeStore records the runner's writes and answers its reads.
type fakeStore struct {
	claims    []string
	completes map[string][]byte
	fails     map[string][]byte
	conn      store.ProviderConnection
	connErr   error
	claimErr  error
}

func newFakeStore() *fakeStore {
	return &fakeStore{completes: map[string][]byte{}, fails: map[string][]byte{},
		// a ready connection by default: the credential is the webhook's, and tests opt out per case
		conn: store.ProviderConnection{BaseURL: "http://forge.example/api/v1", Repo: "acme/widgets",
			Token: "webhook-token", State: store.ProviderConnectionReady}}
}

func (f *fakeStore) ClaimTodo(ctx context.Context, endpointID, id, owner string, ttl time.Duration) (store.Todo, error) {
	if f.claimErr != nil {
		return store.Todo{}, f.claimErr
	}
	f.claims = append(f.claims, id)
	return store.Todo{ID: id, EndpointID: endpointID}, nil
}

func (f *fakeStore) CompleteTodo(ctx context.Context, endpointID, id, owner string, result []byte) (store.Todo, error) {
	f.completes[id] = result
	return store.Todo{ID: id}, nil
}

func (f *fakeStore) FailTodo(ctx context.Context, endpointID, id, owner string, result []byte) (store.Todo, error) {
	f.fails[id] = result
	return store.Todo{ID: id}, nil
}

func (f *fakeStore) ProviderReadConnection(ctx context.Context, webhookID string) (store.ProviderConnection, error) {
	if f.connErr != nil {
		return store.ProviderConnection{}, f.connErr
	}
	return f.conn, nil
}

// stubProvider answers one canned Result or one error, and records the states it was asked.
type stubProvider struct {
	name   string
	res    Result
	err    error
	states []string
}

func (p *stubProvider) Name() string {
	if p.name == "" {
		return ProviderSystemOne
	}
	return p.name
}

func (p *stubProvider) Decide(ctx context.Context, in Input) (Result, error) {
	p.states = append(p.states, in.State)
	if p.err != nil {
		return Result{}, p.err
	}
	return p.res, nil
}

// stubAdapter records the actions one target was handed, per Apply call; applyErrOf names the
// action values whose Apply fails, so one action can fail while its siblings run (failure
// isolation). It also records the token it was built with, for the credential tests.
type stubAdapter struct {
	name     string
	identity string
	token    string
	targets  []Target
	actions  []Action
	failVals map[string]bool
}

func (a *stubAdapter) Name() string     { return a.name }
func (a *stubAdapter) Identity() string { return a.identity }

func (a *stubAdapter) Apply(ctx context.Context, t Target, actions []Action) error {
	a.targets = append(a.targets, t)
	var failed error
	for _, act := range actions {
		if a.failVals != nil && a.failVals[labelOrState(act)] {
			failed = errors.New("forge refused " + labelOrState(act))
		}
	}
	if failed != nil {
		return failed
	}
	a.actions = append(a.actions, actions...)
	return nil
}

// labelOrState names an action for failure selection: the label value, or the state kind.
func labelOrState(act Action) string {
	if act.Kind == ActionLabel {
		return act.Value
	}
	return string(act.Kind)
}

func answers(as ...Answer) Result { return Result{Answers: as} }

// deciderTodo is a todo a {"decider": "argus"} rule minted: queue decider:argus, a forge issue
// payload, the webhook's idempotency key.
func deciderTodo() store.Todo {
	return store.Todo{
		ID: "todo-1", EndpointID: "e1", Source: "gitea", Kind: "webhook", Queue: routing.DeciderQueue("argus"),
		Title: "Fix the flaky test",
		Payload: []byte(`{"action":"opened","repository":{"full_name":"acme/widgets"},
			"issue":{"number":42,"title":"Fix the flaky test","body":"It flakes on CI"}}`),
		IdempotencyKey: "11111111-1111-1111-1111-111111111111:d41d8cd9",
	}
}

// plainTodo is a todo no rule routed anywhere: an ordinary queue.
func plainTodo() store.Todo {
	t := deciderTodo()
	t.ID, t.Queue = "todo-2", "forge-intake"
	return t
}

// runnerFor wires a Runner with the given stubs, without Run: the tests drive decide directly,
// so every outcome is synchronous.
func runnerFor(fs *fakeStore, p *stubProvider, a *stubAdapter, spec Spec) *Runner {
	return New(Options{
		Store:    fs,
		Deciders: map[string]Spec{"argus": spec},
		Factories: map[string]AdapterFactory{
			"gitea":  func(baseURL, token string) (ServiceAdapter, error) { a.token = token; return a, nil },
			"github": func(baseURL, token string) (ServiceAdapter, error) { a.token = token; return a, nil },
		},
	})
}

// specFor builds a decider Spec with the given actions, with a stub provider wired in place.
func specFor(t *testing.T, p *stubProvider, actions ...DeciderActionConfig) Spec {
	t.Helper()
	spec, err := BuildDecider(DeciderConfig{Name: "argus", Provider: ProviderSystemOne,
		Endpoint: "http://decisions.example/v1/systemone", Actions: actions}, func(string) string { return "" })
	if err != nil {
		t.Fatalf("BuildDecider: %v", err)
	}
	spec.Provider = p // the stub stands in for the systemone client the spec built
	return spec
}

// resultOf decodes the todo's recorded result.
func resultOf(t *testing.T, raw []byte) todoResult {
	t.Helper()
	var r todoResult
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("result: %v", err)
	}
	return r
}

// TestRunnerConsumesOnlyDeciderQueues pins the trigger: only a todo on a decider's queue —
// minted there by a rule's {"decider": "…"} action — reaches the judge; every other todo passes
// through untouched (nothing is enriched implicitly), and a requeue is not a fresh decision.
func TestRunnerConsumesOnlyDeciderQueues(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{}
	spec := specFor(t, p, DeciderActionConfig{Type: ActionTypeLabel, LabelsFrom: QuestionKind})
	r := runnerFor(fs, p, &stubAdapter{name: "gitea", identity: "argus"}, spec)

	// The hook's own gate: an ordinary queue never stages; a requeued todo DOES — the retry
	// scheduler's requeue is how a failed decision call comes back for another attempt, exactly
	// as the relay listens on both.
	r.OnTodoReady(plainTodo(), store.ReadyCreated)
	if len(r.stage) != 0 {
		t.Fatalf("ordinary-queue todo staged: %d", len(r.stage))
	}
	r.OnTodoReady(deciderTodo(), store.ReadyRequeued)
	if len(r.stage) != 1 {
		t.Fatalf("requeued decider todo not staged: %d", len(r.stage))
	}
	r.OnTodoReady(deciderTodo(), store.ReadyCreated)
	if len(r.stage) != 2 {
		t.Fatalf("decider-queue todo not staged: %d", len(r.stage))
	}
	// A ready signal that is neither (a stall sweep's "stalled") stages nothing.
	r.OnTodoReady(deciderTodo(), store.ReadyStalled)
	if len(r.stage) != 2 {
		t.Fatalf("stalled notice staged: %d", len(r.stage))
	}

	// The decide gate: a todo whose decider is no longer configured is left alone.
	r.opts.Deciders = map[string]Spec{}
	r.decide(plainTodo())
	if len(fs.claims)+len(fs.completes)+len(fs.fails) != 0 {
		t.Fatalf("non-decider todo was touched (claims %v completes %v fails %v)", fs.claims, fs.completes, fs.fails)
	}
}

// TestRunnerThresholdBoundary pins the floor: at 0.80 a label action applies, at 0.79 the same
// answer is a recorded skip and no action. A per-action min_probability overrides the decider's
// floor.
func TestRunnerThresholdBoundary(t *testing.T) {
	for name, tc := range map[string]struct {
		prob      float64
		wantLabel bool
	}{
		"at the threshold (0.80)": {0.80, true},
		"just below it (0.79)":    {0.79, false},
	} {
		fs := newFakeStore()
		p := &stubProvider{res: answers(
			Answer{ID: QuestionKind, Value: "bug", Probability: tc.prob},
			Answer{ID: QuestionSafe, Value: "true", Probability: 1},
		)}
		adapter := &stubAdapter{name: "gitea", identity: "argus"}
		spec := specFor(t, p, DeciderActionConfig{Type: ActionTypeLabel, LabelsFrom: QuestionKind})
		spec.Threshold = DefaultThreshold
		runnerFor(fs, p, adapter, spec).decide(deciderTodo())

		if len(fs.fails) > 0 {
			t.Fatalf("%s: todo failed: %s", name, fs.fails["todo-1"])
		}
		raw, ok := fs.completes["todo-1"]
		if !ok {
			t.Fatalf("%s: todo not completed", name)
		}
		r := resultOf(t, raw)
		if tc.wantLabel {
			if len(r.Actions) != 1 || r.Actions[0].Outcome != "applied" {
				t.Fatalf("%s: outcomes: %+v", name, r.Actions)
			}
			if len(adapter.actions) != 1 || adapter.actions[0].Value != "bug" {
				t.Fatalf("%s: adapter actions: %v", name, adapter.actions)
			}
			continue
		}
		if len(adapter.actions) != 0 {
			t.Fatalf("%s: adapter acted below the floor: %v", name, adapter.actions)
		}
		if len(r.Actions) != 1 || r.Actions[0].Outcome != "skipped: probability 0.79 below floor 0.80" {
			t.Fatalf("%s: outcomes: %+v", name, r.Actions)
		}
	}

	// A per-action floor overrides the decider's: 0.9 demanded, 0.85 given, skip.
	fs := newFakeStore()
	p := &stubProvider{res: answers(Answer{ID: QuestionSize, Value: "M", Probability: 0.85})}
	adapter := &stubAdapter{}
	spec := specFor(t, p, DeciderActionConfig{Type: ActionTypeLabel, LabelsFrom: QuestionSize, MinProbability: 0.9})
	runnerFor(fs, p, adapter, spec).decide(deciderTodo())
	r := resultOf(t, fs.completes["todo-1"])
	if len(r.Actions) != 1 || r.Actions[0].Outcome != "skipped: probability 0.85 below floor 0.90" {
		t.Fatalf("per-action floor: %+v", r.Actions)
	}
}

// TestRunnerGuardedActions pins the guard: a needs_human and a close action both gated on
// safe=false run only when the model says so; safe=true leaves both skipped, not errored.
func TestRunnerGuardedActions(t *testing.T) {
	for name, safe := range map[string]string{"quarantined": "false", "quiet": "true"} {
		fs := newFakeStore()
		p := &stubProvider{res: answers(Answer{ID: QuestionSafe, Value: safe, Probability: 0.51})}
		adapter := &stubAdapter{name: "gitea", identity: "argus"}
		spec := specFor(t, p,
			DeciderActionConfig{Type: ActionTypeNeedsHuman, When: "safe=false"},
			DeciderActionConfig{Type: ActionTypeClose, When: "safe=false"},
		)
		runnerFor(fs, p, adapter, spec).decide(deciderTodo())
		r := resultOf(t, fs.completes["todo-1"])
		if safe == "false" {
			if len(adapter.actions) != 2 ||
				adapter.actions[0].Kind != ActionLabel || adapter.actions[0].Value != "stage/needs-human" ||
				adapter.actions[1].Kind != ActionClose {
				t.Fatalf("%s: actions: %v", name, adapter.actions)
			}
			if r.Error != "" {
				t.Fatalf("%s: unexpected error: %q", name, r.Error)
			}
			continue
		}
		if len(adapter.actions) != 0 {
			t.Fatalf("%s: guard did not hold: %v", name, adapter.actions)
		}
		for _, out := range r.Actions {
			if out.Outcome == "applied" {
				t.Fatalf("%s: safe=true applied a guarded action: %+v", name, out)
			}
		}
	}
}

// TestRunnerActionFailureIsolation pins the N-action contract: one action failing is recorded on
// that action alone, and the others still run — the todo completes with the classification and
// every action's outcome, never lost to one forge refusal.
func TestRunnerActionFailureIsolation(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{res: answers(
		Answer{ID: QuestionKind, Value: "bug", Probability: 0.99},
		Answer{ID: QuestionSafe, Value: "true", Probability: 1},
	)}
	// The close action fails (the forge refuses "close"); the label actions must still apply.
	adapter := &stubAdapter{name: "gitea", identity: "argus", failVals: map[string]bool{"close": true}}
	spec := specFor(t, p,
		DeciderActionConfig{Type: ActionTypeLabel, LabelsFrom: QuestionKind},
		DeciderActionConfig{Type: ActionTypeClose, When: "safe=true"},        // forced on for the test
		DeciderActionConfig{Type: ActionTypeLabel, LabelsFrom: QuestionSafe}, // no answer wanted: safe is answered though
	)
	// Third action: label from "size", unanswered -> skip recorded, not an error.
	spec.Actions[2] = SpecAction{Config: DeciderActionConfig{Type: ActionTypeLabel, LabelsFrom: QuestionSize}}

	runnerFor(fs, p, adapter, spec).decide(deciderTodo())
	if len(fs.fails) != 0 {
		t.Fatalf("one action's failure failed the todo: %s", fs.fails["todo-1"])
	}
	raw, ok := fs.completes["todo-1"]
	if !ok {
		t.Fatal("todo not completed")
	}
	r := resultOf(t, raw)
	if len(r.Actions) != 3 {
		t.Fatalf("outcomes: %+v", r.Actions)
	}
	if r.Actions[0].Outcome != "applied" {
		t.Fatalf("label outcome: %+v", r.Actions[0])
	}
	if r.Actions[1].Outcome == "applied" || r.Actions[1].Type != ActionTypeClose {
		t.Fatalf("close outcome should name the failure: %+v", r.Actions[1])
	}
	if r.Error == "" {
		t.Fatalf("failure summary missing: %+v", r)
	}
	// The label before the failing close WAS applied — failure isolation, in order.
	if len(adapter.actions) != 1 || adapter.actions[0].Value != "bug" {
		t.Fatalf("actions applied: %v", adapter.actions)
	}
}

// TestRunnerProviderFailureFailsTodo pins the retry convention: a decision call that fails fails
// the todo (the store's bounded retry machinery re-runs it), never completes it.
func TestRunnerProviderFailureFailsTodo(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{err: errors.New("endpoint down")}
	adapter := &stubAdapter{}
	spec := specFor(t, p, DeciderActionConfig{Type: ActionTypeLabel, LabelsFrom: QuestionKind})
	runnerFor(fs, p, adapter, spec).decide(deciderTodo())

	if len(fs.fails) != 1 {
		t.Fatalf("failed todos: got %d, want 1", len(fs.fails))
	}
	if len(fs.completes) != 0 {
		t.Fatalf("provider failure completed the todo: %s", fs.completes["todo-1"])
	}
	r := resultOf(t, fs.fails["todo-1"])
	if r.Error == "" || r.Type != "decider" || r.Decider != "argus" {
		t.Fatalf("failure result: %+v", r)
	}
	if len(adapter.actions) != 0 {
		t.Fatalf("adapter acted after a failed decision: %v", adapter.actions)
	}
}

// TestRunnerNotAForgeItem pins the non-forge delivery: the decision is recorded and the todo
// completes with the reason, so the row explains itself.
func TestRunnerNotAForgeItem(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{res: answers(Answer{ID: QuestionKind, Value: "bug", Probability: 0.99})}
	adapter := &stubAdapter{}
	spec := specFor(t, p, DeciderActionConfig{Type: ActionTypeLabel, LabelsFrom: QuestionKind})
	todo := deciderTodo()
	todo.Source, todo.Payload = "generic", []byte(`{"hello":"world"}`)
	runnerFor(fs, p, adapter, spec).decide(todo)

	raw, ok := fs.completes["todo-1"]
	if !ok {
		t.Fatal("todo not completed")
	}
	r := resultOf(t, raw)
	if r.Error == "" || len(adapter.actions) != 0 {
		t.Fatalf("non-forge delivery: %+v actions %v", r, adapter.actions)
	}
	if r.Answers["kind"] != "bug" {
		t.Fatalf("answers not recorded: %+v", r)
	}
}

// TestRunnerNoConnectionSkips pins the credential's absence: the decision is recorded and the
// todo completes with the reason rather than failing on a configuration state.
func TestRunnerNoConnectionSkips(t *testing.T) {
	fs := newFakeStore()
	fs.conn = store.ProviderConnection{} // nothing configured: State "" is not ready
	p := &stubProvider{res: answers(Answer{ID: QuestionKind, Value: "bug", Probability: 0.99})}
	adapter := &stubAdapter{}
	spec := specFor(t, p, DeciderActionConfig{Type: ActionTypeLabel, LabelsFrom: QuestionKind})
	runnerFor(fs, p, adapter, spec).decide(deciderTodo())
	r := resultOf(t, fs.completes["todo-1"])
	if r.Error == "" || !contains(r.Error, "no forge connection") {
		t.Fatalf("skip reason: %+v", r)
	}
	if len(adapter.actions) != 0 {
		t.Fatalf("adapter acted without a connection: %v", adapter.actions)
	}
}

// TestRunnerClaimConflictIsQuiet pins the interplay with the other ready-hook consumers: a todo
// another consumer (a worker, the relay) already claimed is left alone, without a store write.
func TestRunnerClaimConflictIsQuiet(t *testing.T) {
	fs := newFakeStore()
	fs.claimErr = store.ErrConflict
	p := &stubProvider{}
	spec := specFor(t, p, DeciderActionConfig{Type: ActionTypeLabel, LabelsFrom: QuestionKind})
	runnerFor(fs, p, &stubAdapter{}, spec).decide(deciderTodo())
	if len(fs.completes)+len(fs.fails) != 0 {
		t.Fatal("claim conflict closed the todo")
	}
}

// TestRunnerPerDeciderCredentials pins the PER-DECIDER credential: two deciders driving the SAME
// adapter type with different credentials — one the todo's webhook connection, one a
// startup-resolved environment token — each hand their adapter their own token, independently.
func TestRunnerPerDeciderCredentials(t *testing.T) {
	fs := newFakeStore() // the webhook connection's token is "webhook-token"
	env := func(k string) string {
		if k == "ARGUS_ALT_TOKEN" {
			return "alt-token"
		}
		return ""
	}
	p := &stubProvider{res: answers(Answer{ID: QuestionKind, Value: "bug", Probability: 0.99})}
	action := DeciderActionConfig{Type: ActionTypeLabel, LabelsFrom: QuestionKind}

	// Decider A: the fleet default — the webhook's own connection token.
	specA, err := BuildDecider(DeciderConfig{Name: "argus", Actions: []DeciderActionConfig{action}}, env)
	if err != nil {
		t.Fatalf("BuildDecider A: %v", err)
	}
	specA.Provider = p
	// Decider B: the same adapter type, its own credential from the environment.
	specB, err := BuildDecider(DeciderConfig{Name: "beta", Actions: []DeciderActionConfig{action},
		Credentials: map[string]string{AdapterGitea: "env:ARGUS_ALT_TOKEN"}}, env)
	if err != nil {
		t.Fatalf("BuildDecider B: %v", err)
	}
	specB.Provider = p

	adapterA, adapterB := &stubAdapter{name: "gitea", identity: "argus"}, &stubAdapter{name: "gitea", identity: "argus"}
	factory := func(a *stubAdapter) AdapterFactory {
		return func(baseURL, token string) (ServiceAdapter, error) { a.token = token; return a, nil }
	}
	runners := map[string]*Runner{
		"argus": New(Options{Store: fs, Deciders: map[string]Spec{"argus": specA}, Factories: map[string]AdapterFactory{AdapterGitea: factory(adapterA)}}),
		"beta":  New(Options{Store: fs, Deciders: map[string]Spec{"beta": specB}, Factories: map[string]AdapterFactory{AdapterGitea: factory(adapterB)}}),
	}
	todoA := deciderTodo()
	todoB := deciderTodo()
	todoB.ID, todoB.Queue = "todo-b", routing.DeciderQueue("beta")
	runners["argus"].decide(todoA)
	runners["beta"].decide(todoB)

	if adapterA.token != "webhook-token" {
		t.Fatalf("decider A credential: got %q, want the webhook connection's", adapterA.token)
	}
	if adapterB.token != "alt-token" {
		t.Fatalf("decider B credential: got %q, want the environment token", adapterB.token)
	}
	if len(fs.fails) != 0 {
		t.Fatalf("todos failed: %v", fs.fails)
	}
	if _, ok := fs.completes["todo-1"]; !ok {
		t.Fatal("decider A todo not completed")
	}
	if _, ok := fs.completes["todo-b"]; !ok {
		t.Fatal("decider B todo not completed")
	}
}

// TestRunnerRecordsAnswersAndTarget pins the result's shape: the answers by question, the forge
// target, the acting identity — everything a replay or a pm-intake consumer reads off the row.
func TestRunnerRecordsAnswersAndTarget(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{res: answers(
		Answer{ID: QuestionKind, Value: "bug", Probability: 0.99},
		Answer{ID: QuestionSafe, Value: "true", Probability: 1},
	)}
	adapter := &stubAdapter{name: "gitea", identity: "argus"}
	spec := specFor(t, p, DeciderActionConfig{Type: ActionTypeLabel, LabelsFrom: QuestionKind})
	runnerFor(fs, p, adapter, spec).decide(deciderTodo())
	r := resultOf(t, fs.completes["todo-1"])
	if r.Type != "decider" || r.Decider != "argus" || r.Provider != ProviderSystemOne {
		t.Fatalf("naming: %+v", r)
	}
	if r.Adapter != "gitea" || r.Identity != "argus" {
		t.Fatalf("identity: %+v", r)
	}
	if r.Repo != "acme/widgets" || r.Number != 42 || r.Event != "issues" || r.Action != "opened" {
		t.Fatalf("target: %+v", r)
	}
	if r.Answers["kind"] != "bug" || r.Answers["safe"] != "true" {
		t.Fatalf("answers: %+v", r)
	}
	if len(r.Actions) != 1 || r.Actions[0].Type != ActionTypeLabel || r.Actions[0].Outcome != "applied" {
		t.Fatalf("actions: %+v", r)
	}
}

// TestRunnerStatePassedToProvider pins the state: the item's title and body, joined and truncated
// to the decider's bound — never the whole payload.
func TestRunnerStatePassedToProvider(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{res: answers(Answer{ID: QuestionSafe, Value: "true", Probability: 1})}
	spec := specFor(t, p, DeciderActionConfig{Type: ActionTypeLabel, LabelsFrom: QuestionKind})
	spec.MaxStateLen = 20
	runnerFor(fs, p, &stubAdapter{}, spec).decide(deciderTodo())
	if len(p.states) != 1 {
		t.Fatalf("provider asked %d times", len(p.states))
	}
	if want := State("Fix the flaky test", "It flakes on CI", 20); p.states[0] != want {
		t.Fatalf("state: got %q, want %q", p.states[0], want)
	}
}

// TestDeciderName parses the queue prefix back into the decider name.
func TestDeciderName(t *testing.T) {
	if name, ok := deciderName(routing.DeciderQueue("argus")); !ok || name != "argus" {
		t.Fatalf("deciderName: got %q %v", name, ok)
	}
	for _, q := range []string{"", "quarantine", "forge-intake", "decider:", "decider"} {
		if _, ok := deciderName(q); ok {
			t.Fatalf("deciderName(%q) matched", q)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
