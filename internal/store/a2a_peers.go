package store

// A2A peers: registration in one transaction, the auth descriptor at rest, and the owner-scoped
// reads the peer surfaces list.
//
// A peer IS an agent plus an endpoint whose transport marker is `a2a` (ADR-0059): it inherits
// routes, grants, exclusive delivery and leases because every delivery path already resolves an
// endpoint, and the only new state is the card and the auth descriptor, both cached on the agent's
// runtime_meta (the "a2a" key — see AgentCardCache in agents.go).
//
// Governing: ADR-0059 (external A2A agents register by agent card), SPEC-0039 REQ "Peer
// Registration", REQ "Peer Auth Descriptor", REQ "Peer Health and Visibility" (the listing's
// fields), REQ "Database Operation Standards".
//
// @joestump 12/21/2026 - Added the oidc auth descriptor (#679): the client id and token endpoint
//   ride beside the sealed client secret through registration and the owner-scoped reads.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Peer auth schemes this store holds. The wire meaning lives in internal/a2a (ApplyPeerAuth); the
// store only needs to tell "no descriptor" from a scheme that carries a secret.
const (
	PeerAuthSchemeBearer = "bearer"
	PeerAuthSchemeAPIKey = "api_key"
	// PeerAuthSchemeOIDC is the client-credentials scheme (#679): the descriptor carries the
	// client id and the token endpoint beside the sealed client secret, and every use exchanges
	// them for a fresh access token.
	PeerAuthSchemeOIDC = "oidc"
)

// ErrInvalidPeerAuthDescriptor is an auth descriptor the store refuses to hold: an unknown scheme,
// an api_key scheme with no header name, or a scheme with an empty secret. The message names the
// condition and never the secret.
var ErrInvalidPeerAuthDescriptor = errors.New("store: invalid peer auth descriptor")

// ErrPeerNameTaken is a registration that would give one human two peers with the same name,
// compared case-insensitively. Names are how operators and routing rules refer to a peer, so two
// peers answering to one name make every rule that names it ambiguous. The check is in
// RegisterA2APeer's transaction under a per-owner advisory lock, so two concurrent registrations of
// one name cannot both pass it. A revoked peer still holds its name (it is still listed and still
// resolvable by it); only REMOVING the peer (RemoveA2APeer, a hard delete) frees the name.
// Governing: SPEC-0039 REQ "Peer Registration" (a rerun never leaves duplicates), REQ "Peer
// Removal".
var ErrPeerNameTaken = errors.New("store: a peer with that name is already registered")

// PeerAuthInput is a descriptor as the registration caller hands it over: plaintext secret, once.
type PeerAuthInput struct {
	Scheme string
	Header string
	Secret string
	// ClientID and TokenURL are the oidc scheme's two ends (#679): the client id of the
	// client-credentials grant and the token endpoint it is exchanged at.
	ClientID string
	TokenURL string
}

// PeerAuthSecret is a descriptor opened for use: the plaintext secret, for the one caller about to
// dial the peer. It is never marshalled and never logged.
type PeerAuthSecret struct {
	Scheme   string
	Header   string
	Secret   string
	ClientID string
	TokenURL string
}

