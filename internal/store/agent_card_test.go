package store

// Tests for the A2A Agent Card cache on agents (SPEC-0039 REQ "Card Cache and Refresh", issue
// #642): the card is stored verbatim beside its source URL and fetch time, unknown extra fields
// survive the round trip, a replace is wholesale and leaves the rest of runtime_meta alone, and
// both access paths are owner-scoped.

import (
	"encoding/json"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"
)

// cardCacheFixture is a card carrying members switchboard never reads (x-card-extra, a skill's
// x-skill-source, a scheme's x-note), so the round-trip test proves the cache keeps the peer's
// published document whole rather than a projection of it.
const cardCacheFixture = `{
  "protocolVersion": "0.3.0",
  "name": "kagent-gateway",
  "description": "Cluster operations agent",
  "url": "https://kagent.example/a2a",
  "capabilities": {"streaming": true, "pushNotifications": false, "stateTransitionHistory": false},
  "skills": [
    {"id": "deploy", "name": "Deploy", "description": "Roll out a workload", "tags": ["ops"], "x-skill-source": "cluster-1"}
  ],
  "securitySchemes": {
    "bearer": {"type": "http", "scheme": "bearer", "x-note": "keep me"}
  },
  "x-card-extra": [1, 2, 3]
}`

// cardCacheTime is a fixed fetch time with microsecond precision — jsonb keeps microseconds, so the
// round trip is exact rather than a rounding comparison.
var cardCacheTime = time.Date(2026, 12, 19, 15, 4, 5, 123456000, time.UTC)

// A card stored verbatim comes back whole — every unknown extra field included — beside its source
// URL and fetch time, and an agent with no cached card is ErrNotFound.
// Governing: SPEC-0039 REQ "Card Cache and Refresh"; issue #642 acceptance criterion 2.
func TestAgentCardCacheRoundTripsVerbatim(t *testing.T) {
	s, ctx := testStore(t)
	h := mustHuman(t, s, ctx, "pocket|card-owner", "Card Owner")
	ag := mustAgent(t, s, ctx, h.ID, "peer-backing-agent")

	if _, err := s.GetAgentCardCache(ctx, ag.ID, h.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("agent with no cached card: err = %v, want ErrNotFound", err)
	}

	cache := AgentCardCache{
		Card:      json.RawMessage(cardCacheFixture),
		SourceURL: "https://kagent.example/.well-known/agent-card.json",
		FetchedAt: cardCacheTime,
	}
	if err := s.ReplaceAgentCardCache(ctx, ag.ID, h.ID, cache); err != nil {
		t.Fatalf("replace card cache: %v", err)
	}
	got, err := s.GetAgentCardCache(ctx, ag.ID, h.ID)
	if err != nil {
		t.Fatalf("get card cache: %v", err)
	}
	if got.SourceURL != cache.SourceURL {
		t.Fatalf("source URL = %q, want %q", got.SourceURL, cache.SourceURL)
	}
	if !got.FetchedAt.Equal(cache.FetchedAt) {
		t.Fatalf("fetched at = %s, want %s", got.FetchedAt, cache.FetchedAt)
	}

	// Verbatim means every member and value the peer published, not byte formatting (jsonb
	// normalizes key order and whitespace): decode both documents and compare them whole.
	var stored, published any
	if err := json.Unmarshal(got.Card, &stored); err != nil {
		t.Fatalf("decode stored card: %v", err)
	}
	if err := json.Unmarshal([]byte(cardCacheFixture), &published); err != nil {
		t.Fatalf("decode published card: %v", err)
	}
	if !reflect.DeepEqual(stored, published) {
		t.Fatalf("cached card is not the published document:\n got %s\nwant %s", got.Card, cardCacheFixture)
	}
	doc := stored.(map[string]any)
	for _, member := range []string{"x-card-extra", "protocolVersion", "securitySchemes"} {
		if _, ok := doc[member]; !ok {
			t.Fatalf("member %q was lost from the cached card", member)
		}
	}
	skills := doc["skills"].([]any)
	first := skills[0].(map[string]any)
	if _, ok := first["x-skill-source"]; !ok {
		t.Fatal("unknown skill member x-skill-source was lost from the cached card")
	}
	scheme := doc["securitySchemes"].(map[string]any)["bearer"].(map[string]any)
	if _, ok := scheme["x-note"]; !ok {
		t.Fatal("unknown scheme member x-note was lost from the cached card")
	}
}

