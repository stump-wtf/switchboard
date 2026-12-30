---
status: draft
date: 2026-12-16
implements: [ADR-0060]
requires: [SPEC-0003, SPEC-0011, SPEC-0024, SPEC-0039]
extends: [SPEC-0018, SPEC-0019]
related: [SPEC-0020, SPEC-0022]
---

# SPEC-0040: Agent Relay — Server Push of Todos into A2A Sessions

## Graph Edges

- **Implements:** [ADR-0060](../../../adrs/ADR-0060-agent-relay-server-push-to-agents.md) — server push of todos into A2A sessions via `message/send` plus a push-notification callback
- **Requires:** [SPEC-0003](../todo-queue/spec.md) — the durable todo state machine the relay transitions; [SPEC-0011](../channels/spec.md) — the doorbell relay sits beside, sharing the commit hook and sender gate; [SPEC-0024](../notify-hooks/spec.md) — the delivery-worker, health, and presence patterns relay reuses; [SPEC-0039](../a2a-peers/spec.md) — peer registration, the card cache, and the transport marker
- **Extends:** [SPEC-0018](../a2a-tasks/spec.md) — the A2A RPC surface (`message/send`, task states) applied with switchboard as client; [SPEC-0019](../a2a-push-notifications/spec.md) — `PushNotificationConfig` shapes applied to the relay callback
- **Related:** [SPEC-0020](../event-routing/spec.md) — routing that selects a peer; [SPEC-0022](../endpoint-presence/spec.md) — presence gating and the clock-in backlog

## Overview

The **relay** is how a todo pinned to an `a2a`-transport endpoint is pushed into the peer's A2A
session. When a push-eligible todo commits, switchboard POSTs an A2A JSON-RPC `message/send` to the
peer's card `url` — carrying the work as the message — and registers a `PushNotificationConfig`
callback so the peer's task-state updates flow back and transition the todo through the existing
state machine. See
[ADR-0060](../../../adrs/ADR-0060-agent-relay-server-push-to-agents.md).

> **Amended 2026-12-16, with the relay-held claim.** REQ-1 now has the relay claim the todo on the
> peer's behalf before the first `message/send`. Every terminal and interrupt transition the store
> exposes (`done`, `failed`, `input-required`, `auth-required`) is legal only from `claimed`, so a
> relayed todo that nobody claimed could never be closed by a callback, and a peer that never called
> back was never recovered: an unleased `pending` todo has no lease to expire. REQ-1, REQ-3 and
> REQ-4 carry the change.