// sealPeerAuth validates and seals a descriptor for storage. No descriptor ("" scheme) is nil, nil
// error. A descriptor requires the credential envelope: like a notify-hook secret, a peer's secret
// is never stored in plaintext, so no key means no descriptor.
func (s *Store) sealPeerAuth(in PeerAuthInput) (*PeerAuthDescriptor, error) {
	in.Scheme = strings.ToLower(strings.TrimSpace(in.Scheme))
	if in.Scheme == "" || in.Scheme == "none" {
		if strings.TrimSpace(in.Secret) != "" {
			return nil, fmt.Errorf("%w: a scheme of none carries no secret", ErrInvalidPeerAuthDescriptor)
		}
		return nil, nil
	}
	d := &PeerAuthDescriptor{
		Scheme:   in.Scheme,
		Header:   strings.TrimSpace(in.Header),
		ClientID: strings.TrimSpace(in.ClientID),
		TokenURL: strings.TrimSpace(in.TokenURL),
	}
	switch in.Scheme {
	case PeerAuthSchemeBearer:
	case PeerAuthSchemeAPIKey:
		if d.Header == "" {
			return nil, fmt.Errorf("%w: an api_key descriptor requires a header name", ErrInvalidPeerAuthDescriptor)
		}
	case PeerAuthSchemeOIDC:
		// The exchange needs both ends: the client id and the token endpoint it is posted to.
		if d.ClientID == "" {
			return nil, fmt.Errorf("%w: an oidc descriptor requires a client id", ErrInvalidPeerAuthDescriptor)
		}
		if d.TokenURL == "" {
			return nil, fmt.Errorf("%w: an oidc descriptor requires a token url", ErrInvalidPeerAuthDescriptor)
		}
	default:
		return nil, fmt.Errorf("%w: scheme must be bearer, api_key or oidc", ErrInvalidPeerAuthDescriptor)
	}
	if in.Secret == "" {
		return nil, fmt.Errorf("%w: a %s descriptor requires a secret", ErrInvalidPeerAuthDescriptor, in.Scheme)
	}
	if s.secretCipher == nil {
		return nil, ErrSecretCipherRequired
	}
	sealed, err := s.secretCipher.Encrypt(in.Secret)
	if err != nil {
		return nil, fmt.Errorf("store: seal peer auth secret: %w", err)
	}
	d.Secret = sealed
	return d, nil
}

// RegisterPeerParams carries a registration: the owning human, the card the caller already fetched
// and validated, the optional auth descriptor (plaintext, sealed here), and the pre-minted endpoint
// material — the same split as VendParams: the plaintext credential never enters the store.
type RegisterPeerParams struct {
	OwnerHumanID string
	// Name and Description become the backing agent's; the caller takes them from the card unless
	// the human named the peer.
	Name        string
	Description string
	// Card is the fetched card cache (document, source URL, fetch time). Its Auth is ignored: the
	// descriptor comes from AuthInput and is sealed here.
	Card AgentCardCache
	// Auth is the human-supplied descriptor. A zero value registers the peer with none.
	Auth PeerAuthInput

	CredHash   string
	CredPrefix string
	Slug       string
	Queues     []string
	Verbs      []string
}

