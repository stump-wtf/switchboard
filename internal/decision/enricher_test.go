package decision

// The enrichment pipeline against stubs: a fake store, a stub provider and a stub adapter factory,
// so the provider seam and the adapter seam are exercised independently of each other and of any
// network. Covers the threshold boundary (0.79 vs 0.80), the quarantine path (safe=false →
// stage/needs-human), the provider-failure retry, the label-application failure recording, and
// the untouched pass-through of every other todo.

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/store"
)

// fakeStore records the enricher's writes and answers its reads.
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
			Token: "sekrit", State: store.ProviderConnectionReady}}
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
	res    Result
	err    error
	states []string
}

func (p *stubProvider) Name() string { return ProviderSystemOne }

func (p *stubProvider) Decide(ctx context.Context, in Input) (Result, error) {
	p.states = append(p.states, in.State)
	if p.err != nil {
		return Result{}, p.err
	}
	return p.res, nil
}

// stubAdapter records the actions one target was handed; applyErr makes Apply fail.
type stubAdapter struct {
	name     string
	identity string
	targets  []Target
	actions  []Action
	applyErr error
}

func (a *stubAdapter) Name() string     { return a.name }
func (a *stubAdapter) Identity() string { return a.identity }

func (a *stubAdapter) Apply(ctx context.Context, t Target, actions []Action) error {
	a.targets = append(a.targets, t)
	a.actions = append(a.actions, actions...)
	return a.applyErr
}

func answers(as ...Answer) Result { return Result{Answers: as} }

func eligibleTodo() store.Todo {
	return store.Todo{
		ID: "todo-1", EndpointID: "e1", Source: "gitea", Kind: "webhook", Queue: "forge-intake",
		Title: "Fix the flaky test",
		Payload: []byte(`{"action":"opened","repository":{"full_name":"acme/widgets"},
			"issue":{"number":42,"title":"Fix the flaky test","body":"It flakes on CI"}}`),
		IdempotencyKey: "11111111-1111-1111-1111-111111111111:d41d8cd9",
	}
}

// enricherFor wires an Enricher with the given stubs, without Run: the tests drive enrich
// directly, so every outcome is synchronous.
func enricherFor(fs *fakeStore, p *stubProvider, a *stubAdapter, threshold float64) *Enricher {
	return New(Options{
		Store:     fs,
		Provider:  p,
		Adapters:  map[string]AdapterFactory{"gitea": func(baseURL, token string) (ServiceAdapter, error) { return a, nil }},
		Threshold: threshold,
	})
}

// TestEnricherThresholdBoundary pins the floor: at 0.80 a label applies, at 0.79 the same answer
// is a recorded skip and no label. safe=false carries stage/needs-human at any probability — a
// decision that says a human must look is not something a confidence floor suppresses.
func TestEnricherThresholdBoundary(t *testing.T) {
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
		e := enricherFor(fs, p, adapter, DefaultThreshold)
		e.enrich(eligibleTodo())

		if len(fs.fails) > 0 {
			t.Fatalf("%s: todo failed: %s", name, fs.fails["todo-1"])
		}
		raw, ok := fs.completes["todo-1"]
		if !ok {
			t.Fatalf("%s: todo not completed", name)
		}
		var r result
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatalf("%s: result: %v", name, err)
		}
		if tc.wantLabel {
			if len(r.Labels) != 1 || r.Labels[0] != "kind/bug" {
				t.Fatalf("%s: labels: got %v, want [kind/bug]", name, r.Labels)
			}
			if len(adapter.actions) != 1 || adapter.actions[0].Value != "kind/bug" {
				t.Fatalf("%s: adapter actions: got %v", name, adapter.actions)
			}
			continue
		}
		if len(r.Labels) != 0 {
			t.Fatalf("%s: labels: got %v, want none below the threshold", name, r.Labels)
		}
		if len(adapter.actions) != 0 {
			t.Fatalf("%s: adapter was asked to act below the threshold: %v", name, adapter.actions)
		}
		if len(r.Skipped) != 3 { // kind skipped below threshold; size and risk unanswered
			t.Fatalf("%s: skips: got %v", name, r.Skipped)
		}
	}
}

