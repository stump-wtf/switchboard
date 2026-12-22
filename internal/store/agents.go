package store

// @joestump 12/21/2026 - The PeerAuthDescriptor carries the oidc scheme's two ends (#679): the
//   client id of the client-credentials grant and the token endpoint it is exchanged at.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/stump-wtf/switchboard/internal/lease"
)

// Agent is a lightweight owned record; registration grants nothing. ADR-0008.
type Agent struct {
	ID           string
	OwnerHumanID string
	Name         string
	Description  string
	CreatedAt    time.Time
}

// Endpoint is a vended capability: URL + credential = the grant, scope is immutable. ADR-0008.
// Slug is the endpoint's public URL segment (/mcp/{slug}); it is not a secret (SPEC-0014).
type Endpoint struct {
	ID               string
	AgentID          string
	Slug             string
	CredentialPrefix string
	ScopeQueues      []string
	ScopeVerbs       []string
	Mutability       string
	State            string
	CreatedAt        time.Time
	LastSeenAt       *time.Time // nil until the credential first authenticates (TouchEndpoint)
	// ExpiresAt is the optional credential lifetime chosen at vend time; nil = valid until revoked.
	// Enforced as revocation (auth + reaper). Governing: SPEC-0016 REQ "Credential Lifetime", ADR-0019.
	ExpiresAt *time.Time
	// DefaultLeaseTTLSeconds is the lease a claim or heartbeat on this endpoint gets when the call
	// names no lease_ttl_seconds; nil = the server default (lease.DefaultTTL). It is not scope, so
	// its human edits it in place. Governing: ADR-0043, SPEC-0007 REQ "Endpoint Default Lease".
	DefaultLeaseTTLSeconds *int
	// Transport is the wake-path marker: mcp rings the Channels doorbell, a2a is relayed to over the
	// peer's card URL. Every endpoint vended before A2A peers reads mcp (the column default).
	// Governing: ADR-0059, SPEC-0039 REQ "Transport Marker".
	Transport string
	// Presence is the endpoint's stored presence state — its shift, override and the effective
	// presence last acted upon — read in the same row, with no join. Effective presence is
	// derived from it, never stored as a decision: Presence.Effective(now). Governing: ADR-0027,
	// SPEC-0022 REQ-1 "Presence Model".
	Presence EndpointPresence
}

// AuthEndpoint is the minimal view resolved from a presented credential to authorize an agent call.
// The webhook ceiling (WebhookMax, WebhookSourceTypes, WebhookQueues) is the human-vended policy an
// agent's webhook self-management verbs operate strictly within (ADR-0012, SPEC-0006).
type AuthEndpoint struct {
	ID           string
	AgentID      string
	AgentName    string
	OwnerHumanID string
	Slug         string
	ScopeQueues  []string
	ScopeVerbs   []string
	// Webhook ceiling — the maximum number of self-managed webhooks, the source types an agent may
	// create, and the target queues those webhooks may route to. Enforced at the boundary before any
	// webhook mutation. Governing: ADR-0012, SPEC-0006 REQ "Webhook Self-Management Within a Vended
	// Ceiling".
	WebhookMax         int
	WebhookSourceTypes []string
	WebhookQueues      []string
	// DefaultLeaseTTLSeconds is the endpoint's default claim lease as of authentication (nil = the
	// server default). It feeds the lease numbers a new session's instructions and tool
	// descriptions state; the lease verbs re-read the live value on every call
	// (EndpointDefaultLease), so an edit applies to the next claim, not the next session.
	// Governing: ADR-0043.
	DefaultLeaseTTLSeconds *int
	// PersonaID is the persona the endpoint is scoped to ("" = an agent-level endpoint). It lets a
	// call resolve the persona whose Agent Card answers for the endpoint — the card projection the
	// A2A push-config capability gate reads (SPEC-0019 REQ "Capability Gate") — without a second
	// lookup by join.
	PersonaID string
}

// CreateAgent registers an agent owned by a human.
func (s *Store) CreateAgent(ctx context.Context, ownerHumanID, name, description string) (Agent, error) {
	var a Agent
	err := s.pool.QueryRow(ctx, `
		INSERT INTO agents (owner_human_id, name, description)
		VALUES ($1, $2, NULLIF($3, ''))
		RETURNING id::text, owner_human_id::text, name, COALESCE(description, ''), created_at`,
		ownerHumanID, name, description,
	).Scan(&a.ID, &a.OwnerHumanID, &a.Name, &a.Description, &a.CreatedAt)
	return a, err
}