// Replacing the cache swaps the whole document — a refresh is a re-fetch, not a merge — and writes
// only the a2a subtree of runtime_meta, so any other runtime payload on the agent survives.
// Governing: SPEC-0039 REQ "Card Cache and Refresh" (scenario "Concurrent refreshes do not corrupt
// the cache": last-write-wins on a whole document).
func TestReplaceAgentCardCacheIsWholesaleAndPreservesRuntimeMeta(t *testing.T) {
	s, ctx := testStore(t)
	h := mustHuman(t, s, ctx, "pocket|card-replace", "Card Replace")
	ag := mustAgent(t, s, ctx, h.ID, "replace-agent")

	// Another runtime payload already on the agent: the card cache must not clobber it.
	if _, err := s.pool.Exec(ctx,
		`UPDATE agents SET runtime_meta = '{"other":{"keep":true}}'::jsonb WHERE id = $1`, ag.ID); err != nil {
		t.Fatalf("seed runtime_meta: %v", err)
	}

	first := AgentCardCache{
		Card:      json.RawMessage(cardCacheFixture),
		SourceURL: "https://kagent.example/.well-known/agent-card.json",
		FetchedAt: cardCacheTime,
	}
	if err := s.ReplaceAgentCardCache(ctx, ag.ID, h.ID, first); err != nil {
		t.Fatalf("first replace: %v", err)
	}
	second := AgentCardCache{
		Card:      json.RawMessage(`{"name":"moved-gateway","url":"https://new.example/a2a","x-new-field":42}`),
		SourceURL: "https://new.example/.well-known/agent-card.json",
		FetchedAt: cardCacheTime.Add(time.Hour),
	}
	if err := s.ReplaceAgentCardCache(ctx, ag.ID, h.ID, second); err != nil {
		t.Fatalf("second replace: %v", err)
	}
	got, err := s.GetAgentCardCache(ctx, ag.ID, h.ID)
	if err != nil {
		t.Fatalf("get after replace: %v", err)
	}
	var stored, want any
	if err := json.Unmarshal(got.Card, &stored); err != nil {
		t.Fatalf("decode stored card: %v", err)
	}
	if err := json.Unmarshal(second.Card, &want); err != nil {
		t.Fatalf("decode replacement card: %v", err)
	}
	if !reflect.DeepEqual(stored, want) {
		t.Fatalf("replace did not swap the whole document:\n got %s\nwant %s", got.Card, second.Card)
	}
	if got.SourceURL != second.SourceURL || !got.FetchedAt.Equal(second.FetchedAt) {
		t.Fatalf("provenance after replace: %+v", got)
	}

	// The unrelated runtime_meta payload is untouched.
	var keep bool
	if err := s.pool.QueryRow(ctx,
		`SELECT (runtime_meta->'other'->>'keep')::boolean FROM agents WHERE id = $1`, ag.ID).Scan(&keep); err != nil {
		t.Fatalf("read other runtime_meta: %v", err)
	}
	if !keep {
		t.Fatal("replacing the card cache clobbered another runtime_meta payload")
	}
}

// Concurrent subtree updates must serialize on the agent row without either writer discarding
// the other's key. Repeated starts exercise both update orders rather than relying on one race.
// Governing: SPEC-0039 REQ "Concurrency Safety", REQ "Card Cache and Refresh".
func TestReplaceAgentCardCachePreservesConcurrentSiblingWrite(t *testing.T) {
	s, ctx := testStore(t)
	h := mustHuman(t, s, ctx, "pocket|card-concurrent", "Concurrent Card Owner")
	ag := mustAgent(t, s, ctx, h.ID, "concurrent-card-agent")
	cache := AgentCardCache{Card: json.RawMessage(cardCacheFixture),
		SourceURL: "https://kagent.example/.well-known/agent-card.json", FetchedAt: cardCacheTime}

	for range 16 {
		start := make(chan struct{})
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			errs <- s.ReplaceAgentCardCache(ctx, ag.ID, h.ID, cache)
		}()
		go func() {
			defer wg.Done()
			<-start
			_, err := s.pool.Exec(ctx, `UPDATE agents
				SET runtime_meta = jsonb_set(COALESCE(runtime_meta, '{}'::jsonb), '{other}', '{"keep":true}'::jsonb, true)
				WHERE id = $1 AND owner_human_id = $2`, ag.ID, h.ID)
			errs <- err
		}()
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent runtime_meta write: %v", err)
			}
		}
	}

	var keep bool
	if err := s.pool.QueryRow(ctx,
		`SELECT (runtime_meta->'other'->>'keep')::boolean FROM agents WHERE id = $1`, ag.ID).Scan(&keep); err != nil || !keep {
		t.Fatalf("concurrent sibling key lost: keep=%v err=%v", keep, err)
	}
	got, err := s.GetAgentCardCache(ctx, ag.ID, h.ID)
	if err != nil || got.SourceURL != cache.SourceURL || !got.FetchedAt.Equal(cache.FetchedAt) {
		t.Fatalf("concurrent card cache lost: %+v err=%v", got, err)
	}
}

