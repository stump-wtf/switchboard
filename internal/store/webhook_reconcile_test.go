package store

// DB-backed tests for the reconcile pass's two reads (#616): which webhooks a pass may read a
// provider for, and what intake recorded for one webhook, keyed by item number. Skip cleanly without
// SWITCHBOARD_TEST_DATABASE_URL like every other store test.
//
// Governing: stump.wtf/switchboard#616; ADR-0022, ADR-0063.

import (
	"errors"
	"testing"
	"time"
)

// TestProviderConnectedWebhooksListsAddressedForges pins the listing: only github and gitea
// webhooks with an address configured appear, in creation order, and whatever their credential
// state — the pass decides what to do with an awaiting_credential row, so the listing must not
// hide it. No credential is selected: a listed Webhook carries only the fact one is set.
func TestProviderConnectedWebhooksListsAddressedForges(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	_, _, plain := providerFixture(t, s, ctx, "rcplain")
	_, epReady, ready := providerFixture(t, s, ctx, "rcready")
	_, epGitea, gitea := providerFixture(t, s, ctx, "rcgitea")
	_, epGeneric, generic := providerFixture(t, s, ctx, "rcgeneric")

	githubAddress := ProviderConnectionEdit{BaseURL: "https://api.github.com", Repo: "stump-wtf/switchboard"}
	token := "ghp_readonly_rc"
	if _, err := s.SetWebhookProviderConnection(ctx, ready, epReady, ProviderConnectionEdit{
		BaseURL: githubAddress.BaseURL, Repo: githubAddress.Repo, Token: &token,
	}); err != nil {
		t.Fatalf("set ready connection: %v", err)
	}
	// The fixtures are github rows; the gitea case needs a gitea source, rewritten in place the way a
	// webhook's source is otherwise fixed at create.
	if _, err := s.pool.Exec(ctx, `UPDATE endpoint_webhooks SET source_type = 'gitea' WHERE id = $1`, gitea); err != nil {
		t.Fatalf("rewrite source: %v", err)
	}
	if _, err := s.SetWebhookProviderConnection(ctx, gitea, epGitea, ProviderConnectionEdit{
		BaseURL: "https://gitea.stump.rocks/api/v1", Repo: "stump.wtf/switchboard",
	}); err != nil {
		t.Fatalf("set gitea connection: %v", err)
	}
	if _, err := s.SetWebhookProviderConnection(ctx, generic, epGeneric, ProviderConnectionEdit{
		BaseURL: githubAddress.BaseURL, Repo: githubAddress.Repo,
	}); err != nil {
		t.Fatalf("set generic connection: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE endpoint_webhooks SET source_type = 'generic' WHERE id = $1`, generic); err != nil {
		t.Fatalf("rewrite generic source: %v", err)
	}

	got, err := s.ProviderConnectedWebhooks(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("listed %d webhooks (%+v), want the addressed github and gitea rows only", len(got), got)
	}
	if got[0].ID != ready || got[0].ProviderBaseURL != "https://api.github.com" || got[0].ProviderRepo != "stump-wtf/switchboard" {
		t.Errorf("first = %+v, want the addressed github row", got[0])
	}
	if got[0].ProviderConnectionState() != ProviderConnectionReady || !got[0].ProviderReadTokenSet {
		t.Errorf("github = %s state %q, want ready with the token reported set", got[0].ID, got[0].ProviderConnectionState())
	}
	if got[1].ID != gitea || got[1].SourceType != "gitea" || got[1].ProviderConnectionState() != ProviderConnectionAwaitingCredential {
		t.Errorf("second = %+v, want the addressed gitea row awaiting its credential", got[1])
	}
	for _, w := range got {
		if w.ID == plain || w.ID == generic {
			t.Errorf("listed %s, which has no address or is not a forge", w.ID)
		}
	}
}

// TestRecentIntakeForWebhookKeysByNumberAndKeepsLatest pins the diff input: one latest received_at
// per item number across issues and pull requests alike, nothing from another webhook, nothing
// from before the window, and nothing from an event about no item.
func TestRecentIntakeForWebhookKeysByNumberAndKeepsLatest(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	_, endpointID, webhookID := providerFixture(t, s, ctx, "rcseen")
	_, endpointOther, webhookOther := providerFixture(t, s, ctx, "rcelse")

	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	record := func(wh, ep, externalID string, at time.Time, payload string) {
		t.Helper()
		if _, err := s.pool.Exec(ctx, `
			INSERT INTO events (source, family, event_type, external_id, trust_mode, verified, payload,
				payload_size, webhook_id, endpoint_id, received_at, disposition)
			VALUES ('github', 'webhook', 'issues', $1, 'signed', true, $2, $3, NULLIF($4, '')::uuid, $5, $6, 'routed')`,
			externalID, []byte(payload), len(payload), wh, ep, at); err != nil {
			t.Fatalf("record %s: %v", externalID, err)
		}
	}
	record(webhookID, endpointID, "d1", base, `{"action":"opened","issue":{"number":7}}`)
	record(webhookID, endpointID, "d2", base.Add(time.Hour), `{"action":"closed","issue":{"number":7}}`)
	record(webhookID, endpointID, "d3", base.Add(30*time.Minute), `{"action":"opened","pull_request":{"number":9}}`)
	record(webhookID, endpointID, "d4", base.Add(time.Hour), `{"zen":"ping"}`)
	record(webhookID, endpointID, "d5", base.Add(-time.Minute), `{"action":"opened","issue":{"number":11}}`)   // before the window
	record(webhookOther, endpointOther, "d6", base.Add(time.Hour), `{"action":"opened","issue":{"number":7}}`) // another webhook's item

	seen, err := s.RecentIntakeForWebhook(ctx, webhookID, base, 100)
	if err != nil {
		t.Fatalf("recent intake: %v", err)
	}
	if len(seen) != 2 {
		t.Fatalf("seen = %v, want items 7 and 9 only", seen)
	}
	if !seen[7].Equal(base.Add(time.Hour)) {
		t.Errorf("item 7 latest = %v, want d2's %v", seen[7], base.Add(time.Hour))
	}
	if !seen[9].Equal(base.Add(30 * time.Minute)) {
		t.Errorf("item 9 = %v, want d3's", seen[9])
	}
}

// TestRecentIntakeForWebhookRefusesPastCap pins the fail-closed read: a webhook that filled the cap
// is an error rather than a prefix, so the pass cannot diff against a partial answer.
func TestRecentIntakeForWebhookRefusesPastCap(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	_, endpointID, webhookID := providerFixture(t, s, ctx, "rccap")
	now := time.Now().UTC()
	for i, payload := range []string{`{"issue":{"number":1}}`, `{"issue":{"number":2}}`, `{"issue":{"number":3}}`} {
		if _, err := s.pool.Exec(ctx, `
			INSERT INTO events (source, family, trust_mode, verified, payload, payload_size, webhook_id, endpoint_id, received_at)
			VALUES ('github', 'webhook', 'signed', true, $1, $2, $3, $4, $5)`,
			[]byte(payload), len(payload), webhookID, endpointID, now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
	}
	if _, err := s.RecentIntakeForWebhook(ctx, webhookID, now.Add(-time.Hour), 2); !errors.Is(err, ErrIntakeWindowTooLarge) {
		t.Fatalf("err = %v, want ErrIntakeWindowTooLarge", err)
	}
	seen, err := s.RecentIntakeForWebhook(ctx, webhookID, now.Add(-time.Hour), 3)
	if err != nil || len(seen) != 3 {
		t.Fatalf("at the cap: seen = %v, err = %v; want all three", seen, err)
	}
	if _, err := s.RecentIntakeForWebhook(ctx, webhookID, now.Add(-time.Hour), 0); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("zero cap err = %v, want ErrInvalidArgument", err)
	}
	if _, err := s.RecentIntakeForWebhook(ctx, "not-a-uuid", now.Add(-time.Hour), 3); !errors.Is(err, ErrNotFound) {
		t.Errorf("malformed id err = %v, want ErrNotFound", err)
	}
}