// ListAgents returns a human's agents, newest first.
func (s *Store) ListAgents(ctx context.Context, ownerHumanID string) ([]Agent, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, owner_human_id::text, name, COALESCE(description, ''), created_at
		FROM agents WHERE owner_human_id = $1 ORDER BY created_at DESC`, ownerHumanID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Agent
	for rows.Next() {
		var a Agent
		if err := rows.Scan(&a.ID, &a.OwnerHumanID, &a.Name, &a.Description, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// GetAgentOwned returns an agent only if owned by the given human (authorization guard).
func (s *Store) GetAgentOwned(ctx context.Context, id, ownerHumanID string) (Agent, error) {
	var a Agent
	err := s.pool.QueryRow(ctx, `
		SELECT id::text, owner_human_id::text, name, COALESCE(description, ''), created_at
		FROM agents WHERE id = $1 AND owner_human_id = $2`, id, ownerHumanID,
	).Scan(&a.ID, &a.OwnerHumanID, &a.Name, &a.Description, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Agent{}, ErrNotFound
	}
	return a, err
}

// AgentNameByID resolves an agent's display name from its id, for rendering `claimed · <agent name>`
// lease-owner labels on the board (owners are stored as `agent:<agent id>`). Returns ErrNotFound for
// an unknown id. Governing: SPEC-0013 REQ "Board View — Live Incoming Lines" (claimed · <agent name>).
func (s *Store) AgentNameByID(ctx context.Context, id string) (string, error) {
	var name string
	err := s.pool.QueryRow(ctx, `SELECT name FROM agents WHERE id = $1`, id).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("agent name by id: %w", err)
	}
	return name, nil
}

// AgentCardCache is an external A2A peer's Agent Card cached on its backing agent, with the
// provenance of the fetch. It lives in agents.runtime_meta under the "a2a" key — the jsonb column
// exists for exactly this kind of runtime-specific payload (ADR-0059), so a peer grows no parallel
// table and no card columns. The card itself is stored VERBATIM: switchboard projects what it needs
// at use time (internal/a2a.ProjectPeerCard) and never rewrites the peer's published document, so an
// upstream card-schema change is a re-fetch, not a migration.
//
// SourceURL is where the card DOCUMENT was fetched from; it is distinct from the card's own `url`
// member, which for a peer is the work intake the relay POSTs to (ADR-0059, "Card URL is the work
// endpoint"). FetchedAt is when the cached document was fetched — the staleness clock the refresh
// story (#643 onward) reads. Governing: SPEC-0039 REQ "Card Cache and Refresh".
type AgentCardCache struct {
	// Card is the peer's published Agent Card document, kept whole — unknown members included.
	Card json.RawMessage `json:"card"`
	// SourceURL is the card URL the document was fetched from.
	SourceURL string `json:"card_url"`
	// FetchedAt is when the cached document was fetched.
	FetchedAt time.Time `json:"fetched_at"`
	// Auth is the peer's auth descriptor, when the human supplied one: the scheme, its header,
	// and the secret SEALED through the internal/cred envelope (a2a_peers.go). Nil = no
	// descriptor. It rides the cache because it is the peer's own runtime state; a replace that
	// carries none keeps the descriptor already on the agent (a refresh never drops the
	// descriptor). Governing: SPEC-0039 REQ "Peer Auth Descriptor".
	Auth *PeerAuthDescriptor `json:"auth,omitempty"`
	// Refresh records how the LAST refresh of this card went (SPEC-0039 REQ "Card Cache and
	// Refresh"). It rides inside the envelope a successful refresh writes; a failed refresh writes
	// it on its own, under the "a2a" key's "refresh" member, leaving the card untouched. Nil on a
	// peer registered but never refreshed.
	Refresh *CardRefresh `json:"refresh,omitempty"`
}

// CardRefresh is the outcome of one card refresh, as the peer listings show it. It never carries
// a card URL, a response body or a secret: Error is the fetcher's caller-safe reason.
type CardRefresh struct {
	// At is when the refresh finished. A write older than the stored card's fetch time or the
	// stored refresh is discarded, so concurrent refreshes cannot move the cache backwards.
	At      time.Time `json:"at"`
	Outcome string    `json:"outcome"` // CardRefreshOK | CardRefreshFailed
	Error   string    `json:"error,omitempty"`
}

// The refresh outcomes. CardRefreshOK replaced the card; CardRefreshFailed kept the old one.
const (
	CardRefreshOK     = "ok"
	CardRefreshFailed = "failed"
)

// ErrCardCacheStale is returned when a card-cache write carries a fetch OLDER than the card already
// stored: the result is discarded, nothing is written, and the newer card stays. It is what makes
// concurrent refreshes safe (SPEC-0039 REQ "Concurrency Safety"): the last successful fetch wins.
var ErrCardCacheStale = errors.New("store: stale A2A card cache write discarded")

// PeerAuthDescriptor is a peer's auth descriptor as it is held at rest: the scheme switchboard
// applies outbound (a2a.PeerAuthBearer, a2a.PeerAuthAPIKey or a2a.PeerAuthOIDC), the api_key header
// name, and the secret in sealedSecret form (internal/cred). Secret is ciphertext here and nothing
// in this package hands the plaintext back through a struct that is ever marshalled — OpenPeerAuth
// returns it as its own type. ClientID and TokenURL are the oidc scheme's two ends (#679): the
// client id of the client-credentials grant and the token endpoint it is exchanged at, empty for
// the other schemes.
type PeerAuthDescriptor struct {
	Scheme   string `json:"scheme"`
	Header   string `json:"header,omitempty"`
	Secret   string `json:"secret"`
	ClientID string `json:"client_id,omitempty"`
	TokenURL string `json:"token_url,omitempty"`
}

// ErrInvalidCardCache is returned when a card-cache write is missing something the cache MUST
// record (SPEC-0039 REQ "Card Cache and Refresh"): a card document that is not a JSON object, an
// empty source URL, or an absent fetch time. It is wrapped with the rejected condition.
var ErrInvalidCardCache = errors.New("store: invalid A2A card cache")

// GetAgentCardCache returns the A2A Agent Card cached on an agent the human owns. An agent that is
// unknown, owned by another human, or has no card cached is ErrNotFound — the same answer in every
// case, so a probe learns nothing about another human's agents. The card comes back exactly as it
// was stored (jsonb preserves every member and value; it does not preserve byte formatting).
func (s *Store) GetAgentCardCache(ctx context.Context, agentID, ownerHumanID string) (AgentCardCache, error) {
	var raw []byte
	err := s.pool.QueryRow(ctx, `
		SELECT runtime_meta->'a2a' FROM agents WHERE id = $1 AND owner_human_id = $2`,
		agentID, ownerHumanID,
	).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentCardCache{}, ErrNotFound
	}
	if err != nil {
		return AgentCardCache{}, fmt.Errorf("store: get agent card cache: %w", err)
	}
	if raw == nil {
		// The agent exists and is owned, but nothing has cached a card on it yet.
		return AgentCardCache{}, ErrNotFound
	}
	var cache AgentCardCache
	if err := json.Unmarshal(raw, &cache); err != nil {
		return AgentCardCache{}, fmt.Errorf("store: decode agent card cache: %w", err)
	}
	return cache, nil
}

// ReplaceAgentCardCache replaces the cached card on an agent the human owns, wholesale: the new
// document, source URL and fetch time become the cache, and nothing of the previous card survives
// a replace (a refresh is a re-fetch, not a merge) — except the auth descriptor: a replace that
// names none keeps the one already on the agent (a2a_peers.go). The write is a single UPDATE that sets only the
// "a2a" subtree of runtime_meta, so any other runtime payload on the agent is untouched. The write
// carries its fetch time as a predicate: a result fetched before the stored card was is discarded
// with ErrCardCacheStale, so concurrent replaces are last-SUCCESSFUL-fetch-wins on a whole
// document rather than last-write-wins, and no reader ever sees a torn card.
//
// An agent that is unknown or owned by another human is ErrNotFound and nothing is written. A cache
// missing its card, source URL or fetch time is ErrInvalidCardCache naming the condition. Card
// SHAPE validation (name and url required) happens at fetch time in the registration story; this
// method only insists the document is a JSON object, because a non-object can never be projected.
// Governing: SPEC-0039 REQ "Card Cache and Refresh", REQ "Concurrency Safety", REQ "Database
// Operation Standards".
func (s *Store) ReplaceAgentCardCache(ctx context.Context, agentID, ownerHumanID string, cache AgentCardCache) error {
	return s.writeAgentCardCache(ctx, cache, `ag.id = $1 AND ag.owner_human_id = $2`, agentID, ownerHumanID)
}

// StoreA2APeerCard is ReplaceAgentCardCache keyed by the peer's ENDPOINT id and with no owner
// predicate: the write the refresh story uses, from surfaces that hold only the endpoint (the relay
// after a delivery failure, a verb scoped by its own lookup). Only an endpoint whose transport is
// a2a can receive a card. An unknown endpoint is ErrNotFound.
func (s *Store) StoreA2APeerCard(ctx context.Context, endpointID string, cache AgentCardCache) error {
	return s.writeAgentCardCache(ctx, cache,
		`EXISTS (SELECT 1 FROM endpoints e WHERE e.id = $1 AND e.agent_id = ag.id AND e.transport = 'a2a')`, endpointID)
}

const cardCacheWriteSQL = `
	UPDATE agents ag
	SET runtime_meta = jsonb_set(COALESCE(ag.runtime_meta, '{}'::jsonb), '{a2a}',
		-- A replace that names no descriptor keeps the one already on the agent.
		CASE WHEN ag.runtime_meta->'a2a'->'auth' IS NULL THEN '{}'::jsonb
		     ELSE jsonb_build_object('auth', ag.runtime_meta->'a2a'->'auth') END || $N::jsonb, true)
	WHERE (SELPRED)
		-- A fetch older than the stored card is discarded: last successful fetch wins. The same
		-- instant (cut to microseconds above) is a legitimate replace, not an older fetch.
		AND (ag.runtime_meta->'a2a'->>'fetched_at' IS NULL
			OR (ag.runtime_meta->'a2a'->>'fetched_at')::timestamptz <= $T::timestamptz)`

// writeAgentCardCache validates and writes one card envelope to the one agent selPred selects
// (a predicate on the alias `ag`), refusing a fetch older than that agent's stored card.
func (s *Store) writeAgentCardCache(ctx context.Context, cache AgentCardCache, selPred string, args ...any) error {
	if err := validateAgentCardCache(cache); err != nil {
		return err
	}
	// Postgres keeps microseconds. The fetch time travels twice — as jsonb text inside the envelope
	// and as the comparison's parameter — so it is cut to microseconds HERE: text with nanoseconds
	// is rounded on the way in while the parameter is truncated, and the same instant would read as
	// "older than itself" and be discarded.
	cache.FetchedAt = cache.FetchedAt.Truncate(time.Microsecond)
	envelope, err := json.Marshal(cache)
	if err != nil {
		return fmt.Errorf("store: encode agent card cache: %w", err)
	}
	args = append(args, envelope, cache.FetchedAt)
	ct, err := s.pool.Exec(ctx,
		strings.NewReplacer("(SELPRED)", "("+selPred+")", "$N", fmt.Sprintf("$%d", len(args)-1), "$T", fmt.Sprintf("$%d", len(args))).
			Replace(cardCacheWriteSQL), args...)
	if err != nil {
		return fmt.Errorf("store: write agent card cache: %w", err)
	}
	if ct.RowsAffected() > 0 {
		return nil
	}
	// Nothing written: the agent is not this caller's, or the fetch is older than the stored card.
	exists, err := s.peerRowExists(ctx, selPred, args[:len(args)-2]...)
	if err != nil {
		return err
	}
	if !exists {
		return ErrNotFound
	}
	return fmt.Errorf("%w: fetched at %s", ErrCardCacheStale, cache.FetchedAt.Format(time.RFC3339))
}

// peerRowExists reports whether the agent selPred selects (on the alias `ag`) exists.
func (s *Store) peerRowExists(ctx context.Context, selPred string, args ...any) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agents ag WHERE (`+selPred+`))`, args...).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("store: read agent card cache: %w", err)
	}
	return exists, nil
}

