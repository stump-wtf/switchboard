package db

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestEndpointPresenceMigration runs 0041_endpoint_presence against a database that already holds
// an endpoint (issue #463, SPEC-0022 REQ-1 "Presence Model"): the eight columns appear, the
// endpoint that predates them reads back as `in` with no shift and no override, the two
// enumerations enforce their CHECKs, and a second run changes nothing.
func TestEndpointPresenceMigration(t *testing.T) {
	pool, ctx := migrateTestPool(t)
	if err := applyMigrations(ctx, pool, migrationsBefore(t, "0041"), "migrations"); err != nil {
		t.Fatalf("migrate to before 0041: %v", err)
	}
	var human, agent, ep string
	if err := pool.QueryRow(ctx, `INSERT INTO humans (oidc_subject) VALUES ('presence-mig') RETURNING id::text`).Scan(&human); err != nil {
		t.Fatalf("human: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO agents (owner_human_id, name) VALUES ($1, 'presence-bot') RETURNING id::text`, human).Scan(&agent); err != nil {
		t.Fatalf("agent: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO endpoints (agent_id, slug, credential_hash, credential_prefix)
		VALUES ($1, 'presence-old', 'h', 'p') RETURNING id::text`, agent).Scan(&ep); err != nil {
		t.Fatalf("endpoint: %v", err)
	}

	if err := applyMigrations(ctx, pool, migrationsFS, "migrations"); err != nil {
		t.Fatalf("apply 0041 and later: %v", err)
	}
	if !recorded(t, pool, ctx, "0041_endpoint_presence.sql") {
		t.Fatal("0041_endpoint_presence.sql did not apply")
	}

	// An endpoint from before the migration is in, by default, with nothing set.
	var shift, override, until, setAt, by, changedAt, changedBy *string
	var seen string
	if err := pool.QueryRow(ctx, `SELECT shift, presence_override, override_until::text, override_set_at::text, override_by,
		presence_seen, presence_changed_at::text, presence_changed_by FROM endpoints WHERE id = $1`, ep).
		Scan(&shift, &override, &until, &setAt, &by, &seen, &changedAt, &changedBy); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if shift != nil || override != nil || until != nil || setAt != nil || by != nil || changedAt != nil || changedBy != nil {
		t.Fatalf("a pre-existing endpoint gained presence state: %v %v %v %v %v %v %v", shift, override, until, setAt, by, changedAt, changedBy)
	}
	if seen != "in" {
		t.Fatalf("presence_seen = %q, want in", seen)
	}

	// A new endpoint gets the same default without naming the column.
	var fresh string
	if err := pool.QueryRow(ctx, `INSERT INTO endpoints (agent_id, slug, credential_hash, credential_prefix)
		VALUES ($1, 'presence-new', 'h2', 'p') RETURNING presence_seen`, agent).Scan(&fresh); err != nil {
		t.Fatalf("insert new endpoint: %v", err)
	}
	if fresh != "in" {
		t.Fatalf("a new endpoint's presence_seen = %q, want in", fresh)
	}

	// The stored shape round-trips: a shift, an operator override with its anchor, and the
	// effective presence last acted upon.
	if _, err := pool.Exec(ctx, `UPDATE endpoints SET shift = 'TZ=America/Los_Angeles Mon-Fri 09:00-13:00',
		presence_override = 'out', override_set_at = now(), override_by = 'operator:h1',
		presence_seen = 'out', presence_changed_at = now(), presence_changed_by = 'operator:h1'
		WHERE id = $1`, ep); err != nil {
		t.Fatalf("write presence: %v", err)
	}
	for name, stmt := range map[string]string{
		"an unknown override":    `UPDATE endpoints SET presence_override = 'away' WHERE id = $1`,
		"an unknown seen value":  `UPDATE endpoints SET presence_seen = 'away' WHERE id = $1`,
		"a NULL presence_seen":   `UPDATE endpoints SET presence_seen = NULL WHERE id = $1`,
		"a NULL override is not": `UPDATE endpoints SET presence_override = NULL WHERE id = $1`,
	} {
		_, err := pool.Exec(ctx, stmt, ep)
		var pgErr *pgconn.PgError
		switch name {
		case "a NULL override is not":
			if err != nil {
				t.Fatalf("clearing an override failed: %v", err)
			}
		default:
			if err == nil || !errors.As(err, &pgErr) || pgErr.Code != "23514" && pgErr.Code != "23502" {
				t.Fatalf("%s passed its constraint: %v", name, err)
			}
		}
	}
	if err := applyMigrations(ctx, pool, migrationsFS, "migrations"); err != nil {
		t.Fatalf("re-apply must be idempotent: %v", err)
	}
}
