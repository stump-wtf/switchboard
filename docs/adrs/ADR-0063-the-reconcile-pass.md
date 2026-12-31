---
status: proposed
date: 2026-12-31
decision-makers: Proposed by joestump-agent, pending Joe
extends: [ADR-0022, ADR-0052, ADR-0053]
related: [ADR-0002, ADR-0003, ADR-0024, ADR-0025, ADR-0031, ADR-0051, ADR-0062]
---

# ADR-0063: The Reconcile Pass — A Scheduled Provider Read That Re-Drives What Intake Never Saw, Through Intake

**Status note:** this ADR is **proposed**. It records code that ships in the pull request for #616 (part D
of the #587 split) so the design can be argued against working code rather than prose. It is the pass
[ADR-0052](ADR-0052-per-webhook-provider-read-config.md) Decision 2 and [ADR-0053](ADR-0053-provider-read-clients-for-reconcile.md)
were written for, and nothing here is settled until Joe accepts it.

## Context and Problem Statement

Switchboard's intake is webhook-push only. A delivery a producer never sent, or sent while switchboard
answered `429`, leaves a gap no queue state can show: there is no todo, so nothing is pending, stale or
dead-lettered — the work simply does not exist. ADR-0051 made that gap countable per source; the
reporter of #587 measured it (open issues unchanged for twenty minutes that no delivery ever arrived
for) and closed it with a job that lists the tracker and re-sends what never came.

Three pieces landed first. #614 put a provider address, a repository and a sealed read-only token on the
webhook row, written by a human only ([ADR-0052](ADR-0052-per-webhook-provider-read-config.md)). #613 gave
the read one interface — `provider.Reader.ListRecentlyUpdated` — with GitHub and Gitea behind it
([ADR-0053](ADR-0053-provider-read-clients-for-reconcile.md)). #615 is still open: nobody has provisioned a
token yet. What remains is the pass itself, and it has to answer two questions at once.

**What counts as missing.** A listing says an item changed at a time; intake says what it recorded about
that item's number. Neither is a complete account on its own — a delivery a rule dropped was seen and
left no work, and a delivery the gate held was seen and left a held todo — so the diff has to be against
what intake *recorded*, not against what work exists, and it has to fail closed: a provider read that
errors or returns a prefix looks exactly like a repository in which everything is stranded.

**What a re-drive is allowed to be.** A synthesized delivery has no signature; its only authentication is
the token switchboard chose to hold and the address it chose to aim. ADR-0052 Decision 2 settled the
posture — the same `trusted_actors` gate, never marked signed, never a direct todo insert — but left the
mechanism to this pass, and ADR-0022 adds the ownership side: whatever the pass produces may mint todos
only on that webhook's own targets, because the pass reads on the webhook's behalf and nothing else.

## Decision

**Run a scheduled pass over every provider-connected webhook that diffs the provider's listing against
intake's record and re-drives the genuinely stranded items as deliveries through the ordinary admission
path. The pass owns the choice of items and nothing else.**

- **Scheduled like the other loops.** `internal/server` runs one pass at startup and then one every
  `SWITCHBOARD_RECONCILE_INTERVAL` (default 15m) in the same context-managed shape as the reaper, the
  pruner and the dependency recheck: exit on shutdown, a failed pass is logged and survived. Each
  instance runs its own pass; a re-drive is idempotent (below), so two instances finding one item record
  it once.