// RecordA2APeerCardRefreshFailure records a refresh that FAILED: the outcome and its caller-safe
// reason, and nothing else — the card, its source URL and its fetch time stay as they were, so
// the peer keeps serving on the old card (SPEC-0039 REQ "Card Cache and Refresh"). Keyed by the
// endpoint id; only an a2a endpoint has a card to fail refreshing. An outcome older than the
// stored one is not written, so a late failure cannot overwrite a newer refresh's result.
func (s *Store) RecordA2APeerCardRefreshFailure(ctx context.Context, endpointID string, refresh CardRefresh) error {
	if refresh.At.IsZero() {
		return fmt.Errorf("%w: refresh time is required", ErrInvalidCardCache)
	}
	// Cut to microseconds for the same reason the card write is (writeAgentCardCache): the time
	// travels as jsonb text and as the comparison's parameter, and Postgres rounds the one and
	// truncates the other.
	refresh.At = refresh.At.UTC().Truncate(time.Microsecond)
	state, err := json.Marshal(refresh)
	if err != nil {
		return fmt.Errorf("store: encode card refresh: %w", err)
	}
	ct, err := s.pool.Exec(ctx, `
		UPDATE agents ag
		SET runtime_meta = jsonb_set(COALESCE(ag.runtime_meta, '{}'::jsonb), '{a2a,refresh}', $2::jsonb, true)
		WHERE EXISTS (SELECT 1 FROM endpoints e WHERE e.id = $1 AND e.agent_id = ag.id AND e.transport = 'a2a')
			AND (ag.runtime_meta->'a2a'->'refresh'->>'at' IS NULL
				OR (ag.runtime_meta->'a2a'->'refresh'->>'at')::timestamptz <= $3::timestamptz)`,
		endpointID, state, refresh.At)
	if err != nil {
		return fmt.Errorf("store: record a2a peer card refresh failure: %w", err)
	}
	if ct.RowsAffected() == 0 {
		// Nothing written: either there is no such peer, or a newer refresh's outcome is already
		// recorded and this older one must not overwrite it. Only the first is an error.
		exists, err := s.peerRowExists(ctx, `EXISTS (SELECT 1 FROM endpoints e WHERE e.id = $1 AND e.agent_id = ag.id AND e.transport = 'a2a')`, endpointID)
		if err != nil {
			return err
		}
		if !exists {
			return ErrNotFound
		}
	}
	return nil
}

