---
status: draft
date: 2026-12-16
implements: [ADR-0059]
requires: [SPEC-0003, SPEC-0007]
extends: [SPEC-0009]
related: [SPEC-0010, SPEC-0018, SPEC-0020, SPEC-0024]
---

# SPEC-0039: A2A Peers — External Agents Registered by Agent Card

## Graph Edges

- **Implements:** [ADR-0059](../../../adrs/ADR-0059-external-a2a-agents-register-by-agent-card.md) — external A2A agents register by agent card and become first-class routing targets
- **Requires:** [SPEC-0003](../todo-queue/spec.md) — the durable todo model a peer endpoint's todos ride; [SPEC-0007](../vended-endpoints/spec.md) — the endpoint substrate (credential, scope, lease) a peer inherits
- **Extends:** [SPEC-0009](../personas/spec.md) — Agent Cards as the discovery shape, extended from switchboard-hosted personas to externally-hosted peers
- **Related:** [SPEC-0010](../friending/spec.md) — the friend flow for switchboard-hosted personas; [SPEC-0018](../a2a-tasks/spec.md) — the A2A RPC surface a peer may also speak; [SPEC-0020](../event-routing/spec.md) — routing rules that select peers; [SPEC-0024](../notify-hooks/spec.md) — the delivery pattern relay reuses

## Overview

