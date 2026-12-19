package db

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestRelayFramesMigration runs 0040_relay_frames against a database that already holds todos
// (issue #649, SPEC-0040 REQ-3, REQ-10): the audit table appears with no backfill, takes a frame
// row, enforces its kind and outcome sets, dies with its todo, and a second run changes nothing.
func TestRelayFramesMigration(t *testing.T) {
	pool, ctx := migrateTestPool(t)
	if err := applyMigrations(ctx, pool, migrationsBefore(t, "0040"), "migrations"); err != nil {
		t.Fatalf("migrate to before 0040: %v", err)
	}
	var human, agent, ep string
	if err := pool.QueryRow(ctx, `INSERT INTO humans (oidc_subject) VALUES ('relay-frames-mig') RETURNING id::text`).Scan(&human); err != nil {
		t.Fatalf("human: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO agents (owner_human_id, name) VALUES ($1, 'frames-bot') RETURNING id::text`, human).Scan(&agent); err != nil {
		t.Fatalf("agent: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO endpoints (agent_id, slug, credential_hash, credential_prefix)
		VALUES ($1, 'frames-old', 'h', 'p') RETURNING id::text`, agent).Scan(&ep); err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	for _, id := range []string{"td_frames_old", "td_frames_new"} {
		if _, err := pool.Exec(ctx, `INSERT INTO todos (id, endpoint_id, queue, source, kind, title)
			VALUES ($1, $2, 'inbox', 'gitea', 'issue', 't')`, id, ep); err != nil {
			t.Fatalf("todo %s: %v", id, err)
		}
	}

	if err := applyMigrations(ctx, pool, migrationsFS, "migrations"); err != nil {
		t.Fatalf("apply 0040 and later: %v", err)
	}
	if !recorded(t, pool, ctx, "0040_relay_frames.sql") {
		t.Fatal("0040_relay_frames.sql did not apply")
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM todo_relay_frames`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("frames after migrate = %d (%v), want none: nothing is backfilled", n, err)
	}
	insert := `INSERT INTO todo_relay_frames (todo_id, endpoint_id, kind, state, outcome, state_before, state_after)
		VALUES ($1, $2, $3, 'completed', $4, 'claimed', 'done')`
	if _, err := pool.Exec(ctx, insert, "td_frames_new", ep, "task", "applied"); err != nil {
		t.Fatalf("insert a frame: %v", err)
	}
	for name, args := range map[string][]any{
		"an unknown kind":    {"td_frames_new", ep, "message", "applied"},
		"an unknown outcome": {"td_frames_new", ep, "task", "maybe"},
	} {
		_, err := pool.Exec(ctx, insert, args...)
		var pgErr *pgconn.PgError
		if err == nil || !errors.As(err, &pgErr) || pgErr.Code != "23514" {
			t.Fatalf("%s passed a CHECK: %v", name, err)
		}
	}
	if _, err := pool.Exec(ctx, `DELETE FROM todos WHERE id = 'td_frames_new'`); err != nil {
		t.Fatalf("delete the todo: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM todo_relay_frames`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("frames after their todo died = %d (%v), want none: they cascade", n, err)
	}
	if err := applyMigrations(ctx, pool, migrationsFS, "migrations"); err != nil {
		t.Fatalf("re-apply must be idempotent: %v", err)
	}
}
