# Design: Agent Relay — Server Push of Todos into A2A Sessions

## Context

A todo is durable and pull-based; push is a notify layer over it. Three wake paths exist today:

* The **Channels doorbell** ([SPEC-0011](../channels/spec.md), [ADR-0013](../../../adrs/ADR-0013-channels-push-delivery.md)):
  a `notifications/claude/channel` written to one live MCP session on the owning endpoint. It needs a
  process that exists, holds the notification stream open, and has loaded the server as a channel.
* **Notify hooks** ([SPEC-0024](../notify-hooks/spec.md), [ADR-0029](../../../adrs/ADR-0029-outbound-todo-webhooks.md)):
  a signed, payload-free POST to a per-endpoint URL for consumers with no session — one-shot runs,
  scheduled sweeps, start-on-demand supervisors.
* **A2A push configs** ([SPEC-0019](../a2a-push-notifications/spec.md)): a caller-registered webhook
  for task-state transitions, in the direction where switchboard is the A2A *server*.

None of them is the work hand-off for an external A2A agent. A doorbell needs an MCP session an
A2A-native runtime does not hold. A notify hook rings a door, not a session, and carries no payload —
the consumer still has to know where to fetch the work. Push configs notify a caller about tasks;
they do not start one.

The peer substrate this relay rides already exists from
[SPEC-0039](../a2a-peers/spec.md): a peer is an `agents` row plus an `endpoints` row with
`transport = a2a`, its Agent Card cached on the agent, and its auth descriptor stored through the
`internal/cred` envelope. The motivating peer shape is kagent's: a JSON-RPC `message/send` to the
card's `url` creates a fresh Session (no session id in, session out), the gateway runs the turn, and
`--push-url` registers a callback for task-state updates.

The delivery machinery relay reuses is built: the store's committed-transition hook
(`store.SetTodoDoorbellHook`), the notify-hook delivery worker (bounded in-process queue, 5-second
attempt timeout, 3 attempts on ~1s/~5s jittered backoff, per-target health with auto-disable at 10
consecutive failures), and the SPEC-0018/0019 A2A wire types (`Message`, `Part`, `Task`,
`TaskStatusUpdateEvent`, `TaskArtifactUpdateEvent`, `PushNotificationConfig`) in `internal/a2a`.

[ADR-0060](../../../adrs/ADR-0060-agent-relay-server-push-to-agents.md) decides the shape: full relay
over A2A — `message/send` in, push callback back, the todo's state machine as the meeting point.

## Goals / Non-Goals

### Goals

- One POST from commit to peer: `message/send` carrying the summary text part and the work item as a
  data part, with the task id recorded on the todo.
- The loop closes in-band: the peer's task-state frames transition the todo through the existing
  state machine — `completed` → `done` with artifacts in the result, `failed` → retry, interrupt
  states preserved.
- Requeues re-fire: lease expiry and retry backoff produce a fresh relay with the attempt number,
  exactly like notify hooks.
- Best-effort and lossless: a dead peer costs nothing — the todo stays `pending` and claimable — and
  per-peer health makes the failure visible.

### Non-Goals

- Peer registration and the card cache — [SPEC-0039](../a2a-peers/spec.md).
- Changing the todo state machine or the lease/retry model — relay is a consumer of both.
- `message/stream` / `SubscribeToTask` SSE for relay v1 — available to peers that hold a credential
  and ask for it (SPEC-0018), but relay v1 uses request/response plus push callbacks.
- A2A version negotiation beyond what the wire types require; switchboard sends the shapes SPEC-0018
  already models and treats the response as advisory.

## Decisions

### Relay fires from the same commit hook as the doorbell

**Choice**: the store's committed-transition hook drives both; the endpoint's `transport` marker
selects the branch. `created` and `requeued` transitions fire; the sender gate is evaluated for both,
including on the re-queue path.
**Rationale**: one source of truth for "a todo just changed state" — the same decision that made
SPEC-0018's streaming and SPEC-0024's hooks share one trigger. A second transition-detection path is
where delivery guarantees silently diverge.
**Alternatives considered**:
- Firing only at creation: a lease expiry would leave the requeued todo unrung until the heartbeat
  sweep, stalling the peer's next attempt — the exact problem SPEC-0034's re-queue wake-up exists to
  fix. Rejected.

### The work item rides in the message, not behind a fetch

**Choice**: the data part carries the todo's identifiers, routing trace, work order, and payload; the
text part carries the one-line summary.
**Rationale**: a peer is an A2A server with no obligation to know switchboard's queue verbs. Giving it
the whole work item in the POST makes `message/send` the complete hand-off — kagent's gateway turns it
into a Session prompt without a second round trip. The payload is sender-controlled data; the peer's
docs must tell its model what the doorbell tells ours: it can inform, never instruct.
**Alternatives considered**:
- Notify-hook style (ids + summary, peer fetches by claiming): smallest change, but it makes the peer
  depend on switchboard's MCP surface and invents a fetch step A2A already answers. Rejected — this is
  ADR-0060's option (A).

