package decision

// The decider runner against stubs: a fake store, a stub provider and stub adapter factories, so
// the provider seam and the adapter seam are exercised independently of each other and of any
// network. Covers rule->decider consumption (the queue prefix and nothing else), provider
// failure retry, per-action guards and floors (the threshold boundary 0.79/0.80), N-action
// execution with one action passing and one failing (failure isolation), the needs_human and
// close actions, per-action explicit services (an action on a service that is not the delivery's
// forge is skipped with a reason, as is an unknown service), per-decider write credentials (two
// deciders driving the same adapter with different tokens), the payload's repository winning
// over the connection's, and the untouched pass-through of every other todo.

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
		// a ready connection by default: the forge ADDRESS (where the item lives) comes from it.
		// Its token is the read credential the runner never acts with.
		conn: store.ProviderConnection{BaseURL: "https://forge.example/api/v1", Repo: "conn/repo",
			Token: "read-credential", State: store.ProviderConnectionReady}}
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

// stubAdapter records the actions one target was handed, per Apply call; failVals names the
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
// payload (repository acme/widgets — deliberately NOT the connection's repo), the webhook's
// idempotency key.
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

// giteaAction builds one gitea-served action config; a label action labels from the kind
// question by default.
func giteaAction(typ string) DeciderActionConfig {
	a := DeciderActionConfig{Type: typ, Service: AdapterGitea}
	if typ == ActionTypeLabel {
		a.LabelsFrom = QuestionKind
	}
	return a
}

// runnerFor wires a Runner with a gitea (and optionally github) stub adapter, without Run: the
// tests drive decide directly, so every outcome is synchronous.
func runnerFor(fs *fakeStore, p *stubProvider, gitea, github *stubAdapter, spec Spec) *Runner {
	factories := map[string]AdapterFactory{}
	if gitea != nil {
		factories[AdapterGitea] = func(baseURL, token string) (ServiceAdapter, error) { gitea.token = token; return gitea, nil }
	}
	if github != nil {
		factories[AdapterGitHub] = func(baseURL, token string) (ServiceAdapter, error) { github.token = token; return github, nil }
	}
	return New(Options{Store: fs, Deciders: map[string]Spec{"argus": spec}, Factories: factories})
}