// RegisterA2APeer creates a peer — the backing agent (card and descriptor cached on it) and its
// endpoint with transport = a2a — in ONE transaction, so a bad write can leave neither half: a
// half-registered peer cannot exist. The card's shape is validated before anything is written by
// the registration caller (internal/a2a.CardFetcher); here the cache envelope and the descriptor
// are. A name that one of the caller's live peers already carries is refused with ErrPeerNameTaken
// (see the duplicate-name note there and the lock below). Governing: SPEC-0039 REQ "Peer
// Registration", REQ "Database Operation Standards"; ADR-0008 (URL + credential = the grant, minted
// atomically).
func (s *Store) RegisterA2APeer(ctx context.Context, p RegisterPeerParams) (VendResult, error) {
	auth, err := s.sealPeerAuth(p.Auth)
	if err != nil {
		return VendResult{}, err
	}
	card := p.Card
	card.Auth = auth
	if err := validateAgentCardCache(card); err != nil {
		return VendResult{}, err
	}
	envelope, err := json.Marshal(card)
	if err != nil {
		return VendResult{}, fmt.Errorf("store: encode agent card cache: %w", err)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return VendResult{}, fmt.Errorf("store: register peer begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once committed; rolls back on any early return

	// One peer per name per human while it exists (SPEC-0039 REQ "Peer Registration"). agents.name
	// carries no unique constraint — personas and plain agents share the column — so the lock is
	// what makes this check-then-insert race-safe: it serializes concurrent registrations by the
	// same owner until commit or rollback, and two different humans never contend. A caller
	// rerunning a vend therefore gets ErrPeerNameTaken instead of a second peer. Every peer row
	// holds its name, revoked or not; removing it (RemoveA2APeer) is what frees the name. The card
	// URL is deliberately NOT a uniqueness key: the same card registered under two names is two
	// distinct peers.
	if p.Name != "" {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, p.OwnerHumanID); err != nil {
			return VendResult{}, fmt.Errorf("store: register peer name lock: %w", err)
		}
		var taken bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM agents ag
				JOIN endpoints e ON e.agent_id = ag.id
				WHERE ag.owner_human_id = $1
				  AND e.transport = $2
				  AND lower(ag.name) = lower($3))`,
			p.OwnerHumanID, TransportA2A, p.Name).Scan(&taken); err != nil {
			return VendResult{}, fmt.Errorf("store: register peer name check: %w", err)
		}
		if taken {
			return VendResult{}, fmt.Errorf("%w: %q", ErrPeerNameTaken, p.Name)
		}
	}

	// The card and the descriptor ride the agent from its first row, so the cache is never seen
	// absent on a peer. runtime_meta is NULLABLE, so a non-peer agent is unaffected.
	var agentID string
	err = tx.QueryRow(ctx, `
		INSERT INTO agents (owner_human_id, name, description, runtime_meta)
		VALUES ($1, $2, NULLIF($3, ''), jsonb_build_object('a2a', $4::jsonb))
		RETURNING id::text`,
		p.OwnerHumanID, p.Name, p.Description, envelope,
	).Scan(&agentID)
	if err != nil {
		return VendResult{}, fmt.Errorf("store: register peer agent: %w", err)
	}

	// The endpoint is vended like any other, then marked in the same transaction: the marker is
	// owner intent set at registration (SPEC-0039 REQ "Transport Marker").
	ep, err := createEndpoint(ctx, tx, agentID, p.CredHash, p.CredPrefix, p.Slug, p.Queues, p.Verbs, nil, nil, 0, nil, nil)
	if err != nil {
		return VendResult{}, err
	}
	ep.Transport, err = setTransportTx(ctx, tx, ep.ID, TransportA2A)
	if err != nil {
		return VendResult{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return VendResult{}, fmt.Errorf("store: register peer commit: %w", err)
	}
	return VendResult{AgentName: p.Name, Endpoint: ep}, nil
}

// RemoveA2APeer deletes a peer outright — its endpoint row, and the backing agent when nothing else
// still refers to it — and returns the agent id the endpoint belonged to (for the caller's session
// teardown and log line). Hard delete, not a state flip: the operator's removal must take the
// stored credential, the sealed auth descriptor and the cached card WITH IT, not merely disable
// them, so that a removed peer is unrecoverably gone and a rerun of the removal cannot resurrect or
// duplicate anything. A peer in any state (active or revoked) can be removed; a peer that is
// already gone, unknown, malformed, or someone else's is ErrNotFound.
//
// What goes with the row is what the schema's ON DELETE CASCADE clauses already promise (the same
// doctrine as DeleteEndpoint and SPEC-0007): its todos are erased (ADR-0022: a todo has no home
// without its endpoint), its OAuth tokens and codes, its webhook self-management rows and the
// webhook_routes that fanned someone else's deliveries into it, its notify hooks, its relay health,
// scope widenings and events. Routing rules need no rewriting: jq rules are evaluated on every
// delivery against the LIVE target set (ResolveWebhookTargets), so a rule that named this peer
// simply matches nothing once the row is gone. In-flight todos are erased, not dead-lettered;
// an operator who wants failed rows kept revokes the endpoint and leaves it revoked, because
// revocation's dead-letters stay pinned to the endpoint and removal cascades them away too
// (removal still takes a revoked peer, so a revoke-then-remove retire needs no un-revoke step).
//
// The transport predicate keeps this method to peers: it cannot delete a vended worker endpoint
// (those are revoked then deleted through the endpoint API's own paths). The agent is GC'd only
// when it backs no remaining endpoint, persona or friend edge, mirroring DeleteEndpoint so an
// authored persona is never collaterally destroyed.
// Governing: SPEC-0039 REQ "Peer Removal"; ADR-0059; ADR-0022; SPEC-0007 REQ "Database Operation
// Standards".
func (s *Store) RemoveA2APeer(ctx context.Context, endpointID, ownerHumanID string) (agentID string, err error) {
	if !isUUID(endpointID) || !isUUID(ownerHumanID) {
		return "", ErrNotFound
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("store: remove peer begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // no-op once committed; rolls back on any early return

	err = tx.QueryRow(ctx, `
		DELETE FROM endpoints
		WHERE id = $1 AND transport = $2
		  AND agent_id IN (SELECT id FROM agents WHERE owner_human_id = $3)
		RETURNING agent_id::text`,
		endpointID, TransportA2A, ownerHumanID,
	).Scan(&agentID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: remove peer endpoint: %w", err)
	}

	// GC the now-possibly-orphaned backing agent — the same three guards as DeleteEndpoint.
	if _, err := tx.Exec(ctx, `
		DELETE FROM agents AS a
		WHERE a.id = $1 AND a.owner_human_id = $2
		  AND NOT EXISTS (SELECT 1 FROM endpoints    e WHERE e.agent_id = a.id)
		  AND NOT EXISTS (SELECT 1 FROM personas     p WHERE p.agent_id = a.id)
		  AND NOT EXISTS (SELECT 1 FROM friend_edges f WHERE f.from_agent_id = a.id)`,
		agentID, ownerHumanID,
	); err != nil {
		return "", fmt.Errorf("store: remove peer gc agent: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("store: remove peer commit: %w", err)
	}
	return agentID, nil
}

// A2APeer is one registered peer as its owner sees it: the endpoint it IS, and what the card and
// descriptor cache say. There is no secret field by construction — the listing shows the scheme
// and never the secret after the one-time reveal (SPEC-0039 REQ "Peer Auth Descriptor").
type A2APeer struct {
	AgentID string
	// Name is the backing agent's name (the card's name at registration unless the human named it).
	Name             string
	EndpointID       string
	Slug             string
	CredentialPrefix string
	ScopeQueues      []string
	ScopeVerbs       []string
	State            string
	Transport        string
	CreatedAt        time.Time
	// Card is the cached document, verbatim; the caller projects it (internal/a2a.ProjectPeerCard).
	Card json.RawMessage
	// SourceURL is where the card was fetched from.
	SourceURL string
	// FetchedAt is when it was fetched (zero only on a row written outside registration).
	FetchedAt *time.Time
	// AuthScheme is the descriptor's scheme ("" when the peer has none); AuthHeader is the api_key
	// header name. AuthClientID and AuthTokenURL are the oidc scheme's two ends (#679), empty for
	// the other schemes.
	AuthScheme   string
	AuthHeader   string
	AuthClientID string
	AuthTokenURL string
	// Refresh is how the last refresh went: nil on a peer registered but never refreshed (the
	// registration fetch is then the card's whole history).
	Refresh *CardRefresh
	// Relay is the peer's relay health (SPEC-0040 REQ-5): the zero value on a peer never
	// relayed to. Relay.DisabledReason is the relay's own disable and outranks the reasons a
	// listing derives (see DisabledReason).
	Relay RelayHealth
}

// DisabledReason is why the peer cannot take delivery: "" when it can. `derived` is the reason
// the caller works out from the endpoint's state and the cached card (the card projection lives in
// internal/a2a). The relay's own disable takes precedence over it: a peer whose relays failed ten
// times in a row is disabled for THAT reason even if its card is also missing or invalid, because
// it is the reason its owner's manual action lifts and the one REQ-5 names. Governing: SPEC-0040
// REQ-5; SPEC-0039 REQ "Peer Health and Visibility".
func (p A2APeer) DisabledReason(derived string) string {
	if p.Relay.DisabledReason != "" {
		return p.Relay.DisabledReason
	}
	return derived
}

// relayHealthCols and relayHealthJoin carry a peer's relay health into every peer read. The join
// is a LEFT one: a peer never relayed to has no row, and every column coalesces to "none".
const (
	relayHealthCols = `h.last_relay_at, h.last_status, COALESCE(h.last_error, ''), COALESCE(h.consecutive_failures, 0),
	COALESCE(h.disabled_reason, ''), h.disabled_at`
	relayHealthJoin = `LEFT JOIN a2a_peer_relay_health h ON h.endpoint_id = e.id`
)

// setTransportTx is the transaction-scoped half of SetEndpointTransportForHuman: it sets
// the marker on an endpoint the caller has just created inside tx, with no ownership predicate
// (the row is not yet visible to anyone else).
func setTransportTx(ctx context.Context, tx pgx.Tx, endpointID, transport string) (string, error) {
	if transport != TransportMCP && transport != TransportA2A {
		return "", ErrInvalidTransport
	}
	var stored string
	err := tx.QueryRow(ctx, `UPDATE endpoints SET transport = $2 WHERE id = $1 RETURNING transport`,
		endpointID, transport).Scan(&stored)
	if err != nil {
		return "", fmt.Errorf("store: set endpoint transport: %w", err)
	}
	return stored, nil
}

const a2aPeerColumns = `e.id::text, ag.id::text, ag.name, e.slug, e.credential_prefix, e.scope_queues, e.scope_verbs,
	e.state, e.transport, e.created_at,
	COALESCE(ag.runtime_meta->'a2a'->'card', 'null'::jsonb),
	COALESCE(ag.runtime_meta->'a2a'->>'card_url', ''),
	NULLIF(ag.runtime_meta->'a2a'->>'fetched_at', '')::timestamptz,
	COALESCE(ag.runtime_meta->'a2a'->'auth'->>'scheme', ''),
	COALESCE(ag.runtime_meta->'a2a'->'auth'->>'header', ''),
	COALESCE(ag.runtime_meta->'a2a'->'auth'->>'client_id', ''),
	COALESCE(ag.runtime_meta->'a2a'->'auth'->>'token_url', ''),
	ag.runtime_meta->'a2a'->'refresh', ` + relayHealthCols

func scanA2APeer(row pgx.Row) (A2APeer, error) {
	var p A2APeer
	err := row.Scan(&p.EndpointID, &p.AgentID, &p.Name, &p.Slug, &p.CredentialPrefix, &p.ScopeQueues, &p.ScopeVerbs,
		&p.State, &p.Transport, &p.CreatedAt, &p.Card, &p.SourceURL, &p.FetchedAt,
		&p.AuthScheme, &p.AuthHeader, &p.AuthClientID, &p.AuthTokenURL, &p.Refresh,
		&p.Relay.LastRelayAt, &p.Relay.LastStatus, &p.Relay.LastError, &p.Relay.ConsecutiveFailures,
		&p.Relay.DisabledReason, &p.Relay.DisabledAt)
	if p.ScopeQueues == nil {
		p.ScopeQueues = []string{}
	}
	if err == nil && p.Refresh != nil && (p.Refresh.At.IsZero() || p.Refresh.Outcome != CardRefreshOK && p.Refresh.Outcome != CardRefreshFailed) {
		return A2APeer{}, fmt.Errorf("store: scan a2a peer: malformed card refresh state")
	}
	return p, err
}

// ListA2APeers returns the human's registered peers — their endpoints whose transport is a2a —
// newest first. It is scoped strictly by owner_human_id, so one operator never sees another's
// peers, and it reads no secret: only the descriptor's scheme and header.
func (s *Store) ListA2APeers(ctx context.Context, ownerHumanID string) ([]A2APeer, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+a2aPeerColumns+`
		FROM endpoints e JOIN agents ag ON ag.id = e.agent_id
	`+relayHealthJoin+`
		WHERE ag.owner_human_id = $1 AND e.transport = 'a2a'
		ORDER BY e.created_at DESC`, ownerHumanID)
	if err != nil {
		return nil, fmt.Errorf("store: list a2a peers: %w", err)
	}
	defer rows.Close()
	var out []A2APeer
	for rows.Next() {
		p, err := scanA2APeer(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan a2a peer: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// A2APeerForHuman returns one peer by its ENDPOINT id, only for the human who owns it. An endpoint
// that is unknown, owned by another human, or not an a2a peer is ErrNotFound — the same answer in
// every case, so a probe learns nothing about another human's endpoints.
func (s *Store) A2APeerForHuman(ctx context.Context, endpointID, ownerHumanID string) (A2APeer, error) {
	p, err := scanA2APeer(s.pool.QueryRow(ctx, `
		SELECT `+a2aPeerColumns+`
		FROM endpoints e JOIN agents ag ON ag.id = e.agent_id
	`+relayHealthJoin+`
		WHERE e.id = $1 AND ag.owner_human_id = $2 AND e.transport = 'a2a'`, endpointID, ownerHumanID))
	if errors.Is(err, pgx.ErrNoRows) {
		return A2APeer{}, ErrNotFound
	}
	if err != nil {
		return A2APeer{}, fmt.Errorf("store: get a2a peer: %w", err)
	}
	return p, nil
}

// A2APeerByID returns one peer by its ENDPOINT id with NO owner predicate, for code that holds only
// the endpoint a delivery names (the relay's post-failure card refresh). It is never a read
// surface: callers answer for a human go through A2APeerForHuman.
func (s *Store) A2APeerByID(ctx context.Context, endpointID string) (A2APeer, error) {
	p, err := scanA2APeer(s.pool.QueryRow(ctx, `
		SELECT `+a2aPeerColumns+`
		FROM endpoints e JOIN agents ag ON ag.id = e.agent_id
	`+relayHealthJoin+`
		WHERE e.id = $1 AND e.transport = 'a2a'`, endpointID))
	if errors.Is(err, pgx.ErrNoRows) {
		return A2APeer{}, ErrNotFound
	}
	if err != nil {
		return A2APeer{}, fmt.Errorf("store: get a2a peer by id: %w", err)
	}
	return p, nil
}

// PeerAuthForHuman opens a peer's auth descriptor for an outbound call to it: the plaintext
// secret, for the caller about to dial. Keyed by the peer's endpoint id and scoped to its owner.
// A peer with no descriptor is a zero PeerAuthSecret and no error. Like a notify-hook secret, a
// descriptor that is not sealed ciphertext is refused (ErrSecretNotSealed): nothing in this
// package writes one.
func (s *Store) PeerAuthForHuman(ctx context.Context, endpointID, ownerHumanID string) (PeerAuthSecret, error) {
	// The ownership check first: another human's endpoint is ErrNotFound before anything is opened.
	if _, err := s.A2APeerForHuman(ctx, endpointID, ownerHumanID); err != nil {
		return PeerAuthSecret{}, err
	}
	return s.OpenPeerAuth(ctx, endpointID)
}

// OpenPeerAuth is PeerAuthForHuman with no owner predicate, for the caller that already holds the
// endpoint a delivery named: the card refresher (internal/a2a.Refresher), which re-fetches the card
// with the peer's descriptor. It is never a read surface for a human.
func (s *Store) OpenPeerAuth(ctx context.Context, endpointID string) (PeerAuthSecret, error) {
	var stored *string
	err := s.pool.QueryRow(ctx, `
		SELECT ag.runtime_meta->'a2a'->'auth'->>'secret'
		FROM endpoints e JOIN agents ag ON ag.id = e.agent_id
	`+relayHealthJoin+`
		WHERE e.id = $1 AND e.transport = 'a2a'`, endpointID,
	).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return PeerAuthSecret{}, ErrNotFound
	}
	if err != nil {
		return PeerAuthSecret{}, fmt.Errorf("store: get peer auth: %w", err)
	}
	if stored == nil {
		return PeerAuthSecret{}, nil
	}
	if s.secretCipher == nil {
		return PeerAuthSecret{}, ErrSecretCipherRequired
	}
	if !strings.HasPrefix(*stored, sealedSecretPrefix) {
		return PeerAuthSecret{}, ErrSecretNotSealed
	}
	plaintext, err := s.secretCipher.Decrypt(*stored)
	if err != nil {
		return PeerAuthSecret{}, fmt.Errorf("store: open peer auth secret: %w", err)
	}
	p, err := s.A2APeerByID(ctx, endpointID)
	if err != nil {
		return PeerAuthSecret{}, err
	}
	return PeerAuthSecret{
		Scheme: p.AuthScheme, Header: p.AuthHeader, Secret: plaintext,
		ClientID: p.AuthClientID, TokenURL: p.AuthTokenURL,
	}, nil
}

// PeerForRefresh is the refresher's peer read: scoped to the human when ownerHumanID is set, by
// endpoint id alone when it is empty (internal/a2a.Refresher).
func (s *Store) PeerForRefresh(ctx context.Context, endpointID, ownerHumanID string) (A2APeer, error) {
	if ownerHumanID == "" {
		return s.A2APeerByID(ctx, endpointID)
	}
	return s.A2APeerForHuman(ctx, endpointID, ownerHumanID)
}