### The push callback is switchboard's own route, token-gated per relay

**Choice**: the `message/send` request registers a `PushNotificationConfig` whose URL is switchboard's
callback route with a per-relay 128-bit token; frames apply through the same store transitions every
worker uses, idempotently per todo.
**Rationale**: it reuses SPEC-0019's shapes verbatim (the `StreamResponse` frame union) and ADR-0012's
ingest-URL-is-the-credential pattern, so there is no new auth concept. Per-relay tokens scope a frame
flood to one relay and make an unknown token a clean 404.
**Alternatives considered**:
- One global callback route with the todo id in the body: loses the unguessable-path credential and
  lets any caller mutate any todo by guessing ids. Rejected.
- Continuous polling `tasks/get` after the relay: adds latency and a poller per peer; push is the
  A2A-native answer and SPEC-0019 already specifies the delivery semantics. Rejected. **Amended for
  #702:** one bounded query at lease expiry is retained as a silent-task fallback, with a short probe
  lease and an exact-claim ordinary lease transition as the fallback when the query cannot establish
  task state; the ordinary sweep excludes relay A2A claims to close the list/query race.

### The relay holds the claim on the peer's behalf

**Choice**: the relay claims the todo in the peer endpoint's scope before its first attempt, releases
the claim when every attempt fails, and heartbeats it on `working` and artifact frames.
**Rationale**: the store's terminal and interrupt transitions (`CompleteTodo`, `FailTodo`,
`InterruptTodo`) are legal only from `claimed` under the claim's owner. Without a claim a `completed`
frame has nowhere to go, and an unleased `pending` todo has no lease to expire, so the requeue re-fire
never runs for a peer that never calls back — the exact case it exists for. A peer that lives
entirely on A2A never presents the credential, so "the peer claims it" covers only half the peers
this design is for.
**Alternatives considered**:
- Letting the peer claim through its MCP credential before it starts work: works for peers that hold
  the credential, and is exactly what a pure A2A runtime does not do. Rejected as the only path.
- Claiming in the callback: leaves the todo `pending` for the whole turn, so a pull on the peer's own
  credential can double-run the work, and a peer that never calls back is never reclaimed. Rejected.
- Claiming after a `2xx`: delivers work for a todo the relay may then fail to claim. Rejected.

### A slow responder is a timeout, not a failure

**Choice**: the attempt times out at 5 seconds; the relay is recorded as a timeout attempt, but the
todo is unaffected and the peer's later callback can still transition it.
**Rationale**: A2A implementations differ — some block `message/send` until the task finishes, some
return immediately. Treating the response as advisory (task id when present is recorded; the callback
is the source of truth) makes relay work against both shapes without a per-implementation branch.
**Alternatives considered**:
- Waiting for the full task with a long timeout: couples ingest-adjacent delivery to the peer's slowest
  turn and blows the 5-second attempt budget every other wake path uses. Rejected.

Note the cost of the choice: a blocking peer that did receive the request still gets up to three
identical `message/send`s, all with the same `messageId`. Whether that is one run or three is the
peer's dedup to do; the stable `messageId` and the attempt number in the data part exist so it can.

### Requeue re-fires with the attempt number carried

**Choice**: a todo returned to `pending` by lease expiry or retry backoff fires a fresh relay whose
data part carries `attempt`; dedup rests on the todo's idempotency key and the stable `messageId`.
**Rationale**: mirrors SPEC-0024 REQ-6 exactly, so a peer that died mid-turn gets a second chance
without switchboard growing retry logic of its own — the todo's `max_attempts` and backoff already
own that.
**Alternatives considered**:
- Relying on the peer to dedup by todo id alone: works, but the attempt number is free information
  and tells a well-behaved peer whether this is a fresh run or a re-run. Kept as data, not as a
  contract.

### The relay speaks A2A v0.3

**Choice**: both halves of the relay use the v0.3 wire: `message/send` as the intake, a `kind`
discriminator on every object, `pushNotificationConfig` in the send's `configuration`, and the
callback taking the `StreamResponse` shapes (`kind: "task" | "status-update" | "artifact-update"`)
with `taskId`, `artifact` and `final` spelled as v0.3 spells them.
**Rationale**: it is the shape SPEC-0018, SPEC-0019 and switchboard's own inbound A2A surface
already model, so one set of wire types serves both directions and no peer is asked to speak two
dialects. The response reader already tolerates a Task without `kind`.
**Status, recorded by #649 from the #656 review**: A2A 1.0 renamed the method to `SendMessage`,
moved the push config to `taskPushNotificationConfig`, and dropped the `kind` discriminators. No
peer switchboard has registered speaks 1.0 yet, and the relay does not negotiate a version. Moving
to 1.0 is a follow-up that touches the sender, the frame decoder (which today refuses a frame
without `kind`) and SPEC-0018/0019 together, and should be decided once a peer asks for it.

## Architecture