An **A2A peer** is an external agent runtime — kagent's gateway, or any A2A-speaking server — that an
owning human registers into switchboard by its [A2A](https://a2a-protocol.org/latest/specification/)
Agent Card URL. Registration fetches and caches the card, and creates an `agents` row plus an
`endpoints` row carrying an A2A transport marker, so the peer inherits everything a vended endpoint
has: scope queues, webhook routes, rule-action selectability, exclusive delivery, notify hooks, and
leases. See [ADR-0059](../../../adrs/ADR-0059-external-a2a-agents-register-by-agent-card.md).

Terms:

* **Peer**: one registered external agent, owned by exactly one human.
* **Card**: the peer's A2A Agent Card, fetched from its published URL and cached verbatim.
* **Transport marker**: the `endpoints.transport` column (`mcp` | `a2a`) selecting how todos pinned to
  the endpoint are woken — Channels doorbell for `mcp`, the A2A relay for `a2a`
  ([SPEC-0040](../agent-relay/spec.md)).

## Requirements

### Requirement: Peer Registration

An owning human MUST be able to register a peer by supplying a name and an Agent Card URL.
Registration MUST fetch the card through the shared SSRF validator (`internal/push.Validator`): HTTPS
required unless the operator's `PushAllowHTTP` opt-in is set, no userinfo in the URL, at most 2048
bytes, re-resolved at dial time, and redirects NOT followed. The fetched body MUST parse as exactly one
JSON value shaped as an A2A Agent Card (a `name` and a `url` are REQUIRED; `protocolVersion`,
`capabilities`, and `skills` are surfaced when present). A registration whose card fails validation
MUST fail with `invalid_argument` naming the rejected condition and MUST persist nothing.

A successful registration MUST, in one transaction, create the backing agent and its endpoint: the
endpoint's credential is minted like any vended endpoint's and revealed exactly once; the endpoint's
`transport` MUST be `a2a`; and its `scope_queues` MUST be whatever the human granted at registration.
The registration MUST also be reachable as an MCP verb family — `register_a2a_peer`,
`list_a2a_peers`, `refresh_a2a_peer`, `remove_a2a_peer` — grantable per endpoint like the notify-hook
verbs, and in the operator web UI.

A human's peer names MUST be unique, compared case-insensitively among that human's peers in any state
(an active or revoked peer still holds its name until it is removed). A registration carrying a name
one of the caller's peers already holds MUST fail with `conflict` (HTTP 409) naming the existing peer
(`existing_peer_id`, `existing_peer_slug`) and MUST persist nothing, so a rerun of a provisioning
command never leaves two active peers with one name. The Agent Card URL is NOT a uniqueness key: the
same card URL registered under distinct names creates distinct peers (see Concurrency Safety). Checking
and inserting MUST be atomic per owner so concurrent registrations of one name leave exactly one peer.

#### Scenario: Registration creates agent and endpoint together

- **WHEN** a human registers a peer with a valid card URL and grants it the queues `inbox` and `deploys`
- **THEN** the result carries the agent, the endpoint with its one-time credential, `transport = a2a`,
  and `scope_queues = ["inbox", "deploys"]`, and a subsequent `list_agents` shows the peer

#### Scenario: A card that does not parse is refused

- **WHEN** a registration's card URL returns a body that is not JSON, or JSON without a `name`
- **THEN** the call fails with `invalid_argument`, and no agent, endpoint, or card row is stored

#### Scenario: Private target is refused at registration

- **WHEN** a card URL's host resolves to a loopback or private address and no operator CIDR allowlist
  exempts it
- **THEN** the call fails with `invalid_argument` naming the rejected address class, and nothing is
  stored

#### Scenario: Registering a name already in use is refused

- **WHEN** a human registers a peer named `deploy-bot` and then registers again with the name
  `DEPLOY-BOT` (or `deploy-bot`)
- **THEN** the second registration fails with `conflict`, carries the existing peer's id and slug, and
  the human still has exactly one peer by that name

#### Scenario: Same card URL under a different name is a distinct peer

- **WHEN** a human registers the same Agent Card URL a second time under a different name
- **THEN** the registration succeeds and the human has two peers, each with its own endpoint and
  credential

### Requirement: Peer Removal

An owning human MUST be able to remove a peer through the operator API
(`DELETE /api/v1/peers/{ref}`, where `{ref}` is the endpoint id or slug) and the MCP verb
`remove_a2a_peer`. Removal is a **hard delete** of the peer endpoint: the stored credential, the sealed
auth descriptor, the cached card, and the relay health row MUST be gone, and the backing agent MUST be
garbage-collected when no endpoint, persona, or friend edge still refers to it. A removed peer MUST NOT
authenticate, appear in `list_a2a_peers`, or receive any further relayed todos, and its name MUST be
free to register again. Removing a peer in any state (active, disabled, revoked) MUST succeed; a
reference that does not belong to the caller, is not a peer, or was already removed MUST answer
`not_found`.

The consequences of the hard delete follow [ADR-0022](../../../adrs/ADR-0022-endpoint-lifecycle-and-revocation.md)
for every endpoint:

- **In-flight todos** pinned to the removed peer are erased with it (their rows cascade). An operator
  who needs visible dead-letter records MUST revoke the peer (`revoke_endpoint`) before removing it;
  revocation flips the endpoint to revoked and dead-letters its pending todos, after which removal
  deletes the endpoint and those dead-lettered todos with it.
- **Rules, webhook routes, and notify hooks naming the peer** cascade away or stop resolving: webhook
  routes targeting the endpoint are deleted with it, and routing rules run against the live resolved
  targets (active, vouched endpoints only), so a rule whose `endpoints` named the removed peer simply no
  longer matches it. The rule text itself is not rewritten.
- **OAuth tokens, authorization codes, and scope widenings** for the endpoint cascade away.

Removal MUST reuse the existing revoked-endpoint teardown so any live MCP session attached to the
peer is torn down.

#### Scenario: Removal deletes credential and stops relays

- **WHEN** a human removes a peer via `DELETE /api/v1/peers/{ref}`
- **THEN** the response carries `{"endpoint_id", "slug", "removed": true}`, the peer's credential hash no
  longer resolves to an endpoint, the sealed descriptor and card cache are gone, the peer is absent from
  `list_a2a_peers` (and from the MCP verb), and no further todo can be minted or relayed to it

#### Scenario: Removing a peer twice answers not_found

- **WHEN** a rerun of the provisioning command issues `DELETE /api/v1/peers/{ref}` for a peer already
  removed (by endpoint id, or by the slug of a removed peer)
- **THEN** the call answers 404 `not_found` with fixed prose, and the response never echoes the
  reference or any stored secret

#### Scenario: A removed name can be registered again

- **WHEN** a human removes a peer named `deploy-bot` and then registers `deploy-bot` again
- **THEN** the registration succeeds as a fresh peer with a new endpoint id and credential

#### Scenario: A revoked peer can be removed

- **WHEN** a human revokes a peer and then calls `DELETE /api/v1/peers/{ref}`
- **THEN** the removal succeeds and the peer's endpoint and agent are gone, as the retire path
  (`revoke`, then remove) expects

### Requirement: Peer Is an Endpoint

A registered peer MUST be an endpoint in every existing sense: rule actions MUST be able to name it in
`endpoints`, `exclusive` delivery MUST be able to select on its `scope_queues`, webhooks MUST be able
to route to it via `add_webhook_route`, and todos pinned to it MUST carry its `endpoint_id` under the
same tenant-isolation rules as any vended endpoint's. The peer MUST NOT grow a parallel target kind
that delivery paths have to learn separately.

#### Scenario: A peer is a routing target

- **WHEN** a webhook routes to a peer's endpoint and a delivery matches a rule naming that endpoint
- **THEN** exactly one todo is minted pinned to the peer's endpoint, indistinguishable in the store
  from a todo pinned to an `mcp` endpoint

#### Scenario: Exclusive delivery selects a peer

- **WHEN** two delivery targets both have `scope_queues` including `lane-m`, one an `mcp` endpoint and
  one an `a2a` peer, and an exclusive rule routes to `lane-m`
- **THEN** exactly one todo is minted, on the first candidate in target order whose scope grants the
  queue, whichever transport kind it is

### Requirement: Transport Marker

The `endpoints` table MUST carry a `transport` column with values `mcp` and `a2a`, defaulting to
`mcp`. Every existing endpoint created before this capability MUST read as `mcp`. The marker MUST
select the wake path for todos pinned to the endpoint: an `mcp` endpoint rings the Channels doorbell
([SPEC-0011](../channels/spec.md)); an `a2a` endpoint fires the relay
([SPEC-0040](../agent-relay/spec.md)). The marker MUST be set at registration and changeable only by
the owning human through the peer-management surface; changing it MUST NOT mutate any todo.

#### Scenario: Transport selects the wake path

- **WHEN** a push-eligible todo is created on an endpoint whose `transport` is `a2a`
- **THEN** the relay fires for it and no Channels doorbell is emitted, because no MCP session is
  attached to an A2A peer by default

#### Scenario: Pre-existing endpoints read as mcp

- **WHEN** the migration lands and `list_endpoints` runs on an endpoint vended before this capability
- **THEN** its `transport` reads `mcp` and its doorbell behavior is unchanged

### Requirement: Card Cache and Refresh

The fetched card MUST be cached on the peer verbatim — switchboard projects what it needs (name,
description, skills, capabilities, the card `url`, security schemes) but MUST NOT rewrite the peer's
published document. The cache MUST record the source URL and fetch time. A card MUST be refreshed:
on demand via `refresh_a2a_peer`; when stale past a TTL (default 24 hours, operator-tunable); and
after a relay or delivery failure against the peer, on the theory that a stale card is a dead peer and
re-reading it is the cheapest repair. A refresh whose fetch fails MUST leave the previous card in
place, MUST record the failure (time, classified reason) on the peer, and MUST NOT disable the peer —
only sustained relay failures do that (SPEC-0040).

#### Scenario: Stale card is re-fetched on use

- **WHEN** a todo is relayed to a peer whose card was fetched 25 hours ago under a 24-hour TTL
- **THEN** the card is re-fetched first; a changed card `url` routes the relay to the new URL, and the
  cache records the new fetch time

#### Scenario: A failed refresh keeps the old card

- **WHEN** `refresh_a2a_peer` runs and the card URL answers 503
- **THEN** the previous card stays cached, the peer records the refresh failure, and the peer remains
  selectable by routing

### Requirement: Peer Auth Descriptor

A peer's card MAY declare security schemes; the owning human MUST be able to supply an auth descriptor
(bearer token, API key header, or the peer's chosen scheme) at registration or update. The descriptor's
secret MUST be stored through the `internal/cred` envelope like every other held secret, and MUST be
applied to every outbound call to the peer: card refreshes, relay `message/send` POSTs, and any A2A
RPC the peer's credential unlocks. `list_a2a_peers` MUST show the scheme name and never the secret
after the one-time reveal at registration.

#### Scenario: Outbound calls carry the descriptor

- **WHEN** a relay fires against a peer registered with a bearer-token descriptor
- **THEN** the `message/send` POST carries the token in its authorization header, and the token never
  appears in `list_a2a_peers` output

### Requirement: Peer Health and Visibility

Each peer MUST record relay health: `last_relay_at`, `last_status` (HTTP status, or null for a network
error), `last_error` (a short classified reason such as `timeout`, `tls`, `rejected_ssrf`, or
`card_404`, never response body text), and `consecutive_failures`. `list_a2a_peers` MUST surface each
peer's card name, card URL host, transport, scope queues, credential prefix, health, and disabled
state. A peer whose relay has failed 10 consecutive times MUST be disabled with
`disabled_reason = "consecutive_failures"` and re-enabled only by a successful manual action
(`refresh_a2a_peer` or an operator edit), never automatically.

#### Scenario: Dead peer is disabled and says so

- **WHEN** a peer's relay receiver has been down for 10 consecutive relays
- **THEN** the peer is disabled, `list_a2a_peers` shows `enabled = false` with
  `disabled_reason = "consecutive_failures"`, and a warning is logged

### Requirement: Error Handling Standards

All error-producing operations in this capability MUST follow structured error handling:

- Errors MUST be wrapped with contextual information at each layer boundary (e.g., "peer registration
  failed: card fetch failed: dial tcp: connection refused").
- Sentinel errors MUST be defined for the failure modes callers need to distinguish: card-validation
  failures, SSRF rejections, refresh failures, and unknown-peer references.
- Silent error swallowing MUST NOT occur — every failure MUST be returned to the caller, logged with
  sufficient context, or explicitly handled with a documented reason for suppression.
- Structured logging MUST be used for error reporting (key-value pairs, not string interpolation).

#### Scenario: A sentinel tells the caller what broke

- **WHEN** a caller invokes `refresh_a2a_peer` on a peer whose card URL now 404s
- **THEN** the response distinguishes the card-gone failure from a timeout, so the caller can choose
  re-registration versus retry

### Requirement: Concurrency Safety

Registration and refresh MUST follow safe concurrency patterns:

- Context propagation MUST be used for cancellation and timeout signaling across every outbound fetch.
- Concurrent `register_a2a_peer` calls for the same card URL by the same human under distinct names
  MUST each create their own peer (peers are distinct registrations, not a URL-keyed singleton);
  concurrent calls for the same name MUST leave exactly one peer, with the others refused
  `conflict` (serialized per owner with a transaction-scoped advisory lock); and concurrent refreshes
  of one peer MUST last-write-wins on the cache without corrupting it.
- Race safety MUST be ensured for the peer's health counters under concurrent relay outcomes; shared
  state MUST be protected by appropriate synchronization or eliminated via message passing.
- Concurrent tests for this capability MUST run with race detection enabled in CI.

#### Scenario: Concurrent refreshes do not corrupt the cache

- **WHEN** two `refresh_a2a_peer` calls for one peer complete out of order
- **THEN** the cached card is exactly one of the two fetched documents, with a matching fetch time,
  and no torn JSON

### Requirement: Database Operation Standards

Peer, endpoint, and card-cache writes MUST follow structured data access patterns:

- Transactions MUST be used for the multi-step registration mutation (agent + endpoint + card cache)
  so a half-registered peer cannot exist.
- Connection lifecycle MUST be explicitly managed — connections MUST be returned to the pool after use,
  with timeouts configured.
- Query parameters MUST use parameterized queries — string interpolation in queries MUST NOT occur.

#### Scenario: Registration is atomic

- **WHEN** `register_a2a_peer` commits
- **THEN** the agent row, its endpoint row, and the cached card are visible together or not at all

## Security Requirements

### Authentication

| Endpoint | Auth | Justification |
|----------|------|----------------|
| `register_a2a_peer` / `list_a2a_peers` / `refresh_a2a_peer` / `remove_a2a_peer` (MCP) | Required | Vended-endpoint bearer credential; verbs act only within the caller's owner scope. |
| `DELETE /api/v1/peers/{ref}` (operator API) | Required | Human session behind `oauthGuard`, owner-scoped; deleting a peer destroys a credential and cascades its todos, so it shares the operator write route's per-human rate limit. |
| Peer management in the operator web UI | Required | Authenticated human owner only; mutates a scoped identity surface. |
| Card fetch (outbound GET to the peer's card URL) | Per the card's security scheme | Switchboard acts as an HTTP client; the peer's declared scheme, if any, is applied with the stored descriptor. |

There are no public endpoints in this capability.

### Rate Limiting

Card fetches MUST be rate-limited per peer to bound outbound load (a refresh storm against one peer
MUST NOT amplify into an unbounded fetch loop), and outbound relay attempts inherit the per-peer
limits in [SPEC-0040](../agent-relay/spec.md). The MCP peer verbs inherit the general per-endpoint
request rate limit already applied to vended endpoints ([SPEC-0007](../vended-endpoints/spec.md)).

### Security Headers

All HTTP responses from peer-management surfaces (JSON API and web UI) MUST include:
- `Content-Security-Policy`: `default-src 'none'` for JSON endpoints; `default-src 'self'` for HTML.
- `X-Frame-Options`: DENY
- `X-Content-Type-Options`: nosniff
- `Referrer-Policy`: strict-origin-when-cross-origin

### Request Body Size Limits

Endpoints accepting bodies (peer registration and update) MUST bound them with `http.MaxBytesReader`.
Default limit: 64 KiB (a name, queues, and an auth descriptor — not large blobs). Outbound card fetches
MUST bound the response they read at 1 MiB before parsing.

### CSRF Protection

State-changing peer-management endpoints served from the human web UI MUST implement CSRF protection
via the same session-bound token strategy as the rest of the switchboard web UI (SameSite cookie +
per-form token). The MCP verbs are bearer-credential-authenticated API calls, never browser-form
flows; CSRF protection is not applicable in the same way.

### Redirect Validation

Outbound card fetches MUST NOT follow redirects automatically: a `3xx` from the card URL MUST be
treated as a failed fetch (subject to the retry policy), not silently followed, because following it
would bypass the SSRF validation performed on the originally-registered URL. The peer's card `url`
used for relay dials MUST be re-validated by the SSRF guard immediately before every dial
([SPEC-0024](../notify-hooks/spec.md) REQ-3's pattern).

## More Information

* Why peers are agents plus endpoints rather than a parallel table:
  [ADR-0059](../../../adrs/ADR-0059-external-a2a-agents-register-by-agent-card.md).
* The relay this registration feeds: [SPEC-0040](../agent-relay/spec.md),
  [ADR-0060](../../../adrs/ADR-0060-agent-relay-server-push-to-agents.md).
* The endpoint substrate: [SPEC-0007](../vended-endpoints/spec.md); tenant isolation:
  [SPEC-0003](../todo-queue/spec.md).
* Cards as discovery for switchboard-hosted personas: [SPEC-0009](../personas/spec.md).
* The SSRF validator: `internal/push/ssrf.go`, per [ADR-0029](../../../adrs/ADR-0029-outbound-todo-webhooks.md).