// validateAgentCardCache refuses a cache write that would leave the peer without the provenance the
// spec requires, before anything reaches the database.
func validateAgentCardCache(cache AgentCardCache) error {
	card := bytes.TrimSpace(cache.Card)
	if len(card) == 0 {
		return fmt.Errorf("%w: card document is required", ErrInvalidCardCache)
	}
	if !json.Valid(card) {
		return fmt.Errorf("%w: card document is not valid JSON", ErrInvalidCardCache)
	}
	if card[0] != '{' {
		return fmt.Errorf("%w: card document is not a JSON object", ErrInvalidCardCache)
	}
	if cache.SourceURL == "" {
		return fmt.Errorf("%w: source URL is required", ErrInvalidCardCache)
	}
	if cache.FetchedAt.IsZero() {
		return fmt.Errorf("%w: fetch time is required", ErrInvalidCardCache)
	}
	if cache.Auth != nil {
		if cache.Auth.Scheme == "" || cache.Auth.Secret == "" ||
			!strings.HasPrefix(cache.Auth.Secret, sealedSecretPrefix) {
			return fmt.Errorf("%w: descriptor must name a scheme and carry a sealed secret", ErrInvalidCardCache)
		}
	}
	return nil
}

// MintSlug derives an endpoint's public URL slug from its agent's name plus a short random suffix
// so slugs are unique without being guessable from the name alone. The slug is not a secret: the
// URL grants nothing without the credential. Governing: SPEC-0014 REQ "Streamable HTTP MCP Endpoint".
func MintSlug(agentName string) (string, error) {
	var b strings.Builder
	prevDash := true // suppress a leading dash
	for _, r := range strings.ToLower(agentName) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		case !prevDash:
			b.WriteByte('-')
			prevDash = true
		}
	}
	base := strings.TrimSuffix(b.String(), "-")
	if base == "" {
		base = "endpoint"
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return "", fmt.Errorf("store: mint slug: %w", err)
	}
	return base + "-" + hex.EncodeToString(suffix), nil
}

// CreateEndpoint vends a scoped endpoint for an agent. The caller supplies the credential hash + prefix
// (the plaintext is shown to the human once and never stored) and the minted URL slug. Scope is
// immutable (ADR-0008). The endpoint is bound to no persona (persona_id NULL) — persona binding is
// done through VendAgentEndpoint, which validates the persona against the endpoint's agent.
func (s *Store) CreateEndpoint(ctx context.Context, agentID, credHash, credPrefix, slug string, queues, verbs []string) (Endpoint, error) {
	return createEndpoint(ctx, s.pool, agentID, credHash, credPrefix, slug, queues, verbs, nil, nil, 0, nil, nil)
}

// createEndpoint is the querier-based core of CreateEndpoint: it runs on either the pool or a
// transaction so approval-time vending (SPEC-0010) can mint the endpoint in the SAME transaction
// that transitions a friend edge to approved — approval is the vend, atomically. Governing:
// ADR-0008 (URL + credential together = the grant; scope immutable). personaID is nil for an
// agent-level endpoint, or a persona uuid (as a string) to scope the endpoint to a persona of the
// SAME agent — the caller is responsible for that same-agent invariant (ADR-0009). expiresAt is
// the optional credential lifetime chosen at vend time; nil = valid until revoked (SPEC-0016 REQ
// "Credential Lifetime").
func createEndpoint(ctx context.Context, q querier, agentID, credHash, credPrefix, slug string, queues, verbs []string, personaID any, expiresAt *time.Time, webhookMax int, webhookSourceTypes, webhookQueues []string) (Endpoint, error) {
	// Every vend path lands here, so this is where the reserved quarantine queue is refused as a
	// scope queue or a webhook-queue ceiling. Governing: SPEC-0026 REQ-6.
	if err := CheckQueueNames(append(slices.Clone(queues), webhookQueues...)...); err != nil {
		return Endpoint{}, err
	}
	var e Endpoint
	// The ceiling columns are `text[] NOT NULL DEFAULT '{}'`, and a nil Go slice encodes as SQL
	// NULL — not as the column default — so passing nil violates the NOT NULL constraint outright:
	//   ERROR: null value in column "webhook_source_types" ... violates not-null constraint (23502)
	// nil is the DOCUMENTED way to vend an endpoint with webhook self-management disabled (see
	// VendParams), and CreateEndpoint below passes it unconditionally, so normalize here rather
	// than at each call site.
	if webhookSourceTypes == nil {
		webhookSourceTypes = []string{}
	}
	if webhookQueues == nil {
		webhookQueues = []string{}
	}
	err := q.QueryRow(ctx, `
		INSERT INTO endpoints (agent_id, credential_hash, credential_prefix, slug, scope_queues, scope_verbs, persona_id, expires_at, webhook_max, webhook_source_types, webhook_queues)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		RETURNING id::text, agent_id::text, slug, credential_prefix, scope_queues, scope_verbs, mutability, state, created_at, expires_at, transport,`+
		endpointPresenceColumns,
		agentID, credHash, credPrefix, slug, queues, verbs, personaID, expiresAt, webhookMax, webhookSourceTypes, webhookQueues,
	).Scan(&e.ID, &e.AgentID, &e.Slug, &e.CredentialPrefix, &e.ScopeQueues, &e.ScopeVerbs, &e.Mutability, &e.State, &e.CreatedAt, &e.ExpiresAt, &e.Transport,
		&e.Presence.Shift, &e.Presence.Override, &e.Presence.OverrideUntil, &e.Presence.OverrideSetAt, &e.Presence.OverrideBy,
		&e.Presence.Seen, &e.Presence.ChangedAt, &e.Presence.ChangedBy)
	return e, err
}

