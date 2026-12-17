---
status: proposed
date: 2026-12-16
decision-makers: Joe Stump
extends: [ADR-0009, ADR-0021]
related: [ADR-0010, ADR-0022, ADR-0024]
governs: [SPEC-0039]
---

# ADR-0059: External A2A Agents Register by Agent Card

## Context and Problem Statement

Every agent switchboard knows today was vended over MCP: an `agents` row, an `endpoints` row whose
credential and scope are the grant ([ADR-0008](ADR-0008-human-principal-vended-endpoints.md)), and —
optionally — a persona published as an A2A Agent Card ([ADR-0009](ADR-0009-personas-as-scoped-agent-cards.md)).
Routing, fan-out, exclusive delivery and notify hooks all key off that endpoint substrate.

A large class of agent runtimes lives outside switchboard and speaks A2A natively — kagent's gateway,
for one, owns Session creation behind an A2A card and a JSON-RPC endpoint. These runtimes hold no
switchboard credential and ring no MCP doorbell. Today an operator can only reach them by pointing an
upstream webhook at a generic ingest and hoping some session claims the work: the peer has no identity
in the registry, no cached card, no queues of its own, and no way for switchboard to push work into an
A2A session. **How does an external A2A agent become a first-class routing target without forking the
endpoint machinery every delivery already flows through?**

## Decision Drivers

* **One target model.** A delivery is routed once and mints one todo per selected target
  ([ADR-0022](ADR-0022-endpoint-scoped-todo-ownership.md)). Peers should ride `webhook_routes`, rule
  actions, exclusive delivery and notify hooks unchanged — not grow a parallel target table.
* **The card is the discovery primitive.** A2A's Agent Card is the standard advertisement: name,
  description, skills, capabilities, and the `url` of the peer's JSON-RPC endpoint. Registering by card
  URL is the whole onboarding.
* **Outbound HTTP to operator-chosen URLs is an SSRF primitive.** The guard already exists —
  `internal/push.Validator` — and must run at registration and before every fetch and dial, the way
  notify hooks use it ([ADR-0029](ADR-0029-outbound-todo-webhooks.md)).
* **Human vending stays the gate.** Registration is an act of the owning human
  ([ADR-0008](ADR-0008-human-principal-vended-endpoints.md)); no autonomous agent registers peers.
* **The queue stays the ledger.** A peer is a target a todo can be pinned to and a doorbell/relay can
  ring — nothing about registration changes the todo model
  ([ADR-0007](ADR-0007-todos-as-core-primitive.md)).

## Considered Options

* **(A) A parallel `agent_peers` table** with its own target semantics, routes and scope columns.
* **(B) Peer = an `agents` row plus an internal `endpoints` row carrying an A2A transport marker**,
  with the card cached on the agent. *(chosen)*
* **(C) No registration at all** — operators wire upstream senders to a generic ingest and hand the
  peer a shared credential; identity, card caching and queues live outside switchboard.

## Decision Outcome

Chosen option: **"(B) Peer = agent + endpoint with an A2A transport marker."** Because the endpoint is
already the thing every delivery path resolves, a peer that *is* an endpoint inherits fan-out, grants,
exclusive delivery, notify hooks and lease semantics for free, and the only genuinely new state is the
card.

### Mechanics

* **Registration.** The owning human registers a peer by name and card URL (MCP verbs
  `register_a2a_peer` / `list_a2a_peers` / `refresh_a2a_peer` / `remove_a2a_peer`, or the operator web
  UI). Registration fetches the card through `internal/push.Validator` (HTTPS, no redirects followed,
  re-resolve at dial), schema-validates it as an A2A Agent Card, and in one transaction creates an
  `agents` row and an `endpoints` row. The endpoint's credential is minted like any other and revealed
  once; the peer may hold it and pull or call the MCP verbs, or ignore it and live entirely on A2A.
* **Transport marker.** The `endpoints` table gains a `transport` column (`mcp` | `a2a`, default
  `mcp`). It selects the wake path for todos pinned to the endpoint: an `mcp` endpoint rings the
  Channels doorbell ([ADR-0013](ADR-0013-channels-push-delivery.md)); an `a2a` endpoint is relayed to
  over its card `url` ([ADR-0060](ADR-0060-agent-relay-server-push-to-agents.md)). One marker, one
  branch, no second delivery pipeline.