// TestEnricherQuarantineLabel pins the safe=false path: stage/needs-human is applied whatever
// the scored answers say, because the item is quarantined for a human, not classified.
func TestEnricherQuarantineLabel(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{res: answers(
		Answer{ID: QuestionKind, Value: "story", Probability: 0.99},
		Answer{ID: QuestionSize, Value: "S", Probability: 0.99},
		Answer{ID: QuestionRisk, Value: "low", Probability: 0.99},
		Answer{ID: QuestionSafe, Value: "false", Probability: 0.51},
	)}
	adapter := &stubAdapter{name: "gitea", identity: "argus"}
	e := enricherFor(fs, p, adapter, DefaultThreshold)
	e.enrich(eligibleTodo())

	raw, ok := fs.completes["todo-1"]
	if !ok {
		t.Fatal("todo not completed")
	}
	var r result
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("result: %v", err)
	}
	want := []string{"kind/story", "size/S", "risk/low", "stage/needs-human"}
	if len(r.Labels) != len(want) {
		t.Fatalf("labels: got %v, want %v", r.Labels, want)
	}
	for i := range want {
		if r.Labels[i] != want[i] {
			t.Fatalf("labels: got %v, want %v", r.Labels, want)
		}
	}
}

// TestEnricherProviderFailureFailsTodo pins the retry convention: a decision call that fails
// fails the todo (the store's bounded retry machinery re-runs it), never completes it.
func TestEnricherProviderFailureFailsTodo(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{err: errors.New("endpoint down")}
	adapter := &stubAdapter{}
	e := enricherFor(fs, p, adapter, DefaultThreshold)
	e.enrich(eligibleTodo())

	if len(fs.fails) != 1 {
		t.Fatalf("failed todos: got %d, want 1", len(fs.fails))
	}
	if len(fs.completes) != 0 {
		t.Fatalf("provider failure completed the todo: %s", fs.completes["todo-1"])
	}
	var r result
	if err := json.Unmarshal(fs.fails["todo-1"], &r); err != nil {
		t.Fatalf("result: %v", err)
	}
	if r.Error == "" || r.Type != "decision-enrichment" {
		t.Fatalf("failure result: %+v", r)
	}
	if len(adapter.actions) != 0 {
		t.Fatalf("adapter acted after a failed decision: %v", adapter.actions)
	}
}

// TestEnricherApplyFailureRecordsOnTodo pins the label-application failure: the todo is NOT lost
// and NOT retried — it completes with the failure named, so the row explains the missing labels.
func TestEnricherApplyFailureRecordsOnTodo(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{res: answers(Answer{ID: QuestionKind, Value: "bug", Probability: 0.99})}
	adapter := &stubAdapter{name: "gitea", identity: "argus", applyErr: errors.New("403 from the forge")}
	e := enricherFor(fs, p, adapter, DefaultThreshold)
	e.enrich(eligibleTodo())

	if len(fs.fails) != 0 {
		t.Fatal("apply failure failed the todo; want a completion recording it")
	}
	raw, ok := fs.completes["todo-1"]
	if !ok {
		t.Fatal("todo not completed after apply failure")
	}
	var r result
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("result: %v", err)
	}
	if r.Error == "" || !contains(r.Error, "403 from the forge") {
		t.Fatalf("failure result names no error: %+v", r)
	}
	if len(r.Labels) != 1 || r.Labels[0] != "kind/bug" {
		t.Fatalf("labels: got %v, want the decision's label named beside its failure", r.Labels)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 || indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// TestEnricherNoConnectionSkips pins the credential's absence: the decision ran, and the todo
// completes with the skip reason rather than failing on a configuration state.
func TestEnricherNoConnectionSkips(t *testing.T) {
	fs := newFakeStore()
	fs.conn = store.ProviderConnection{} // nothing configured: State "" is not ready
	p := &stubProvider{res: answers(Answer{ID: QuestionKind, Value: "bug", Probability: 0.99})}
	adapter := &stubAdapter{}
	e := enricherFor(fs, p, adapter, DefaultThreshold)
	e.enrich(eligibleTodo())

	raw, ok := fs.completes["todo-1"]
	if !ok {
		t.Fatal("todo not completed")
	}
	var r result
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatalf("result: %v", err)
	}
	if !contains(r.Error, "no forge connection") {
		t.Fatalf("skip reason: %+v", r)
	}
	if len(adapter.actions) != 0 {
		t.Fatalf("adapter acted without a connection: %v", adapter.actions)
	}
}

// TestEnricherPassesThroughUntouched pins the trigger filter end to end: a todo that is not a
// forge issue/pull-request opened/edited item, or whose source has no enabled adapter, is never
// claimed, decided or closed.
func TestEnricherPassesThroughUntouched(t *testing.T) {
	closed := eligibleTodo()
	closed.Payload = []byte(`{"action":"closed","repository":{"full_name":"acme/widgets"},"issue":{"number":42,"title":"x"}}`)
	cairn := eligibleTodo()
	cairn.Source = "cairn"
	for name, todo := range map[string]store.Todo{"closed issue": closed, "non-forge source": cairn} {
		fs := newFakeStore()
		p := &stubProvider{}
		e := enricherFor(fs, p, &stubAdapter{}, DefaultThreshold)
		e.enrich(todo)
		if len(fs.claims)+len(fs.completes)+len(fs.fails) != 0 {
			t.Fatalf("%s: todo was touched (claims %v completes %v fails %v)", name, fs.claims, fs.completes, fs.fails)
		}
		if len(p.states) != 0 {
			t.Fatalf("%s: provider was asked: %v", name, p.states)
		}
	}
}

