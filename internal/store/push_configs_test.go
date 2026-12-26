package store

import (
	"context"
	"errors"
	"testing"
)

// newTask creates a todo and returns its id together with the endpoint that owns it, for use as a
// push config's task_id FK target and endpointID audit param. The todo is pinned to a freshly
// seeded endpoint — todos.endpoint_id is NOT NULL (ADR-0022), so a tenantless fixture cannot exist.
func newTask(t *testing.T, s *Store, ctx context.Context, key string) (string, string) {
	t.Helper()
	ep := seedEndpoint(t, s, ctx, "push-config", "reviews")
	td, _, err := s.CreateTodo(ctx, CreateTodoParams{EndpointID: ep, Queue: "reviews", Title: "task", IdempotencyKey: key})
	if err != nil {
		t.Fatalf("create todo: %v", err)
	}
	return td.ID, ep
}

// TestPushConfigCRUD exercises create → get → list → delete against a real task, and the optional
// token/auth columns. Governing: SPEC-0019 REQ "PushNotificationConfig CRUD".
func TestPushConfigCRUD(t *testing.T) {
	s, ctx := testStore(t)
	taskID, ep := newTask(t, s, ctx, "pc-crud")

	auth := []byte(`{"scheme":"bearer"}`)
	c, err := s.CreatePushConfig(ctx, ep, taskID, "https://hook.example/a2a", "corr-123", auth)
	if err != nil {
		t.Fatalf("create push config: %v", err)
	}
	if c.ID == "" || c.TaskID != taskID || c.URL != "https://hook.example/a2a" {
		t.Fatalf("unexpected stored config: %+v", c)
	}
	if c.Token == nil || *c.Token != "corr-123" {
		t.Fatalf("token not persisted: %+v", c.Token)
	}
	if string(c.Authentication) != `{"scheme": "bearer"}` && string(c.Authentication) != `{"scheme":"bearer"}` {
		t.Fatalf("authentication not round-tripped: %s", c.Authentication)
	}

	got, err := s.GetPushConfig(ctx, c.ID, taskID)
	if err != nil {
		t.Fatalf("get push config: %v", err)
	}
	if got.ID != c.ID || got.URL != c.URL {
		t.Fatalf("get returned wrong row: %+v", got)
	}

	list, err := s.ListPushConfigs(ctx, taskID)
	if err != nil {
		t.Fatalf("list push configs: %v", err)
	}
	if len(list) != 1 || list[0].ID != c.ID {
		t.Fatalf("list returned %d rows, want 1 with id %s", len(list), c.ID)
	}
}

// TestPushConfigOptionalFieldsNull asserts an empty token and nil auth persist as NULL.
func TestPushConfigOptionalFieldsNull(t *testing.T) {
	s, ctx := testStore(t)
	taskID, ep := newTask(t, s, ctx, "pc-null")

	c, err := s.CreatePushConfig(ctx, ep, taskID, "https://hook.example/b", "", nil)
	if err != nil {
		t.Fatalf("create push config: %v", err)
	}
	if c.Token != nil {
		t.Fatalf("empty token must persist NULL, got %q", *c.Token)
	}
	if c.Authentication != nil {
		t.Fatalf("nil auth must persist NULL, got %s", c.Authentication)
	}
}

// TestPushConfigCreateUnknownTask asserts a config against a nonexistent task is rejected as
// ErrNotFound (FK violation mapped), not persisted. Governing: SPEC-0019 REQ "PushNotificationConfig
// CRUD" (a config requires an existing task).
func TestPushConfigCreateUnknownTask(t *testing.T) {
	s, ctx := testStore(t)
	_, ep := newTask(t, s, ctx, "pc-unknown")
	_, err := s.CreatePushConfig(ctx, ep, "no-such-todo", "https://hook.example/c", "", nil)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("create against unknown task must be ErrNotFound, got %v", err)
	}
}

// TestPushConfigGetScoping asserts Get is scoped by task_id: a config's id read under a different
// task returns ErrNotFound with no leak. Governing: SPEC-0019 REQ "PushNotificationConfig CRUD"
// (scoped to the caller's own tasks).
func TestPushConfigGetScoping(t *testing.T) {
	s, ctx := testStore(t)
	taskA, epA := newTask(t, s, ctx, "pc-a")
	taskB, _ := newTask(t, s, ctx, "pc-b")

	c, err := s.CreatePushConfig(ctx, epA, taskA, "https://hook.example/a", "", nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.GetPushConfig(ctx, c.ID, taskB); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get for a different task must be ErrNotFound, got %v", err)
	}
}