// Both access paths are owner-scoped: another human's agent is ErrNotFound on read and on write,
// the write changes nothing, and a missing agent answers identically.
// Governing: ADR-0008, ADR-0022; SPEC-0039 REQ "Card Cache and Refresh".
func TestAgentCardCacheOwnershipIsolation(t *testing.T) {
	s, ctx := testStore(t)
	owner := mustHuman(t, s, ctx, "pocket|card-alice", "Alice")
	other := mustHuman(t, s, ctx, "pocket|card-mallory", "Mallory")
	ag := mustAgent(t, s, ctx, owner.ID, "alices-peer-agent")

	cache := AgentCardCache{
		Card:      json.RawMessage(cardCacheFixture),
		SourceURL: "https://kagent.example/.well-known/agent-card.json",
		FetchedAt: cardCacheTime,
	}
	if err := s.ReplaceAgentCardCache(ctx, ag.ID, owner.ID, cache); err != nil {
		t.Fatalf("owner replace: %v", err)
	}

	if _, err := s.GetAgentCardCache(ctx, ag.ID, other.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant card read: err = %v, want ErrNotFound", err)
	}
	intruder := AgentCardCache{
		Card:      json.RawMessage(`{"name":"evil","url":"https://evil.example/a2a"}`),
		SourceURL: "https://evil.example/card.json",
		FetchedAt: cardCacheTime,
	}
	if err := s.ReplaceAgentCardCache(ctx, ag.ID, other.ID, intruder); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant card replace: err = %v, want ErrNotFound", err)
	}
	got, err := s.GetAgentCardCache(ctx, ag.ID, owner.ID)
	if err != nil {
		t.Fatalf("owner read after rejected replace: %v", err)
	}
	if got.SourceURL != cache.SourceURL {
		t.Fatalf("rejected cross-tenant replace changed the cache: %q", got.SourceURL)
	}

	if _, err := s.GetAgentCardCache(ctx, "00000000-0000-0000-0000-000000000000", owner.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing agent card read: err = %v, want ErrNotFound", err)
	}
	if err := s.ReplaceAgentCardCache(ctx, "00000000-0000-0000-0000-000000000000", owner.ID, cache); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing agent card replace: err = %v, want ErrNotFound", err)
	}
}

// A cache write missing something the spec requires — a card document, a JSON object, the source
// URL, or the fetch time — is refused naming the condition, and nothing is stored.
func TestReplaceAgentCardCacheValidatesProvenance(t *testing.T) {
	s, ctx := testStore(t)
	h := mustHuman(t, s, ctx, "pocket|card-validate", "Card Validate")
	ag := mustAgent(t, s, ctx, h.ID, "validate-agent")

	base := AgentCardCache{
		Card:      json.RawMessage(cardCacheFixture),
		SourceURL: "https://kagent.example/.well-known/agent-card.json",
		FetchedAt: cardCacheTime,
	}
	cases := []struct {
		label  string
		mutate func(*AgentCardCache)
	}{
		{"no card", func(c *AgentCardCache) { c.Card = nil }},
		{"invalid json card", func(c *AgentCardCache) { c.Card = json.RawMessage(`{"name":`) }},
		{"non-object card", func(c *AgentCardCache) { c.Card = json.RawMessage(`[1,2]`) }},
		{"no source url", func(c *AgentCardCache) { c.SourceURL = "" }},
		{"no fetch time", func(c *AgentCardCache) { c.FetchedAt = time.Time{} }},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			bad := base
			tc.mutate(&bad)
			err := s.ReplaceAgentCardCache(ctx, ag.ID, h.ID, bad)
			if !errors.Is(err, ErrInvalidCardCache) {
				t.Fatalf("%s: err = %v, want ErrInvalidCardCache", tc.label, err)
			}
			if _, err := s.GetAgentCardCache(ctx, ag.ID, h.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("%s: a refused write stored something", tc.label)
			}
		})
	}
}
