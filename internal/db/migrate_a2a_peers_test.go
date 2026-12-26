package db

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/stump-wtf/switchboard/internal/store"
)

// TestA2APeersMigration runs 0038_a2a_peers against an instance that already holds endpoints vended
// before the marker existed: the column appears, every pre-existing row reads `mcp` without a
// backfill and still rings the Channels doorbell instead of the relay, a fresh endpoint defaults to
// `mcp`, an `a2a` value is accepted, and the named CHECK
// refuses anything else while NOT NULL refuses an absent marker. Applying the chain a second time
// must change nothing.
//
// Governing: stump.wtf/switchboard#642, SPEC-0039 REQ "Transport Marker", ADR-0059, ADR-0002.
func TestA2APeersMigration(t *testing.T) {
	pool, ctx := migrateTestPool(t)
	if err := applyMigrations(ctx, pool, migrationsBefore(t, "0038"), "migrations"); err != nil {
		t.Fatalf("migrate to before 0038: %v", err)
	}

	var human, agent, ep string
	if err := pool.QueryRow(ctx, `INSERT INTO humans (oidc_subject) VALUES ('a2a-peers-mig') RETURNING id::text`).Scan(&human); err != nil {
		t.Fatalf("human: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO agents (owner_human_id, name) VALUES ($1, 'pre-a2a-bot') RETURNING id::text`, human).Scan(&agent); err != nil {
		t.Fatalf("agent: %v", err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO endpoints (agent_id, slug, credential_hash, credential_prefix)
		VALUES ($1, 'a2a-old', 'h', 'p') RETURNING id::text`, agent).Scan(&ep); err != nil {
		t.Fatalf("endpoint: %v", err)
	}

	if err := applyMigrations(ctx, pool, migrationsFS, "migrations"); err != nil {
		t.Fatalf("apply 0038 and later: %v", err)
	}
	if !recorded(t, pool, ctx, "0038_a2a_peers.sql") {
		t.Fatal("0038_a2a_peers.sql did not apply")
	}

	// An endpoint vended before the marker reads mcp — the default covers it, nothing was backfilled.
	var transport string
	if err := pool.QueryRow(ctx, `SELECT transport FROM endpoints WHERE id = $1`, ep).Scan(&transport); err != nil {
		t.Fatalf("read transport of the pre-existing endpoint: %v", err)
	}
	if transport != "mcp" {
		t.Fatalf("pre-existing endpoint transport = %q, want mcp", transport)
	}

	// The same row that predates the migration keeps its original wake path: a verified todo rings
	// the Channels doorbell, and the relay does not recognize an mcp endpoint as one of its peers.
	st := store.New(pool)
	var rings atomic.Int64
	st.SetTodoDoorbellHook(func(store.Todo) { rings.Add(1) })
	defer st.SetTodoDoorbellHook(nil)
	_, td, created, err := st.CreateEventTodo(ctx, store.EventInput{
		Source: "gitea", Family: "webhook", EventType: "issues", ExternalID: "pre-marker-1",
		TrustMode: "signed", Verified: true, Payload: []byte(`{"action":"opened"}`),
	}, store.CreateTodoParams{
		EndpointID: ep, Queue: "q", Source: "gitea", Kind: "webhook", Title: "pre-marker endpoint",
		Payload: []byte(`{"action":"opened"}`), IdempotencyKey: "pre-marker-1",
	})
	if err != nil || !created {
		t.Fatalf("create todo on pre-existing endpoint: created=%v err=%v", created, err)
	}
	if td.EndpointID != ep || rings.Load() != 1 {
		t.Fatalf("pre-existing endpoint wake: endpoint=%q rings=%d, want %q and one doorbell", td.EndpointID, rings.Load(), ep)
	}
	if _, err := st.RelayPeer(ctx, ep); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("relay peer for pre-existing endpoint: err=%v, want ErrNotFound", err)
	}

	// A fresh endpoint with no explicit transport gets the default too.
	var fresh string
	if err := pool.QueryRow(ctx, `INSERT INTO endpoints (agent_id, slug, credential_hash, credential_prefix)
		VALUES ($1, 'a2a-new', 'h2', 'p') RETURNING id::text`, agent).Scan(&fresh); err != nil {
		t.Fatalf("insert fresh endpoint: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT transport FROM endpoints WHERE id = $1`, fresh).Scan(&transport); err != nil {
		t.Fatalf("read transport of the fresh endpoint: %v", err)
	}
	if transport != "mcp" {
		t.Fatalf("fresh endpoint transport = %q, want the mcp default", transport)
	}

	// The a2a marker is storable — registration (#643) will set it in the vend transaction.
	if _, err := pool.Exec(ctx, `UPDATE endpoints SET transport = 'a2a' WHERE id = $1`, fresh); err != nil {
		t.Fatalf("setting the a2a marker was refused: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT transport FROM endpoints WHERE id = $1`, fresh).Scan(&transport); err != nil {
		t.Fatalf("read back the a2a marker: %v", err)
	}
	if transport != "a2a" {
		t.Fatalf("a2a marker read back as %q", transport)
	}

	// Anything outside the two wake paths is refused by the named CHECK, and a missing marker by
	// NOT NULL — the marker can never be unknown or absent.
	_, err = pool.Exec(ctx, `UPDATE endpoints SET transport = 'grpc' WHERE id = $1`, fresh)
	var pgErr *pgconn.PgError
	if err == nil || !errors.As(err, &pgErr) || pgErr.Code != "23514" || !strings.Contains(pgErr.ConstraintName, "endpoints_transport_check") {
		t.Fatalf("an unknown transport must be refused by endpoints_transport_check (23514), got %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO endpoints (agent_id, slug, credential_hash, credential_prefix, transport)
		VALUES ($1, 'a2a-null', 'h3', 'p', NULL)`, agent); err == nil {
		t.Fatal("a NULL transport passed the NOT NULL constraint")
	}

	// The migration applies once and a second run is a clean no-op (SPEC-0004).
	if err := applyMigrations(ctx, pool, migrationsFS, "migrations"); err != nil {
		t.Fatalf("re-apply must be idempotent: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT transport FROM endpoints WHERE id = $1`, ep).Scan(&transport); err != nil {
		t.Fatalf("re-read pre-existing endpoint: %v", err)
	}
	if transport != "mcp" {
		t.Fatalf("re-apply changed the pre-existing endpoint's transport to %q", transport)
	}
}
