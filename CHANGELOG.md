# Changelog

All notable changes to Switchboard are documented in this file.

The format is based on [Keep a Changelog 1.1.0](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

Every release section is written by a person from the commit history, not generated
from commit subjects. `[Unreleased]` accumulates the entries for the next release and
is emptied at tag time. Pre-1.0, a superseded surface is removed outright rather than
deprecated, so a breaking change is listed under **Breaking** and carries a note in
[Upgrading](https://github.com/stump-wtf/switchboard/blob/main/docs/guides/15-upgrading.md).

## [Unreleased]

### Added

- **Deciders: decision-model judges routing rules can deliver to.** A new, off-by-default
  `SWITCHBOARD_DECIDERS` block (a JSON array) configures named decision-model judges, and a webhook
  routing rule can now target one beside a queue: an action `{"decider": "argus"}` routes matching
  deliveries to that decider through the same rules engine, delivery storage, idempotency, retry
  and replay as any other route — nothing is enriched unless a rule routes it there, and a decider
  route mints one todo on the owner endpoint (no fan-out), so one delivery is judged once. The
  runner asks the decider's decision provider (v1: systemone, default endpoint
  `http://ai05.stump.rocks:8002/v1/systemone`) four questions about the item (kind, size, risk,
  safe), then executes the decider's ordered, declarative **actions**. Every action names its
  `provider` explicitly — the service it acts on. In v1 an action acts on the forge its delivery
  came from: an action naming another service (a Gitea delivery's GitHub action, a `jira` with no
  adapter) is skipped with a reason naming why, never a failed delivery. Action types: `label`
  (`labels_from` a question, gated on the decider's `threshold` — 0.8 by default — or the action's
  own `min_probability`), `needs_human`, `close`, `reopen`, each with its own `when` guard over
  the decision (`safe=false`, `kind=bug`, `kind!=story`); `react` (emoji) is a documented,
  unimplemented seam. **Labels are never created**: the vocabulary is the org's own taxonomy —
  unprefixed `bug`/`feature`/`toil`/`story` (`docs` is a flag, not a kind), `size/S|M|L|XL`,
  `risk/low|med|high` — the adapter lists the repository's (and a Gitea organization's) labels and
  applies only those that exist, recording `label(s) absent: …` on the todo; an answer outside the
  vocabulary is a recorded skip. Each provider an action names must appear in the decider's
  **per-decider write credentials** map (`env:NAME`, an environment variable read at startup —
  the `argus` bot's Gitea PAT with label scope, `joestump-agent` with issues write; the webhook's
  read-only provider token is refused), or the configuration fails startup. The todo completes
  with a result recording the answers and what each action did (one action failing never skips
  the others), and a failed decision call fails the todo for the store's bounded retry — the
  runner listens on requeues exactly as the agent relay does. An adapter never comments or
  retitles; the repository acted on is the payload's own. This is where the decision-model
  classification the old `argus` bot (now torn down) used to do lives, driven by routing rules
  instead of a sidecar.
- **An operator can read a todo's full history across a lane's consumer endpoints.** The operator
  read verb `queue_stats` now also switches `get_todo` to the tenant-scoped read the supervision
  surface uses: it reads any todo its human owns in the endpoint's granted queues — another
  consumer's claimed todo included — with its lease, result and full attempt history. A consumer
  credential holds no `queue_stats` grant and keeps the endpoint-scoped `get_todo` of SPEC-0034,
  so it still cannot read a sibling endpoint's todo. See
  [ADR-0056](docs/adrs/ADR-0056-operator-queue-supervision-over-mcp.md).
- **The reconcile pass: a scheduled read of each provider that re-drives what intake never saw.** Every
  `SWITCHBOARD_RECONCILE_INTERVAL` (15m by default, and once at startup) switchboard lists the recently
  updated issues and pull requests of every GitHub and Gitea webhook that has a provider connection,
  diffs them against the events intake recorded for that webhook, and re-drives the genuinely stranded
  ones — an item whose latest update is older than the age gate (15m) and newer than anything intake
  recorded for it — through the ordinary intake path. A re-drive is a delivery, not a shortcut: it is
  synthesized in the forge's own event shape, is never verified, passes the webhook's `trusted_actors`
  gate and rules, and mints todos only on that webhook's targets. Re-drives are idempotent on the item
  and its update time, capped at five per webhook per pass with a two-second pause between writes, and
  bounded by a 24-hour lookback; a failed provider read, a listing or intake window over its cap, or a
  routing outage drives nothing, because a partial answer looks exactly like a list of stranded items.
  The pass is a **dry run by default** — it logs and counts what it would re-drive and writes nothing
  until `SWITCHBOARD_RECONCILE_APPLY=1` — so it is safe before any read token exists. Three series
  report it (`switchboard_reconcile_reads_total`, `switchboard_reconcile_items_total`,
  `switchboard_reconcile_redriven_total`), and a re-driven todo is titled `reconcile: …` so an agent
  can tell a recovery from a fresh event. See [ADR-0063](docs/adrs/ADR-0063-the-reconcile-pass.md).
  Closes #616.

### Changed