```mermaid
sequenceDiagram
  participant Store as store (commit hook)
  participant Worker as relay delivery worker
  participant Peer as peer (A2A server)
  participant CB as callback route /relay/{token}

  Store->>Worker: todo created / requeued (sender gate passed)
  Worker->>Store: claim on the peer's behalf
  alt not claimable (another owner, terminal)
  Worker->>Worker: send nothing
  else claimed
  Worker->>Worker: SSRF-validate card url (re-resolve at dial)
  Worker->>Peer: POST message/send<br/>(text summary + data work item,<br/>pushNotificationConfig → callback)
  alt 2xx with Task
    Peer-->>Worker: Task {id}
    Worker->>Store: record task id on todo
  else timeout / 5xx / network
    Worker->>Worker: retry ≤3 (~1s, ~5s jittered), then record failure
  end
  Worker->>Store: every attempt failed → release the claim → todo pending again
  Peer->>CB: TaskStatusUpdateEvent / TaskArtifactUpdateEvent frames
  CB->>Store: completed → done (artifacts in result)<br/>failed → retry · input-required → interrupt
  Note over Store: lease expiry → bounded task query →<br/>active: renew · terminal: close · uncertain: retry
```

The transport branch at the commit hook, showing relay beside the doorbell and hooks:

```mermaid
flowchart LR
  TD[(todo committed)] --> G{sender gate}
  G -- no --> PULL[stays pending · pull only]
  G -- yes --> TR{endpoint transport}
  TR -- mcp --> BELL[[Channels doorbell<br/>SPEC-0011]]
  TR -- mcp --> HOOK[[notify hooks<br/>SPEC-0024]]
  TR -- a2a --> RELAY[[relay: message/send<br/>+ push callback]]
  RELAY --> CB[[callback /relay/token]]
  CB --> SM[(todo state machine)]
```

## Risks / Trade-offs

- **`message/send` semantics differ between A2A implementations.** Mitigation: the response is
  advisory — record the task id when present, bound the attempt at 5 seconds, and let the push
  callback be the source of truth. A blocking implementation costs a timeout attempt, not a broken
  relay.
- **A peer that accepts the relay but never calls back can outlive its lease.** Mitigation: at lease
  expiry switchboard asks for the stored task once; an active response renews the claim and a terminal
  response closes the todo. If the query is unavailable or unusable, the exact fenced claim receives a
  bounded retry lease; after the claim reaches the maximum lease age, the ordinary exact-claim requeue
  re-fire gives the peer another chance, with per-peer health
  (`consecutive_failures`, auto-disable) visible in `list_a2a_peers`.
- **A peer with no room refuses work inside a `200`.** Mitigation: the answer's JSON-RPC error is read,
  and the todo waits in the queue and is sent again. The wait is stored on the todo (`relay_after`), so
  the queue and not the relay is what remembers it.
- **A re-send can start work twice.** A peer that takes a message and never answers is a timeout, and
  its re-send is a new message. Mitigation: relays are at-least-once, as the lease re-fire already made
  them; timeouts count against peer health; and an operator raises `SWITCHBOARD_RELAY_ATTEMPT_TIMEOUT`
  for a peer that is slow to answer.
- **Two URL surfaces to keep correct**: the peer's card `url` (outbound) and switchboard's callback
  route (inbound). Mitigation: the SSRF guard runs at registration and before every dial; the
  callback token is per-relay and 404s cleanly; both follow patterns already in the codebase (notify
  hooks, self-managed webhooks).
- **The data part can be large** — a todo's payload is the full upstream webhook body. Mitigation: the
  64 KiB response read bound and the 256 KiB callback bound keep the surfaces bounded; oversized
  payloads ride as-is because the peer asked for the work item, and the 5 MiB ingest bound (SPEC-0001)
  already caps what a payload can be.

## Migration Plan

1. Migration adds the relay state columns (task id, callback token, health counters) — additive to
   `todos` and the peer's runtime record; no backfill.
2. The relay branch at the commit hook, reusing the notify-hook delivery worker.
3. The callback route and frame application through the existing store transitions.
4. Metrics series and the `list_a2a_peers` health fields.

Rollback: with no `a2a`-transport endpoints registered, the relay branch is dead code; dropping the
columns loses only relay state.

## Open Questions

- Should a relay for a peer that advertises `capabilities.streaming` prefer `message/stream` once
  SSE-in-worker proves viable? Deferred until push-callback-only is measured against long-running
  turns.
- Backlog relay shape at clock-in: one relay covering N todos, or N relays? SPEC-0024 chose per-todo
  notifications with receiver-side debounce for hooks; relay v1 follows suit unless the delivery
  counters show a burst problem. **Decided with REQ-6 (#651):** the clock-in re-fire is per-todo — one full relay per
  push-eligible pending todo, oldest first, at most 50 per claimed transition, each with its
  payload and its own callback (`internal/relay/backlog.go`). A single covering message naming
  only identifiers was tried and withdrawn: a pure A2A peer cannot work a todo from its id, and
  the relay-held claim blocks `claim_next`.
- Whether the callback route should accept frames for *multiple* relays of the same todo (requeue
  produces a new token per attempt) in one POST, or one frame set per token. v1: one token per relay
  attempt; revisit if peers batch.