- **Per webhook, from its own connection.** Only a GitHub or Gitea webhook with a provider address is
  examined, through `ProviderReadConnection` — the address, repository and sealed token its human wrote.
  A webhook whose credential is not stored yet (`awaiting_credential`, the state #615 leaves) is skipped
  and logged as such, so an operator can tell "nothing to reconcile" from "nothing configured". The
  address is checked against `SWITCHBOARD_PROVIDER_READ_ALLOWED_ORIGINS` again at read time, because the
  allowlist can have tightened since the address was stored.
- **Stranded means: the provider says it changed, intake never recorded that change.** The pass lists
  items updated since `now − lookback` (24h), and reads the latest `received_at` intake recorded for the
  webhook per item number over the same window. An item is stranded when its `updated_at` is newer than
  that by more than the clock skew (2m). Every recorded event counts as seen whatever its disposition:
  a delivery a rule dropped or the gate quarantined was seen, and re-driving it would only mint the same
  outcome again. An item updated less than the age gate (15m) ago is left alone — its delivery is
  probably still in flight — and the dry run remembers what it has reported so a permanently stranded
  item is heard once per process, not once per pass.
- **Bounded, and fail-closed on every bound.** At most `batch_cap` (5) items are re-driven per webhook
  per pass, oldest update first, with a `spacing` (2s) pause between writes so a pass never lands a
  burst on the routing sandbox or a queue. A provider read that errors, a listing walk past 50 pages or
  10 000 items, or a webhook that recorded more than 5 000 events since the window opened makes that
  webhook *unreadable* for the pass: it is counted and logged, and nothing is driven, because a partial
  answer would name seen items as stranded.
- **A re-drive is a delivery, not a shortcut.** The pass synthesizes the forge's event shape around the
  row the provider listed — `action`, `issue`/`pull_request` as the provider encoded it, `repository`,
  `sender` from the row's author — with the headers the forge sends (`X-GitHub-Event` and delivery id, or
  `X-Gitea-Event`, `X-Gitea-Event-Type` and delivery id), and hands it to `ingest.Redrive`. From target
  resolution on, that is the receiver's own `admit`: the same `ResolveWebhookTargets`, so todos can land
  only where a delivery to this webhook would put them (ADR-0022); the same `trusted_actors` gate, read
  from the webhook's stored list since the provider's account of who acted is the only one there is;
  the same rules, projection (ADR-0062), dependency verdict (ADR-0055), work order (ADR-0025), trace and
  one transaction (SPEC-0002/0004). The pass never writes a todo, and an untrusted synthesis is held in
  the owner's quarantine exactly as the delivery it replaces would have been.
- **Idempotent on the item and its update.** The delivery id is `reconcile:<kind>:<number>:<updated_at unix>`,
  so intake's event dedup collapses every later pass over the same update onto the first, and an item
  updated again is a new delivery about a new update. A refusal — routing unavailable, no resolvable
  target — records nothing, so the item is still stranded and the next pass tries again.
- **Marked, never signed, and unmarkable by a producer.** The event is recorded `verified=false` with a
  `verify_detail` that says where the body came from, whatever the webhook's trust mode. The admission
  headers carry `X-Switchboard-Origin: reconcile` for the rules and the record, and that header is
  stripped from every producer delivery before sanitization, so only switchboard can set it. The todo is
  titled `reconcile: <the delivery's own title>`, so the board and the doorbell say a recovery is a
  recovery. The body itself stays in the forge's shape; nothing in it is marked.
- **Dry run by default.** Without `SWITCHBOARD_RECONCILE_APPLY=1` the pass reads, diffs, logs every item
  it would re-drive, counts it, and writes nothing. This is what makes it safe to ship before #615 has
  provisioned a single token, and it lets an operator read what the pass would do to their repository
  before letting it do anything. Turning writes on logs a warning at startup, like every risky opt-in.
