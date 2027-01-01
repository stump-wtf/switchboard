---
status: proposed
date: 2026-12-16
decision-makers: Joe Stump
extends: [ADR-0013, ADR-0029]
related: [ADR-0021, ADR-0022, ADR-0024, ADR-0027]
governs: [SPEC-0040]
---

# ADR-0060: Agent Relay — Server Push of Todos into A2A Sessions

> **Amended 2026-12-16, with the relay-held claim.** The relay now claims the todo on the peer's
> behalf before its first `message/send`. The store's terminal and interrupt transitions are legal
> only from `claimed`, so without this a peer's `completed` frame had no legal transition and a
> silent peer was never recovered. The "Mechanics" bullet and two "Confirmation" lines carry it.
>
> **Amended 2026-12-31, with silent-task reconciliation (#702).** Push remains the normal return
> path. At lease expiry, switchboard may make one bounded `tasks/get`/`GetTask` query for a claim that
> already has a task id: an active response renews the claim, a terminal response uses the same guarded
> frame transition, and an uncertain response receives a bounded retry lease rather than an immediate
> requeue. Once the claim reaches the maximum lease age, an unusable query falls back to the ordinary
> exact-claim transition. The ordinary sweep excludes relay A2A claims so it cannot win the list/query
> race. This is not continuous client polling, and it does not make an unsupported query a delivery.

## Context and Problem Statement

A todo is durable and pull-based; push is a notify layer over it. Three wake paths exist today. The
Channels doorbell rings a live MCP session ([ADR-0013](ADR-0013-channels-push-delivery.md)); notify
hooks POST a signed, payload-free notification to a URL for consumers with no session
([ADR-0029](ADR-0029-outbound-todo-webhooks.md)); and A2A's `PushNotificationConfig` gives an external
caller a registered webhook for task-state transitions
([ADR-0021](ADR-0021-a2a-task-delegation-transport.md), SPEC-0019).

None of them *is* the work hand-off for an external A2A agent. A doorbell needs an MCP session that an
A2A-native runtime (kagent and friends) does not hold. A notify hook carries identifiers and a summary
but no payload, and rings a door, not a session — the consumer still has to know where to fetch the
work from. `PushNotificationConfig` runs in the wrong direction for intake: it notifies a caller about
tasks, it does not start one. When a delivery routes to a peer endpoint registered by agent card
([ADR-0059](ADR-0059-external-a2a-agents-register-by-agent-card.md)), **how does the work itself get
pushed into the peer, and how does the peer's finished work close the todo?**

## Decision Drivers

* **The queue stays the ledger.** Push never gates correctness: a relay that fails, times out, or is
  never configured loses nothing — the todo is `pending` and claimable
  ([ADR-0007](ADR-0007-todos-as-core-primitive.md), ADR-0013's contract).
* **One trigger, many wakes.** The store's committed-transition hook already drives the doorbell, the
  notify hooks and A2A streaming. Relay must fire from the same hook, on the same sender gate, not a
  second transition-detection path.
* **Server push first, bounded reconciliation at lease expiry.** The peer is a server behind its card
  `url`; switchboard is the client. The relay POSTs `message/send` — A2A's intake — so the peer's
  gateway creates the Session and runs the turn without continuous polling. A single task query at
  lease expiry is the fallback for a peer that accepted work but went silent, not a second delivery
  path.
* **The loop must close.** A relay that fires and forgets leaves the todo `pending` forever while the
  peer finished minutes ago. The peer's task-state updates must be able to transition the todo, and
  A2A's own push-notification mechanism is the standard way to receive them.
* **Requeues are real.** A lease expiry or a failed attempt re-queues the todo; the peer that died the
  first time may be alive the second. Relay fires on requeue exactly like the notify hooks do.
* **Bounded, observable, self-healing.** Notify hooks already set the pattern: per-target health,
  consecutive-failure auto-disable, bounded attempts off the ingest path.

## Considered Options

* **(A) Notify-hook style**: relay a payload-free `todo.ready` POST to the peer's card `url` and let the
  peer fetch by claiming.
* **(B) Full relay over A2A**: POST `message/send` with the todo's payload as the message, register a
  `PushNotificationConfig` callback on the created task, and let task-state updates transition the todo.
* **(C) Streaming relay**: open `message/stream` / `SubscribeToTask` SSE per todo and mirror events
  into the todo's history.

## Decision Outcome

Chosen option: **"(B) Full relay over A2A."** Because the peer is an A2A server, `message/send` is its
native intake — one POST creates the task, delivers the work, and yields a task id to correlate on —
and `PushNotificationConfig` is the native, durable way to get state back without holding a connection.

### Mechanics

* **Transport selection.** A todo pinned to an endpoint wakes by that endpoint's `transport` marker
  ([ADR-0059](ADR-0059-external-a2a-agents-register-by-agent-card.md)): `mcp` rings the Channels
  doorbell; `a2a` fires the relay. Both run from the same committed-transition hook and the same
  sender gate as the notify hooks (per-source verification, or a token-trust self-managed webhook).
* **The relay POST.** Switchboard POSTs an A2A JSON-RPC `message/send` to the peer's card `url`,
  authenticated with the peer's stored auth descriptor. The message carries: a text part with the
  one-line summary the doorbell would have carried, and a data part with the todo's identifiers and
  payload — queue, kind, source, title, routing trace, work order when present. The peer's gateway
  creates the Session (kagent's model: no session id in, fresh session out) and returns a `Task` whose
  id switchboard records on the todo.
* **The push callback.** The `message/send` request registers a `PushNotificationConfig` whose URL is
  switchboard's own callback route, with a per-relay token. The peer POSTs `Task`,
  `TaskStatusUpdateEvent`, and `TaskArtifactUpdateEvent` frames to it — the same `StreamResponse`
  shapes SPEC-0019 already specifies for the reverse direction.
* **The relay holds the claim.** Before the first attempt the relay claims the todo in the peer
  endpoint's scope under a relay claimant identity, and it sends nothing for a todo it could not claim.
  Every transition below is legal only from `claimed` under the claim's owner, so this is what makes
  the loop closable at all — including for a peer that lives entirely on A2A and never presents the
  credential. `working` and artifact frames heartbeat the claim; a relay whose every attempt fails
  releases it, back to `pending`.
* **Silent-task reconciliation.** Before the ordinary expired-lease sweep, an expired relay claim with
  a stored task id is fenced with a short probe lease and queried with `tasks/get` or A2A 1.0
  `GetTask`, using the same authentication and SSRF rules as the send. `submitted` and `working`
  responses heartbeat the same claim; terminal and interrupt responses go through the guarded relay
  frame path. A stale response cannot overwrite a newer callback or attempt. Query errors, malformed
  responses, unfamiliar states, and peers without the method do not count as completion: the exact
  fenced claim receives a 15-minute retry lease, with an exact-claim requeue/dead-letter fallback once
  the claim reaches the 24-hour maximum age. The ordinary sweep excludes relay A2A claims, closing the
  list/query expiry race. An endpoint whose peer cannot answer queries should configure a default lease
  longer than its silent turn (see the self-hosting guide). The separate interrupt-lease reaper retains
  its existing recovery behavior for interrupted rows.
* **Closing the loop.** Callback frames transition the todo through the same state machine every
  worker uses: `completed` → `done` (with the terminal task's artifacts recorded in the todo's
  result), `failed` → `failed` (retry backoff applies, and a retry re-fires the relay with a fresh
  attempt), `input-required` / `auth-required` → the interrupt states, `canceled` → `canceled`. The
  callback is authenticated by the per-relay token in its path, exactly like a self-managed webhook's
  ingest URL is its credential.
* **Requeues re-fire.** A todo returned to `pending` by lease expiry or retry backoff fires the relay
  again, with the attempt number carried so the peer can tell a fresh run from a re-run. The silent-task
  query runs first when it can establish that the original task is still active; a genuinely dead or
  unreconcilable claim still re-fires. Dedup rests on the todo's idempotency key and the message id,
  never on exactly-once delivery.
* **Delivery is best-effort and off the ingest path.** The notify-hook delivery pattern applies
  wholesale: bounded in-process queue, drop-and-count on overflow, 5-second attempt timeout, at most
  three attempts on ~1s/~5s jittered backoff, no persisted pending deliveries, per-peer health with
  consecutive-failure auto-disable, and `webhook-id`-style stable ids across attempts so a receiver
  can dedup.
* **Presence.** Relay respects endpoint presence like notify hooks do, with the same
  `ignore_presence` opt-out for on-demand peers: a peer is a server, but a clocked-out endpoint's
  owner may still want the push held until clock-in.

### Consequences

* Good, because the peer gets the whole work item in one POST — payload, trace, work order — instead of
  a doorbell it must then go fetch, and an A2A-native runtime needs no MCP credential to be useful.
* Good, because the loop closes in-band: the todo's state becomes the peer's task state through the
  existing state machine, with artifacts landing in the todo's result for audit.
* Good, because it reuses three proven pieces — the commit hook, the notify-hook delivery worker, and
  SPEC-0019's push-config shapes — rather than inventing a fourth wake path.
* Bad, because switchboard now terminates A2A JSON-RPC as a client: two URL surfaces (the peer's card
  `url`, and switchboard's own callback route) and an auth descriptor per peer to keep correct. The SSRF
  guard runs at registration and before every dial; the callback route is token-gated like any ingest.
* Bad, because a peer that accepts the relay but never calls back can outlive its lease. The bounded
  task query reconciles peers that answer it; other peers use the bounded retry and maximum-age requeue
  re-fire, so their operator must size the endpoint lease for the silent turn and relay health remains
  visible per peer.
* Bad, because `message/send` semantics differ between A2A implementations (some block until the task
  finishes, some return immediately). Mitigated by treating the response as advisory: the recorded task
  id and the push callback are the source of truth, and a slow responder is bounded by the attempt
  timeout without failing the relay.

### Confirmation

* A todo pinned to an `a2a`-transport endpoint produces exactly one `message/send` POST to the peer's
  card `url` carrying the summary text part and the payload data part, and the todo records the
  returned task id.
* The same todo returned to `pending` by lease expiry produces a second relay with `attempt ≥ 1`; a
  redelivery that dedups onto the live todo produces none. If the accepted task instead answers
  `working` after silence, reconciliation renews the claim and produces no second relay; a later
  `completed` response finishes that one todo as `done` with exactly one relay.
* A callback frame of `completed` transitions the todo to `done` with the terminal artifacts in its
  result; `failed` routes it through retry backoff; an unknown token on the callback route 404s.
* A todo the relay could not claim — already held by a session that pulled it with the peer's
  credential, or terminal — produces no `message/send`.
* A relay whose every attempt fails releases its claim; the todo is `pending` and claimable again.
* With the peer's card `url` unreachable, ingest latency is unchanged and the todo is `pending` and
  claimable; after 10 consecutive failures the peer's relay is disabled and says so.
* A todo that fails the sender gate fires no relay, matching the notify-hook gate.

## Pros and Cons of the Options

### (A) Notify-hook style POST to the card URL

* Good, because it is the smallest possible change: one POST, no A2A semantics.
* Bad, because it discards what makes the peer an A2A server: no task id comes back, there is nothing
  to correlate a completion against, and the peer must poll or hold its own queue to learn the work —
  the exact client-poll shape this ADR exists to replace.

### (B) Full relay over A2A

* Good, because `message/send` is the peer's native intake and `PushNotificationConfig` its native
  return path — one protocol, both directions, no switchboard-proprietary glue.
* Good, because the todo's state machine already has the interrupt and terminal states the peer's task
  states map onto.
* Bad, because switchboard takes on A2A client behavior (version negotiation, implementation quirks)
  that the MCP-side code never needed.

### (C) Streaming relay over SSE

* Good, because streaming yields every event as it happens and could mirror artifacts into the todo's
  history in flight.
* Bad, because it couples relay delivery to long-lived connections the notify-hook worker model
  explicitly avoids; a restart loses in-flight streams, and backpressure on a bounded queue is harder
  than on request/response POSTs. Streaming stays available to peers that hold a credential and ask
  for it (SPEC-0018); relay v1 uses push callbacks.

## Architecture Diagram

```mermaid
sequenceDiagram
  participant H as commit hook
  participant T as todo (pending)
  participant P as peer (A2A server)
  participant C as switchboard callback route

  H->>T: created / requeued (sender gate passed)
  T->>P: POST message/send (summary + payload data part,<br/>pushNotificationConfig → callback URL)
  P-->>T: Task {id} recorded on todo
  Note over P: peer gateway creates Session,<br/>runs the turn
  P->>C: TaskStatusUpdateEvent / TaskArtifactUpdateEvent frames<br/>(per-relay token)
  C->>T: completed → done (artifacts in result)<br/>failed → retry · input-required → interrupt
  Note over T: lease expiry → task query →<br/>active: renew · terminal: close · uncertain: retry
```

## More Information

* Peer registration and the transport marker: [ADR-0059](ADR-0059-external-a2a-agents-register-by-agent-card.md).
* The doorbell and notify hooks this sits beside: [ADR-0013](ADR-0013-channels-push-delivery.md),
  [ADR-0029](ADR-0029-outbound-todo-webhooks.md). Presence: [ADR-0027](ADR-0027-endpoint-presence-clock-in-clock-out.md).
* The A2A RPC surface and push-config shapes: [ADR-0021](ADR-0021-a2a-task-delegation-transport.md),
  SPEC-0018/SPEC-0019. Routing that selects the peer: [ADR-0024](ADR-0024-event-routing-deterministic-and-llm.md).
* Requirements: [SPEC-0040](../openspec/specs/agent-relay/spec.md).