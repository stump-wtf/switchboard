package server

// The decider runner as Run wires it. Every runner test in internal/decision builds its own
// Runner, so none would notice Run dropping the operator's configuration or forgetting the
// ready-hook subscription. This drives startDeciders, the function Run calls: no deciders
// configured starts nothing and subscribes nothing; a configured list subscribes the runner to
// the store's ready hook beside the dispatcher and the agent relay; a decider that cannot be
// built (an env: credential that vanished) is skipped loudly while the rest still run.

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/config"
	"github.com/stump-wtf/switchboard/internal/decision"
	"github.com/stump-wtf/switchboard/internal/store"
)

// wiringDecisionStore counts ready-hook subscribers; the runner's own store calls are stubbed by
// the decision package's tests, so the wiring test only needs the subscription seam.
type wiringDecisionStore struct {
	mu    sync.Mutex
	hooks []store.TodoReadyHook
}

func (s *wiringDecisionStore) AddTodoReadyHook(fn store.TodoReadyHook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hooks = append(s.hooks, fn)
}

func (s *wiringDecisionStore) subscribers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.hooks)
}

func (s *wiringDecisionStore) ClaimTodo(ctx context.Context, endpointID, id, owner string, ttl time.Duration) (store.Todo, error) {
	return store.Todo{ID: id, EndpointID: endpointID}, nil
}

func (s *wiringDecisionStore) CompleteTodo(ctx context.Context, endpointID, id, owner string, result []byte) (store.Todo, error) {
	return store.Todo{ID: id}, nil
}

func (s *wiringDecisionStore) FailTodo(ctx context.Context, endpointID, id, owner string, result []byte) (store.Todo, error) {
	return store.Todo{ID: id}, nil
}

func (s *wiringDecisionStore) ProviderReadConnection(ctx context.Context, webhookID string) (store.ProviderConnection, error) {
	return store.ProviderConnection{}, nil
}

func TestStartDecidersWiring(t *testing.T) {
	t.Setenv("SWITCHBOARD_WIRING_TEST_TOKEN", "t")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// No deciders configured (the default): nothing is built and nothing subscribes.
	st := &wiringDecisionStore{}
	if r := startDeciders(ctx, config.Config{}, st, log); r != nil {
		t.Error("no deciders started a runner")
	}
	if n := st.subscribers(); n != 0 {
		t.Fatalf("ready-hook subscribers = %d, want 0 with no deciders", n)
	}

	// A configured decider: the runner subscribes to the store's ready hook and stops with its
	// context, the same wait Run's shutdown performs.
	on := config.Config{}
	on.Deciders = []decision.DeciderConfig{{
		Name:     "argus",
		Provider: "systemone",
		Actions:  []decision.DeciderActionConfig{{Type: "needs_human", Service: "gitea", When: "safe=false"}},
		Credentials: map[string]string{
			"gitea": "env:SWITCHBOARD_WIRING_TEST_TOKEN", // the decider's own write credential
		},
	}}
	r := startDeciders(ctx, on, st, log)
	if r == nil {
		t.Fatal("a configured decider started no runner")
	}
	if n := st.subscribers(); n != 1 {
		t.Fatalf("ready-hook subscribers = %d, want the runner", n)
	}
	r.Stop()
	select {
	case <-r.Done(): // the workers have left; Run's shutdown does the same wait
	case <-time.After(2 * time.Second):
		t.Fatal("the runner did not stop")
	}

	// A decider whose env: credential is unset at wiring time is skipped loudly, subscribing
	// nothing for it — the grants still carry its name, so rules routing to it keep routing and
	// their todos stay pending — while a decider that does resolve still runs.
	mixed := config.Config{}
	mixed.Deciders = []decision.DeciderConfig{
		{Name: "broken", Actions: []decision.DeciderActionConfig{{Type: "needs_human", Service: "gitea"}},
			Credentials: map[string]string{"gitea": "env:SWITCHBOARD_NOT_SET_FOR_THIS_TEST"}},
		{Name: "argus", Actions: []decision.DeciderActionConfig{{Type: "needs_human", Service: "gitea"}},
			Credentials: map[string]string{"gitea": "env:SWITCHBOARD_WIRING_TEST_TOKEN"}},
	}
	st2 := &wiringDecisionStore{}
	if r := startDeciders(ctx, mixed, st2, log); r == nil {
		t.Fatal("no runner started for the decider that resolves")
	}
	if n := st2.subscribers(); n != 1 {
		t.Fatalf("ready-hook subscribers = %d, want one runner", n)
	}
}