// VendParams carries the inputs for VendAgentEndpoint: the vending human, the new agent's name (used
// only when no persona is bound), an optional persona id, and the pre-minted credential material +
// URL slug + immutable scope. The plaintext credential never enters the store — the caller mints it
// and keeps the plaintext for the one-time reveal, handing the store only the hash + display prefix.
type VendParams struct {
	OwnerHumanID string
	Name         string // agent name for the freshly created agent; ignored when PersonaID is set
	PersonaID    string // "" = agent-level endpoint; otherwise a persona the endpoint is scoped to
	CredHash     string
	CredPrefix   string
	Slug         string
	Queues       []string
	Verbs        []string
	// ExpiresAt is the optional credential lifetime chosen in the vend flow (SPEC-0015 lifetime
	// step); nil vends an endpoint valid until revoked. Governing: SPEC-0016 REQ "Credential
	// Lifetime", ADR-0019.
	ExpiresAt *time.Time
	// Webhook ceiling (ADR-0012, SPEC-0006): the max self-managed webhooks this endpoint may
	// create, the source types it may use, and the queues those webhooks may route to. Defaults
	// (WebhookMax=0, nil slices) disable webhook self-management for this endpoint.
	WebhookMax         int
	WebhookSourceTypes []string
	WebhookQueues      []string
	// ReplayTargets are the replay destinations the endpoint owns, fixed at vend time like the rest
	// of its scope; the first is the default when a replay names no target. The caller validates
	// each against the SSRF guard before vending: ownership never exempts a target from it.
	// Governing: ADR-0038, SPEC-0033 REQ "Owned Replay Targets".
	ReplayTargets []string
	// DefaultLeaseTTLSeconds is the endpoint's default claim lease, chosen at vend time; nil = the
	// server default. Validated against the lease bounds before anything is minted.
	// Governing: ADR-0043, SPEC-0007 REQ "Endpoint Default Lease".
	DefaultLeaseTTLSeconds *int
}

// VendResult is what VendAgentEndpoint returns: the backing agent's name (for the one-time reveal)
// and the freshly minted endpoint.
type VendResult struct {
	AgentName string
	Endpoint  Endpoint
}