// TestOnTodoReadyFiltering pins the hook's own gate: only a `created` ready todo whose target is
// eligible and whose source has an adapter is staged; everything else never reaches the queue.
func TestOnTodoReadyFiltering(t *testing.T) {
	fs := newFakeStore()
	e := enricherFor(fs, &stubProvider{}, &stubAdapter{}, DefaultThreshold)
	eligible := eligibleTodo()
	e.OnTodoReady(eligible, store.ReadyCreated)
	if len(e.stage) != 1 {
		t.Fatalf("eligible created todo not staged: %d", len(e.stage))
	}
	e.OnTodoReady(eligible, store.ReadyRequeued) // a requeue is not a fresh decision
	if len(e.stage) != 1 {
		t.Fatalf("requeued todo staged: %d", len(e.stage))
	}
	closed := eligible
	closed.Payload = []byte(`{"action":"closed","issue":{"number":42,"title":"x"}}`)
	e.OnTodoReady(closed, store.ReadyCreated)
	if len(e.stage) != 1 {
		t.Fatalf("ineligible todo staged: %d", len(e.stage))
	}
	noAdapter := enricherFor(fs, &stubProvider{}, &stubAdapter{}, DefaultThreshold) // gitea-only factory map
	noAdapter.OnTodoReady(store.Todo{ID: "x", Source: "github", Payload: eligible.Payload}, store.ReadyCreated)
	if len(noAdapter.stage) != 0 {
		t.Fatalf("todo with no adapter staged: %d", len(noAdapter.stage))
	}
}

// TestEnricherClaimConflictIsQuiet pins the interplay with the other ready-hook consumers: a todo
// another consumer (a worker, the relay) already claimed is left alone, without a store write.
func TestEnricherClaimConflictIsQuiet(t *testing.T) {
	fs := newFakeStore()
	fs.claimErr = store.ErrConflict
	e := enricherFor(fs, &stubProvider{}, &stubAdapter{}, DefaultThreshold)
	e.enrich(eligibleTodo())
	if len(fs.completes)+len(fs.fails) != 0 {
		t.Fatal("claim conflict closed the todo")
	}
}

// TestEnricherClosesUnderOwnerFence pins the owner: every write the enricher makes is fenced to
// the decision claimant, exactly as the relay's claim is.
func TestEnricherClosesUnderOwnerFence(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{res: answers(
		Answer{ID: QuestionKind, Value: "bug", Probability: 0.99},
		Answer{ID: QuestionSafe, Value: "true", Probability: 1})}
	adapter := &stubAdapter{name: "gitea", identity: "argus"}
	e := enricherFor(fs, p, adapter, DefaultThreshold)
	e.enrich(eligibleTodo())
	if len(fs.claims) != 1 || fs.claims[0] != "todo-1" {
		t.Fatalf("claims: %v", fs.claims)
	}
	if raw, ok := fs.completes["todo-1"]; !ok {
		t.Fatal("todo not completed")
	} else {
		var r result
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatalf("result: %v", err)
		}
		if r.Provider != ProviderSystemOne || r.Adapter != "gitea" || r.Identity != "argus" {
			t.Fatalf("result naming: %+v", r)
		}
		if r.Repo != "acme/widgets" || r.Number != 42 || r.Event != "issues" || r.Action != "opened" {
			t.Fatalf("result target: %+v", r)
		}
	}
}

// TestEnricherStatePassedToProvider pins the state: the todo's title and body, joined and
// truncated to the configured bound — never the whole payload.
func TestEnricherStatePassedToProvider(t *testing.T) {
	fs := newFakeStore()
	p := &stubProvider{res: answers(Answer{ID: QuestionSafe, Value: "true", Probability: 1})}
	e := New(Options{Store: fs, Provider: p, MaxStateLen: 20,
		Adapters: map[string]AdapterFactory{"gitea": func(b, t string) (ServiceAdapter, error) { return &stubAdapter{}, nil }}})
	e.enrich(eligibleTodo())
	if len(p.states) != 1 {
		t.Fatalf("provider asked %d times", len(p.states))
	}
	want := State("Fix the flaky test", "It flakes on CI", 20)
	if p.states[0] != want {
		t.Fatalf("state: got %q, want %q", p.states[0], want)
	}
}
