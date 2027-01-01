package db

import (
	"errors"
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/jackc/pgx/v5/pgconn"
)

// TestHumanIssuerBackfill runs 0047_human_issuer against rows shaped like a long-lived instance's:
// an OIDC human with provenance sessions, GitHub humans (one with a session recorded as
// `https://github.com/`, one without), the dev login human, a human whose only session predates
// provenance (0020), a friend-intake requester (never a session), and a human whose sessions name
// two issuers. It asserts the key split, the backfill from sessions.issuer, that a subject the old
// globally-unique key held at two providers now sits at two issuers, that the new key is enforced,
// and that applying the file a second time changes nothing.
//
// Governing: ADR-0038, SPEC-0033 REQ "Closing the Audited Surfaces", scenario "Same subject at two
// issuers" (F15); REQ "Operator and User Profiles" (`github.com|42` is the operator form).
func TestHumanIssuerBackfill(t *testing.T) {
	pool, ctx := migrateTestPool(t)
	if err := applyMigrations(ctx, pool, migrationsBefore(t, "0047_human_issuer.sql"), "migrations"); err != nil {
		t.Fatalf("migrate to 0046: %v", err)
	}

	human := func(subject string) string {
		t.Helper()
		var id string
		if err := pool.QueryRow(ctx, `INSERT INTO humans (oidc_subject) VALUES ($1) RETURNING id::text`, subject).Scan(&id); err != nil {
			t.Fatalf("human %q: %v", subject, err)
		}
		return id
	}
	session := func(humanID, hash string, createdAt int, issuer *string, sub string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `
			INSERT INTO sessions (token_hash, human_id, created_at, expires_at, issuer, provider_sub)
			VALUES ($1, $2, now() - make_interval(mins => $3), now() + interval '1 hour', $4, NULLIF($5, ''))`,
			hash, humanID, createdAt, issuer, sub); err != nil {
			t.Fatalf("session %s: %v", hash, err)
		}
	}
	str := func(s string) *string { return &s }

	oidc := str("https://id.example.com")
	alice := human("alice-sub") // signed in before provenance existed and again after
	session(alice, "alice-old", 90, nil, "")
	session(alice, "alice-new", 10, oidc, "alice-sub")
	octocat := human("github.com|42")
	session(octocat, "octocat", 10, str("https://github.com/"), "42")
	lonely := human("github.com|7") // logged out since: no session at all
	dev := human("dev|local")
	legacy := human("old-sub") // only ever signed in before provenance existed
	session(legacy, "legacy", 90, nil, "")
	requester := human("requester") // arrived by friend intake: never a session
	moved := human("bob-sub")       // the configured issuer changed under this human
	session(moved, "bob-old", 50, str("https://old.example.net/"), "bob-sub")
	session(moved, "bob-new", 5, oidc, "bob-sub")
	digits := human("42") // an OIDC sub equal to the GitHub account id above
	slashless := human("github.com|99")
	session(slashless, "slashless", 5, str("https://github.com"), "99")

	if err := applyMigrations(ctx, pool, migrationsFS, "migrations"); err != nil {
		t.Fatalf("apply 0047 and later: %v", err)
	}
	if !recorded(t, pool, ctx, "0047_human_issuer.sql") {
		t.Fatal("0047_human_issuer.sql should be recorded")
	}

	// The key: (issuer, subject) per human. A human the data cannot attribute stays empty rather
	// than guessed: no login reaches it (docs/guides/15-upgrading.md).
	want := map[string][2]string{
		alice:     {"https://id.example.com", "alice-sub"},
		octocat:   {"github.com", "42"},
		lonely:    {"github.com", "7"},
		dev:       {"dev", "local"},
		legacy:    {"", "old-sub"},
		requester: {"", "requester"},
		moved:     {"https://id.example.com", "bob-sub"},
		digits:    {"", "42"},
		slashless: {"github.com", "99"},
	}
	rows, err := pool.Query(ctx, `SELECT id::text, issuer, oidc_subject FROM humans`)
	if err != nil {
		t.Fatalf("read humans: %v", err)
	}
	var seen int
	for rows.Next() {
		var id, issuer, subject string
		if err := rows.Scan(&id, &issuer, &subject); err != nil {
			t.Fatalf("scan human: %v", err)
		}
		seen++
		if got, want := [2]string{issuer, subject}, want[id]; got != want {
			t.Errorf("human %s keyed (%q, %q), want (%q, %q)", id, got[0], got[1], want[0], want[1])
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("humans: %v", err)
	}
	if seen != len(want) {
		t.Fatalf("read %d humans, want %d", seen, len(want))
	}
	// The OIDC `42` and the GitHub account 42 are the same subject at two issuers — two humans
	// under the new key, and two humans already under the old one (the old key could only tell
	// them apart by GitHub's namespaced spelling, which is what this migration turns into the
	// issuer). The F15 case itself, a second issuer presenting an existing human's sub, is proven
	// against the key below and in internal/store's TestHumanKeyedOnIssuerAndSubject.
	if alice == octocat || octocat == digits {
		t.Fatal("distinct humans collapsed")
	}

	// GitHub session provenance is written the way the operator format spells it; nothing else
	// about any session changed, and a pre-provenance session stays unattributed (NULL).
	sessIssuer := func(hash string) *string {
		t.Helper()
		var issuer *string
		if err := pool.QueryRow(ctx, `SELECT issuer FROM sessions WHERE token_hash = $1`, hash).Scan(&issuer); err != nil {
			t.Fatalf("session %s: %v", hash, err)
		}
		return issuer
	}
	for hash, want := range map[string]*string{
		"octocat":   str("github.com"),
		"slashless": str("github.com"),
		"alice-new": oidc,
		"bob-old":   str("https://old.example.net/"),
		"alice-old": nil,
		"legacy":    nil,
	} {
		if got := sessIssuer(hash); (got == nil) != (want == nil) || (got != nil && *got != *want) {
			t.Errorf("session %s issuer = %v, want %v", hash, got, want)
		}
	}
	var sub string
	if err := pool.QueryRow(ctx, `SELECT provider_sub FROM sessions WHERE token_hash = 'octocat'`).Scan(&sub); err != nil || sub != "42" {
		t.Fatalf("github provider_sub = %q, %v; want 42 untouched", sub, err)
	}

	// The new key is the only one: a subject may repeat across issuers, never within one, and
	// every row names an issuer (the migration's empty-string rows included — only it writes them).
	if _, err := pool.Exec(ctx, `INSERT INTO humans (issuer, oidc_subject) VALUES ('https://evil.example', 'alice-sub')`); err != nil {
		t.Fatalf("a second issuer presenting alice's sub must get its own human: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO humans (issuer, oidc_subject) VALUES ('https://id.example.com', 'alice-sub')`); !isPgCode(err, "23505") {
		t.Fatalf("the same (issuer, subject) twice must violate the unique key, got %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO humans (issuer, oidc_subject) VALUES ('github.com', '42')`); !isPgCode(err, "23505") {
		t.Fatalf("a GitHub account id repeated at github.com must violate the unique key, got %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO humans (oidc_subject) VALUES ('no-issuer')`); !isPgCode(err, "23502") {
		t.Fatalf("a human without an issuer must violate NOT NULL, got %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM humans WHERE issuer = ''`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("%d humans without an issuer (%v), want exactly the three the data could not attribute", n, err)
	}

	// Idempotent: the file's statements, applied again (under a fresh version so the runner does
	// not skip it), succeed and leave every human and session exactly as it was.
	snapshot := func() string {
		t.Helper()
		var humans, sessions string
		if err := pool.QueryRow(ctx, `
			SELECT string_agg(id::text || '=' || issuer || '|' || oidc_subject, ',' ORDER BY id) FROM humans`).Scan(&humans); err != nil {
			t.Fatalf("snapshot humans: %v", err)
		}
		if err := pool.QueryRow(ctx, `
			SELECT COALESCE(string_agg(token_hash || '=' || COALESCE(issuer, '<NULL>'), ',' ORDER BY token_hash), '') FROM sessions`).Scan(&sessions); err != nil {
			t.Fatalf("snapshot sessions: %v", err)
		}
		return humans + "\n" + sessions
	}
	before := snapshot()
	sql, err := fs.ReadFile(migrationsFS, "migrations/0047_human_issuer.sql")
	if err != nil {
		t.Fatalf("read 0047: %v", err)
	}
	again := migrationsBefore(t, "9999")
	again["migrations/0047_human_issuer_again.sql"] = &fstest.MapFile{Data: sql}
	if err := applyMigrations(ctx, pool, again, "migrations"); err != nil {
		t.Fatalf("re-applying 0047 must be a no-op, got %v", err)
	}
	if after := snapshot(); after != before {
		t.Fatalf("re-applying 0047 changed rows:\n%s\nwant\n%s", after, before)
	}
}

func isPgCode(err error, code string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == code
}
