package store

import (
	"errors"
	"testing"
	"time"
)

func TestRelayClaimReconciliationFencesAndRejectsStaleFrames(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "relay-reconcile-guard")
	td, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "q", Title: "t", IdempotencyKey: "relay-reconcile-guard"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.ClaimTodo(ctx, ep, td.ID, "relay", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := s.SetRelayCallback(ctx, ep, td.ID, "", "task-1"); err != nil {
		t.Fatalf("record task: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE todos SET lease_expires_at=now()-interval '1 second' WHERE id=$1`, td.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	claims, err := s.ExpiredRelayClaims(ctx, "relay", 10)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(claims) != 1 || claims[0].ID != td.ID {
		t.Fatalf("claims = %+v", claims)
	}
	fenced, err := s.HeartbeatRelayClaim(ctx, claims[0], 15*time.Second)
	if err != nil {
		t.Fatalf("fence: %v", err)
	}
	// A callback heartbeat while the query is in flight must win. The delayed terminal response
	// cannot overwrite that newer lease or complete the todo.
	if _, err := s.HeartbeatTodo(ctx, ep, td.ID, "relay", time.Hour); err != nil {
		t.Fatalf("callback heartbeat: %v", err)
	}
	if _, err := s.ApplyRelayFrameForClaim(ctx, fenced, RelayFrame{Kind: "task", State: "completed", TaskID: "task-1"}, 0); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale frame error = %v, want ErrConflict", err)
	}
	got, err := s.GetTodo(ctx, ep, td.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.State != "claimed" {
		t.Fatalf("stale frame changed state to %s", got.State)
	}
}

func TestRelayClaimReconciliationAppliesCurrentTerminalFrame(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "relay-reconcile-terminal")
	td, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "q", Title: "t", IdempotencyKey: "relay-reconcile-terminal"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.ClaimTodo(ctx, ep, td.ID, "relay", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := s.SetRelayCallback(ctx, ep, td.ID, "", "task-1"); err != nil {
		t.Fatalf("record task: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE todos SET lease_expires_at=now()-interval '1 second' WHERE id=$1`, td.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	claims, err := s.ExpiredRelayClaims(ctx, "relay", 10)
	if err != nil || len(claims) != 1 {
		t.Fatalf("list: claims=%+v err=%v", claims, err)
	}
	fenced, err := s.HeartbeatRelayClaim(ctx, claims[0], 15*time.Second)
	if err != nil {
		t.Fatalf("fence: %v", err)
	}
	if _, err := s.ApplyRelayFrameForClaim(ctx, fenced, RelayFrame{Kind: "task", State: "completed", TaskID: "task-1"}, 0); err != nil {
		t.Fatalf("current terminal frame: %v", err)
	}
	got, err := s.GetTodo(ctx, ep, td.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.State != "done" {
		t.Fatalf("state = %s, want done", got.State)
	}
}

func TestRelayA2AReaperSkipsClaimUntilExactFallback(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "relay-reconcile-skip")
	relayTodo, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "q", Title: "relay", IdempotencyKey: "relay-reconcile-skip-relay"})
	if err != nil {
		t.Fatalf("create relay todo: %v", err)
	}
	ordinaryTodo, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "q", Title: "ordinary", IdempotencyKey: "relay-reconcile-skip-ordinary"})
	if err != nil {
		t.Fatalf("create ordinary todo: %v", err)
	}
	if _, err := s.ClaimTodo(ctx, ep, relayTodo.ID, "relay", time.Hour); err != nil {
		t.Fatalf("claim relay todo: %v", err)
	}
	if err := s.SetRelayCallback(ctx, ep, relayTodo.ID, "", "task-1"); err != nil {
		t.Fatalf("record task: %v", err)
	}
	if _, err := s.ClaimTodo(ctx, ep, ordinaryTodo.ID, "worker", time.Hour); err != nil {
		t.Fatalf("claim ordinary todo: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE todos SET lease_expires_at=now()-interval '1 second' WHERE id=ANY($1)`, []string{relayTodo.ID, ordinaryTodo.ID}); err != nil {
		t.Fatalf("expire claims: %v", err)
	}
	if n, err := s.ReapExpiredSkippingRelayA2A(ctx); err != nil || n != 1 {
		t.Fatalf("ordinary sweep: n=%d err=%v, want only the non-relay claim", n, err)
	}
	relayGot, err := s.GetTodo(ctx, ep, relayTodo.ID)
	if err != nil || relayGot.State != "claimed" {
		t.Fatalf("relay claim was reaped without reconciliation: state=%s err=%v", relayGot.State, err)
	}
	ordinaryGot, err := s.GetTodo(ctx, ep, ordinaryTodo.ID)
	if err != nil || ordinaryGot.State != "pending" {
		t.Fatalf("ordinary claim state=%s err=%v, want pending", ordinaryGot.State, err)
	}
	claims, err := s.ExpiredRelayClaims(ctx, "relay", 10)
	if err != nil || len(claims) != 1 {
		t.Fatalf("expired relay claims=%+v err=%v", claims, err)
	}
	fenced, err := s.HeartbeatRelayClaim(ctx, claims[0], 15*time.Second)
	if err != nil {
		t.Fatalf("fence: %v", err)
	}
	reaped, err := s.ReapRelayClaim(ctx, fenced)
	if err != nil || !reaped {
		t.Fatalf("exact fallback: reaped=%v err=%v", reaped, err)
	}
	relayGot, err = s.GetTodo(ctx, ep, relayTodo.ID)
	if err != nil || relayGot.State != "pending" {
		t.Fatalf("exact fallback state=%s err=%v, want pending", relayGot.State, err)
	}
}

func TestRelayA2AExactReaperRejectsNewerHeartbeat(t *testing.T) {
	s, ctx := testStore(t)
	ep := seedEndpoint(t, s, ctx, "relay-reconcile-reap-guard")
	td, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "q", Title: "t", IdempotencyKey: "relay-reconcile-reap-guard"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.ClaimTodo(ctx, ep, td.ID, "relay", time.Hour); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := s.SetRelayCallback(ctx, ep, td.ID, "", "task-1"); err != nil {
		t.Fatalf("record task: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE todos SET lease_expires_at=now()-interval '1 second' WHERE id=$1`, td.ID); err != nil {
		t.Fatalf("expire: %v", err)
	}
	claims, err := s.ExpiredRelayClaims(ctx, "relay", 10)
	if err != nil || len(claims) != 1 {
		t.Fatalf("list: claims=%+v err=%v", claims, err)
	}
	fenced, err := s.HeartbeatRelayClaim(ctx, claims[0], 15*time.Second)
	if err != nil {
		t.Fatalf("fence: %v", err)
	}
	if _, err := s.HeartbeatTodo(ctx, ep, td.ID, "relay", time.Hour); err != nil {
		t.Fatalf("callback heartbeat: %v", err)
	}
	reaped, err := s.ReapRelayClaim(ctx, fenced)
	if err != nil || reaped {
		t.Fatalf("stale exact reap: reaped=%v err=%v", reaped, err)
	}
	got, err := s.GetTodo(ctx, ep, td.ID)
	if err != nil || got.State != "claimed" {
		t.Fatalf("stale reap changed state=%s err=%v", got.State, err)
	}
}
