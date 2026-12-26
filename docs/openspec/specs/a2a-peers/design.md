# Design: A2A Peers — External Agents Registered by Agent Card

## Context

Switchboard's delivery machinery resolves everything to an **endpoint**: the unit of scope, fan-out,
and wake-up ([ADR-0008](../../../adrs/ADR-0008-human-principal-vended-endpoints.md),
[ADR-0022](../../../adrs/ADR-0022-endpoint-scoped-todo-ownership.md)). A delivery is routed once by
the webhook that received it, and one decision mints one todo per selected target
(`internal/ingest/selfmanaged.go`). Notify hooks hang off the endpoint
([SPEC-0024](../notify-hooks/spec.md)); exclusive delivery selects on the endpoint's `scope_queues`
([SPEC-0020](../event-routing/spec.md)).

External A2A runtimes — kagent's gateway is the motivating case — speak A2A natively and hold no
switchboard credential. kagent's model: an Agent Card advertises the runtime, and a JSON-RPC
`message/send` to the card's `url` creates a fresh Session (no session id in, session out) that runs
the turn; `kagent agent invoke --push-url` registers a callback for task-state updates. None of this
exists in switchboard's registry today: an operator can only point an upstream webhook at a generic
ingest and hope some session claims the work.

The pieces this design reuses already exist in code:

* `internal/store/agents.go` — `CreateAgent`, `VendAgentEndpoint` (agent + endpoint in one
  transaction), and the `agents.runtime_meta` jsonb column, which has no consumer schema yet.
* `internal/push/ssrf.go` — the DNS-rebinding-aware URL validator, already used by notify hooks.
* `internal/cred` — the secret envelope every held credential is stored through.
* `internal/web/agentcard.go` — the A2A Agent Card projection for switchboard-hosted personas
  ([SPEC-0009](../personas/spec.md)), including the card shape this spec validates fetched cards
  against.

[ADR-0059](../../../adrs/ADR-0059-external-a2a-agents-register-by-agent-card.md) decides the shape:
a peer **is** an agent plus an endpoint, with an `a2a` transport marker and the card cached on the
agent. This design is the requirements-level realization.

## Goals / Non-Goals

### Goals

- One transaction from card URL to a fully-formed peer: agent row, endpoint row with `transport =
  a2a` and granted `scope_queues`, cached card.
- Peers indistinguishable from vended endpoints everywhere delivery resolves targets: routes, rule
  actions, exclusive delivery, leases, tenant isolation.
- Card fetched once, cached verbatim, refreshed on demand / TTL / post-failure, with failures visible
  per peer.
- The four management verbs (`register_a2a_peer`, `list_a2a_peers`, `refresh_a2a_peer`,
  `remove_a2a_peer`) grantable per endpoint and surfaced in the operator web UI.

### Non-Goals

- The relay itself — `message/send` POSTs and the push callback are
  [SPEC-0040](../agent-relay/spec.md); this spec ends at "the peer is registered, healthy, and
  selectable."