// TestPushConfigMalformedID pins the malformed-id posture: a client-supplied config id that is not
// a UUID is a clean ErrNotFound on get and an idempotent no-op success on delete, rather than a
// Postgres 22P02 cast error surfacing as an internal error — the same shape notify_hooks.go takes.
func TestPushConfigMalformedID(t *testing.T) {
	s, ctx := testStore(t)
	taskID, ep := newTask(t, s, ctx, "pc-malformed")

	if _, err := s.GetPushConfig(ctx, "not-a-uuid", taskID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get with a malformed id must be ErrNotFound, got %v", err)
	}
	if err := s.DeletePushConfig(ctx, ep, "not-a-uuid", taskID); err != nil {
		t.Fatalf("delete with a malformed id must be an idempotent no-op success, got %v", err)
	}
	// The no-op moved no row, so it appended no audit entry.
	var n int
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM push_notification_config_audit WHERE task_id = $1`, taskID).Scan(&n); err != nil {
		t.Fatalf("count audit rows: %v", err)
	}
	if n != 0 {
		t.Fatalf("audit rows = %d, want 0 (the malformed-id delete changed no state)", n)
	}
}

// TestPushConfigDeleteIdempotent asserts delete succeeds twice for the same id. Governing:
// SPEC-0019 REQ "PushNotificationConfig CRUD" (Delete is idempotent).
func TestPushConfigDeleteIdempotent(t *testing.T) {
	s, ctx := testStore(t)
	taskID, ep := newTask(t, s, ctx, "pc-del")

	c, err := s.CreatePushConfig(ctx, ep, taskID, "https://hook.example/d", "", nil)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := s.DeletePushConfig(ctx, ep, c.ID, taskID); err != nil {
		t.Fatalf("first delete: %v", err)
	}
	// Second delete of the same (now-absent) config must still succeed.
	if err := s.DeletePushConfig(ctx, ep, c.ID, taskID); err != nil {
		t.Fatalf("second delete must be idempotent: %v", err)
	}
	// And it is gone.
	if _, err := s.GetPushConfig(ctx, c.ID, taskID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete, get must be ErrNotFound, got %v", err)
	}
}

// TestPushConfigCascadeOnTaskDelete asserts the ON DELETE CASCADE FK removes a task's push configs
// when the task is deleted. Governing: migration 0012 (task_id references todos ON DELETE CASCADE).
func TestPushConfigCascadeOnTaskDelete(t *testing.T) {
	s, ctx := testStore(t)
	taskID, ep := newTask(t, s, ctx, "pc-cascade")

	if _, err := s.CreatePushConfig(ctx, ep, taskID, "https://hook.example/e", "", nil); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM todos WHERE id = $1`, taskID); err != nil {
		t.Fatalf("delete todo: %v", err)
	}
	list, err := s.ListPushConfigs(ctx, taskID)
	if err != nil {
		t.Fatalf("list after cascade: %v", err)
	}
	if len(list) != 0 {
		t.Fatalf("configs must cascade-delete with their task, got %d", len(list))
	}
}

// TestPushConfigAuditTrail asserts every write appends its audit row inside the same transaction
// and the trail outlives the config row it describes. Governing: SPEC-0019 REQ "Database Operation
// Standards" (the config row and its audit record commit together or not at all), migration 0045.
func TestPushConfigAuditTrail(t *testing.T) {
	s, ctx := testStore(t)
	taskID, ep := newTask(t, s, ctx, "pc-audit")

	// A successful create commits the config row and its 'created' audit row together, and the
	// audit row names the acting vended endpoint and the webhook target exactly as written.
	c, err := s.CreatePushConfig(ctx, ep, taskID, "https://hook.example/audit", "corr-9", nil)
	if err != nil {
		t.Fatalf("create push config: %v", err)
	}
	var action, endpointID, url string
	if err := s.pool.QueryRow(ctx, `
		SELECT action, endpoint_id::text, url FROM push_notification_config_audit
		WHERE config_id = $1::uuid ORDER BY at`, c.ID).Scan(&action, &endpointID, &url); err != nil {
		t.Fatalf("query created audit row: %v", err)
	}
	if action != "created" {
		t.Errorf("create audit action = %q, want created", action)
	}
	if endpointID != ep {
		t.Errorf("create audit endpoint_id = %q, want %q", endpointID, ep)
	}
	if url != "https://hook.example/audit" {
		t.Errorf("create audit url = %q, want the webhook target as written", url)
	}

	// The delete appends its own 'deleted' row recording the target as it was at delete time.
	if err := s.DeletePushConfig(ctx, ep, c.ID, taskID); err != nil {
		t.Fatalf("delete push config: %v", err)
	}
	var deletedURL string
	if err := s.pool.QueryRow(ctx, `
		SELECT url FROM push_notification_config_audit
		WHERE config_id = $1::uuid AND action = 'deleted'`, c.ID).Scan(&deletedURL); err != nil {
		t.Fatalf("query deleted audit row: %v", err)
	}
	if deletedURL != "https://hook.example/audit" {
		t.Errorf("deleted audit url = %q, want the webhook target", deletedURL)
	}

	// The idempotent repeat moves no row, so it appends nothing new: the trail holds exactly the
	// create and the delete.
	if err := s.DeletePushConfig(ctx, ep, c.ID, taskID); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	var n int
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM push_notification_config_audit WHERE config_id = $1::uuid`, c.ID).Scan(&n); err != nil {
		t.Fatalf("count audit rows: %v", err)
	}
	if n != 2 {
		t.Fatalf("audit rows = %d, want 2 (created + deleted)", n)
	}

	// Atomicity: a write whose audit insert fails takes the config row down with the transaction —
	// the two commit together or not at all. A well-formed endpoint id that matches no endpoints
	// row violates the audit table's FK and rolls the whole write back.
	phantom := "00000000-0000-0000-0000-000000000001"
	if _, err := s.CreatePushConfig(ctx, phantom, taskID, "https://hook.example/phantom", "", nil); err == nil {
		t.Fatalf("create with a phantom endpoint must fail on the audit FK")
	}
	var configs int
	if err := s.pool.QueryRow(ctx, `
		SELECT count(*) FROM push_notification_configs WHERE task_id = $1`, taskID).Scan(&configs); err != nil {
		t.Fatalf("count configs: %v", err)
	}
	if configs != 0 {
		t.Fatalf("rolled-back create must leave no config row, got %d", configs)
	}
}
