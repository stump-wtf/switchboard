package store

import (
	"context"
	"errors"
	"testing"
)

// QueueOwnerOldest answers whose oldest pending todo this is: each (queue, owning agent) pair
// reports its own age, zero-filled for endpoints that have nothing pending on a queue they hold,
// and the queue's rows are not folded together across owners.
// Governing: SPEC-0023 REQ-2 "Queue liveness — the mandatory pair"; design.md "Zero-value series".
func TestQueueOwnerOldestAttributesEachEndpoint(t *testing.T) {
	s, ctx := testStore(t)
	staleEP := seedEndpoint(t, s, ctx, "owner-stale", "reviews")
	freshEP := seedEndpoint(t, s, ctx, "owner-fresh", "reviews")
	seedEndpoint(t, s, ctx, "owner-empty", "reviews")

	old, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: staleEP, Queue: "reviews",
		Title: "old", IdempotencyKey: "owner-old"})
	if err != nil {
		t.Fatalf("create old todo: %v", err)
	}
	if _, err := s.pool.Exec(ctx,
		`UPDATE todos SET created_at = now() - interval '2 hours' WHERE id = $1`, old.ID); err != nil {
		t.Fatalf("backdate old todo: %v", err)
	}
	if _, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: freshEP, Queue: "reviews",
		Title: "new", IdempotencyKey: "owner-new"}); err != nil {
		t.Fatalf("create fresh todo: %v", err)
	}

	rows, err := s.QueueOwnerOldest(ctx)
	if err != nil {
		t.Fatalf("queue owner oldest: %v", err)
	}
	byKey := make(map[string]float64, len(rows))
	for _, r := range rows {
		if _, dup := byKey[r.Queue+"|"+r.Endpoint]; dup {
			t.Fatalf("pair %s/%s reported twice: %+v", r.Queue, r.Endpoint, rows)
		}
		byKey[r.Queue+"|"+r.Endpoint] = r.OldestPendingSeconds
	}
	if got := byKey["reviews|owner-stale"]; got < 7200 || got > 7200+300 {
		t.Errorf("owner-stale reviews oldest = %.1fs, want ~7200s", got)
	}
	if got, ok := byKey["reviews|owner-fresh"]; !ok || got < 0 || got > 300 {
		t.Errorf("owner-fresh reviews oldest = %.1fs (present=%v), want ~0", got, ok)
	}
	if got, ok := byKey["reviews|owner-empty"]; !ok || got != 0 {
		t.Errorf("owner-empty reviews oldest = %.1fs (present=%v), want 0", got, ok)
	}
}

func TestQueueOwnerOldestHonoursContext(t *testing.T) {
	s, ctx := testStore(t)
	seedEndpoint(t, s, ctx, "owner-ctx", "anything")
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	rows, err := s.QueueOwnerOldest(cctx)
	if err == nil {
		t.Fatalf("QueueOwnerOldest on a cancelled context = %+v, nil error; want an error", rows)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want it to wrap context.Canceled", err)
	}
	if rows != nil {
		t.Errorf("rows = %+v on error, want nil", rows)
	}
}