- Changing how vended endpoints are acquired (SPEC-0007's vend flow) or how personas publish cards
  (SPEC-0009).
- A2A version negotiation beyond what card validation needs; switchboard projects the card it is
  given and does not rewrite it.
- Friend edges for peers. Friending ([SPEC-0010](../friending/spec.md)) mints endpoints between
  switchboard-hosted personas; a peer is registered directly by its owning human, which is the same
  act of human vending, not a new grant type.

## Decisions

### Peer = agent + endpoint, not a parallel table

**Choice**: registration creates an `agents` row and an `endpoints` row in one transaction; the peer
is that endpoint like any other.
**Rationale**: every delivery path already resolves to endpoints, so a peer inherits fan-out, grants,
exclusive selection, notify hooks and leases for free. The genuinely new state is the card, and
`agents.runtime_meta` jsonb exists for exactly this kind of runtime-specific payload — no new table,
no new target kind for consumers to learn.
**Alternatives considered**:
- A parallel `agent_peers` table: cleaner card storage, but every consumer of delivery targets grows a
  second branch. Rejected — the fork is the cost this design exists to avoid.

### The transport marker lives on `endpoints`

**Choice**: a `transport` column (`mcp` | `a2a`, default `mcp`) on `endpoints`, set at registration,
editable only by the owning human.
**Rationale**: the wake path is a property of how the endpoint is reached, and the endpoint is already
the row every wake path reads (the doorbell gate keys off `endpoint_id`; notify hooks hang off it).
One column, one branch at the commit hook, no second pipeline.
**Alternatives considered**:
- Deriving transport from "does an MCP session exist": wrong — a peer may hold a credential and never
  connect, and an `mcp` endpoint may have no session attached. The marker is owner intent, not
  runtime state.
- Storing transport in `runtime_meta`: invisible to SQL predicates and every existing query that
  joins on endpoints. Rejected.

### The card is cached verbatim on the agent

**Choice**: the fetched card JSON is stored as-is in `runtime_meta` alongside its source URL and fetch
time; switchboard projects name/description/skills/capabilities/`url`/security schemes at use time.
**Rationale**: A2A card schemas drift between protocol versions; caching verbatim means a schema
change upstream is a re-fetch, not a migration, and projection bugs are fixable without losing data.
**Alternatives considered**:
- Normalizing the card into columns at fetch time: locks switchboard to one card shape and loses
  fields on every schema drift. Rejected.

### Refresh on demand, TTL, and post-failure

**Choice**: three refresh triggers — `refresh_a2a_peer`, staleness past a TTL (default 24h,
operator-tunable), and any relay/delivery failure against the peer.
**Rationale**: a stale card is the most common cause of a dead peer (the card `url` moved), and
re-reading it is cheaper and safer than debugging a dial to a stale address. Post-failure refresh
turns the most confusing failure mode into a self-healing one.
**Alternatives considered**:
- TTL only: a peer whose card moved yesterday stays broken for up to a TTL with no signal. Rejected.
- Refresh per delivery: an outbound fetch on every todo is load for nothing when cards are stable.
  Rejected in favor of TTL + failure-triggered.

### Auth descriptor rides the credential envelope

**Choice**: the human supplies the peer's auth descriptor (bearer token, API key header, or the
card's declared scheme) at registration; the secret is stored through `internal/cred` and applied to
every outbound call — card fetches, relay POSTs, A2A RPCs.
**Rationale**: it is the same pattern notify hooks use for their signing secret (minted, stored,
revealed once), and peers are heterogeneous: kagent may want a bearer token, another runtime an API
key header.
**Alternatives considered**:
- Per-call auth supplied by routing rules: puts secrets in jq-sandbox params and webhook payloads.
  Rejected — rules choose *which* peer, the peer record owns *how* to call it.

## Architecture

```mermaid
flowchart TB
  subgraph Registration
    H[owning human] -->|register_a2a_peer| V[SSRF validate<br/>internal/push.Validator]
    V -->|GET card| CV{parse + schema-check}
    CV -->|ok| TX[(one transaction)]
  end

  subgraph "One transaction"
    TX --> AG[(agents row<br/>runtime_meta: card, url,<br/>fetched_at, auth ref)]
    TX --> EP[(endpoints row<br/>transport=a2a<br/>scope_queues, credential)]
  end

  subgraph Delivery paths
    EP --> RT[webhook_routes / rule actions]
    EP --> EX[exclusive delivery]
    EP --> NH[notify hooks]
    RT --> TD[(todo pinned to peer)]
  end

  subgraph Refresh triggers
    ON[refresh_a2a_peer] --> FG[fetch card]
    TL[TTL elapsed] --> FG
    FL[relay failure] --> FG
    FG --> AG
  end
```

The wake path a peer's todo takes, decided by the transport marker at the commit hook:

```mermaid
flowchart LR
  TD[(todo committed)] --> G{sender gate<br/>passed?}
  G -- no --> PULL[stays pending · pull only]
  G -- yes --> TR{endpoint transport?}
  TR -- mcp --> BELL[[Channels doorbell<br/>SPEC-0011]]
  TR -- a2a --> RELAY[[A2A relay: message/send<br/>SPEC-0040]]
  TR -- mcp --> HOOKS{notify hooks?}
  HOOKS -- yes --> POST[[signed POST<br/>SPEC-0024]]
```

## Risks / Trade-offs

- **`endpoints` semantics stretch.** An endpoint was "a vended MCP credential"; now it can be a peer
  that never presents one. Mitigation: the credential remains minted and valid — using it is the
  peer's choice — and every existing query keeps working because the row shape is unchanged.
- **Card schemas drift between A2A versions.** Mitigation: validate at fetch time against the card
  shape (name + url required), cache verbatim, and project at use time so a projection fix never
  loses data.
- **Two wake paths must stay behaviorally consistent.** The doorbell and the relay fire from the same
  commit hook and the same sender gate; the notify-hook health pattern (counters, auto-disable) is
  the template both follow. Mitigation: shared delivery-worker code, per-peer health visible in
  `list_a2a_peers`.
- **Registration makes switchboard an outbound client to operator-chosen hosts.** Mitigation: the SSRF
  guard runs at registration and before every dial; HTTPS-only unless `PushAllowHTTP`; no redirects
  followed; the operator CIDR allowlist bounds homelab installs exactly as it does for notify hooks.
  Card fetches read their own list, `SWITCHBOARD_A2A_CARD_FETCH_ALLOW_CIDRS`, which falls back to
  `SWITCHBOARD_NOTIFY_HOOK_ALLOW_CIDRS` when unset — a list opened for a LAN notify receiver should
  not silently admit LAN card URLs, and the fallback means no deployment changes on upgrade.

## Migration Plan

1. Migration adds `endpoints.transport` (`text`, default `mcp`, CHECK in (`mcp`, `a2a`)) — additive,
   no backfill needed since the default covers every existing row.
2. Store layer: registration transaction (agent + endpoint + card cache), refresh, health counters.
3. MCP verb family + operator web UI rows, grouped with the notify-hook verbs under outbound HTTP.
4. The relay itself lands in [SPEC-0040](../agent-relay/spec.md)'s stories; until then an `a2a`
   peer's todos are pull-only like any endpoint without a session, and the commit hook simply has
   nothing to ring.

Rollback is the column's default: dropping `transport` loses only the marker; peers remain valid
endpoints.

## Open Questions

- Should a peer's endpoint support persona-scoped endpoints (multiple hats per peer runtime), or is
  one endpoint per peer the right granularity until a peer needs them? Deferred until a real
  multi-persona peer appears.
- Card TTL default: 24h is chosen to match a daily cadence, but a fast-moving kagent deployment may
  warrant a shorter one. The value is operator-tunable, so this is a default to measure, not a
  decision to relitigate.
- Whether `message/stream` deserves a place in relay v1 for peers that advertise `streaming` —
  SPEC-0040's design keeps it out of v1; revisit if push-callback-only proves too lossy for
  long-running turns.