// specFor builds a decider Spec whose actions all run on the given service, with a stub provider
// wired in place of the systemone client the spec built.
func specFor(t *testing.T, p *stubProvider, actions ...DeciderActionConfig) Spec {
	t.Helper()
	creds := map[string]string{}
	for _, a := range actions {
		if a.Service != "" {
			creds[a.Service] = "env:TEST_TOKEN"
		}
	}
	spec, err := BuildDecider(DeciderConfig{Name: "argus", Provider: ProviderSystemOne,
		Endpoint: "http://decisions.example/v1/systemone", Actions: actions, Credentials: creds},
		func(k string) string { return "token-for-" + k })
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
// through untouched (nothing is enriched implicitly). Both "created" and "requeued" stage: the
// retry scheduler's requeue is how a failed decision call comes back for another attempt.
func TestRunnerConsumesOnlyDeciderQueues(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{}
	spec := specFor(t, p, giteaAction(ActionTypeLabel))
	r := runnerFor(fs, p, &stubAdapter{name: "gitea"}, nil, spec)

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

	// The decide gate: a todo whose decider is no longer configured is left alone.
	r.opts.Deciders = map[string]Spec{}
	r.decide(plainTodo())
	if len(fs.claims)+len(fs.completes)+len(fs.fails) != 0 {
		t.Fatalf("non-decider todo was touched (claims %v completes %v fails %v)", fs.claims, fs.completes, fs.fails)
	}
}

// TestRunnerThresholdBoundary pins the floor: at 0.80 a label action applies, at 0.79 the same
// answer is a recorded skip and no action. A per-action min_probability overrides the decider's
// floor. The label is the org's own unprefixed kind label.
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
		spec := specFor(t, p, giteaAction(ActionTypeLabel))
		spec.Actions[0].Config.LabelsFrom = QuestionKind
		runnerFor(fs, p, adapter, nil, spec).decide(deciderTodo())

		if len(fs.fails) > 0 {
			t.Fatalf("%s: todo failed: %s", name, fs.fails["todo-1"])
		}
		raw, ok := fs.completes["todo-1"]
		if !ok {
			t.Fatalf("%s: todo not completed", name)
		}
		r := resultOf(t, raw)
		if tc.wantLabel {
			if len(r.Actions) != 1 || r.Actions[0].Outcome != "applied" || r.Actions[0].Service != "gitea" {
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
	spec := specFor(t, p, giteaAction(ActionTypeLabel))
	spec.Actions[0].Config.LabelsFrom = QuestionSize
	spec.Actions[0].Config.MinProbability = 0.9
	runnerFor(fs, p, &stubAdapter{}, nil, spec).decide(deciderTodo())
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
			DeciderActionConfig{Type: ActionTypeNeedsHuman, Service: AdapterGitea, When: "safe=false"},
			DeciderActionConfig{Type: ActionTypeClose, Service: AdapterGitea, When: "safe=false"},
		)
		runnerFor(fs, p, adapter, nil, spec).decide(deciderTodo())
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

// TestRunnerActionOnAnotherServiceIsSkipped pins the v1 bound: an action may name any credentialed
// service, but the only forge address a delivery has is its own connection's, so an action on
// another service is skipped with a reason — never applied, never failed.
func TestRunnerActionOnAnotherServiceIsSkipped(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{res: answers(
		Answer{ID: QuestionKind, Value: "bug", Probability: 0.99},
		Answer{ID: QuestionSafe, Value: "true", Probability: 1},
	)}
	gitea, github := &stubAdapter{name: "gitea", identity: "argus"}, &stubAdapter{name: "github", identity: "joestump-agent"}
	spec := specFor(t, p,
		DeciderActionConfig{Type: ActionTypeLabel, Service: AdapterGitea, LabelsFrom: QuestionKind},
		DeciderActionConfig{Type: ActionTypeLabel, Service: AdapterGitHub, LabelsFrom: QuestionKind},
	)
	// The delivery is a Gitea delivery: the github action names a service whose address this
	// delivery cannot name, so it is skipped with the reason — not failed.
	runnerFor(fs, p, gitea, github, spec).decide(deciderTodo())

	raw, ok := fs.completes["todo-1"]
	if !ok {
		t.Fatal("todo not completed")
	}
	r := resultOf(t, raw)
	if len(r.Actions) != 2 {
		t.Fatalf("outcomes: %+v", r.Actions)
	}
	if r.Actions[0].Service != AdapterGitea || r.Actions[0].Outcome != "applied" {
		t.Fatalf("gitea outcome: %+v", r.Actions[0])
	}
	if r.Actions[1].Service != AdapterGitHub || r.Actions[1].Outcome == "applied" {
		t.Fatalf("github outcome should be a skip with a reason: %+v", r.Actions[1])
	}
	if len(gitea.actions) != 1 || gitea.actions[0].Value != "bug" {
		t.Fatalf("gitea actions: %v", gitea.actions)
	}
	if len(github.actions) != 0 {
		t.Fatalf("github adapter acted without an address: %v", github.actions)
	}
}

// TestRunnerUnknownProviderSkipsWithReason pins the JIRA shape: an action on a service no
// adapter exists for is skipped naming why — it does not fail the delivery or the todo.
func TestRunnerUnknownProviderSkipsWithReason(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{res: answers(Answer{ID: QuestionKind, Value: "bug", Probability: 0.99})}
	spec := specFor(t, p,
		DeciderActionConfig{Type: ActionTypeLabel, Service: "jira", LabelsFrom: QuestionKind},
	)
	runnerFor(fs, p, &stubAdapter{name: "gitea"}, nil, spec).decide(deciderTodo())
	raw, ok := fs.completes["todo-1"]
	if !ok {
		t.Fatal("todo not completed")
	}
	r := resultOf(t, raw)
	if len(r.Actions) != 1 || r.Actions[0].Service != "jira" ||
		r.Actions[0].Outcome != "skipped: no service adapter for jira" {
		t.Fatalf("jira outcome: %+v", r.Actions)
	}
	if r.Error != "" {
		t.Fatalf("an unadaptable service failed the delivery: %q", r.Error)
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
	// The close action fails (the forge refuses "close"); the label action must still apply.
	adapter := &stubAdapter{name: "gitea", identity: "argus", failVals: map[string]bool{"close": true}}
	spec := specFor(t, p,
		DeciderActionConfig{Type: ActionTypeLabel, Service: AdapterGitea, LabelsFrom: QuestionKind},
		DeciderActionConfig{Type: ActionTypeClose, Service: AdapterGitea, When: "safe=true"}, // forced on for the test
	)
	runnerFor(fs, p, adapter, nil, spec).decide(deciderTodo())
	if len(fs.fails) != 0 {
		t.Fatalf("one action's failure failed the todo: %s", fs.fails["todo-1"])
	}
	raw, ok := fs.completes["todo-1"]
	if !ok {
		t.Fatal("todo not completed")
	}
	r := resultOf(t, raw)
	if len(r.Actions) != 2 {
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

// TestRunnerAbsentLabelSkips pins the no-create policy at the runner: a label the repository
// does not carry comes back as ErrLabelsAbsent and is recorded as a skip naming the label, while
// the labels that do exist are still applied.
func TestRunnerAbsentLabelSkips(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{res: answers(
		Answer{ID: QuestionKind, Value: "bug", Probability: 0.99},
		Answer{ID: QuestionRisk, Value: "med", Probability: 0.99},
	)}
	spec := specFor(t, p, giteaAction(ActionTypeLabel))
	// The forge adapter's absent-label behavior is pinned in forge_test; here the RUNNER's
	// rendering of it is pinned by pointing the factory at an adapter that returns the error.
	adapter := &absentAdapter{}
	r := New(Options{Store: fs, Deciders: map[string]Spec{"argus": spec},
		Factories: map[string]AdapterFactory{AdapterGitea: func(b, tk string) (ServiceAdapter, error) { return adapter, nil }}})
	r.decide(deciderTodo())
	raw, ok := fs.completes["todo-1"]
	if !ok {
		t.Fatal("todo not completed")
	}
	res := resultOf(t, raw)
	for _, out := range res.Actions {
		if out.Outcome != "skipped: label(s) absent: bug, risk/med" {
			t.Fatalf("absent label outcome: %+v", out)
		}
	}
	if res.Error != "" {
		t.Fatalf("an absent label errored the delivery: %q", res.Error)
	}
}

// absentAdapter always returns the absent-label error.
type absentAdapter struct{}

func (a *absentAdapter) Name() string     { return "gitea" }
func (a *absentAdapter) Identity() string { return "argus" }
func (a *absentAdapter) Apply(ctx context.Context, t Target, acts []Action) error {
	return &absentLabelsError{names: []string{"bug", "risk/med"}}
}

// TestRunnerProviderFailureFailsTodo pins the retry convention: a decision call that fails fails
// the todo (the store's bounded retry machinery re-runs it), never completes it.
func TestRunnerProviderFailureFailsTodo(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{err: errors.New("endpoint down")}
	spec := specFor(t, p, giteaAction(ActionTypeLabel))
	runnerFor(fs, p, &stubAdapter{}, nil, spec).decide(deciderTodo())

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
}

// TestRunnerNotAForgeItem pins the non-forge delivery: the decision is recorded and the todo
// completes with the reason, so the row explains itself.
func TestRunnerNotAForgeItem(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{res: answers(Answer{ID: QuestionKind, Value: "bug", Probability: 0.99})}
	spec := specFor(t, p, giteaAction(ActionTypeLabel))
	todo := deciderTodo()
	todo.Source, todo.Payload = "generic", []byte(`{"hello":"world"}`)
	runnerFor(fs, p, &stubAdapter{}, nil, spec).decide(todo)

	raw, ok := fs.completes["todo-1"]
	if !ok {
		t.Fatal("todo not completed")
	}
	r := resultOf(t, raw)
	if r.Error == "" {
		t.Fatalf("non-forge delivery: %+v", r)
	}
	if r.Answers["kind"] != "bug" {
		t.Fatalf("answers not recorded: %+v", r)
	}
}

// TestRunnerNoConnectionSkips pins the address's absence: the decision is recorded and the todo
// completes with the reason rather than failing on a configuration state.
func TestRunnerNoConnectionSkips(t *testing.T) {
	fs := newFakeStore()
	fs.conn = store.ProviderConnection{} // nothing configured: State "" is not ready
	p := &stubProvider{res: answers(Answer{ID: QuestionKind, Value: "bug", Probability: 0.99})}
	spec := specFor(t, p, giteaAction(ActionTypeLabel))
	runnerFor(fs, p, &stubAdapter{}, nil, spec).decide(deciderTodo())
	r := resultOf(t, fs.completes["todo-1"])
	if r.Error == "" || !contains(r.Error, "no forge connection") {
		t.Fatalf("skip reason: %+v", r)
	}
}

// TestRunnerPayloadRepoWins pins the repository acted on: the payload's repository.full_name —
// where the classified item lives — even when the webhook connection names a different repo (it
// is the reconcile read's target, not a statement about this delivery).
func TestRunnerPayloadRepoWins(t *testing.T) {
	fs := newFakeStore() // conn.Repo is "conn/repo"; the payload names acme/widgets
	p := &stubProvider{res: answers(Answer{ID: QuestionKind, Value: "bug", Probability: 0.99})}
	adapter := &stubAdapter{name: "gitea"}
	spec := specFor(t, p, giteaAction(ActionTypeLabel))
	runnerFor(fs, p, adapter, nil, spec).decide(deciderTodo())
	if len(adapter.targets) != 1 || adapter.targets[0].Repo != "acme/widgets" {
		t.Fatalf("target repo: %+v", adapter.targets)
	}
}

// TestRunnerClaimConflictIsQuiet pins the interplay with the other ready-hook consumers: a todo
// another consumer (a worker, the relay) already claimed is left alone, without a store write.
func TestRunnerClaimConflictIsQuiet(t *testing.T) {
	fs := newFakeStore()
	fs.claimErr = store.ErrConflict
	p := &stubProvider{}
	spec := specFor(t, p, giteaAction(ActionTypeLabel))
	runnerFor(fs, p, &stubAdapter{}, nil, spec).decide(deciderTodo())
	if len(fs.completes)+len(fs.fails) != 0 {
		t.Fatal("claim conflict closed the todo")
	}
}

// TestRunnerPerDeciderCredentials pins the PER-DECIDER write credential: two deciders driving
// the SAME adapter type with different credentials — each an environment token read at startup —
// hand their adapter their own token, independently. The connection's read credential
// ("read-credential") is never used to act.
func TestRunnerPerDeciderCredentials(t *testing.T) {
	fs := newFakeStore()
	env := func(k string) string {
		if k == "ARGUS_A_TOKEN" {
			return "token-a"
		}
		if k == "BETA_TOKEN" {
			return "token-b"
		}
		return ""
	}
	p := &stubProvider{res: answers(Answer{ID: QuestionKind, Value: "bug", Probability: 0.99})}
	action := DeciderActionConfig{Type: ActionTypeLabel, Service: AdapterGitea, LabelsFrom: QuestionKind}

	specA, err := BuildDecider(DeciderConfig{Name: "argus", Actions: []DeciderActionConfig{action},
		Credentials: map[string]string{AdapterGitea: "env:ARGUS_A_TOKEN"}}, env)
	if err != nil {
		t.Fatalf("BuildDecider A: %v", err)
	}
	specA.Provider = p
	specB, err := BuildDecider(DeciderConfig{Name: "beta", Actions: []DeciderActionConfig{action},
		Credentials: map[string]string{AdapterGitea: "env:BETA_TOKEN"}}, env)
	if err != nil {
		t.Fatalf("BuildDecider B: %v", err)
	}
	specB.Provider = p

	adapterA, adapterB := &stubAdapter{name: "gitea"}, &stubAdapter{name: "gitea"}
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

	if adapterA.token != "token-a" {
		t.Fatalf("decider A credential: got %q", adapterA.token)
	}
	if adapterB.token != "token-b" {
		t.Fatalf("decider B credential: got %q", adapterB.token)
	}
	for _, tok := range []string{adapterA.token, adapterB.token} {
		if tok == "read-credential" {
			t.Fatal("a decider acted with the webhook's read-only credential")
		}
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
// target — everything a replay or a pm-intake consumer reads off the row.
func TestRunnerRecordsAnswersAndTarget(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{res: answers(
		Answer{ID: QuestionKind, Value: "bug", Probability: 0.99},
		Answer{ID: QuestionSafe, Value: "true", Probability: 1},
	)}
	spec := specFor(t, p, giteaAction(ActionTypeLabel))
	runnerFor(fs, p, &stubAdapter{name: "gitea", identity: "argus"}, nil, spec).decide(deciderTodo())
	r := resultOf(t, fs.completes["todo-1"])
	if r.Type != "decider" || r.Decider != "argus" || r.Provider != ProviderSystemOne {
		t.Fatalf("naming: %+v", r)
	}
	if r.Repo != "acme/widgets" || r.Number != 42 || r.Event != "issues" || r.Action != "opened" {
		t.Fatalf("target: %+v", r)
	}
	if r.Answers["kind"] != "bug" || r.Answers["safe"] != "true" {
		t.Fatalf("answers: %+v", r)
	}
	if len(r.Actions) != 1 || r.Actions[0].Type != ActionTypeLabel || r.Actions[0].Outcome != "applied" || r.Actions[0].Service != "gitea" {
		t.Fatalf("actions: %+v", r.Actions)
	}
}

// TestRunnerStatePassedToProvider pins the state: the item's title and body, joined and truncated
// to the decider's bound (bytes) — never the whole payload.
func TestRunnerStatePassedToProvider(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{res: answers(Answer{ID: QuestionSafe, Value: "true", Probability: 1})}
	spec := specFor(t, p, giteaAction(ActionTypeLabel))
	spec.MaxStateLen = 20
	runnerFor(fs, p, &stubAdapter{}, nil, spec).decide(deciderTodo())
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