// VendAgentEndpoint mints an agent+endpoint (or a persona-scoped endpoint) in ONE transaction, so a
// failure minting the endpoint can never orphan a freshly created agent. Two modes:
//
//   - No persona (PersonaID == ""): creates a new agent named Name and vends an agent-level endpoint
//     on it. Agent create + endpoint create commit together or not at all.
//   - With a persona (PersonaID != ""): resolves the persona within the vending human's ownership and
//     vends the endpoint on the persona's OWN backing agent (Name is ignored), binding persona_id.
//     Because the endpoint reuses the persona's agent, the bound persona always backs the SAME agent
//     the endpoint is vended for. A persona that is unknown or owned by another human yields no row →
//     ErrNotFound, so a vend can never bind a foreign persona or one that backs a different agent.
//
// Governing: ADR-0008 (URL + credential = the grant, minted atomically), ADR-0009 (persona_id scopes
// a vended endpoint to a persona of the same agent), SPEC-0013 REQ "Endpoints View and Vend Modal".
func (s *Store) VendAgentEndpoint(ctx context.Context, p VendParams) (VendResult, error) {
	// An out-of-range default lease is refused before the transaction opens, so it mints nothing.
	if p.DefaultLeaseTTLSeconds != nil {
		if err := lease.ValidateDefault(*p.DefaultLeaseTTLSeconds); err != nil {
			return VendResult{}, err
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return VendResult{}, fmt.Errorf("store: vend begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once committed; rolls back on any early return

	var agentID, agentName string
	var personaID any // nil → persona_id NULL
	if p.PersonaID != "" {
		// Owner-scoped join: an unknown or cross-owner persona returns no row (ErrNotFound), so the
		// binding can never reach another human's persona, and the endpoint is always vended on the
		// persona's own agent — the same-agent invariant holds by construction, never by trust.
		err = tx.QueryRow(ctx, `
			SELECT a.id::text, a.name
			FROM personas pe JOIN agents a ON a.id = pe.agent_id
			WHERE pe.id = $1 AND pe.owner_human_id = $2`,
			p.PersonaID, p.OwnerHumanID,
		).Scan(&agentID, &agentName)
		if errors.Is(err, pgx.ErrNoRows) {
			return VendResult{}, ErrNotFound
		}
		if err != nil {
			return VendResult{}, fmt.Errorf("store: vend resolve persona: %w", err)
		}
		personaID = p.PersonaID
	} else {
		err = tx.QueryRow(ctx, `
			INSERT INTO agents (owner_human_id, name)
			VALUES ($1, $2)
			RETURNING id::text, name`,
			p.OwnerHumanID, p.Name,
		).Scan(&agentID, &agentName)
		if err != nil {
			return VendResult{}, fmt.Errorf("store: vend create agent: %w", err)
		}
	}

	ep, err := createEndpoint(ctx, tx, agentID, p.CredHash, p.CredPrefix, p.Slug, p.Queues, p.Verbs, personaID, p.ExpiresAt, p.WebhookMax, p.WebhookSourceTypes, p.WebhookQueues)
	if err != nil {
		return VendResult{}, fmt.Errorf("store: vend create endpoint: %w", err)
	}
	if len(p.ReplayTargets) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE endpoints SET replay_targets = $2 WHERE id = $1`,
			ep.ID, p.ReplayTargets); err != nil {
			return VendResult{}, fmt.Errorf("store: vend replay targets: %w", err)
		}
	}
	if p.DefaultLeaseTTLSeconds != nil {
		if _, err := tx.Exec(ctx, `UPDATE endpoints SET default_lease_ttl_seconds = $2 WHERE id = $1`,
			ep.ID, *p.DefaultLeaseTTLSeconds); err != nil {
			return VendResult{}, fmt.Errorf("store: vend default lease: %w", err)
		}
		ep.DefaultLeaseTTLSeconds = p.DefaultLeaseTTLSeconds
	}
	if err := tx.Commit(ctx); err != nil {
		return VendResult{}, fmt.Errorf("store: vend commit: %w", err)
	}
	return VendResult{AgentName: agentName, Endpoint: ep}, nil
}

// ListEndpoints returns an agent's endpoints, newest first.
func (s *Store) ListEndpoints(ctx context.Context, agentID string) ([]Endpoint, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, agent_id::text, slug, credential_prefix, scope_queues, scope_verbs, mutability, state, created_at, last_seen_at, expires_at,
		       default_lease_ttl_seconds, transport, `+endpointPresenceColumns+`
		FROM endpoints WHERE agent_id = $1 ORDER BY created_at DESC`, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Endpoint
	for rows.Next() {
		var e Endpoint
		if err := rows.Scan(&e.ID, &e.AgentID, &e.Slug, &e.CredentialPrefix, &e.ScopeQueues, &e.ScopeVerbs, &e.Mutability, &e.State, &e.CreatedAt, &e.LastSeenAt, &e.ExpiresAt,
			&e.DefaultLeaseTTLSeconds, &e.Transport, &e.Presence.Shift, &e.Presence.Override,
			&e.Presence.OverrideUntil, &e.Presence.OverrideSetAt, &e.Presence.OverrideBy, &e.Presence.Seen,
			&e.Presence.ChangedAt, &e.Presence.ChangedBy); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// EndpointCard is the operator Endpoints-view projection of a vended endpoint (SPEC-0013 REQ
// "Endpoints View and Vend Modal"): the endpoint enriched with its agent's name and, when personas
// are enabled, the bound persona's name. It never carries the credential — only its non-secret
// display prefix — so the cards can render without ever touching a reversible secret.
type EndpointCard struct {
	ID               string
	AgentID          string
	AgentName        string
	PersonaID        string // "" when no persona is bound — seeds the re-vend wizard (SPEC-0015)
	PersonaName      string // "" when no persona is bound (or personas are disabled)
	Slug             string
	CredentialPrefix string
	ScopeQueues      []string
	ScopeVerbs       []string
	State            string
	CreatedAt        time.Time
	RevokedAt        *time.Time // set once the endpoint was killed (revoke), for the dimmed card stamp
	LastSeenAt       *time.Time // nil until the credential first authenticates
	// ExpiresAt is the optional vend-time credential lifetime the card's countdown renders from;
	// nil = valid until revoked. Governing: SPEC-0016 REQ "Credential Lifetime".
	ExpiresAt *time.Time
	// ReplayTargets are the endpoint's owned replay destinations (SPEC-0033 REQ "Owned Replay
	// Targets"), shown only to the owning human.
	ReplayTargets []string
	// DefaultLeaseTTLSeconds is the endpoint's default claim lease; nil = the server default.
	// Governing: ADR-0043, SPEC-0007 REQ "Endpoint Default Lease".
	DefaultLeaseTTLSeconds *int
	// Presence is the stored presence state read in the same row as the card, for the board's
	// presence display (SPEC-0022 REQ "Operator Presence Controls"). Governing: ADR-0027.
	Presence EndpointPresence
}

// ListEndpointCards returns every endpoint owned by a human (via its agents), enriched with the
// backing agent name and bound persona name, active endpoints first then newest-first. It scopes
// strictly by owner_human_id so one operator can never see another's endpoints.
// Governing: SPEC-0013 REQ "Endpoints View and Vend Modal", SPEC-0007 REQ "Human as Accountable
// Principal".
func (s *Store) ListEndpointCards(ctx context.Context, ownerHumanID string) ([]EndpointCard, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT e.id::text, e.agent_id::text, ag.name, COALESCE(p.id::text, ''), COALESCE(p.name, ''),
		       e.slug, e.credential_prefix, e.scope_queues, e.scope_verbs,
		       e.state, e.created_at, e.revoked_at, e.last_seen_at, e.expires_at, e.replay_targets,
		       e.default_lease_ttl_seconds, e.shift, COALESCE(e.presence_override, ''), e.override_until,
		       e.override_set_at, COALESCE(e.override_by, ''), e.presence_seen, e.presence_changed_at,
		       COALESCE(e.presence_changed_by, '')
		FROM endpoints e
		JOIN agents ag ON ag.id = e.agent_id
		LEFT JOIN personas p ON p.id = e.persona_id
		WHERE ag.owner_human_id = $1
		ORDER BY (e.state = 'active') DESC, e.created_at DESC`, ownerHumanID)
	if err != nil {
		return nil, fmt.Errorf("store: list endpoint cards: %w", err)
	}
	defer rows.Close()
	var out []EndpointCard
	for rows.Next() {
		var c EndpointCard
		if err := rows.Scan(&c.ID, &c.AgentID, &c.AgentName, &c.PersonaID, &c.PersonaName, &c.Slug,
			&c.CredentialPrefix, &c.ScopeQueues, &c.ScopeVerbs, &c.State, &c.CreatedAt,
			&c.RevokedAt, &c.LastSeenAt, &c.ExpiresAt, &c.ReplayTargets, &c.DefaultLeaseTTLSeconds, &c.Presence.Shift,
			&c.Presence.Override, &c.Presence.OverrideUntil, &c.Presence.OverrideSetAt, &c.Presence.OverrideBy,
			&c.Presence.Seen, &c.Presence.ChangedAt, &c.Presence.ChangedBy); err != nil {
			return nil, fmt.Errorf("store: scan endpoint card: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// EndpointReplayTargets returns the replay targets an active endpoint owns, in vend order. It is
// keyed by the endpoint id alone because its one caller passes the AUTHENTICATED endpoint's own id:
// an endpoint can only ever read its own list. An unknown or inactive endpoint is ErrNotFound.
// Governing: ADR-0038, SPEC-0033 REQ "Owned Replay Targets".
func (s *Store) EndpointReplayTargets(ctx context.Context, endpointID string) ([]string, error) {
	var targets []string
	err := s.pool.QueryRow(ctx,
		`SELECT replay_targets FROM endpoints WHERE id = $1 AND state = 'active'`, endpointID,
	).Scan(&targets)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: endpoint replay targets: %w", err)
	}
	return targets, nil
}

// RevokeEndpoint marks an endpoint revoked, but only if it belongs to the given human (via its agent).
// Revoke = invalidate credential + unroute; instant and total (ADR-0008). The OAuth cascade runs in
// the SAME transaction: every token minted onto the endpoint is revoked and every unspent code is
// force-expired, so the one act atomically kills the static bearer, the OAuth credentials, and (via
// the caller's endpointRevoked hook) the live MCP sessions. Governing: SPEC-0016 REQ "Revocation
// Cascade" ("endpoint revoke atomically kills tokens, codes, sessions, and the endpoint").
func (s *Store) RevokeEndpoint(ctx context.Context, endpointID, ownerHumanID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: revoke endpoint begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once committed; rolls back on any early return

	ct, err := tx.Exec(ctx, `
		UPDATE endpoints SET state = 'revoked', revoked_at = now()
		WHERE id = $1 AND state = 'active'
		  AND agent_id IN (SELECT id FROM agents WHERE owner_human_id = $2)`,
		endpointID, ownerHumanID)
	if err != nil {
		return err
	}
	if ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	if err := revokeEndpointOAuth(ctx, tx, []string{endpointID}); err != nil {
		return err
	}
	closed, err := deadLetterEndpointTodos(ctx, tx, []string{endpointID})
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: revoke endpoint commit: %w", err)
	}
	s.countRevokedAttempts(closed)
	return nil
}

// DeleteEndpoint permanently removes a REVOKED endpoint the given human owns (via its agent),
// clearing a dead card from the Endpoints view, and then garbage-collects the backing agent when the
// delete leaves it fully orphaned. The endpoint delete is doubly constrained in the write:
// state='revoked' so an active grant can never be removed without first being revoked (which is what
// tears down live MCP sessions), and ownership via the agent's owner_human_id so one human can never
// delete another's endpoint. The endpoint's child endpoint_webhooks rows cascade with it. A zero-row
// result — not found, not owned, or still active — reports ErrNotFound.
//
// A vend mints an agent alongside its endpoint (VendAgentEndpoint), so deleting the last endpoint
// would otherwise strand that agent forever. The agent is therefore GC'd in the same transaction —
// but ONLY when nothing still accounts to it: no remaining endpoints, no persona is a face of it,
// and no friend edge is backed by it. If any of those still reference it, the agent is left intact,
// so authored personas are never collaterally destroyed. The persona and friend-edge guards also mean
// this can never trigger the agents→personas / agents→friend_edges ON DELETE side effects. Both
// writes are ownership-scoped in the same statement.
//
// The endpoint's todos go with it. Under ADR-0022 todos.endpoint_id is NOT NULL with no sentinel and
// no nullable escape hatch, so a todo has nowhere to live once its owning endpoint is gone: the FK's
// ON DELETE CASCADE is not a policy choice layered on top of the schema, it is the only behaviour the
// schema admits. That makes the endpoint the unit of tenancy AND of erasure — deleting one erases the
// work that belonged to it, which is what SPEC-0007 asks for ("MUST remove its row and any records
// that belong to it"). Operators who need the audit trail must keep the revoked endpoint rather than
// delete it; deletion is explicitly a housekeeping action, never a required step.
//
// This is also why there is NO todo-ownership guard on the GC below, though the shape of the other
// three guards invites one. It would be dead code: an agent-owned todo carries owner "agent:<id>"
// (mcp.owner), and the same call pins it to that agent's own endpoint, so every todo owned by this
// agent lives on one of this agent's endpoints. By the time the `endpoints` guard passes there are
// none left, and the cascade has already removed every such row. A guard that can never fire reads as
// protection that does not exist.
// Governing: ADR-0022, SPEC-0007 REQ "Permanent Deletion of Revoked Endpoints", REQ "Database
// Operation Standards"; SPEC-0013 REQ "Endpoints View and Vend Modal".
func (s *Store) DeleteEndpoint(ctx context.Context, endpointID, ownerHumanID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: delete endpoint begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once committed; rolls back on any early return

	var agentID string
	err = tx.QueryRow(ctx, `
		DELETE FROM endpoints
		WHERE id = $1 AND state = 'revoked'
		  AND agent_id IN (SELECT id FROM agents WHERE owner_human_id = $2)
		RETURNING agent_id::text`,
		endpointID, ownerHumanID,
	).Scan(&agentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: delete endpoint: %w", err)
	}

	// GC the now-possibly-orphaned backing agent. Every NOT EXISTS guard must hold, so an agent that
	// backs a persona, backs a friend edge, or has another endpoint survives untouched — the delete
	// only reaps agents with nothing left to account for. See the doc comment for why todo ownership
	// is deliberately not among the guards.
	if _, err := tx.Exec(ctx, `
		DELETE FROM agents AS a
		WHERE a.id = $1 AND a.owner_human_id = $2
		  AND NOT EXISTS (SELECT 1 FROM endpoints    e WHERE e.agent_id = a.id)
		  AND NOT EXISTS (SELECT 1 FROM personas     p WHERE p.agent_id = a.id)
		  AND NOT EXISTS (SELECT 1 FROM friend_edges f WHERE f.from_agent_id = a.id)`,
		agentID, ownerHumanID,
	); err != nil {
		return fmt.Errorf("store: gc orphan agent: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: delete endpoint commit: %w", err)
	}
	return nil
}

// EndpointByCredHash resolves an active endpoint from a presented credential hash, for agent auth.
// Returns ErrNotFound for unknown, revoked, or expired credentials — an expired endpoint fails auth
// identically to a revoked one, even before the reaper's next tick flips its row, so a passed
// expiry can never be spent. Governing: SPEC-0016 REQ "Credential Lifetime" (scenario "Expiry
// enforcement"), SPEC-0007 REQ "Instant, Total Revocation".
func (s *Store) EndpointByCredHash(ctx context.Context, credHash string) (AuthEndpoint, error) {
	var a AuthEndpoint
	err := s.pool.QueryRow(ctx, `
		SELECT e.id::text, e.agent_id::text, ag.name, ag.owner_human_id::text, e.slug, e.scope_queues, e.scope_verbs,
		       e.webhook_max, e.webhook_source_types, e.webhook_queues, e.default_lease_ttl_seconds,
		       COALESCE(e.persona_id::text, '')
		FROM endpoints e JOIN agents ag ON ag.id = e.agent_id
		WHERE e.credential_hash = $1 AND e.state = 'active'
		  AND (e.expires_at IS NULL OR e.expires_at > now())`,
		credHash,
	).Scan(&a.ID, &a.AgentID, &a.AgentName, &a.OwnerHumanID, &a.Slug, &a.ScopeQueues, &a.ScopeVerbs,
		&a.WebhookMax, &a.WebhookSourceTypes, &a.WebhookQueues, &a.DefaultLeaseTTLSeconds, &a.PersonaID)
	if errors.Is(err, pgx.ErrNoRows) {
		return AuthEndpoint{}, ErrNotFound
	}
	return a, err
}

// ExpireEndpoints flips every active endpoint whose expiry has passed to state='revoked'
// (revoked_at stamped) and returns the affected ids so the caller can tear down live MCP sessions
// (server reaper → CloseEndpointSessions), exactly like a web-UI revoke. Expiry deliberately
// REUSES the SPEC-0007 revocation lifecycle rather than inventing an "expired" state: credentials
// are already dead at auth (EndpointByCredHash), the card dims like any killed endpoint, and a
// second call returns nothing (the rows are no longer active). The OAuth cascade rides the same
// transaction — an expired endpoint's tokens and codes die with it, exactly as a revoke's do —
// so expiry and revocation stay ONE lifecycle from every credential's point of view. Governing:
// SPEC-0016 REQ "Credential Lifetime", REQ "Revocation Cascade", SPEC-0007 REQ "Instant, Total
// Revocation", ADR-0019.
func (s *Store) ExpireEndpoints(ctx context.Context) ([]string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("store: expire endpoints begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once committed; rolls back on any early return

	rows, err := tx.Query(ctx, `
		UPDATE endpoints SET state = 'revoked', revoked_at = now()
		WHERE state = 'active' AND expires_at IS NOT NULL AND expires_at <= now()
		RETURNING id::text`)
	if err != nil {
		return nil, fmt.Errorf("store: expire endpoints: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: scan expired endpoint: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: expire endpoints rows: %w", err)
	}
	closed, err := deadLetterEndpointTodos(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	if err := revokeEndpointOAuth(ctx, tx, ids); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("store: expire endpoints commit: %w", err)
	}
	s.countRevokedAttempts(closed)
	return ids, nil
}

// EndpointOwner resolves the human who owns an endpoint (endpoint → agent → owner_human_id).
// The SSE publisher uses it to scope the endpoint_seen live frame to the owning human's streams
// (SPEC-0013: the event stream is "scoped to the human's own data"). Returns ErrNotFound for
// unknown ids so callers can fail closed rather than broadcasting.
func (s *Store) EndpointOwner(ctx context.Context, endpointID string) (string, error) {
	var owner string
	err := s.pool.QueryRow(ctx, `
		SELECT ag.owner_human_id::text
		FROM endpoints e JOIN agents ag ON ag.id = e.agent_id
		WHERE e.id = $1`, endpointID).Scan(&owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return owner, err
}

// TouchEndpoint stamps an endpoint's last_seen_at, recording that its credential just authenticated
// successfully, and fires the endpoint-seen hook after the stamp commits (the SPEC-0013
// endpoint_seen typed SSE event). Governing: SPEC-0014 REQ "Bearer Authentication Bound to the
// Vended Endpoint", SPEC-0013 REQ "Live Updates and Toasts".
func (s *Store) TouchEndpoint(ctx context.Context, endpointID string) error {
	var seenAt time.Time
	err := s.pool.QueryRow(ctx,
		`UPDATE endpoints SET last_seen_at = now() WHERE id = $1 RETURNING last_seen_at`,
		endpointID).Scan(&seenAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// Endpoint vanished between auth and stamp: nothing to record, nothing to announce.
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: touch endpoint: %w", err)
	}
	s.fireEndpointSeenHook(endpointID, seenAt)
	return nil
}

// KnownQueues returns every distinct queue name the store knows — queues todos have ridden plus
// queues scoped onto vended endpoints — sorted for stable display. The vend modal offers these as
// its scoped-queue toggle chips (SPEC-0013 REQ "Endpoints View and Vend Modal": queues are chosen
// via toggle chips, per the Endpoints design canvas). Queues are a global namespace (SPEC-0003),
// so the enumeration is not per-owner; it reveals only names already visible on the shared Board.
func (s *Store) KnownQueues(ctx context.Context) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT DISTINCT q FROM (
			SELECT queue AS q FROM todos
			UNION ALL
			SELECT unnest(scope_queues) FROM endpoints
		) AS qs
		-- quarantine is reserved (SPEC-0026 REQ-6): never offered as a queue to scope onto an endpoint.
		WHERE q <> 'quarantine'
		ORDER BY q`)
	if err != nil {
		return nil, fmt.Errorf("store: known queues: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var q string
		if err := rows.Scan(&q); err != nil {
			return nil, fmt.Errorf("store: scan known queue: %w", err)
		}
		out = append(out, q)
	}
	return out, rows.Err()
}