- **The oldest-pending queue gauge names its owner.** `switchboard_queue_oldest_pending_seconds` now carries an
  `endpoint` label (the owning agent's name) alongside `queue`, one zero-filled series per `(queue, endpoint)`
  pair. A queue name is a global namespace, so more than one endpoint can hold a queue called `reviews` or
  `inbox`; the old aggregate age could not say whose stall it was, and a watcher reading it either restarted the
  wrong worker or refused while the item aged. Endpoint names are bounded by the same kind of label limiter as
  queues, and endpoint ids and slugs never become labels. `switchboard_queue_todos{queue,state}` is unchanged
  and still fleet-wide per queue.

### Fixed

- **The Board's lanes say when their card list is shorter than the header count.** Each durable
  lane renders at most eight cards while its header count is the real queue total, with nothing
  saying the list was capped. When fewer cards are shown than the count reports, the lane now
  shows a `showing N of M` marker under its header, kept truthful as live cards and counts frames
  arrive; complete, empty and failed-to-load lanes show no marker (#567).

- **A relay an A2A peer did not take is sent again, and an error inside a `200` is no longer a
  delivery.** A2A agents report errors as JSON-RPC, usually under HTTP 200. Switchboard counted those as
  delivered, so a todo sent to an agent with no free worker sat claimed for its whole lease with nobody
  working on it. It now reads the answer. When the agent has no room, the todo goes back to `pending` and
  is relayed again after about 30 seconds, then at growing intervals up to 5 minutes, without using up
  its attempts or counting against the peer's health. A relay that fails for any other reason is sent
  again on the same schedule; before, it waited until somebody pulled it. A message the agent can never
  accept fails the todo, so it dead-letters where you can see it. The relay metrics gain the outcome
  `busy` and the results `busy`, `rpc_error` and `rpc_refused`. Migration `0046_relay_after` adds two
  columns to `todos`. ([SPEC-0040](docs/openspec/specs/agent-relay/spec.md) REQ-2, REQ-4).

### Security

- **Humans are keyed on the OIDC issuer and subject, not the subject alone.** The `humans` table was
  unique on `oidc_subject` across the whole instance, and an OIDC `sub` is unique only within its
  issuer: a second issuer, or a provider that lets its users choose a subject, that presented a
  `sub` equal to an existing human's signed in as that human and reached their agents, endpoints and
  todos. Every provider now names an issuer (`https://id.example.com` for OIDC, `github.com` for
  GitHub) and the same subject at two issuers is two humans. Migration `0047_human_issuer` splits
  GitHub's `github.com|<id>` subjects into that issuer and the bare id, writes GitHub session
  provenance the same way (`sessions.issuer` becomes `github.com`), and backfills each human's
  issuer from its newest session's provenance. A human it cannot attribute keeps an empty issuer,
  which no login can reach, and the server warns at startup until the row is attributed by hand; the
  [upgrade note](docs/guides/15-upgrading.md) has the query and the fix. (#428)

## [0.15.0] - 2026-12-28

A2A support reaches MVP: Switchboard hands a todo to an external A2A agent and closes it from the
agent's own callback. That work landed over several releases; this one makes the task streams carry
their updates, adds the authenticated Agent Card, and lets a deploy finish the requests it already
holds. Nothing here is breaking.

### Added

- **`agent/getExtendedCard` answers with the authenticated, richer Agent Card.** A credential
  holder can now read the enriched variant of the persona's Agent Card over the A2A surface: the
  public card's projection (name, description, discovery URL, provider, derived skills) plus the
  endpoint-specific facts a holder needs to work the surface — the A2A JSON-RPC URL, the queues and
  verbs the grant carries, the webhook ceiling, and the default lease. A persona-scoped endpoint
  resolves its persona through the owning human; an agent-level endpoint (or a persona deleted
  after the vend) falls back to the endpoint's own vended verbs. Unauthenticated callers never
  reach the handler — bearer auth rejects them with 401 — so the extended fields are
  credential-gated by construction. The well-known card now advertises
  `capabilities.streaming: true`, backed by the real SSE surface.
  ([SPEC-0018](docs/openspec/specs/a2a-tasks/spec.md) REQ "GetExtendedAgentCard", REQ "Agent Card
  Advertises Streaming", [ADR-0021](docs/adrs/ADR-0021-a2a-task-delegation-transport.md)).

### Fixed

- **A2A task streams get their updates.** `message/stream` and `tasks/resubscribe` sent the task's
  current state and then nothing: no `status-update`, no final event, and a stream that stayed open
  after its task had finished. The store held one transition hook, and wiring the push dispatcher
  replaced the one that fed the streams. Every consumer now subscribes beside the others, so one
  committed transition reaches the web board, the streams and the push webhooks.

- **A stop or a deploy no longer cuts off the requests being served.** On SIGTERM the server stopped
  accepting and exited without waiting for the requests it already held, so each deploy could drop a
  webhook delivery, an API call or a page mid-answer. It now waits up to 8 seconds for them, inside
  Docker's default 10-second stop timeout, and closes whatever is still open after that. The
  long-lived streams (the web UI's `/events`, an MCP session's notification stream and an A2A task
  stream) are ended cleanly as soon as the stop begins, so an open one does not delay it; clients
  reconnect as they do after any dropped stream. A deployment that sets its own stop timeout should
  keep it above 8 seconds.

## [0.14.0] - 2026-12-26

The A2A task surface grows end to end and endpoint presence lands with clock in/out and digests. **Read the [upgrade note](https://github.com/stump-wtf/switchboard/blob/main/docs/guides/15-upgrading.md) before upgrading**: existing Stripe and Slack webhooks move to `awaiting_secret` until you paste the provider's signing secret, and a queue literally named `quarantine` must be moved before migration `0028_quarantine` runs.

### Added

- **`switchboard login --device` signs in on a headless host, with no port forward.** The operator
  login has needed a browser that can reach the CLI's own loopback, so on a server you open an SSH
  tunnel before the callback can land; `--no-browser` prints the URL but cannot move the redirect.
  The authorization server now also speaks the OAuth device authorization grant (RFC 8628): the
  command prints a short code, you sign in and approve it from any device you happen to be holding,
  and the command picks the grant up on its next poll. What it saves is the same operator grant the
  loopback flow mints — it acts as you, for the operator API, bound to the human who approved it —
  and a device request carries no endpoint column at all, so this path cannot produce an agent
  credential even by accident. The ten-minute request polls five seconds apart, answers
  `authorization_pending`, `slow_down`, `expired_token` and `access_denied` as the RFC describes, and
  is spent exactly once, at the moment the tokens are minted. User codes are eight unambiguous
  characters, stored hashed like every other credential here, and entry is rate-limited against the
  signed-in principal rather than the request: a wrong code matches no row, so counting guesses per
  request would never see the guesses worth stopping. Closes issue #308, requested by harness#423;
  the choices are ADR-0057.
- **Payload projection: take the fields you need, leave the rest.** A routing rule's action can now
  carry `payload_fields` — a bounded selector list like
  `["issue.number", "repository.full_name", "commits[].id"]` — and the todo is stored with just those
  fields instead of the whole delivery body, which for a Gitea `push` or a GitHub `pull_request` is
  tens of kilobytes of repository metadata a worker never reads. The same `payload_fields` argument
  works on `claim`, `claim_next`, `get_todo` and `list_todos` to project on the way out, and
  `switchboard todo claim|next|get|list --fields a.b,c[]` passes it through. A `[]` walk keeps one
  slot per element, so `commits[].id` and `commits[].message` come back as one array of
  `{id, message}` objects, and an empty array stays `[]`. A selector that matches nothing, resolves
  outside an object, or would grow past 256 KiB is reported on the trace as
  `projection_cause` and the body is stored whole, so a bad projection costs context, never data — and
  omitting the argument is the escape hatch. The event keeps the full body either way: projection
  shrinks what a worker is handed, not what the operator can audit. See
  [ADR-0062](docs/adrs/ADR-0062-payload-projection-is-a-field-selector.md). Closes #585.

- **A2A push-notification configs are manageable over the task surface.** The four
  `tasks/pushNotificationConfig` methods — `set`, `get`, `list`, and `delete` — now run over the
  per-endpoint A2A JSON-RPC surface. `set` registers the webhook switchboard POSTs task updates to
  for a task: the URL passes the same SSRF guard the notify hooks and the agent relay ride before it
  is persisted, an optional correlation `token` and an optional JSON `authentication` descriptor ride
  along, and the config id is assigned server-side. `get` reads one config back by id — or the task's
  current one when no id is given — `list` returns every config a task carries newest-first, and
  `delete` is idempotent: the second call for the same config id succeeds. Every operation resolves
  the referenced task through the endpoint-scoped todo lookup and enforces the endpoint's queue scope
  the way `message/send` does, so a task the endpoint does not own is indistinguishable from one that
  does not exist, and each write commits with its audit row naming the acting endpoint and the
  webhook target exactly as written. `set` is rate-limited per endpoint under the same
  `SWITCHBOARD_A2A_SEND_RPS` / `SWITCHBOARD_A2A_SEND_BURST` knobs that size the task-creation
  bucket, and every params member is decoded under the stricter 8 KiB body bound these methods carry.
  The capability gate reads exactly what the persona's Agent Card advertises: a persona whose card
  does not advertise `capabilities.pushNotifications` is answered with
  `PushNotificationNotSupportedError` (-32003) on all four methods until the delivery worker is
  wired, at which point the shared derivation flips the flag and the gate opens
  ([SPEC-0019](docs/openspec/specs/a2a-push-notifications/spec.md) REQ "PushNotificationConfig
  CRUD", REQ "Capability Gate", REQ "Database Operation Standards",
  [ADR-0021](docs/adrs/ADR-0021-a2a-task-delegation-transport.md)).
- **A2A task updates are delivered to push-notification webhooks, authenticated, retried, and
  deduplicated.** Every committed todo transition on a task with an active
  `configuration.pushNotificationConfig` now POSTs a StreamResponse-shaped body (`Task`,
  `TaskStatusUpdateEvent`, or `TaskArtifactUpdateEvent`) to the config's URL: the stored
  authentication descriptor is applied as the outbound headers and the caller's token is echoed.
  Delivery is triggered off the store's committed-transition hook — the same transition-detection
  path the web SSE hub rides — so one committed transition feeds both consumers with no polling.
  Each attempt is bounded by `SWITCHBOARD_A2A_PUSH_ATTEMPT_TIMEOUT` (default 5s) and retried with
  bounded exponential backoff up to `SWITCHBOARD_A2A_PUSH_MAX_ATTEMPTS` (default 5), after which
  the failure is recorded and logged with its config id, task id, attempt number, and reason. Each
  task carries a monotonic sequence number minted race-safely, and retries carry the same seq after
  an ambiguous failure so the receiver can dedup; slow receivers are isolated across a pool of
  `SWITCHBOARD_A2A_PUSH_WORKERS` (default 8) workers over `SWITCHBOARD_A2A_PUSH_QUEUE_SIZE`-deep
  queues (default 1024), and outbound attempts are rate-limited per destination host with
  `SWITCHBOARD_A2A_PUSH_RATE_PER_MINUTE` (default 120). The SSRF guard re-validates before every
  attempt: a resolver outage is a retryable network error, an address-policy refusal fails closed
  without connecting, and 3xx responses are failures that are not followed. Outcomes are counted in
  `switchboard_a2a_push_deliveries_total` and `switchboard_a2a_push_attempts_total`, and
  `Run` joins every worker before returning
  ([SPEC-0019](docs/openspec/specs/a2a-push-notifications/spec.md),
  [ADR-0021](docs/adrs/ADR-0021-a2a-task-delegation-transport.md)).

- **`tasks/get`, `tasks/list`, and idempotent `tasks/cancel` join the A2A task surface.** An A2A
  client holding a vended endpoint credential can now read and cancel its tasks over switchboard's
  native binding. `tasks/get` answers with the current projected state of one todo — id verbatim,
  queue as `contextId`, state through the TaskState mapping — with `historyLength` bounding the
  projected history (unset = no limit, 0 = none, N = the N most recent). `tasks/list` pages the
  endpoint's todos across its granted queues, newest first, filtered by status and by `contextId`
  (the queue), using an opaque `(created_at, id)` keyset cursor that never skips or repeats a row
  under concurrent inserts, and reports `totalSize` as the count matching the filters before the
  cursor; both reads are read-only. `tasks/cancel` moves a live todo — pending, claimed, or an
  interrupt state — to the terminal `canceled` state in one committed UPDATE and clears its claim,
  so a claimed worker is signaled through the same committed-transition hook every other lifecycle
  move uses; calling cancel again succeeds and leaves the terminal state unchanged. A todo on a
  queue outside the endpoint's scope answers the same task-not-found a missing id gets, so nothing
  leaks across scopes
  ([SPEC-0018](docs/openspec/specs/a2a-tasks/spec.md) REQ "GetTask and ListTasks", REQ "CancelTask
  Is Idempotent", [ADR-0021](docs/adrs/ADR-0021-a2a-task-delegation-transport.md)).

- **A2A tasks stream their lifecycle over SSE.** `message/stream` (SendStreamingMessage) and
  `tasks/resubscribe` (SubscribeToTask) now answer with a Server-Sent Events stream on the A2A
  task surface. `message/stream` creates the todo exactly like `message/send` and then streams it;
  `tasks/resubscribe` attaches to an existing task by id and emits its current state immediately.
  Every frame after the initial `Task` is a projection of a committed todo transition delivered
  through the same store transition hook that feeds the Channels doorbell and the Board — one
  source of truth, no polling: a `status-update` per transition, an `artifact-update` ahead of it
  when the transition carries a result, and a `final: true` status-update that closes the stream
  once the task is terminal (`done`/`failed`/`canceled`/`rejected`). Streaming is gated on the
  endpoint's scope carrying the reserved `streaming` verb; a scope without it gets
  `UnsupportedOperationError` (-32004) and no stream. The token is grantable on every credential an
  A2A caller can hold: the vend wizard and quick vend offer it as a deliberately-toggled verb chip,
  the add-friend modal requests it, and a friend approval grants it onto the vended endpoint.
  Concurrent streams ride one race-safe
  fan-out — all subscribers of a task see the identical event sequence in the identical order —
  SSE connections are capped per endpoint, and a caller disconnect tears its stream down via
  context cancellation
  ([SPEC-0018](docs/openspec/specs/a2a-tasks/spec.md) REQ "Streaming via SendStreamingMessage and
  SubscribeToTask", [ADR-0021](docs/adrs/ADR-0021-a2a-task-delegation-transport.md)).

- **The agent relay speaks A2A 1.0, and peers authenticate with short-lived OIDC tokens.** A peer
  whose Agent Card names any `1.x` protocol version — kagent 1.0.2 among them — is spoken to in the
  A2A 1.0 wire: the relay sends `SendStreamingMessage` with the `A2A-Version: 1.0` header, the
  `ROLE_USER` role spelling, parts that carry their content member directly (no `kind`), and the push
  config under its 1.0 name (`taskPushNotificationConfig`), reading the Task id back from the
  server-sent-event stream. A v0.3 card keeps the `message/send` dialect it has always used; the
  switch is the card's own `protocolVersion`, so the projection and the dial never disagree about
  which URL a peer is spoken to at. A 1.0-era card carries its work URL and wire version per
  interface in `supportedInterfaces` (no top-level `url`), whose first entry is preferred, and the
  relay's peer read COALESCEs the two eras so a card from either resolves. Peers gain an `oidc` auth
  descriptor: it stores the client id and the token endpoint beside the sealed client secret and
  exchanges them for a fresh access token on every use — cached per client until just before it
  expires — because kagent's Pocket ID tokens are short-lived (one hour) and a static bearer would go
  stale between relays. The descriptor's two ends ride the registration response, the peer listings,
  the `register_a2a_peer` verb and the board's register form. See
  [SPEC-0040](docs/openspec/specs/agent-relay/spec.md),
  [SPEC-0039](docs/openspec/specs/a2a-peers/spec.md) and
  [ADR-0060](docs/adrs/ADR-0060-agent-relay-server-push-to-agents.md). Part of #679.
- **`message/send` creates todos on the A2A task surface.** An A2A client holding a vended endpoint
  credential can now create work over switchboard's native A2A binding. `message/send` resolves the
  target queue — the message's `contextId`, or the endpoint's sole scoped queue when it has exactly
  one — and rides the same `create_for` backend MCP uses, so an A2A-created todo and an MCP-created
  one are the same row under the same lease/retry/dedup/dead-letter semantics. The answer is the
  todo projected as a `Task`: id is the todo's id, status `submitted`, history bounded by
  `configuration.historyLength` (unset = no limit, 0 = none, N = the N most recent). The message's
  own `messageId` doubles as the idempotency key, so a retried handoff dedups against the first
  attempt. A `configuration.pushNotificationConfig` is SSRF-validated before the todo is created and
  stored for the task. Task creation is rate-limited per endpoint — `SWITCHBOARD_A2A_SEND_RPS` /
  `SWITCHBOARD_A2A_SEND_BURST`, default 1 todo/s with a burst of 20 — independent of the
  friend-request quota, and a throttled call answers 429 with the stable `-32000` code
  ([SPEC-0018](docs/openspec/specs/a2a-tasks/spec.md) REQ "SendMessage Requires a Vended Endpoint",
  [ADR-0021](docs/adrs/ADR-0021-a2a-task-delegation-transport.md)).

- **The agent relay holds a clocked-out peer's todos and re-fires them at clock-in.** A relay no
  longer fires for an `a2a` peer endpoint whose effective presence is `out`: the todos stay
  `pending` and unclaimed. When the endpoint comes back `in`, the instance that claims the
  transition — the same conditional `presence_seen` update that decides the clock-in digest, so it
  happens once across instances and restarts — relays each waiting push-eligible todo exactly as
  if it had just become ready: one `message/send` per todo, oldest first, with its full payload, its
  own stable message id and its own callback. At most the 50 oldest todos are re-fired for one
  transition; the rest stay `pending` and claimable by pull until the endpoint's next clock-in
  transition, or until a regular relay path reaches them (a lease-expiry or retry re-queue). An
  endpoint whose owner sets `ignore_presence` (a new `endpoints` column, default `false`, writable
  through the store for the owning human; no verb or route exposes it yet) is relayed to regardless
  of presence and is never re-fired. A claimant that dies between the claim and the re-fire loses
  that pass; its todos remain claimable by pull
  ([SPEC-0040](docs/openspec/specs/agent-relay/spec.md) REQ "Presence",
  [ADR-0060](docs/adrs/ADR-0060-agent-relay-server-push-to-agents.md)).

- **Every presence change leaves one audit line, and a cleared one names who cleared it.** Each
  change of an endpoint's effective presence — by the agent's verbs, by an operator, or by a shift
  boundary or an override ending — records who made it and when on the endpoint row, and the
  instance that recorded it logs `endpoint presence changed` with the endpoint slug, the old and
  new effective presence, `source` (`agent`, `operator:<human_id>` or `shift`), `until` and, for a
  return, the digest reason. A cleared override used to be recorded against `default`, because
  nothing on the row says who cleared it; the write's notification now names its writer, so the
  agent's `clock_in` and the operator's clear are attributed to them. During a mixed-version
  rollout an instance on an older build ignores that notification's writer and its 30-second
  check records the change as `default`. A clock-out that reaches its own end is likewise
  recorded against the agent or operator who set it, where it used to read `shift` or `default`. Every digest outcome is one line naming its endpoint and
  reason. A guard test fails if any presence log line carries any part of an endpoint's credential
  ([SPEC-0022](docs/openspec/specs/endpoint-presence/spec.md) REQ "Presence Error Handling and
  Audit"). With it: an operator's guide to presence — shifts, clocking an agent in or out, what
  held means on the board, the two digests, the audit trail
  ([docs](docs/guides/19-endpoint-presence.md)) — and the agent's side in the connect guide (the
  two doorbell shapes, the three self verbs and the 8-hour cap). SPEC-0022 is marked implemented.
- **An agent that reconnects gets one digest, not a ring storm.** An endpoint that was in the whole
  time but had no session on an instance — off for the night, or simply disconnected — gets the
  same digest, with `meta.reason = "reconnect"`, when the first notification stream for it opens
  on that instance and at least one push-eligible todo is waiting. It carries what the clock-in
  digest carries — counts, queue names, the oldest wait, and no todo id — marks the todos it
  counted as rung without spending ring budget, and only when it was written. At most one goes out
  per endpoint per instance per 10 minutes, so an agent that crashes and reconnects every 30
  seconds is not rung repeatedly; the gate is per instance (two instances may each send one) and
  lives in process memory, so a restart may send one more. An endpoint that is out gets nothing.
  A reconnect digest never repeats a clock-in digest: it counts only the todos nobody has surfaced
  in that 10-minute window, and the catch-up ring on attach runs after it, so the todos it
  summarized are not then rung one by one ([SPEC-0022](docs/openspec/specs/endpoint-presence/spec.md)
  REQ "Clock-In Digest", scenarios "Reconnect after a night off", "Reconnect loop" and "Reconnect
  digest replaces individual rings";
  [ADR-0027](docs/adrs/ADR-0027-endpoint-presence-clock-in-clock-out.md)). This settles #431 for
  the digest's own todos: a reconnect is answered with a digest, never a per-todo ring. The attach
  catch-up for an endpoint that is out is gated by #469.
- **A returning agent gets one digest of what waited.** When an endpoint's effective presence goes
  from `out` to `in` — a `clock_in`, an operator change, a shift start or an override ending — its
  session receives one `notifications/claude/channel` digest instead of a doorbell per todo:
  `meta.kind = "digest"`, `meta.pending`, `meta.queues` (sorted, comma-joined) and `meta.reason`
  (`clock_in`, `operator`, `shift_start`, `override_end`). It is sent only when at least one
  push-eligible todo is waiting, and it names no todo: it carries counts, queue names and the
  oldest wait, nothing from a webhook body, so an agent answers it with `claim_next`. The todos it
  counted are marked as rung at the digest time without spending ring budget, so the heartbeat
  sweep waits the first backoff step from the digest before it rings any of them again. The
  transition is decided once across all instances and restarts by a conditional update of
  `presence_seen`; each instance hosting a streaming session for the endpoint sends one digest to
  one of its own, and a digest that cannot be written is logged and dropped, never retried
  ([SPEC-0022](docs/openspec/specs/endpoint-presence/spec.md) REQ "Clock-In Digest",
  [ADR-0027](docs/adrs/ADR-0027-endpoint-presence-clock-in-clock-out.md)). A presence evaluator
  runs every 30 seconds on each instance and right after any presence write. The session
  `instructions` now describe both doorbell shapes, and a todo whose own kind is `digest` carries
  it as `meta.todo_kind` so it cannot be mistaken for one. The reconnect digest is the next
  entry.

- **Agents can clock out, clock in and ask about their presence.** Every endpoint session is offered
  three new verbs, `clock_out`, `clock_in` and `presence`, without a re-vend: they are self verbs,
  held by every session whatever its grant because they act only on the caller's own endpoint and
  take nothing that could address another one ([ADR-0027](docs/adrs/ADR-0027-endpoint-presence-clock-in-clock-out.md),
  [SPEC-0022](docs/openspec/specs/endpoint-presence/spec.md)). All three answer with the same shape:
  whether the endpoint is `in` or `out`, what decided it (`shift`, `agent`, `operator` or `default`),
  `until` when that changes, its `shift`, the override set on it, and how many todos are waiting for
  a doorbell. `clock_out` stops the endpoint being rung until it clocks in, or, with a shift, until
  the shift's next boundary. `clock_in` clears a clock-out inside a shift and, outside one, keeps the
  endpoint in for `for` (default `1h`, at most `8h`) or until the shift starts, whichever is earlier.
  The 8-hour cap is fixed, not configurable per endpoint. Repeating either verb writes nothing. A
  call carrying an argument a self verb does not declare (an `endpoint`, a `queue`, a todo id) is
  refused with `invalid_argument`. On `presence`, `until` is when effective presence actually
  changes, and a shift with no `TZ=` prefix is reported as read in UTC. The vend wizard and the OAuth
  consent screen do not list the self verbs, because they are not grantable. The verbs do not change
  delivery yet: while an endpoint is out its doorbells are still sent until the held-doorbell story
  of #462 lands.

- **Operators can clock an endpoint in or out and set its shift.** Four owner-only routes join the
  operator API — `GET`, `PUT` and `DELETE /api/v1/endpoints/{ref}/presence` and
  `PUT /api/v1/endpoints/{ref}/shift` — with the CLI commands that wrap them: `switchboard endpoint
  clock-in REF [--until T]`, `switchboard endpoint clock-out REF [--until T]`,
  `switchboard endpoint presence REF [--clear]` and `switchboard endpoint shift REF [EXPR|--clear]`
  ([SPEC-0022](docs/openspec/specs/endpoint-presence/spec.md) REQ-7, REQ-2). An override an operator
  sets has no duration cap, unlike the agent's `clock_in`, and still ends at the first shift boundary
  after it was set; with no shift and no `--until` it has no end. **An operator's override outlives
  the agent's self verbs**: while one is live, the agent's `clock_in` or `clock_out` cannot clear or
  replace it. The verb that would overturn it refuses with the `conflict` code and a reason naming
  the operator and the override's end; a verb that agrees with it changes nothing. A shift is set
  without a re-vend, is not part of the endpoint's scope, and an invalid expression is refused with
  `invalid_argument` naming `shift`, leaving the stored value unchanged. A shift written without a
  `TZ=` prefix is read in UTC, and the route's refusal, the response and the CLI's help all say so.
  Another human's endpoint answers `404`, the same as one that does not exist, on the read and on
  every write; a revoked endpoint answers `409`.

- **The Endpoints card shows presence, with clock in/out and a shift editor.** Each active endpoint
  card states whether the agent is on shift or off shift as text, what decided it (a shift, you, or
  the agent's own clock-out), and when it next changes — so a planned night off no longer reads as a
  fault ([ADR-0027](docs/adrs/ADR-0027-endpoint-presence-clock-in-clock-out.md),
  [SPEC-0022](docs/openspec/specs/endpoint-presence/spec.md) REQ-7). The card carries plain forms to
  clock the endpoint in or out, to clear whichever override is set, and to set or clear its shift;
  each works without JavaScript and from the keyboard. A refused shift is shown on the card with the
  reason and the expression that was typed, and the help says to write `TZ=` because a shift with no
  zone prefix is read in UTC. While an endpoint is off shift the card says how many todos are held,
  as a count per queue and never a title, until the agent is back. Another human's endpoint answers
  `404` on every form and a revoked one `409`. A session that opens its stream on an endpoint that is
  off shift is no longer rung for the backlog on attach, so its ring budget stays whole and it is not
  reported as a consumer that cannot hear.

- **Agent relays keep score of a peer: relay health and auto-disable.** Every finished relay is
  now recorded against the peer it was sent to — when the last one finished, the status it last
  answered or the classified reason it failed (`timeout`, `tls`, `rejected_ssrf`, `network`, a
  status class; never a response body), and how many have failed in a row, reset by a delivery. Ten
  in a row and the peer is disabled with `consecutive_failures` and one warning; nothing more is
  relayed to it, while its todos stay pending and claimable. The disable is lifted only by a
  successful `refresh_a2a_peer` (or the API's refresh), never on its own. `list_a2a_peers`, the
  peers API and the board's Peers page show the health. Before a relay dials a peer whose cached card
  is past `SWITCHBOARD_A2A_PEER_CARD_TTL`, the card is re-fetched (a failed refresh keeps the old
  one). A relay the shutdown cancels between attempts is abandoned, not counted as a peer failure. A
  forward migration brings the relay Task id cap to 256 on databases migrated before its correction.

- **Endpoint presence gets its foundation: the model, the columns and the shift grammar.** An
  endpoint is about to be able to clock out: to stop being rung while its agent is away, and to be
  handed a digest of what waited when it returns ([ADR-0027](docs/adrs/ADR-0027-endpoint-presence-clock-in-clock-out.md),
  [SPEC-0022](docs/openspec/specs/endpoint-presence/spec.md)). This change lays the part every
  later story reads and changes nothing an agent or an operator can see yet. A new `internal/presence`
  package decides effective presence in one pure function, `Effective`: a live override decides,
  then the endpoint's weekly shift, then the endpoint is in. An override ends at the first shift
  boundary after it was set, whether that boundary is a shift start or a shift end, so a clock-out at
  10:00 on a `Mon-Fri 09:00-13:00` shift lasts to 13:00 and no further. `ParseShift` reads the
  `operating_hours` grammar Harness defines — an optional `TZ=`/`CRON_TZ=` zone, `;`-separated
  windows, day ranges and lists, overnight windows, `24:00` as an end — with the zone database
  embedded and membership decided on wall-clock time, so a DST transition shortens or lengthens a
  window instead of skipping it; a shift with no zone prefix is read in UTC. Migration 0043 adds the
  presence columns to `endpoints` (shift, override, its anchor and origin, and the effective presence
  last acted upon). Every default preserves today's behaviour: an endpoint that predates it reads
  back as `in`. The store reads the columns in the same row wherever an endpoint is already read
  (vend, the agent's endpoint list, the operator's endpoint cards, and a dedicated read), and writes
  them through validated set-override, clear-override and set-shift calls that each notify
  `endpoint_presence`. SPEC-0022's front matter moves from `draft` to `approved`, matching its
  accepted ADR.
- **Agent relays close the loop: the token-gated callback route.** The peer's answer to a relay now
  has somewhere to land. `POST /relay/{token}` takes one JSON value in A2A's `StreamResponse` shapes
  (a `Task`, a `TaskStatusUpdateEvent` or a `TaskArtifactUpdateEvent`), and the 128-bit per-relay
  token in the path is the whole credential, as a self-managed webhook's ingest URL is: a token no
  relay was given is the router's own 404, body and status, and a store failure answers the same for
  known and unknown tokens. A frame is bounded at 256 KiB before a byte is parsed, decoded with
  unknown members refused, and throttled per token. It then moves the todo through the store's own
  transitions under the claim the relay holds: `completed` to `done` with the task's artifacts in the
  result, `failed` to `failed` (so retry backoff applies and the retry re-fires the relay),
  `input-required` and `auth-required` to their interrupts, `canceled` and `rejected` to theirs, and
  `working`, `submitted` and artifact frames as progress that heartbeats the claim. Frames are
  idempotent per todo: one for a terminal todo, or for a state the todo is already in, is recorded and
  answered `200` without touching it, and one the relay's claim cannot satisfy is recorded and
  answered `409`. Every frame's transition and its audit row (new table `todo_relay_frames`, migration
  0040) commit in one transaction, so the trail and the todo never disagree. The route is mounted
  whenever the store is, as the relay worker is. Small follow-ups from the #656 review ride along: the
  relay's duplicate callback token field is gone, a lost doc comment is back, migration 0039 caps the
  task id at the 256 bytes the code writes, a test proves the peer's secret stays out of errors and
  logs, one covers the sender's wiring seam, and the design record now says the relay speaks A2A
  v0.3. Peer health and auto-disable (#650) and presence (#651) are still to come. See
  [SPEC-0040](docs/openspec/specs/agent-relay/spec.md) and
  [ADR-0060](docs/adrs/ADR-0060-agent-relay-server-push-to-agents.md). Part of #641.
- **A2A peer cards are refreshed, and peers show their health.** A registered peer's Agent Card
  is no longer frozen at registration. One guarded path re-fetches it — through the same SSRF guard
  as registration, with the peer's stored auth descriptor, and refusing a card whose work URL the
  guard would not dial — on three triggers: `refresh_a2a_peer` (`POST /api/v1/peers/{ref}/refresh`
  and a Refresh card form on the board's peer page), when the card is staler than
  `SWITCHBOARD_A2A_PEER_CARD_TTL` (default `24h`) at the peer's next use, and after any relay
  delivery failure against the peer. A refresh that fails keeps the old card and records the
  outcome and its reason, so the peer keeps serving; a fetch older than the stored card is
  discarded, so concurrent refreshes cannot tear the cache (the last successful fetch wins).
  `list_a2a_peers` (`GET /api/v1/peers`) and the board show, per peer, `enabled` with its
  `disabled_reason` (revoked, or a card that no longer yields a work URL), the card URL, the card's
  fetch time and the last refresh outcome — never the auth secret. Relay-driven auto-disable is
  not part of this change.
- **The A2A peer MCP verbs: `register_a2a_peer`, `list_a2a_peers` and `refresh_a2a_peer`.** A
  separately granted verb family, never in a default grant and listed with the outbound group,
  that calls the operator API's own paths — so the guards, the one-time credential and secret
  reveal in the register result, and the no-secret listing are the same. Each verb acts only within
  the calling endpoint's owner scope.
- **`SWITCHBOARD_A2A_CARD_FETCH_ALLOW_CIDRS` and `SWITCHBOARD_A2A_PEER_CARD_TTL`.** Card fetches
  get their own SSRF allowlist instead of borrowing `SWITCHBOARD_NOTIFY_HOOK_ALLOW_CIDRS`, whose
  name and startup warning understated what the list opened once peers existed. Empty (the default)
  falls back to the notify-hook list, so no deployment changes behaviour on upgrade; the startup
  warning now says when the fallback is in effect. The TTL tunes when a cached card is re-fetched.

- **Agent relays are sent: the `message/send` POST with its push callback config.** The relay worker
  now has its sender. Each attempt POSTs an A2A JSON-RPC `message/send` to the peer's card `url`,
  authenticated with the peer's stored auth descriptor (bearer or API key), carrying a text part with
  the todo's one-line summary (neutralized and cut at 200 characters, as the doorbell's is) and a data
  part with the whole work item: the todo id, queue, kind, source, title, summary, routing trace, work
  order, attempt count and payload. A `messageId` stays the same across a relay's attempts so a peer
  can dedup, and a `PushNotificationConfig` points the peer's task-state frames at switchboard's own
  `/relay/{token}` route with a per-relay 128-bit token. The card `url` is re-validated by the SSRF
  guard immediately before every dial and the connection is pinned to the addresses it approved;
  redirects are never followed; at most 64 KiB of the response is read; a `2xx` is delivered whether
  or not it carries a Task, and a Task id is recorded on the todo. Only the callback token's hash is
  stored (migration 0039 adds `todos.a2a_task_id` and `todos.relay_token_hash`), so a callback resolves
  to its todo through the store on any instance. Two review follow-ups ride along: the shutdown drain
  is bounded in total, so a store that is down cannot hold shutdown past its grace period one relay
  at a time, and a second `SetTodoReadyHook` is refused instead of silently dropping the dispatcher or
  the relay trigger. The callback route itself and peer health are still to come (#649, #650). See
  [SPEC-0040](docs/openspec/specs/agent-relay/spec.md) and
  [ADR-0060](docs/adrs/ADR-0060-agent-relay-server-push-to-agents.md). Part of #641.

- **Agent relays fire from the ready hook and hold the claim on the peer's behalf.** A todo pinned to
  an `a2a` endpoint now branches at the store's ready hook, the same committed-transition seam and
  SPEC-0011 sender gate the channel doorbell and notify hooks use: a verified (or token-trust) delivery
  that creates or re-queues it is relayed, whether or not any MCP session is attached, while an unverified
  delivery, a deduped redelivery and a heartbeat re-ring produce none, and an `mcp` endpoint still only
  rings the doorbell. Before the first attempt the relay claims the todo in the peer endpoint's scope
  under a `relay` claimant identity, so a todo a session already pulled is left to that session and a
  todo the relay cannot claim is sent for by nobody. A relay whose every attempt fails, that is dropped
  from a full queue, or that is cut off by shutdown gives its claim back, leaving the todo `pending` and
  claimable; `working` and artifact frames heartbeat the claim through the relay trigger; lease expiry
  re-queues and re-fires with the attempt count. The store's ready hook accepts more than one subscriber
  (`AddTodoReadyHook`), the relay worker joins its in-flight attempt on shutdown, and nothing is relayed
  yet at that point, since the `message/send` sender had not landed. See
  [SPEC-0040](docs/openspec/specs/agent-relay/spec.md) and
  [ADR-0060](docs/adrs/ADR-0060-agent-relay-server-push-to-agents.md). Part of #641.

- **Agent relays get a bounded delivery queue, worker, config and metrics.** The delivery half of
  the agent relay (SPEC-0040, ADR-0060) lands without a caller yet: a new `internal/relay` worker
  hands each relay to a per-instance in-process queue and gives it at most 3 attempts on a ~1s/~5s
  jittered backoff, 5 seconds each. A full queue drops the relay, logs one warning and counts it; a
  network error, timeout, `408`, `429` or `5xx` retries; every other status, `3xx` included, ends the
  relay; an SSRF-rejected address is never retried. Nothing is persisted. `switchboard_relay_relays_total`,
  `switchboard_relay_attempts_total` and `switchboard_relay_peers_disabled_total` carry bounded labels
  only, and `SWITCHBOARD_RELAY_QUEUE_SIZE`, `SWITCHBOARD_RELAY_WORKERS`,
  `SWITCHBOARD_RELAY_ATTEMPT_TIMEOUT` and `SWITCHBOARD_RELAY_MAX_ATTEMPTS` set the defaults (1024, 8, 5s, 3).

- **A2A peers register by Agent Card, with their auth descriptor.** An owning human can register an
  external A2A agent by the URL of its Agent Card — `POST /api/v1/peers` (`card_url`, optional `name`,
  `queues`, `verbs`, and an `auth` descriptor of `bearer` or `api_key` with a header name) or the new
  Peers view on the board — and the peer becomes an endpoint like any vended one. The card is fetched
  through the shared SSRF guard (https only unless `SWITCHBOARD_PUSH_ALLOW_HTTP`, no redirects followed,
  1 MiB cap) and validated (a `name` and `url` are required; the work `url` must pass the guard too)
  before anything is written, so a refused card leaves no agent and no endpoint; the agent, its endpoint
  with `transport = a2a` and the granted `scope_queues`, the card cached verbatim, and the descriptor
  are then created in one transaction. The descriptor's secret is stored through the credential envelope
  (`SWITCHBOARD_SECRET_ENCRYPTION_KEY` is required to register with one), is applied to the card fetch
  and every later outbound call, and is revealed exactly once — in the registration response — never
  again and never in a log line. `GET /api/v1/peers` and `GET /api/v1/peers/{ref}` list and read the
  caller's own peers without secrets; the register route sits behind the per-human write bucket with a
  64 KiB body cap. A refused card reports `invalid_argument` with a `class` of `refused`, `invalid`,
  `unreachable` or `auth_rejected`. Card refresh, health and relay routing are later stories. See
  [ADR-0059](docs/adrs/ADR-0059-external-a2a-agents-register-by-agent-card.md) and
  [SPEC-0039](docs/openspec/specs/a2a-peers/spec.md). Part of #640.

- **A2A peers get their schema foundation: a transport marker on endpoints and a verbatim Agent Card
  cache on agents.** Migration 0038 adds `endpoints.transport` (`mcp` | `a2a`, default `mcp`, NOT NULL
  with a named CHECK), so an endpoint can be marked as an external A2A peer while every endpoint vended
  before it reads `mcp` — no backfill, nothing existing changes its wake behavior. The store reads the
  live marker and lets only the owning human flip it (another human's endpoint is `not_found`, a revoked
  one `conflict`), and the change mutates no todo. A peer's fetched Agent Card is cached verbatim in the
  agent's existing `runtime_meta` jsonb beside its source URL and fetch time; `internal/a2a.ProjectPeerCard`
  reads name, description, skills, capabilities, the card `url` and security schemes at use time without
  rewriting the peer's published document, so unknown extra fields survive whole. Registration, refresh,
  the human API and the relay are later stories. See
  [ADR-0059](docs/adrs/ADR-0059-external-a2a-agents-register-by-agent-card.md). Part of #640.

- **External A2A agents register by agent card, and todos relay into their sessions.** Two proposed
  records close the gap between switchboard's MCP-vended endpoints and A2A-native runtimes like
  kagent. ADR-0059 / SPEC-0039 define the peer: an owning human registers an external agent by its
  Agent Card URL, which fetches and caches the card and creates an agent plus an endpoint carrying a
  new `transport` marker (`mcp` | `a2a`). Peers ride every existing delivery path — webhook routes,
  rule actions, exclusive delivery, notify hooks, leases — unchanged. ADR-0060 / SPEC-0040 define the
  relay: a todo pinned to an `a2a` endpoint fires an A2A `message/send` POST to the peer's card URL
  carrying the summary and the whole work item, registers a `PushNotificationConfig` callback on
  switchboard's own token-gated route, and lets the peer's task-state frames transition the todo
  through the existing state machine — `completed` to `done` with artifacts in the result, `failed`
  through retry backoff, interrupt states preserved. The relay holds the claim on the peer's behalf,
  so a pure A2A peer needs no credential for its frames to close the todo and a silent one is reclaimed
  by lease expiry. Requeues re-fire the relay with the attempt
  number, per-peer health auto-disables a dead peer at ten consecutive failures, and the queue stays
  the ledger throughout. See [ADR-0059](docs/adrs/ADR-0059-external-a2a-agents-register-by-agent-card.md)
  and [ADR-0060](docs/adrs/ADR-0060-agent-relay-server-push-to-agents.md).
- **Todo lineage has a schema to write into.** SPEC-0037's design landed without its tables, so nothing
  downstream of it had anywhere to record a thread, a link or a tag. Migration 0037 adds them: a nullable
  `subject_key` on `todos` (capped at 256 bytes, with the partial index that serves the thread scan),
  `todo_links`, and `todo_tags`. A link states that a todo, optionally one attempt of it, either produced a
  thread key or spawned another todo, and which of those it is cannot be left ambiguous: the target column is
  fixed by the kind, so a row carrying both targets or neither is refused rather than guessed at later, and
  an unknown provenance is refused the same way. A repeated statement from the same todo is idempotent
  instead of drawing the edge twice, so an agent that retries a call does not redraw its own lineage. Tags
  are limited to one grammar (`[a-z0-9._:/#-]`, at most 64 bytes) so a tag typed on the web is the same tag a
  routing rule or a producer writes, and both tables cascade with their todo, so a pruned todo leaves no
  dangling edge or label behind. Nothing is backfilled at migrate time: history is filled on demand.
  A migration test proves each constraint rejects the malformed row it exists for, and that migrating twice
  is a no-op. See [ADR-0044](docs/adrs/ADR-0044-todo-lineage-subject-threads-and-tags.md). Closes #534.

- **An operator can supervise a queue from an MCP session.** Six verbs join the per-endpoint verb grant as a
  family no consumer grant implies: `queue_stats` answers depth by state, the age of the oldest pending row,
  whether the queue is paused and — in one word — whether it is stalled or merely quiet, with the leases
  outstanding on it and when each expires; `pause_queue`, `resume_queue` and `drain_queue` drive the
  ADR-0048 switch (a drain pauses first, then waits for the last lease to land and reports what is still
  held); `requeue_todo` moves a failed or dead-lettered row back to pending with a fresh attempt budget,
  because a dead letter whose budget is spent cannot be claimed again; and `release_lease` hands a row back
  from under the lease its holder holds, for a run that was killed. None of them appears on a consumer
  credential: they are in no default grant, implied by no other verb, and reachable only when a vend names
  the verb or the new `queue-operator` preset — and calling one without the grant is a clean `forbidden`
  with nothing touched. Reads are tenant-scoped by the endpoint's own human and narrowed by its queue
  grant, a row belonging to another tenant is `not_found` rather than `forbidden`, and every state-changing
  call writes one audit line naming who acted and why. See
  [ADR-0056](docs/adrs/ADR-0056-operator-queue-supervision-over-mcp.md). Closes #582.

- **A todo whose tracker issue is blocked is held, not handed out.** When an event mints a todo for a Gitea
  issue that declares open blockers, the todo is created in the new `blocked` state: it is stored, counted
  and listed like any other todo, but no claim path can return it and no doorbell announces it. It reaches
  the queue by itself when the last blocker closes — from the blocker's own close event, and from a sweep
  every five minutes that also catches an edited dependency link (Gitea fires no webhook for those) and
  releases holds whose recorded blockers have all gone. `list_todos` gains `issue_ref` and `blockers` and
  accepts `state: "blocked"`; the Todos view gains a **blocked** pill and names what each held row waits
  on; `queue_stats` and `switchboard_queue_todos` count the population. Events for an already-held issue
  fold into the one held todo instead of minting a duplicate that would all release at once. Everything
  fails open: no read-only connection configured, GitHub (which has no dependency API), a timeout or a
  malformed answer all mean an ordinary `pending` todo, because a tracker that cannot be asked must not
  freeze the queue. Nothing dials inside the claim transaction. See
  [ADR-0055](docs/adrs/ADR-0055-issue-dependency-holds.md). Closes #583.

- **Per-webhook provider connection config, for the reconcile pass to read from.** A webhook can now carry
  where its provider lives (`provider_base_url` plus `provider_repo`) and a sealed read-only token, written
  only by a human through `PUT /api/v1/webhooks/{webhook_id}/provider-connection` or
  `switchboard webhook connection set WEBHOOK_ID --base-url … --repo … --read-token-from -`; agents see the
  connection on `list_webhooks` and cannot change it, because whoever supplies the token chooses where it is
  sent. The token is encrypted at rest like a signing secret, is never returned by any read, and is refused
  unless `SWITCHBOARD_SECRET_ENCRYPTION_KEY` is set; `SWITCHBOARD_PROVIDER_READ_ALLOWED_ORIGINS` pins which
  provider origins are acceptable (exact origin, never a prefix). `webhook list` and the endpoint listing now
  show whether a webhook could be reconciled at all (`unset`, `awaiting_credential`, `ready`). Nothing dials
  out yet — the reconcile pass is #616 and provisioning the tokens is #615. See
  [ADR-0052](docs/adrs/ADR-0052-per-webhook-provider-read-config.md). Closes #614.

- **Per-source visibility for deliveries refused before intake.** A `429` from the ingest throttle or a
  failed signature check used to vanish: nothing was persisted for a refused delivery, and producers
  that do not retry a `429` (Gitea deliveries among them) lose the event outright, so the tracker item
  stayed in a state no worker would ever see. Each webhook row on the endpoint card now carries the
  refusals attributed to that webhook and how many were throttling, and
  `switchboard_webhook_preintake_rejects_total{webhook,reason}` graphs the same counter. The counts are
  in-process, so they start at zero when Switchboard restarts — the card says so — and no refused
  payload, and no new credential, is stored anywhere. See
  [ADR-0051](docs/adrs/ADR-0051-per-source-pre-intake-reject-counts.md). Closes #612.

- **Add-only endpoint scope widening.** Giving an existing lane one more route no longer costs a re-vend.
  `switchboard endpoint scope widen SLUG --add-queue merge` (or `--add-source-type`, `--add-verb`,
  `--webhook-max`) adds to an endpoint's grant instead of replacing it, and
  `switchboard endpoint scope add-queue SLUG QUEUE` is that command with one flag. It prints the old and
  the new grant and asks before writing; the endpoint's credential is untouched, so the ingest URL and
  signing secret the producer already points at keep working — which was the whole problem, since a
  webhook belongs to the endpoint that created it. The command cannot remove anything: arrays are unioned,
  a `--webhook-max` below the current ceiling is refused rather than clamped, and any key that would
  replace a list is rejected before it is read. Every field that moves is recorded with the value it
  replaced, in the same transaction as the change, and `GET /api/v1/endpoints/{ref}/scope/widenings` reads
  that trail back. Narrowing a grant is still a revoke and a re-vend. Proposed as ADR-0049. (#590)

- **A queue can now be paused without stopping its intake.** An operator draining a downstream
  consumer had no lever short of disabling the endpoint (which drops or fails inbound webhooks) or
  killing the consumer (which still left doorbells and wake hooks starting runs).
  `switchboard queue pause <queue> --reason "..."` now keeps webhooks landing as pending todos —
  nothing lost, no attempts spent — while claims, the channel doorbell, the ready-hook wakes and
  the stall nudge all treat the queue as empty. `switchboard queue resume <queue>` lifts it and
  re-rings the backlog once through the ordinary wake chain; claims already in flight finish
  untouched. Pause state lives in Postgres, survives restarts, and shows up in `list_todos`'s
  `paused_queues`, `GET /api/v1/queues`, `switchboard queue list` and the queue metrics, so a
  quiet queue reads as paused rather than broken. Proposed as ADR-0048. (#581)
- **Dead letters announce themselves.** A todo that stops being retried — attempts exhausted, a lease
  that lapsed at the cap, an interrupted wait whose holder died — now fires `todo.dead_lettered` on the
  same per-endpoint hooks that carry `todo.ready`: same endpoints, queue filter, rate limit, signing and
  SSRF re-validation, and the same identifiers-only body, with the closed attempt (`seq`, `outcome`,
  `summary`, `artifact`) attached so the receiver knows why without asking. It fires only where retrying
  truly stops, never for a below-cap requeue or a revocation cascade, and only for a sender that passed
  verification. The Board's Todos view gained a sixth pill, **Dead**, listing terminal failures with no
  scheduled retry across every endpoint you own. Proposed as ADR-0050. (#588)

- **A scripted vend grants the scope the wizard asks for, and a revealed secret can go to a file.**
  `switchboard endpoint vend` takes `--source-types`, `--allowed-queues`, `--webhook-max` and `--ttl`, or
  all of them from `--from-file scope.json`, so a router endpoint (webhooks from named source types,
  delivered to several queues, a credential that expires) is reproducible in a playbook instead of
  clickable only. Every value is checked by the rules the wizard applies, moved to `internal/vend` where
  both surfaces reach them — scope is immutable after vend, so a looser rule accepted by a script would be
  a permanent endpoint. Naming no ceiling field keeps today's defaults exactly; `webhook_max: 0` is how
  you say "MCP only, no webhook at all". `switchboard webhook create ENDPOINT --source TYPE --queue Q`,
  `webhook rotate WEBHOOK` and `webhook delete WEBHOOK` reach SPEC-0035's human API routes, which run the
  same ceiling, trust and ownership checks as the MCP verbs, so managing your own webhooks no longer needs
  the endpoint's MCP credential. And `--secret-file` / `--env-file` on those commands and on `vend` write
  the revealed credential to a file created 0600 and print the path: no secret on stdout, including in the
  `.mcp.json` stanza and the `--json` body, which are scrubbed of it. (#584, ADR-0061 proposed)

- **The inbound webhook throttle is an operator setting.** The per-client-IP bucket on the ingest surface
  was hardcoded to 10 requests/second with a burst of 20, and the "throttling never drops work" promise
  only holds for senders that retry a `429` — Gitea does not, so a burst of deliveries that outruns the
  bucket was silent event loss. `SWITCHBOARD_WEBHOOK_RATE_RPS` and `SWITCHBOARD_WEBHOOK_BURST` now set
  the rate and burst, defaulting to the old 10/20; a non-positive value fails startup rather than
  mounting a bucket that rejects everything. Per-webhook bucketing after signature verification is the
  tracked follow-up. (#586)

- **Every webhook states who issues its signing secret.** A Stripe or Slack webhook used to be created
  with a secret Switchboard invented, which that provider has never signed anything with: the ingest URL
  looked fine and every delivery failed with 401. Those source types are now `secret_origin: provider`
  and are created in state `awaiting_secret` — the URL works, deliveries answer
  `503 webhook awaiting signing secret` and persist nothing — until you paste the secret the provider
  displays. `create_webhook` gained a `signing_secret` argument for exactly those sources (Stripe's must
  start with `whsec_`), `list_webhooks` reports `secret_origin`, `secret_set`, a 12-character
  fingerprint, `secret_set_at` and who last wrote it, and every supplied secret is encrypted at rest and
  recorded in a new `webhook_secret_audit` table. Rotating a provider webhook now replaces the ingest URL
  and leaves its secret alone. Forge webhooks are unchanged unless the operator sets
  `SWITCHBOARD_WEBHOOK_ALLOW_SUPPLIED_SECRET=true`, which lets an agent hand over a secret for a source
  Switchboard would otherwise mint. Upgrading marks existing Stripe and Slack webhooks as provider-origin:
  see [Upgrading](https://github.com/stump-wtf/switchboard/blob/main/docs/guides/15-upgrading.md).
  Proposed as ADR-0037. (#391)

- **Verb-scoped endpoint vend.** `switchboard endpoint vend` takes `--verbs`, accepting verb names
  and/or the presets `todo` (the eight todo verbs), `webhook-admin` (the webhook, routing, rule,
  trusted-actor and event verbs) and `all`, plus `--allow-webhook-admin` as the one-flag opt-in for a
  lane that administers its own webhooks; an unknown name is refused before the deployment mints
  anything, so a typo cannot leave behind a quieter credential than you asked for. `endpoint list`
  gained a VERBS column — a verb count with the administration verbs called out (`29 (19
  webhook-admin)`), or the names under `-v` — so auditing which lanes can rewrite routing is one
  command. Proposed as ADR-0047. (#589)

- **A todo interrupted on a client no longer parks forever when its holder dies.** A row in
  `input-required`/`auth-required` keeps its owner and lease on purpose so the same worker can resume it,
  which also made it invisible to the lease reaper and unclaimable — so a holder that crashed mid-wait
  left the todo stranded until someone called `resume`. The reaper now ages that wait too: past 24 hours
  it returns the row to `pending` (dead-lettering at the attempt cap, with the cause in `result`), and
  `switchboard_interrupt_leases_reclaimed_total{queue}` says how much of the lease-expiry signal came
  from a wait nobody answered. Set `interrupt_lease_ttl_seconds` in `settings` to tune the deadline, or to
  `0` to leave interrupted todos interrupted indefinitely as before. Proposed as ADR-0046. (#594)

- `/healthz` reports the build version as the `X-Switchboard-Version` response header (the body
  stays bare `ok`, so existing probes are untouched). The Upgrading guide's verify step — confirm
  the new build actually took — is now executable over HTTP, without a shell in the container or
  a vended endpoint. (#25)
- **Token-trusted runtime telemetry ingestion.** Self-managed webhooks can use source
  type `telemetry`, with readable severity-aware todo titles and stable sender
  delivery IDs. The operator's source-type ceiling explicitly grants telemetry;
  oversized delivery IDs fall back to body-hash deduplication. A standard-library
  [OTLP JSONL relay and validator](examples/telemetry-relay/README.md) handle compressed
  rotations, redaction, retry checkpoints, and severity filtering. The
  [deployment guide](docs/guides/18-telemetry-relay.md) covers grants, worker triage,
  scheduling, and validation through a worker acknowledgement.
- **Queue-stall nudge: a queue with unclaimed work wakes its consumer again.** A queue could only wake
  a consumer when something arrived upstream, so a consumer that claims one todo per invocation and is
  started by an outbound notify hook could leave real, claimable work sitting `pending` indefinitely —
  every such consumer had to reimplement "is my queue drained" itself. A sweep on the existing reaper
  tick now asks the database that question: a queue whose oldest gate-passing pending todo is older than
  two minutes, on an active endpoint with an enabled notify hook covering it, is woken once, naming its
  oldest pending todo, as an ordinary `todo.ready` whose `reason` is now `stalled`. Nothing on the wire
  changes and no consumer change is needed — an unknown `reason` is just a wake. Pacing lives in a small
  per-`(endpoint, queue)` ledger: 5 minutes, then 20, 1 hour, 6 hours; a claim in that queue resets it,
  a drained queue forgets it, and a queue that never gets claimed stops being woken after five tries
  rather than paying a model turn forever. No new configuration, and no wake for a queue with no
  receiver. Design decision recorded as proposed ADR-0045 with draft SPEC-0038. (#566)

- **Worker verbs on the endpoint CLI.** A vended endpoint's worker verbs are now scriptable without
  carrying an MCP client: `switchboard todo list|next|claim|get|heartbeat|complete|fail|release`
  authenticate with the endpoint credential (`SWITCHBOARD_URL` + `SWITCHBOARD_API_KEY`, or
  `--url`/`--key`/`--slug`) and act as that endpoint with exactly its verb scope, over the endpoint's
  own MCP session. They never fall back to the operator login: with no endpoint credential they
  refuse (`todo next` on an empty queue prints `{"empty": true}` and exits 3, so a one-shot branches
  without reading a body), and `next`/`claim`/`get` keep the webhook payload off the output unless
  `--payload` is passed. `complete` and `fail` take `--result` as a JSON object or `@file`; every
  verb takes `--json`. (#556)

- **Webhook routes from the CLI and the human API.** The human who owns a webhook can now list, add
  and remove the endpoints it delivers to without the owning endpoint's MCP credential:
  `switchboard webhook route list|add|remove WEBHOOK_ID [ENDPOINT]` (ENDPOINT by slug or id, each
  with `--json`), over `GET /api/v1/webhooks/{id}/routes`, `PUT` and `DELETE
  /api/v1/webhooks/{id}/routes/{endpoint_id}`, and `POST /api/v1/webhooks/{id}/routes` with
  `{"target_endpoint_id"}`. They run the MCP routing verbs' own checks: any webhook of your
  endpoints is yours to route, another human's is `404`, and a target that is unknown, revoked or
  another human's without an approved friend request is one `403 forbidden`. A route is what lets a
  rule's `endpoints` name an endpoint, so `webhook rules set` now works for targets that were never
  routed while someone held the owner's key. Adding a route to a revoked endpoint's webhook is
  `409`; listing and removing still work. The MCP verbs are unchanged.

- **A per-endpoint default claim lease.** An endpoint's human can now say how long its claims last
  when a call passes no `lease_ttl_seconds`: `default_lease_ttl_seconds`, 60 to 86400 seconds, or
  unset for the server's 300. `claim`, `claim_next` and `heartbeat` apply per-call >
  endpoint default > 300, so a worker that forgets the parameter keeps its todo, and a bare
  `heartbeat` no longer cuts a long lease back to 300 seconds. Set it at vend (`POST
  /api/v1/endpoints`, quick vend, the wizard's lifetime step, `switchboard endpoint vend
  --lease-ttl 1h`) and change it any time without a re-vend (`PATCH /api/v1/endpoints/{ref}`, the
  form on each endpoint card, `switchboard endpoint edit SLUG --lease-ttl 45m|default`). Out of
  range is refused, never clamped; a change applies to the next claim, and granted leases keep their
  expiry. `GET /api/v1/endpoints` and `endpoint list` show it. Session instructions and the claim,
  claim_next and heartbeat descriptions state the endpoint's own default. New MCP verbs
  `get_default_lease` and `set_default_lease` let an endpoint read and set its own default; they
  are in the default grant beside webhook self-management, never friend-grantable, and an endpoint
  vended before this release needs a re-vend to hold them (its human can still set its default).
  Migration `0029_endpoint_default_lease` adds the nullable column. See
  [ADR-0043](https://github.com/stump-wtf/switchboard/blob/main/docs/adrs/ADR-0043-per-endpoint-default-claim-lease.md).

- **A CLI reference page and a safe-routing how-to on the docs site.** The
  [CLI reference](https://github.com/stump-wtf/switchboard/blob/main/docs/guides/16-cli-reference.md)
  lists every `switchboard` operator subcommand and flag as the binary prints it; the
  [safe-routing how-to](https://github.com/stump-wtf/switchboard/blob/main/docs/guides/17-webhook-routing-safely.md)
  walks the backup → dry-run → apply → verify → roll-back loop for a webhook's routing rules, and
  the vend guide gained a section on storing the vended credential without ever printing it.

- **An `llms.txt` for agents.** The docs site publishes
  [`/docs/llms.txt`](https://switchboard.stump.wtf/docs/llms.txt), an llmstxt.org index of
  the pages an agent needs to connect (connect, security model, self-hosting, operator
  CLI, routing), and the connect page gains a **Paste this to your agent** block that
  points the agent at it. (#340)

### Changed

- **`endpoint vend` defaults to a worker's verbs, not every verb.** A vend that names no verbs now
  grants the eight todo verbs plus the two that read and set that endpoint's own default lease, and
  nothing else. It used to grant all 29, including the ability to rotate or delete webhooks, rewrite
  the routing rules every lane depends on, and replay events — so a lane credential that leaked, or a
  lane agent that was prompt-injected, could reach the whole routing setup. This is the one behavior
  change to expect when upgrading a script: a `switchboard endpoint vend router --queue q` that was
  counting on webhook administration now needs `--allow-webhook-admin`, or `--verbs` naming exactly
  what that lane needs. The ingestion webhook the command mints is unchanged, so a narrowed lane still
  receives deliveries and its queue still drains. The web wizard and quick vend are unchanged: a human
  ticking verbs there has already made the choice. Proposed as ADR-0047. (#589)
- **The `pool-review` pack stops two classes of phantom todo.** Both identities subscribe their pools to the
  same org events, so over the 09-20 → 09-22 window every delivery reached both pools and two kinds became
  todos that should never have existed: 92 of 184 comment todos were the receiving identity's own comment
  arriving back on its own pool, and an `issues` delivery with action `assigned` — the documented way an
  interactive session claims work — minted a build todo, so a worker built an issue a second time while a
  session still held it. Two rules join the pack: `own-echo` drops comment and review deliveries whose
  `sender.login` is the pool's own identity, and `assignment-is-not-dispatch` drops `assigned` and
  `unassigned` on `issues` and `pull_request` for every pool. A pool no longer receives work for what its own
  identity just posted, and a claim is no longer a dispatch; the sibling's signal, review requests addressed to
  the identity, and every other issue and PR event route exactly as before. Pools stop picking up an issue by
  assignment alone: work is dispatched by a lane handoff, `/sdd:work`, or Joe, per decision D2 of the
  one-owner epic. (#439)

### Fixed

- **The 1.0 relay message carries the work item in a single text part.** kagent's harness runtime
  accepts exactly one user text part, so the relay's two-part message (a summary text part plus a
  data part) failed the task before the agent ever ran ("harness runtime accepts exactly one user
  text part"). The 1.0 send now leads with the summary and carries the work-item JSON in the same
  text part; the v0.3 dialect keeps its text-plus-data pair.

- **A 1.0 relay's push config no longer carries a token member kagent refuses.** kagent's A2A
  push validation rejects a non-empty `token` on `taskPushNotificationConfig` ("push notification
  token is not supported; verify the signed JWT instead") and signs each delivery JWT itself, so
  a relay to a kagent peer answered 2xx at the HTTP level while the SSE stream carried the
  rejection and no task was ever created. The 1.0 push config now omits the member — the callback
  token already rides the URL path (`/relay/<token>`) — while the v0.3 dialect keeps it.

- **A presence write that lands while its endpoint is being evaluated is no longer dropped.** The
  evaluator ran one evaluation per endpoint at a time and discarded a second notification that
  arrived mid-evaluation, so a quick second write (a clock-out cleared straight away) was not
  re-evaluated until the 30-second sweep and its audit line named no writer. The notification is now
  kept and the endpoint is evaluated once more, against that write's writer, as soon as the in-flight
  evaluation finishes; several writes in one flight coalesce into that one further evaluation
  ([SPEC-0022](docs/openspec/specs/endpoint-presence/spec.md) REQ "Presence Error Handling and Audit").

- **A digest that died at the socket no longer marks its todos as told.** The transport reports a
  pushed frame as written when its write returns, but the flush that puts it on the socket is
  best-effort and its error was discarded, so a digest written to a dead stream was logged as
  delivered and its todos were marked — which kept the heartbeat sweep off them for a backoff. The
  stream's writer now records flush errors and the digest fails on them: it is logged, dropped
  unmarked, and the sweep rings those todos
  ([SPEC-0022](docs/openspec/specs/endpoint-presence/spec.md) scenario "Digest write fails").
- **A digest is no longer queued on a session that only has a request in flight.** Digest
  selection took any session with a request being served as one with an open notification stream,
  so a session handling a `tools/call` could attract a digest that then failed to write. The todo
  doorbell and both digests now share one streaming test. And a digest's mark is stamped with the
  database's clock, the one the heartbeat sweep compares against, so an instance whose clock runs
  ahead of or behind the database cannot have a summarized todo re-rung before its backoff elapses.
- **Main builds again.** Two merged changes each declared a `presenceStore` interface in the MCP
  package, which stopped `go build ./...`; the presence cache's interface is renamed
  `presenceInputSource`. No behaviour changes.
- **Two relays of one todo no longer carry the same message id.** The relay worker minted a
  message id with 32 possible values instead of a time and 80 random bits, so the re-fire after a
  lease expired repeated the first relay's id about one time in 32 and a peer deduplicating on
  it would have dropped the re-fire ([SPEC-0040](docs/openspec/specs/agent-relay/spec.md) REQ-2).

- **An endpoint that is clocked out is no longer rung, and its todos keep their re-rings.** Presence
  now holds the doorbell ([ADR-0027](docs/adrs/ADR-0027-endpoint-presence-clock-in-clock-out.md),
  [SPEC-0022](docs/openspec/specs/endpoint-presence/spec.md) REQ "Held Doorbells"). While an
  endpoint's effective presence is `out`, a new todo rings none of its sessions and the heartbeat
  sweep neither selects its todos nor spends their `ring_attempts`. Before, the sweep counted a ring
  in the same statement that picked the row, so a todo that arrived at the start of a night off had
  burned all five re-rings before its agent returned and was never rung again. Creation, dedup,
  routing, work orders, every pull and lease verb, the reaper and retry scheduling are unchanged: an
  agent that is out can still list, claim and complete. Each instance learns a presence change made
  elsewhere within 5 seconds, from the `endpoint_presence` notification every presence write sends,
  and within 30 seconds if that notification is lost. A doorbell dropped because a session's buffer
  is full still wastes a re-ring; that is the existing lossy contract and is not changed here. An
  `a2a` endpoint's agent relay is not filtered by presence in this change.

- **Installed apps can finish the OAuth consent flow.** An app that registers an RFC 8252 private-use
  callback such as `wtf.stump.jackfield:/oauth-callback` was accepted at registration, but the consent
  page's CSP had no origin to add for a hostless callback, so `form-action` stayed `'self'` and Safari
  (the engine behind in-app sign-in on iOS and macOS) silently dropped the Approve redirect. The consent
  page now grants the callback's scheme-source (`wtf.stump.jackfield:`) for reverse-domain schemes only,
  so single-label schemes such as `javascript:` never reach the policy.

- **A Cairn handoff is no longer pool work.** The pool rule pack gains `cairn-is-not-pool-work`, which
  drops every delivery a pool webhook receives from a cairn webhook: a handoff is dispatched to the one
  lane its tags name, and an identity pool is not a lane. Between 09-13 and 09-19, 24 of 59 handoffs were
  worked in full by both pools, which meant one artifact, two workers, two pull requests. The rule keys
  on the source Switchboard derived, never on anything the body says about itself, and it needs no params,
  so it holds on both pools and with no identity set. Removing the pool endpoints' routes from the Cairn
  webhook remains an operator step, because that path is routed by the Cairn webhook's own rules, where a
  pool's pack is never consulted.

- **An inbound delivery no longer takes the process down when no database is wired.** The delivery-path
  webhook lookup was the one read missing the nil-pool guard every other store read carries, so a request
  that reached it dereferenced a nil pool and killed the process instead of answering. It now fails closed
  like the rest: nothing is persisted, and an unknown token stays indistinguishable from a guess. (#584)

- **Idle notification streams stay open behind a proxy.** The MCP standalone GET stream wrote no
  bytes at all while its queues were quiet, and a proxy with an idle timeout reads silence as a dead
  connection (Cloudflare cancels about 125 s after connect). So a connected consumer was dropped on
  a schedule and heard nothing during the down window: the queue kept filling, and the work only
  surfaced when the agent pulled. The stream now emits an SSE comment every 15 s, the keep-alive the
  web UI stream already uses, so a stream stays usable for the session's lifetime. Comments carry no
  protocol meaning, so doorbell delivery, its catch-up ring and the web UI stream are unchanged. (#44)

- **Landing-page docs links resolve on self-hosted instances.** The docs image ships only to a
  registry self-hosters cannot reach, so an instance from the published image served no `/docs`
  and every docs and ADR link on the landing page was a dead relative link. The links are now
  absolute under `SWITCHBOARD_DOCS_BASE_URL`, which defaults to the hosted docs site; operators
  who serve the docs themselves point it at their own base (#563).

- **Rings into an empty room no longer spend a todo's re-rings.** The doorbell heartbeat marked a
  row as rung whether or not anything could hear it, so an agent down for a few sweep cycles came
  back to a spent 5-ring budget and silence: the re-rings had gone to no session at all, and the
  catch-up ring that serves a reconnecting consumer shares that same budget. The sweep now asks
  which endpoints have a session attached to the instance running it, and selects and charges only
  those rows. A todo whose consumer is away keeps its full budget for its return, and an instance
  with nothing attached spends nothing. Ringing of attached endpoints, claimed rows and the pacing
  between rings are unchanged, and the queue remains the ledger: pull still drains anything a sweep
  skipped.

- **Connecting agents are told how leases work.** The MCP session instructions said only
  that a claim "sets a lease", so a worker could claim, never heartbeat, and lose the todo
  to the reaper mid-task. They now say: take work with `claim_next`; a claim holds a
  300-second lease unless you pass `lease_ttl_seconds` (at most 86400); `heartbeat` before
  it runs out, before slow steps and before irreversible actions; a lapsed lease is
  requeued for another worker; `conflict` means stop; end every claim with `complete`,
  `fail` or `release`; and workers sharing a credential claim with `require_fence`. The
  `claim`, `claim_next` and `heartbeat` descriptions state the same bounds, and the
  instructions no longer point every endpoint at `list_todos`.

- **Migration `0028_friend_release_verb` re-broadens the `release` verb that migration
  `0025_friend_edges_own_authority` stripped.** 0025's narrowing list predates the
  `release` verb (#507), so upgrading silently removed it from friend endpoints that held
  it. Every approved edge that requested `release` and lost it gets it back, along with
  its endpoint's scope; the upgrade note's manual re-grant advice is superseded. (#538)

- **`set_webhook_rules` no longer wipes a webhook's params when the call omits them.**
  Omitting `params` now keeps the saved ones; pass `params: {}` to clear them. An
  explicit `params: null` is rejected by input validation rather than treated as either.
  `list_webhook_rules`, `set_webhook_rules`, `add_webhook_rule`, `update_webhook_rule`,
  `move_webhook_rule` and `remove_webhook_rule` now always return a `params` object,
  `{}` when none are set (SPEC-0026 REQ-4, #213).

- **Signing in no longer drops a pending `/oauth/authorize`.** A signed-out browser
  that opened an authorize URL (`switchboard login --no-browser`, a URL-only MCP
  client config) was bounced to a bare login page and then always landed on the
  board after sign-in, losing the client's PKCE request and leaving the CLI to time
  out. The login bounce now carries the original URI as a validated return path, the
  login page forwards it through every login entry, and the session-establishing
  redirects send the browser back to it. The path is re-validated at every hop and
  accepts only rooted same-origin paths, so it can never become an open redirect.
  (#199)

- **The Board's Release and Fail reach a lease the human's agent holds.** Every Board action
  matched only a lease the human had taken from the Board, so a todo an agent claimed answered
  Release, Fail, Complete and Extend with a conflict, and a stuck attempt — including a fenced
  one whose supervisor died holding the token — waited out its lease for the reaper. Release and
  Fail now act on the todo's current lease, so the owning human recovers a stuck attempt without
  waiting: Release returns it to the queue, Fail re-queues it with backoff (or dead-letters it,
  on its last attempt), and each closes the attempt with the action's outcome, as SPEC-0034
  REQ-6 promises. Complete and Extend stay on operator-taken leases per proposed ADR-0054.
  (#513)

## [0.5.0] - 2026-09-28

Friend-vended endpoints stop acting with the approver's authority, and a worker can end
an attempt without a verdict. **Read the
[upgrade note](https://github.com/stump-wtf/switchboard/blob/main/docs/guides/15-upgrading.md#upgrading-to-v050)
before upgrading**: migration `0025_friend_edges_own_authority` narrows existing friend
endpoints in place, and the verbs it removes cannot be restored.

### Breaking

- **A webhook's rules and routes are managed only from the endpoint that owns it.** The
  ten rule and route verbs called from any other endpoint, including another endpoint of
  the same person, now answer `not_found`. Use the owning endpoint's credential. (#420)
- **Existing friend endpoints are narrowed on upgrade.** Migration
  `0025_friend_edges_own_authority` removes every verb except `create_for` and the drain
  verbs from endpoints minted by approving a friend request, and from their recorded
  grant. It cannot be reversed; back up first. (#420)
- **A friend request that asks only for verbs a friend can never be granted is refused**
  with a 400, over A2A and from the Friends page, instead of being stored. (#420)

### Security

- **Friend endpoints act with their own authority.** A friend endpoint runs on the
  approver's agent, and friend intake accepted any requested tools, so a friend could be
  granted webhook, rule and event-history tools and use them with the approver's authority.
  Friend grants are now limited to `create_for` and the drain verbs, at request and at
  approval, and existing friend endpoints are narrowed to that set on upgrade. A route a
  friend endpoint added before the upgrade is left in place and keeps delivering to it;
  the upgrade note has the query that lists such routes for review. (#420)
- **A webhook's routes and rules are managed only from its own endpoint.** The rule and
  route verbs used to accept any endpoint of the webhook owner's human. Another endpoint's
  webhook now answers `not_found`. To edit a webhook's rules, use the endpoint that owns it.
  (#420)
- Friend requests from two different users' same-named personas no longer collide. (#420)

### Added

- **A worker can end an attempt without a verdict: `release`.** When an attempt ends for a
  reason that is not the work's fault — the daemon is shutting down, an operator stops it,
  a usage limit is hit — `release {id, summary?, artifact?, lease_token?}` hands the todo
  back to the queue. The todo returns to `pending` with its attempt counter unchanged, so
  no retry backoff is burned and the attempt does not read as a failure; the attempt closes
  as `released` and the todo is requeued. It takes the same lease-token fence as
  `complete` and `fail`, and an endpoint holds it only when its grant names it. (#507)
- **`summary` and `artifact` on a released attempt.** Both are optional and both are kept
  on the attempt for later claimers. `artifact` is an `mcp://cairn/<id>` handle or an
  absolute `https` URL of at most 512 bytes; Switchboard never fetches it. A URL carrying
  userinfo is refused, because the artifact is handed to every later claimer and rendered
  as a link on the Board. (#507)

## [0.4.0] - 2026-09-27

Routing rules now fail closed, replay targets belong to their endpoint and every replay
passes the SSRF guard, event history is scoped to its owner, and workers can fence their
leases and read a todo's attempt history with `get_todo`. **Read the
[upgrade note](https://github.com/stump-wtf/switchboard/blob/main/docs/guides/15-upgrading.md)
before upgrading**: two changes are breaking, and the replay-target migration cannot be
reversed.

### Breaking

- **Routing rules fail closed.** A rule that errors, times out, runs out of memory or
  budget, or no longer compiles no longer counts as a no-match: evaluation stops there,
  and the delivery is recorded as `faulted` (a new `events.disposition` column) and routed
  nowhere. A webhook with rules answers `503 routing unavailable` when the rule sandbox
  cannot run, instead of routing by default. Rule saves that would fault on the webhook's
  recent deliveries are refused, and `params` values must be strings, numbers, booleans or
  homogeneous lists. There is no switch. Run the query in the
  [upgrade note](https://github.com/stump-wtf/switchboard/blob/main/docs/guides/15-upgrading.md#routing-rules-fail-closed)
  before upgrading to find webhooks whose rules fault today. (#212)
- **`quarantine` is a reserved queue name.** Held deliveries (from an untrusted actor, a
  faulting rule, or a rule's new `{"quarantine": true}` action) wait there on the webhook
  owner's endpoint until the owner releases or discards them, or they expire after 30
  days; no agent can list, claim or be rung for them. A faulted delivery is held there
  rather than routed nowhere. Migration `0028` aborts if a todo, endpoint or webhook
  already uses a queue with that name; the
  [upgrade note](https://github.com/stump-wtf/switchboard/blob/main/docs/guides/15-upgrading.md)
  has the query to check first. (#386)
- **Replay targets belong to the endpoint, and every replay passes the SSRF guard.** The
  instance settings `replay_default_target` and `replay_allowed_targets` are gone: the
  migration deletes both rows and nothing reads or warns about them. They used to exempt
  their targets from the SSRF checks for every tenant's replay. An endpoint now owns its
  replay targets, named at vend time (`replay_targets` on `POST /api/v1/endpoints`) and
  checked by the shared SSRF guard; the first is the default when `replay_webhook_event`
  names no `target_url`. With neither, the call fails with the new code
  `replay_target_required`. Every target, owned or not, must be `https` on a public
  address, checked when the call is made and again when it connects, so replaying to
  localhost, a private network or plain `http` no longer works. See the upgrade note. (#421)

### Fixed

- **Switchboard now reports its real version over MCP.** `serverInfo.version` was the
  hard-coded `0.1.0` on every build; it now carries the build's own version, and every
  session's instructions open with a `switchboard <version> (built <date>)` line. The
  version, commit and commit date come from one place, `internal/buildinfo`, which also
  fills in the version and commit of a `go install …@vX.Y.Z` build that no release
  pipeline stamped.
- **Release binaries report the full tag.** `switchboard version` on a release prints
  `switchboard v0.3.0` rather than `switchboard 0.3.0`, matching a `go install` build, and
  the CLI's `User-Agent` changes the same way. Release container images report the tag
  too, and images built from `main` report a `git describe` version instead of a bare
  commit hash.

### Security

- **Event history is scoped to its owner.** `list_webhook_events`, `get_webhook_event`,
  `replay_webhook_event` and the `switchboard://events/recent` resource could read and
  replay every tenant's deliveries. Each event now records the endpoint that owns it, and
  every history read and replay returns only the caller's own events; another tenant's
  event id answers `not_found`, like an id that does not exist. Event deduplication is
  keyed per owner as well. Existing events are backfilled from their webhook. Events whose
  owner can no longer be established (their webhook was deleted before this release) stay
  invisible, to the tools and to the board, and age out through retention. (#194)
- **Friend-approved endpoints read no event history.** A friend endpoint is minted on one of
  the approver's agents, so owner scoping alone would have let a friend request that asked for
  the event-history tools read and replay all of the approver's deliveries. A friend endpoint
  now lists nothing and every event id answers `not_found`, whatever it was granted, until
  friend endpoints get their own authority (#420). (#194)
- **The board's dedup markers stay within one owner.** The feed's `deduped` stage, the LIVE
  rate and the todo dedup badge no longer match another owner's delivery that shares an
  external id. (#194)
- Permanently deleting an endpoint now also deletes the deliveries it owns. Todos those
  deliveries created on a friend's endpoint keep their payload but lose the event link, so they
  read as trust `queue` and no longer ring as verified. (#194)

### Added

- **Lease-token fence.** `claim` and `claim_next` take `require_fence`; a fenced claim returns a
  one-time `lease_token` that `heartbeat`, `complete` and `fail` must then present, so another
  worker on the same endpoint, or a stale one, gets `conflict` instead of closing the attempt.
  Only the token's SHA-256 is stored. (#325)
- **`get_todo`.** Reads one todo with its `result`, `next_retry_at`, `dead_letter` and its attempt
  history, newest first (`attempts_limit`, default 20, maximum 50). `list_todos` implies it, so
  existing endpoints get it without a re-vend. A foreign todo, or one outside the granted queues,
  answers `not_found` exactly as an unknown id does. (#326)
- **`release`.** Hands a held todo back to `pending` without a verdict (shutdown, operator stop,
  usage limit): no backoff, attempt counter unchanged, and the attempt closes `released` with an
  optional `summary` (cut to 2048 bytes, `summary_truncated`) and `artifact` (an `mcp://cairn/`
  handle or an absolute `https` URL; anything else is `invalid` and changes nothing). It honours the
  lease-token fence. It is its own grant, listed by the vend wizard and the consent screen, and no
  other verb implies it. (#328)
- **Attempt history on the Board.** The todo drawer lists each attempt, newest first: who claimed
  it, when, how it ended, and a "died" marker with the last heartbeat when the lease lapsed with
  no report. It updates live while open. The A2UI todo detail lists the same history. (#329)

### Fixed

- **`set_webhook_rules` no longer wipes a webhook's params when the call omits them.**
  Omitting `params` now keeps the saved ones; pass `params: {}` to clear them. An
  explicit `params: null` is rejected by input validation rather than treated as either.
  `list_webhook_rules`, `set_webhook_rules`, `add_webhook_rule`, `update_webhook_rule`,
  `move_webhook_rule` and `remove_webhook_rule` now always return a `params` object,
  `{}` when none are set (SPEC-0026 REQ-4, #213).

## [0.3.0] - 2026-09-22

The first release since `v0.2.0`, and the first release under
[ADR-0032](https://github.com/stump-wtf/switchboard/blob/main/docs/adrs/ADR-0032-release-version-reporting-and-upgrade-contract.md).
It carries the webhook-ingestion rework, the operator board fixes and a new Prometheus
metrics surface. **Read the upgrade note before upgrading** — the change to webhook
secrets is breaking and one migration cannot be reversed.

### Breaking

- **Instance-wide webhook receivers are gone. Every sender needs its own webhook.** The
  environment-seeded receivers (`/webhooks/{github,gitea,stripe,slack}`, configured with
  `SWITCHBOARD_{GITHUB,GITEA,STRIPE,SLACK}_SECRET` and
  `SWITCHBOARD_LEGACY_RECEIVER_ENDPOINT_ID`) have been removed, along with the provider
  registry they read from. Each sender now moves to its own webhook, created with
  `create_webhook` or the vend wizard, which returns a unique ingest URL and signing
  secret and binds the webhook to the endpoint that owns the todos it mints. This
  resolves the long-standing "receiver not configured" 503 and the empty providers page.
  Those five variables are now ignored with no warning at startup, and the migration that
  drops the old provider rows cannot be reversed. See the upgrade note for the backup
  step, the full variable list and the per-sender move.

### Added

- **A Prometheus `/metrics` endpoint**, with scrape authentication and a metric registry,
  leading with queue liveness computed at scrape time, and carrying todo lifecycle and
  lease-expiry counters plus webhook ingest and routing-decision counters.
- **Doorbells for work that is already waiting.** A session that opens its notification
  stream is now rung immediately for todos already routed to it, instead of waiting for
  the next delivery.
- **Per-endpoint outbound webhooks**, so a consumer with no session can be notified of
  todos addressed to it.
- **Inbound webhooks are idempotent on the sender's own delivery id**, so a redelivery
  from a generic sender is recognised rather than ingested twice.
- Per-endpoint presence (clock in / clock out), and a **GitHub login provider** with
  session provenance.

### Fixed

- **The operator board no longer spills raw activity text down the page.** Live toasts,
  lane cards and todo rows now survive the `htmx` out-of-band swaps that update them,
  instead of being replaced wholesale.
- **Quick vend now grants a usable webhook scope** when it grants `create_webhook`, so
  the first webhook created from the wizard works instead of being unusable.
- **Webhook rules can route to any queue the owner's endpoints drain**, where they were
  previously limited to the queues of the endpoint that created the rule.
- A routing rule that faults is reported rather than being silently treated as no-match.
- A provider secret or webhook signing secret stored in plaintext now warns, so a
  deployment with the encryption key unset is visible rather than assumed safe.

### Changed

- `golangci-lint` findings are fixed and CI is gated on `make lint`, so the lint gate
  that branch protection names actually runs.
- The `aibot` reviewer no longer takes the merge inputs the action stopped reading.
- Documentation: ADR-0027 / SPEC-0022 (endpoint presence), ADR-0028 / SPEC-0023
  (Prometheus metrics), ADR-0029 (outbound webhooks), ADR-0036 / SPEC-0031 (rule packs)
  and ADR-0038 / SPEC-0033 (teams and tenancy) are recorded, and the Claude Code
  doorbell setup is documented.

## [0.2.0] - 2026-09-15

### Added

- **Per-endpoint ingestion.** A webhook belongs to an endpoint, and the todos it mints
  belong to that endpoint's owner, replacing the operator-owned registries the operator
  board could not attribute to anyone.
- Vend wizard and endpoint cards, so an endpoint, its queues and its webhooks can be set
  up from the web UI.
- Handoff lanes: `handoff`, `lane:*`, `size:*` and `repo:` routing for work orders
  arriving from Cairn.
- A `switchboard` operator CLI for draining, inspecting and repairing the queue.
- Friendly endpoints (grants between endpoints), with a passkey-issuer consent gate on
  the issuer.
- Operator OAuth, and a dev-login path for local development.
- A `docs` companion service alongside the application.

### Changed

- The queue is the record: reading a queue, its rules and its todos is owner-scoped, and
  the operator sees queue names and counts rather than contents.
- The self-hosting guide gained the Docker path and a source-build section.

## [0.1.0] - 2026-08-25

The first release: the durable webhook-to-todo queue, its jq routing rules, and the MCP
server that agents drain it through.

### Added

- **Webhooks become durable todos.** A verified inbound webhook delivery is stored, the
  routing rules are evaluated against it, and it lands on a queue as a todo that
  survives an agent restart.
- **jq routing rules**, ordered, first match wins, with `set_webhook_rules` and
  `test_webhook_rules` so a rule can be dry-run against real stored deliveries before it
  is saved.
- **The MCP server**, with the claim / heartbeat / complete / fail lifecycle, leases with
  a reaper, `claim_next` for competing consumers, and doorbell events that wake a live
  session.
- **Dead-lettering**, so a todo that exhausts its attempts stops consuming a worker and
  stays inspectable.
- **Self-managed webhooks** with a per-webhook signing secret, so a sender can be
  authenticated without a shared instance-wide credential.
- **Web UI**: the operator board, listening history for a queue's deliveries, and the
  wave-1 importers (GitHub, Gitea).
