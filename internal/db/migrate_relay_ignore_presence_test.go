package db

import "testing"

// TestRelayIgnorePresenceMigration runs 0044_relay_ignore_presence against a database that already
// holds an endpoint (issue #651, SPEC-0040 REQ-6): the column appears, an endpoint that predates
// it reads back false, a new endpoint gets the same default, the value round-trips, and a second
// run changes nothing.
func TestRelayIgnorePresenceMigration(t *testing.T) {
	pool, ctx := migrateTestPool(t)
	if err := applyMigrations(ctx, pool, migrationsBefore(t, "0044"), "migrations"); err != nil {
		t.Fatalf("migrate to before 0044: %v", err)
	}
	var human, agent, ep string
	if err := pool.QueryRow(ctx, `INSERT INTO humans (oidc_subject) VALUES ('relay-ignore-mig') RETURNING id::text`).Scan(&human); err != nil {
		t.Fatalf("human: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO agents (owner_human_id, name) VALUES ($1, 'relay-ignore-bot') RETURNING id::text`, human).Scan(&agent); err != nil {
		t.Fatalf("agent: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO endpoints (agent_id, slug, credential_hash, credential_prefix)
		VALUES ($1, 'relay-ignore-old', 'h', 'p') RETURNING id::text`, agent).Scan(&ep); err != nil {
		t.Fatalf("endpoint: %v", err)
	}

	if err := applyMigrations(ctx, pool, migrationsFS, "migrations"); err != nil {
		t.Fatalf("apply 0044 and later: %v", err)
	}
	if !recorded(t, pool, ctx, "0044_relay_ignore_presence.sql") {
		t.Fatal("0044_relay_ignore_presence.sql did not apply")
	}
	var old bool
	if err := pool.QueryRow(ctx, `SELECT ignore_presence FROM endpoints WHERE id = $1`, ep).Scan(&old); err != nil || old {
		t.Fatalf("a pre-existing endpoint's ignore_presence = %v, %v; want false", old, err)
	}
	var fresh bool
	if err := pool.QueryRow(ctx, `INSERT INTO endpoints (agent_id, slug, credential_hash, credential_prefix)
		VALUES ($1, 'relay-ignore-new', 'h2', 'p') RETURNING ignore_presence`, agent).Scan(&fresh); err != nil || fresh {
		t.Fatalf("a new endpoint's ignore_presence = %v, %v; want false", fresh, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE endpoints SET ignore_presence = true WHERE id = $1`, ep); err != nil {
		t.Fatalf("set: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT ignore_presence FROM endpoints WHERE id = $1`, ep).Scan(&old); err != nil || !old {
		t.Fatalf("ignore_presence after set = %v, %v; want true", old, err)
	}
	if err := applyMigrations(ctx, pool, migrationsFS, "migrations"); err != nil {
		t.Fatalf("re-apply must be idempotent: %v", err)
	}
}
