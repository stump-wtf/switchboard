package db

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestRelayTaskIDCapMigration runs 0042_relay_task_id_cap on a database that already ran 0039 in
// its first form, the 1024-byte cap (issue #650): the CHECK is tightened to 256 without touching
// a row, a stored id within the cap stays, and the constraint keeps its name so the reaper's and
// the callback's writes are unaffected.
func TestRelayTaskIDCapMigration(t *testing.T) {
	pool, ctx := migrateTestPool(t)
	if err := applyMigrations(ctx, pool, migrationsBefore(t, "0039"), "migrations"); err != nil {
		t.Fatalf("migrate to before 0039: %v", err)
	}
	var ep string
	if err := pool.QueryRow(ctx, `WITH h AS (INSERT INTO humans (oidc_subject) VALUES ('relay-cap-mig') RETURNING id),
		a AS (INSERT INTO agents (owner_human_id, name) SELECT id, 'cap-bot' FROM h RETURNING id)
		INSERT INTO endpoints (agent_id, slug, credential_hash, credential_prefix) SELECT id, 'cap-old', 'h', 'p' FROM a RETURNING id::text`).Scan(&ep); err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO todos (id, endpoint_id, queue, source, kind, title)
		VALUES ('td_cap_old', $1, 'inbox', 'gitea', 'issue', 't')`, ep); err != nil {
		t.Fatalf("todo: %v", err)
	}
	// The first form of 0039, as a database migrated before its correction holds it.
	if _, err := pool.Exec(ctx, `ALTER TABLE todos
		ADD COLUMN a2a_task_id text, ADD COLUMN relay_token_hash text,
		ADD CONSTRAINT todos_a2a_task_id_check CHECK (octet_length(a2a_task_id) <= 1024);
		INSERT INTO schema_migrations (version) VALUES ('0039_relay_state.sql')`); err != nil {
		t.Fatalf("seed the old 0039: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE todos SET a2a_task_id = repeat('a', 300) WHERE id = 'td_cap_old'`); err != nil {
		t.Fatalf("a 300-byte id under the old cap: %v", err)
	}
	// Bring the column within the cap the way the sender always wrote it, then run 0040 to 0042.
	if _, err := pool.Exec(ctx, `UPDATE todos SET a2a_task_id = repeat('a', 200) WHERE id = 'td_cap_old'`); err != nil {
		t.Fatalf("reset the id: %v", err)
	}

	if err := applyMigrations(ctx, pool, migrationsFS, "migrations"); err != nil {
		t.Fatalf("apply the rest: %v", err)
	}
	if !recorded(t, pool, ctx, "0042_relay_task_id_cap.sql") {
		t.Fatal("0042_relay_task_id_cap.sql did not apply")
	}
	var got string
	if err := pool.QueryRow(ctx, `SELECT a2a_task_id FROM todos WHERE id = 'td_cap_old'`).Scan(&got); err != nil || len(got) != 200 {
		t.Fatalf("the stored id = %d bytes (%v), want the 200 it was written with", len(got), err)
	}
	_, err := pool.Exec(ctx, `UPDATE todos SET a2a_task_id = repeat('a', 257) WHERE id = 'td_cap_old'`)
	var pgErr *pgconn.PgError
	if err == nil || !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "todos_a2a_task_id_check" {
		t.Fatalf("a 257-byte id passed the CHECK a corrected database enforces: %v", err)
	}
	if err := applyMigrations(ctx, pool, migrationsFS, "migrations"); err != nil {
		t.Fatalf("re-apply must be idempotent: %v", err)
	}
}
