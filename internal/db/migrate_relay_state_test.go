package db

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestRelayStateMigration runs 0039_relay_state against todos minted before it existed (issue
// #648, SPEC-0040 REQ-2): both columns appear NULL with no backfill, they take values, the token
// hash is unique while NULLs coexist, and a second run changes nothing.
func TestRelayStateMigration(t *testing.T) {
	pool, ctx := migrateTestPool(t)
	if err := applyMigrations(ctx, pool, migrationsBefore(t, "0039"), "migrations"); err != nil {
		t.Fatalf("migrate to before 0039: %v", err)
	}
	var human, agent, ep string
	if err := pool.QueryRow(ctx, `INSERT INTO humans (oidc_subject) VALUES ('relay-state-mig') RETURNING id::text`).Scan(&human); err != nil {
		t.Fatalf("human: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO agents (owner_human_id, name) VALUES ($1, 'relay-bot') RETURNING id::text`, human).Scan(&agent); err != nil {
		t.Fatalf("agent: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO endpoints (agent_id, slug, credential_hash, credential_prefix)
		VALUES ($1, 'relay-old', 'h', 'p') RETURNING id::text`, agent).Scan(&ep); err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO todos (id, endpoint_id, queue, source, kind, title)
		VALUES ('td_relay_old', $1, 'inbox', 'gitea', 'issue', 't')`, ep); err != nil {
		t.Fatalf("todo: %v", err)
	}

	if err := applyMigrations(ctx, pool, migrationsFS, "migrations"); err != nil {
		t.Fatalf("apply 0039 and later: %v", err)
	}
	if !recorded(t, pool, ctx, "0039_relay_state.sql") {
		t.Fatal("0039_relay_state.sql did not apply")
	}
	var task *string
	var hash *string
	read := func(id string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT a2a_task_id, relay_token_hash FROM todos WHERE id = $1`, id).Scan(&task, &hash); err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
	}
	read("td_relay_old")
	if task != nil || hash != nil {
		t.Fatalf("a pre-existing todo was backfilled: task %v hash %v", *task, *hash)
	}
	for _, id := range []string{"td_relay_a", "td_relay_b"} {
		if _, err := pool.Exec(ctx, `INSERT INTO todos (id, endpoint_id, queue, source, kind, title)
			VALUES ($1, $2, 'inbox', 'gitea', 'issue', 't')`, id, ep); err != nil {
			t.Fatalf("todo %s: %v", id, err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE todos SET a2a_task_id = 'task-1', relay_token_hash = 'hash-a' WHERE id = 'td_relay_a'`); err != nil {
		t.Fatalf("set relay state: %v", err)
	}
	read("td_relay_a")
	if task == nil || hash == nil || *task != "task-1" || *hash != "hash-a" {
		t.Fatal("relay state did not read back")
	}
	read("td_relay_b")
	if task != nil || hash != nil {
		t.Fatal("a never-relayed todo carries relay state")
	}
	_, err := pool.Exec(ctx, `UPDATE todos SET relay_token_hash = 'hash-a' WHERE id = 'td_relay_b'`)
	var pgErr *pgconn.PgError
	if err == nil || !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("a second todo took the same token hash: %v", err)
	}
	_, err = pool.Exec(ctx, `UPDATE todos SET a2a_task_id = repeat('a', 1025) WHERE id = 'td_relay_a'`)
	if err == nil || !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "todos_a2a_task_id_check" {
		t.Fatalf("an oversize task id passed the CHECK: %v", err)
	}
	if err := applyMigrations(ctx, pool, migrationsFS, "migrations"); err != nil {
		t.Fatalf("re-apply must be idempotent: %v", err)
	}
	read("td_relay_a")
	if task == nil || *task != "task-1" {
		t.Fatal("a re-apply disturbed the relay state")
	}
}