> **Amended 2026-12-29, an error inside a 200, and re-sending** (issue #704). A2A carries its errors as
> JSON-RPC, so a `2xx` may have started nothing; REQ-2 and REQ-4 now read the answer. A relay that was
> not delivered is sent again after a wait rather than left for a pull that, for a push-only peer,
> never comes. A peer with no room is `busy`, which is neither a failure of the peer nor an attempt at
> the todo. REQ-1, REQ-2, REQ-4, REQ-5 and REQ-7 carry the change.

> **Amended 2026-12-29, disabled peers are tried again** (issue #705). REQ-5 allowed only a manual
> re-enable, so a peer that recovered stayed off until somebody noticed. The limit is now an operator
> setting, and a delivered trial enables the peer.

The queue stays the ledger. A relay that is never configured, fails, times out, or is disabled loses
nothing: the todo is `pending` and `claim_next` returns it. Terms:

* **Relay**: one outbound `message/send` POST for one todo transition.
* **Attempt**: one HTTP request carrying one relay. A relay has at most three.
* **Callback**: switchboard's own token-gated route the peer POSTs task-state frames to.

## Requirements

### REQ-1: Trigger and Sender Gate

A relay MUST fire after the todo's transaction commits, from the store's ready hook
(`store.TodoReadyHook`, SPEC-0024 REQ-6), the committed-transition seam the channel doorbell also
rings from, and only for a todo that passes the SPEC-0011 sender gate: the delivery verified
under its source's trust mode, or it arrived on a token-trust self-managed webhook. A todo that would
not ring a session MUST NOT fire a relay.

A relay MUST fire for these transitions into `pending`:

* `created`: a new todo commits;
* `requeued`: a claimed todo returns to `pending` because its lease expired, or a failed todo
  re-enters `pending` when its retry is due.

It MUST also fire again for a todo an undelivered relay gave back, when that re-send is due (REQ-4).

The re-queue path MUST re-apply the sender-gate predicate to the rows it moved before considering any
relay, exactly as SPEC-0024 REQ-6 requires for hooks. A relay MUST NOT fire for doorbell heartbeat
re-rings, for redeliveries that dedup onto an existing todo, or for a todo leaving `pending`.

Each transition MUST produce at most one relay per matching peer endpoint across all instances; the
instance whose statement performed the transition sends it. A relay fires whether or not any MCP
session is attached — a peer is a server, not a session.

**The relay holds the claim.** Before its first attempt, the relay MUST claim the todo in the peer
endpoint's scope under a relay claimant identity, so the peer's work runs against a `claimed` todo
like any other worker's. This is what lets REQ-3's frames apply through the store's existing
transitions, which are legal only from `claimed` under the claim's owner. It follows that:

* A relay MUST NOT send for a todo it could not claim — one already claimed by another owner (a
  session that pulled it with the peer's credential), or in a terminal or interrupt state. That todo
  is the other owner's; no second `message/send` is sent for it.
* A relay whose every attempt ends in failure MUST release its claim, so the todo returns to `pending`
  and stays claimable by pull, and MUST be re-sent under REQ-4. The attempt that claim counted MUST be
  given back: the peer started nothing, so waiting for it MUST NOT use up the todo's `max_attempts`.
* A `working`, `submitted`, or artifact frame MUST heartbeat the relay's claim, so a long turn does
  not look like a dead peer. An interrupt state keeps the lease under the interrupt-lease TTL
  ([SPEC-0018](../a2a-tasks/spec.md), ADR-0046) exactly as it does for a worker.
* The per-relay token MUST resolve to the todo through the store, not process memory, so a callback
  that lands on another instance, or after a restart, still finds its claim. Where the claim carries a
  lease token, frames MUST apply under it; a frame that cannot satisfy the lease fence MUST be
  answered `409`, recorded, and leave the todo alone — the lease reaper recovers it.

#### Scenario: Unverified delivery fires no relay

- **GIVEN** a peer endpoint
- **WHEN** a todo is created from a delivery whose signature did not verify
- **THEN** no relay fires, and the todo is still claimable by pull

#### Scenario: Lease expiry re-fires

- **GIVEN** a todo the relay claimed when it fired on creation, and a peer that accepted it and
  died without calling back
- **WHEN** the reaper returns the todo to `pending`
- **THEN** the peer receives one relay with `attempt ≥ 1`, carrying the todo's current attempt count

#### Scenario: An already-claimed todo is not relayed

- **GIVEN** a todo pinned to a peer endpoint that a session claimed with the peer's credential before
  the relay worker picked it up
- **WHEN** the relay worker reaches it
- **THEN** no `message/send` is sent, and the todo stays with the session that claimed it

#### Scenario: A failed relay releases the todo

- **GIVEN** a relay whose three attempts all ended in a network error
- **WHEN** the relay gives up
- **THEN** the todo is back to `pending`, claimable by `claim_next`, with its relay failure recorded

#### Scenario: Two instances, one relay

- **GIVEN** two switchboard instances
- **WHEN** a todo is created through instance 1
- **THEN** the peer receives exactly one relay for that transition, sent by instance 1

### REQ-2: The Relay POST

A relay MUST POST an A2A JSON-RPC `message/send` request to the peer's card `url`, authenticated with
the peer's stored auth descriptor (SPEC-0039 REQ "Peer Auth Descriptor"). The request MUST carry:

* a text part with the one-line summary the doorbell would have carried — the todo's title after the
  neutralization SPEC-0011 applies, truncated to 200 characters;
* a data part with the work item: `todo_id`, `queue`, `kind` and `source` when present, `title`,
  `summary`, the routing trace, the work order when present, and the todo's payload;
* a `messageId` stable across all attempts of one relay, so a receiver can dedup;
* a `PushNotificationConfig` (SPEC-0019's shape) whose `url` is switchboard's callback route for this
  relay, carrying the per-relay token.

The card `url` MUST be re-validated by the SSRF guard (`internal/push.Validator`) immediately before
every dial: HTTPS unless `PushAllowHTTP`, no userinfo, at most 2048 bytes, re-resolved at dial, no
redirects followed. Each attempt MUST time out after 5 seconds covering connection, TLS and response
headers; switchboard MUST read at most 64 KiB of the response body and then discard it. A `2xx`
status counts as delivered unless its body is a JSON-RPC `error` that no task precedes, which is
handled under REQ-4. The response's `Task` id (when present) MUST be recorded on the todo. A `2xx` with
a direct message reply and no task is delivered. A `2xx` whose task is already `failed` or `rejected`
MUST be applied to the todo as the same callback frame would be (REQ-3). Of a JSON-RPC error,
switchboard MUST record only its class and code, never the peer's text.

#### Scenario: The peer gets the whole work item

- **WHEN** a relay fires for a todo whose payload holds an issue body and a work order
- **THEN** the `message/send` request carries the summary text part and a data part containing the
  todo id, queue, routing trace, work order, and payload

#### Scenario: Retries keep the message id

- **WHEN** a relay's first attempt times out and a second is sent
- **THEN** both attempts carry the same `messageId`, and each carries its own attempt timestamp

#### Scenario: A slow responder does not fail the relay

- **GIVEN** a peer whose gateway blocks for 30 seconds before answering `message/send`
- **WHEN** the relay's attempt times out at 5 seconds
- **THEN** the attempt is recorded as a timeout, the todo is unaffected, and the peer's later push
  callback can still transition the todo when the work finishes

### REQ-3: The Callback Route

Switchboard MUST serve a callback route the peer POSTs task-state frames to, at a path carrying a
per-relay token. The token MUST be unguessable (128-bit or better), unique per relay, and MUST route
to exactly one relay: an unknown token MUST 404 without leaking existence. The callback body MUST be
accepted as one JSON value in the A2A `StreamResponse` shapes — `Task`, `TaskStatusUpdateEvent`, or
`TaskArtifactUpdateEvent` — bounded by `http.MaxBytesReader` at 256 KiB, matching the A2A surface's
body limit (SPEC-0018).

The callback MUST apply frames to the todo through the same store transitions every worker uses, on
the claim the relay holds (REQ-1):

| Frame state | Todo transition |
|-------------|-----------------|
| `completed` | `done`, with the terminal task's artifacts recorded in the todo's result |
| `failed` | `failed` — retry backoff applies, and a retry re-fires the relay (REQ-1) |
| `input-required` | `input-required` interrupt state |
| `auth-required` | `auth-required` interrupt state |
| `canceled` | `canceled` |
| `rejected` | `rejected` |
| `working` / `submitted` | recorded on the todo as progress and heartbeat the claim; no state change |

Frames MUST be idempotent per todo: a repeated frame for a state already applied MUST NOT double-apply
it, and a frame arriving for a todo in a terminal state MUST be recorded and answered without
mutating the terminal state.

#### Scenario: Completion closes the todo

- **WHEN** the peer POSTs a `completed` frame whose task carries artifacts
- **THEN** the todo transitions to `done` with the artifacts in its result, and a repeated `completed`
  frame leaves it `done`

#### Scenario: A frame for a terminal todo does not mutate it

- **WHEN** a `working` frame arrives for a todo already `done`
- **THEN** the frame is recorded, the response is a success, and the todo stays `done`

#### Scenario: Unknown token 404s

- **WHEN** a POST arrives at the callback route with an unguessable-but-wrong token
- **THEN** the response is 404 and no todo is touched

### REQ-4: Delivery Is Best-Effort and Off the Ingest Path

Relay delivery MUST NOT block or slow ingest, todo creation, or any MCP verb. Relays MUST be handed
to a bounded in-process queue on each instance; when that queue is full, the relay MUST be dropped,
logged and counted, and the todo MUST be unaffected.

A relay MUST have at most 3 attempts, with backoff of about 1 second and then about 5 seconds,
jittered. A network error, a timeout, `408`, `429` or a `5xx` MUST be retried. A host that fails to
resolve at attempt time is a network error and nothing is dialled; only an address the SSRF guard
rejects is `rejected_ssrf`, and that is never retried. Any other status, including every `3xx` and
every `4xx` except `408` and `429`, MUST end the relay without retry.

A `2xx` carrying a JSON-RPC error (REQ-2) is one of:

| Class | When | What happens |
|-------|------|--------------|
| `busy` | an error detail's metadata carries `retryAfterMs`: the peer is up and has no room | ends the relay at once; re-sent later |
| `rpc_refused` | `-32700`, `-32600`, `-32601`, `-32602`, `-32003`, `-32005` or `-32009`, without `retryAfterMs` | ends the relay; the todo is failed, so it retries on its own backoff and dead-letters at `max_attempts` |
| `rpc_error` | any other code | retried like a `5xx` |

A relay whose last attempt was `429` is `busy` too.

**Re-sending.** A relay that ends undelivered, other than `rpc_refused`, MUST release its claim and
stamp the todo with when it is sent again: about 30 seconds later, doubling per undelivered relay in a
row to at most 5 minutes, jittered. A relay switchboard called off itself (shutdown, a full delivery
queue) is due at once. The due time MUST be stored on the todo, so it survives a restart, and one due
todo MUST be handed to one instance. A re-send is a new relay: it passes REQ-1's gate and claim again,
and carries a new `messageId` and callback token. Any claim of the todo cancels it. A todo whose peer is
disabled or whose queue is paused stays due.

In-flight attempts MUST NOT be persisted. A restart that cannot release a relay's claim loses only the
attempt: the claim lapses with its lease, the todo returns to `pending`, and the next wake re-fires —
the ADR-0013 contract.

#### Scenario: Unreachable peer

- **GIVEN** a peer whose card `url` accepts no connections
- **WHEN** a verified delivery creates a todo
- **THEN** the ingest response time is unchanged, the peer records a failed relay after 3 attempts,
  and the released todo is `pending`, claimable, and due to be sent again

#### Scenario: A peer with no room is asked again

- **GIVEN** a peer that answers `200` with a JSON-RPC error naming `retryAfterMs`
- **WHEN** a relay is sent to it more times than the todo's `max_attempts`
- **THEN** the todo is `pending` between relays and never dead-lettered, `consecutive_failures` does not
  move, and the first relay sent once the peer has room is delivered

#### Scenario: A refused message dead-letters

- **GIVEN** a peer that answers every relay with a JSON-RPC `-32602`
- **WHEN** the todo has been relayed `max_attempts` times
- **THEN** it is dead-lettered, with the class and code recorded on its attempts

#### Scenario: Queue overflow

- **GIVEN** the delivery queue on an instance is full
- **WHEN** another relay is produced
- **THEN** it is dropped, one warning is logged with the peer and todo ids and never the URL, the
  dropped counter increments, and no todo changes state

### REQ-5: Peer Health and Auto-Disable

Each peer MUST record `last_relay_at`, `last_status` (the HTTP status, or null for a network error),
`last_error` (a short classified reason such as `timeout`, `tls`, `rejected_ssrf`, or `card_404`,
never response body text), and `consecutive_failures` (failed relays in a row). A delivered relay MUST
reset `consecutive_failures` to 0. A `busy` relay (REQ-4) MUST change none of these: the peer is up. When it reaches the operator's limit
(`SWITCHBOARD_RELAY_DISABLE_AFTER`, default 10), the peer MUST be disabled with
`disabled_reason = "consecutive_failures"` and a warning logged; a disabled peer's todos stay
`pending` and claimable by pull.

**Trials.** A disabled peer MUST be tried again without a human. `SWITCHBOARD_RELAY_TRIAL_AFTER`
(default 5 minutes) after it was disabled, one of its waiting todos MUST be relayed to it, sent by one
instance; the wait doubles with each trial, to at most the longer of 1 hour and that setting. A todo not
yet tried goes before one an earlier trial put off. A trial that is delivered, or that the peer answers
`busy`, MUST enable the peer, clear its run of failures and make every push-eligible todo waiting for it
due under REQ-4, including those that arrived while it was disabled. Any other outcome leaves it
disabled. A failure of a relay that was under way when the peer was disabled MUST NOT lengthen the wait.

A successful manual action — `refresh_a2a_peer` or an operator edit (SPEC-0039) — MUST enable the peer
at once, with the same effect on its waiting todos. An `operator` disable, should one be added, MUST NOT
be lifted by a trial. `list_a2a_peers` MUST show each peer's relay health, its disabled state and, while
it is disabled, when it is next tried.

#### Scenario: Dead peer is disabled

- **GIVEN** a peer whose receiver has been down for 10 consecutive relays
- **WHEN** an 11th todo becomes ready
- **THEN** no relay is sent, and `list_a2a_peers` shows `enabled = false` with
  `disabled_reason = "consecutive_failures"`

#### Scenario: A disabled peer comes back by itself

- **GIVEN** a disabled peer with three waiting todos, whose receiver is up again
- **WHEN** its trial is due
- **THEN** one relay is sent; once it is delivered the peer shows `enabled = true`, and the other two
  todos are relayed

### REQ-6: Presence

This requirement applies once SPEC-0022 (endpoint presence) is implemented. Until then, every
endpoint's effective presence is `in`, and relays fire under REQ-1 alone.

A relay MUST NOT fire while its endpoint's effective presence is `out`, and todos created while the
endpoint is out stay `pending`, as SPEC-0022 requires. When the endpoint's presence changes from `out`
to `in` and it has at least one push-eligible pending todo, each such peer MUST receive one relay
per waiting todo — each with its full payload, its own stable message id and its own callback,
exactly as if that todo had just become ready, and never one relay covering several todos, because
a peer must be able to work what it is sent (ADR-0060). The pass is decided by the same
conditional `presence_seen` update that decides the SPEC-0022 digest, so a transition produces one
relay per waiting todo per peer across all instances and restarts. One pass MUST re-fire at most the
50 oldest waiting todos; the rest stay `pending` and claimable by pull. A peer endpoint whose owner
set `ignore_presence` MUST fire under REQ-1 regardless of presence.

#### Scenario: Clocked-out endpoint holds its relay

- **GIVEN** a peer endpoint that is `out`
- **WHEN** 3 push-eligible todos are created
- **THEN** no relay fires, and at clock-in the peer receives 3 relays, one per todo, each with its
  full payload and its own callback

### REQ-7: Observability

Switchboard MUST add these series to the SPEC-0023 registry, with bounded labels only:

```
switchboard_relay_relays_total{outcome}        counter
   # outcome: delivered|failed|dropped|busy
switchboard_relay_attempts_total{result}       counter
   # result: 2xx|3xx|4xx|5xx|timeout|network|tls|rejected_ssrf|busy|rpc_error|rpc_refused
switchboard_relay_peers_disabled_total{reason} counter
   # reason: consecutive_failures|operator
```

Peer ids, URLs and hosts MUST NOT be labels. Every attempt MUST produce a structured log line with the
peer id, the todo id, the attempt number, and the outcome.

#### Scenario: Metrics carry bounded labels

- **WHEN** relays fire for peers across queues
- **THEN** the series above increment with only the enumerated label values, and no peer id or URL
  appears as a label

### REQ-8: Error Handling Standards

All error-producing operations in this capability MUST follow structured error handling:

- Errors MUST be wrapped with contextual information at each layer boundary (e.g., "relay failed:
  message/send failed: dial tcp: connection refused").
- Sentinel errors MUST be defined for relay failure modes callers need to distinguish: card-gone,
  SSRF rejection, callback-token mismatch, and terminal-todo frame rejection.
- Silent error swallowing MUST NOT occur — every failure MUST be returned to the caller, logged with
  sufficient context, or explicitly handled with a documented reason for suppression.
- Structured logging MUST be used for error reporting (key-value pairs, not string interpolation).

#### Scenario: Failures are diagnosable

- **WHEN** a relay fails at the dial stage
- **THEN** the failure is logged with the peer id, todo id, attempt number, and classified reason —
  not swallowed silently

### REQ-9: Concurrency Safety

Relay delivery and callback handling MUST follow safe concurrency patterns:

- Context propagation MUST be used for cancellation and timeout signaling across every outbound relay
  attempt and callback request.
- Delivery-worker lifecycle MUST be explicitly managed — retry-scheduling workers MUST have a clean
  startup and graceful shutdown.
- Race safety MUST be ensured for the per-peer health counters and the per-relay token registry under
  concurrent outcomes; shared state MUST be protected by appropriate synchronization or eliminated via
  message passing.
- Concurrent tests for this capability MUST run with race detection enabled in CI.

#### Scenario: Health counters stay correct under concurrency

- **WHEN** relays for one peer succeed and fail concurrently across instances
- **THEN** `consecutive_failures` reflects the true run of failures, and the auto-disable threshold
  fires exactly once

### REQ-10: Database Operation Standards

Relay and callback writes MUST follow structured data access patterns:

- Transactions MUST be used for any multi-step mutation (a callback frame's state transition plus its
  audit record).
- Connection lifecycle MUST be explicitly managed — connections MUST be returned to the pool after
  use, with timeouts configured.
- Query parameters MUST use parameterized queries — string interpolation in queries MUST NOT occur.

#### Scenario: Frame transition and audit are atomic

- **WHEN** a callback frame transitions a todo
- **THEN** the state change and its audit record commit together or not at all

## Security Requirements

### Authentication

| Endpoint | Auth | Justification |
|----------|------|----------------|
| Relay POST (outbound to the peer's card `url`) | Per the peer's auth descriptor | Switchboard acts as an A2A client; the peer's declared scheme is applied with the stored secret. |
| Callback route (`/relay/{token}`) | Per-relay token in path | The unguessable token is the credential, exactly like a self-managed webhook's ingest URL (ADR-0012); an unknown token 404s. |
| Peer health visibility (`list_a2a_peers`) | Required | Vended-endpoint bearer credential scoped to the caller's owner scope. |

### Rate Limiting

Callback POSTs MUST be rate-limited per token to bound a chatty peer's frame flood, and the relay
path MUST be rate-limited per destination host so switchboard cannot be used as a request amplifier
against a third-party target (SPEC-0019's pattern). Outbound relay attempts inherit the per-attempt
bounds in REQ-2 and REQ-4.

### Security Headers

All HTTP responses from the callback route and peer surfaces MUST include:
- `Content-Security-Policy`: `default-src 'none'` (JSON API, no embedded content)
- `X-Frame-Options`: DENY
- `X-Content-Type-Options`: nosniff
- `Referrer-Policy`: strict-origin-when-cross-origin

### Request Body Size Limits

The callback route MUST bound bodies with `http.MaxBytesReader` at 256 KiB, matching the A2A surface's
limit (SPEC-0018). Outbound relay responses MUST be read at most 64 KiB before discarding (REQ-2).

### CSRF Protection

The callback route is a token-in-path API, never a browser-form flow; CSRF protection is not
applicable in the browser-session sense. State changes rely on possession of the per-relay token.

### Redirect Validation

Outbound relay dials MUST NOT follow redirects automatically: a `3xx` from the peer's card `url` MUST
be recorded as a failed attempt with the status code, and its `Location` MUST NOT be dialled, because
following it would bypass the SSRF validation performed on the originally-fetched card `url`.

## More Information

* Why relay is full A2A (`message/send` + push callback) rather than a notify-hook style POST:
  [ADR-0060](../../../adrs/ADR-0060-agent-relay-server-push-to-agents.md).
* Peer registration, the card cache, and the transport marker:
  [SPEC-0039](../a2a-peers/spec.md), [ADR-0059](../../../adrs/ADR-0059-external-a2a-agents-register-by-agent-card.md).
* The doorbell relay sits beside: [SPEC-0011](../channels/spec.md). The delivery-worker, health, and
  presence patterns it reuses: [SPEC-0024](../notify-hooks/spec.md),
  [SPEC-0022](../endpoint-presence/spec.md).
* The A2A RPC surface and task states: [SPEC-0018](../a2a-tasks/spec.md); the push-config shapes:
  [SPEC-0019](../a2a-push-notifications/spec.md).
* The SSRF validator: `internal/push/ssrf.go`, per
  [ADR-0029](../../../adrs/ADR-0029-outbound-todo-webhooks.md).