* **Card cache.** The fetched card, its source URL, the fetch time, and any caller-supplied auth
  descriptor (bearer token, API key — the peer's `securitySchemes`) live in the agent's existing
  `runtime_meta` jsonb; the auth secret is stored through the `internal/cred` envelope like every other
  held secret. Cards are refreshed on demand (`refresh_a2a_peer`), when stale past a TTL, and after a
  delivery failure — a stale card is a dead peer, and re-reading the card is the cheapest repair.
* **Queues and scope.** The peer's endpoint carries `scope_queues` like any vended endpoint, so rule
  actions can name it, `exclusive` delivery can select on it, and a webhook can route to it via
  `add_webhook_route`. A peer's advertised `skills` are the card's own — an external runtime authors
  them, so no verb-subset derivation applies (that rule is for switchboard-hosted personas,
  [ADR-0009](ADR-0009-personas-as-scoped-agent-cards.md)).
* **Card URL is the work endpoint.** The card's `url` is where switchboard POSTs the peer's A2A
  JSON-RPC calls. Per [ADR-0009](ADR-0009-personas-as-scoped-agent-cards.md) the *public* discovery URL
  of a switchboard persona is not a work-intake channel; for a peer the reverse holds — the card `url`
  IS the intake, validated by the same SSRF guard at every dial.

### Consequences

* Good, because peers ride every existing delivery path unchanged: routes, rules, exclusive delivery,
  notify hooks, leases, dedup.
* Good, because the card is fetched once and cached, so routing and relay do not re-discover the peer
  per delivery, and a broken card is visible state rather than a per-delivery surprise.
* Good, because an operator can point the same queue at MCP endpoints and A2A peers interchangeably —
  routing decides *which* agent, the transport marker decides *how* it is woken.
* Bad, because `endpoints` grows a column and two wake paths to keep behaviorally consistent. Mitigated
  by the shared commit-transition hook and the notify-hook health pattern (auto-disable, counters).
* Bad, because registration makes switchboard an outbound HTTP client to operator-chosen hosts. The SSRF
  guard, HTTPS-only default and no-redirect rule bound it; they do not remove it.
* Bad, because card schemas drift between A2A versions. Mitigated by validating against the card shape
  at fetch time and caching the raw card verbatim — switchboard projects what it needs, never rewrites
  what the peer published.

### Confirmation

* Registering a peer with a card URL that resolves to a private address fails at registration and
  persists nothing (the rebinding scenario, with the injected resolver).
* A registered peer appears in `list_agents` with its endpoint, carries its `scope_queues`, and is
  selectable by `exclusive` delivery like any vended endpoint.
* A stale card (past TTL, or after a delivery failure) is re-fetched on the next use; a peer whose card
  404s is marked failed and surfaced in `list_a2a_peers`, not silently dropped.
* The auth descriptor supplied at registration is stored through the credential envelope and applied to
  outbound calls; `list_a2a_peers` never reveals the secret after the one-time reveal.

## Pros and Cons of the Options

### (A) A parallel `agent_peers` table

* Good, because peer state (card, auth, fetch time) gets its own home instead of riding `runtime_meta`.
* Bad, because every delivery path that resolves targets would have to learn a second target kind:
  routes, grants, exclusive selection, notify hooks, the operator board. That is the fork this decision
  exists to avoid, paid in every consumer.

### (B) Peer = agent + endpoint with an A2A transport marker

* Good, because the endpoint is already the unit of scope, fan-out and wake-up; a peer inherits all of
  it by being one.
* Good, because the only new state is the card, and `runtime_meta` jsonb already exists for exactly
  this kind of runtime-specific payload.
* Bad, because it stretches "endpoint" (once: a vended MCP credential) to cover a peer that may never
  present that credential. Accepted: the credential remains minted and valid; whether the peer uses it
  is the peer's choice.

### (C) No registration; generic ingest plus a shared credential

* Good, because it is zero new code.
* Bad, because the peer has no identity: no queues of its own, no card cache, no way to tell which
  peer a todo was meant for, and no A2A push — the peer can only poll a shared queue blind.

## Architecture Diagram

```mermaid
flowchart LR
  op[owning human] -->|register_a2a_peer name + card_url| reg{fetch + validate card<br/>internal/push.Validator}
  reg -->|schema-valid| ag[(agents row<br/>runtime_meta: card, auth ref)]
  ag --> ep[(endpoints row<br/>transport = a2a, scope_queues)]
  ep --> routes[webhook_routes / rule actions<br/>exclusive delivery]
  routes --> todo[(todo pinned to peer endpoint)]
  todo -->|commit hook| wake{transport?}
  wake -->|mcp| bell[[Channels doorbell]]
  wake -->|a2a| relay[[A2A relay: message/send<br/>to card url + push callback]]
```

## More Information

* The wake path this registration feeds: [ADR-0060](ADR-0060-agent-relay-server-push-to-agents.md).
* The endpoint substrate and human vending: [ADR-0008](ADR-0008-human-principal-vended-endpoints.md),
  [ADR-0022](ADR-0022-endpoint-scoped-todo-ownership.md).
* Cards as discovery: [ADR-0009](ADR-0009-personas-as-scoped-agent-cards.md); the A2A task RPC surface
  peers may also speak: [ADR-0021](ADR-0021-a2a-task-delegation-transport.md).
* The SSRF validator shared with notify hooks: [ADR-0029](ADR-0029-outbound-todo-webhooks.md),
  `internal/push/ssrf.go`.
* Requirements: [SPEC-0039](../openspec/specs/a2a-peers/spec.md).