package server

// The decision-model enricher as Run wires it. Every enricher test in internal/decision builds
// its own Enricher, so none would notice Run dropping the operator's configuration or forgetting
// the ready-hook subscription. This drives startDecisionEnricher, the function Run calls: the
// block off starts nothing and subscribes nothing; the block on subscribes the enricher to the
// store's ready hook beside the dispatcher and the agent relay.

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/config"
	"github.com/stump-wtf/switchboard/internal/store"
)

// wiringDecisionStore counts ready-hook subscribers; the enricher's own store calls are stubbed
// by the decision package's tests, so the wiring test only needs the subscription seam.
type wiringDecisionStore struct {
	mu     sync.Mutex
	hooks  []store.TodoReadyHook
	claims []string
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
	s.mu.Lock()
	defer s.mu.Unlock()
	s.claims = append(s.claims, id)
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

func TestStartDecisionEnricherWiring(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The block off (the default): nothing is built and nothing subscribes.
	st := &wiringDecisionStore{}
	if e := startDecisionEnricher(ctx, config.Config{}, st, log); e != nil {
		t.Error("a disabled decision block started an enricher")
	}
	if n := st.subscribers(); n != 0 {
		t.Fatalf("ready-hook subscribers = %d, want 0 with the block off", n)
	}

	// The block on: the enricher subscribes to the store's ready hook and stops with its context.
	on := config.Config{}
	on.Decision.Enabled = true
	on.Decision.Provider = "systemone"
	on.Decision.Endpoint = "http://decisions.example/v1/systemone"
	on.Decision.Adapters = []config.DecisionAdapter{{Name: "gitea", Credential: "webhook"}}
	e := startDecisionEnricher(ctx, on, st, log)
	if e == nil {
		t.Fatal("an enabled decision block started no enricher")
	}
	if n := st.subscribers(); n != 1 {
		t.Fatalf("ready-hook subscribers = %d, want the enricher", n)
	}
	e.Stop()
	select {
	case <-e.Done(): // the workers have left; Run's shutdown does the same wait
	case <-time.After(2 * time.Second):
		t.Fatal("the enricher did not stop")
	}

	// A provider the decision package does not know refuses to start, subscribing nothing —
	// Validate normally refuses this at startup; the wiring holds even if it somehow got here.
	bad := config.Config{}
	bad.Decision.Enabled = true
	bad.Decision.Provider = "hosted-jev"
	if e := startDecisionEnricher(ctx, bad, st, log); e != nil {
		t.Error("an unknown provider started an enricher")
	}
	if n := st.subscribers(); n != 1 {
		t.Fatalf("ready-hook subscribers = %d, want only the good enricher's", n)
	}
}