- **Reported per item.** One log line per item (would re-drive, re-drove, failed, refused) and three
  counter families on the webhook label routing decisions already use: `switchboard_reconcile_reads_total{outcome}`
  per webhook per pass (`read|skipped|unreadable` — its steady increase is the pass's heartbeat),
  `switchboard_reconcile_items_total{outcome}` per stranding (`stranded|capped|failed`), and
  `switchboard_reconcile_redriven_total{disposition}` per item intake recorded, by the disposition it
  recorded. The board's received lane is not rung — no card ever appeared for a synthesis — and the
  routing decision is counted as for any persisted event.

## Considered Options

- **Insert the todos the pass decides on directly.** Rejected: it would skip the trust gate, the rules,
  the projection, the dependency hold, the work order and the trace, and make the pass a second intake
  path with its own bugs — exactly what ADR-0052 Decision 2 and SPEC-0003 forbid. The shared `admit` is
  small because the receiver was already doing all of this; the pass adds only the choice of items.
- **Replay the provider's own event feed instead of a listing.** GitHub's events API is not uniform
  across forges (Gitea offers no equivalent JSON feed per repository), returns only the most recent
  few hundred events, and is itself unverified; the recently-updated listing is the one read both
  forges offer, and it answers the question the pass asks — what changed — without pretending to
  know how.
- **Mark the synthesis `verified` because switchboard chose the address.** Rejected, as in ADR-0052: it
  would make the intake trust boundary rest on nobody ever editing a field. The gate reads the stored
  `trusted_actors` against the provider's account of the actor, and an outsider's item is held.
- **An instance-wide pass with one credential.** Rejected: a webhook points at one repository, and
  ADR-0022 scopes every todo to the endpoint that owns it. A pass over one webhook's connection can only
  re-drive that webhook's work; an instance-wide reader could enumerate everything the instance can reach.
- **Diff against todo state.** Rejected: a dropped or quarantined delivery has no work todo, and a
  held one has a held todo; both were seen. The `events` table is the ledger of what intake recorded,
  whatever it then decided, and it is what the diff reads.
- **Trust a partial answer.** Rejected: the first page of a listing is indistinguishable from a
  repository in which nothing older was seen. Every cap is an error, and an error drives nothing.
- **A marker field inside the synthesized body.** Rejected: the body must stay in the forge's shape so
  existing rules, the projection and the Board read it unchanged. Provenance lives on the event
  (`verified`, `verify_detail`), on the admission headers, in the trace and in the title.
- **Writes on by default once a token exists.** Rejected: #615 is not done, and a pass that writes on
  first sight of a credential gives an operator no chance to read what it would do. The dry run is the
  default and the warning logs when it is not.

## Consequences

**Gains.** A delivery that never arrived is recovered within `interval + age gate` instead of being
lost, and the recovery is visible: a log line, three counters, a titled todo and an event that says it
was synthesized. Operators can run the dry run against real repositories before enabling writes, and
the pass reads nothing until a human writes a connection and a token. The receiver lost no code to the
pass — `admit` is the receiver's own path, now shared.

**Costs and limits.** The pass knows an item changed, not how: the synthesized `action` is the item's
state (`opened` or `closed`), so a lost label, edit or comment is re-driven as that transition, and a
rule keyed on the action it expected will not match — the honest answer, since a listing cannot say
more. An item whose event the webhook is not subscribed to at the provider will look stranded every
time it changes, and will be re-driven as `opened`/`closed`; that is a subscription to fix at the
provider, visible as a repeat stranding. A GitHub pull request listed through the issues endpoint is
issue-shaped (no `head`/`base`). Items stranded before the lookback are history and a human's to find.
Each instance runs the pass, so an operator should expect `instances × passes` reads against the
provider's rate limit; the read timeout and the page and item caps bound one pass's cost, and a `429`
from the provider is an unreadable webhook, not a guess.

**Implied requirement changes.** SPEC-0026 REQ-5 and SPEC-0003 gain the sentences ADR-0052 Decision 2
listed — a provider-read synthesis is evaluated by the gate and cannot bypass it — now that code
depends on them; this PR applies the mechanism and records the wording here rather than editing the
specs until this ADR is accepted. The metrics spec gains the three reconcile families by reference;
they are documented in the self-hosting guide. Nothing here grants a source new access: the pass dials
only an address a human stored, under an origin the operator allowed, with a token the operator
provisioned.
