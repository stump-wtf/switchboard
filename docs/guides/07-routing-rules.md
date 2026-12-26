---
title: Route events with jq rules
---

# Route events with jq rules

Every delivery to a webhook used to become a todo on that webhook's target queue — verbatim,
unfiltered. That stops working once producers are noisy: cairn announces **every** paste, a Gitea
org hook announces every CI run. **Routing rules** let the webhook's owner decide, per delivery,
*where* the todo lands — or whether there is a todo at all.

A rule is a jq filter plus an action. Rules run in order and **the first match wins**; anything
unmatched takes the webhook's **default action**. With no rules and no default, a webhook behaves
exactly as it always did.

```
verify → idempotency key → resolve targets → TRUST GATE → ROUTE (rules → default) → todo(s) | drop
```

## Trusted actors: who may start work

On `github`, `gitea` and `cairn` webhooks, a **trust gate** runs before any rule. It checks the
delivery's actor against the webhook's `trusted_actors`, which Switchboard parses in Go from the
**verified** body. A delivery from anyone not on the list never reaches your rules: it is recorded
and held in the owner's **quarantine** (below). Trust
lives on the webhook, not in the rules, so a rule edit can never remove it.

| Source | `trusted_actors` | Compared |
|---|---|---|
| `github`, `gitea` | `{"logins": ["…"], "match": "sender" \| "author" \| "both"}` (default `sender`) | case-insensitively |
| `cairn` | `{"actor_ids": ["…"]}`, the signed `actor_id` (`on_behalf_of` never counts) | exactly |
| any of them | `{"allow_all": true}`, which trusts every verified sender | — |

- **sender** is whoever triggered the event (`sender.login`). **author** is whoever wrote the thing
  it is about: the comment, review, pull request, issue or discussion author. A Gitea review
  payload names no reviewer, so a Gitea review's author is its sender. With
  `match: "sender"`, a maintainer who labels an outsider's issue moves it on, while
  `.actor.author_trusted` stays `false` so your rules and workers still know the text is an
  outsider's.
- **`author_trusted` covers the whole thread.** A comment or review delivery also carries its issue
  or pull request, so `author_trusted` is `true` only when the comment's author *and* the thread's
  author are both trusted. A maintainer's comment on an outsider's issue has
  `.actor.author = "<maintainer>"` and `author_trusted = false`. Under `match: "author"` or
  `"both"`, such a delivery is held. Promote outside threads with `match: "sender"` instead.
- Logins compare with an ASCII-only case fold, and keys are read exactly as `.payload` reads them.
- **A new webhook trusts no one.** `create_webhook` without `trusted_actors` stores an empty list
  and says so in its result. Set the list with `set_trusted_actors`, and reset it with
  `clear_trusted_actors`. `set_trusted_actors` requires the argument; omitting it never clears.
- **`allow_all` is an explicit opt-in**, flagged by `list_webhooks` (`allow_all: true`). It is
  exclusive with the other fields.
- `generic`, `stripe` and `slack` webhooks refuse `trusted_actors`. A `generic` body is unsigned,
  so anyone holding the URL could claim to be anyone.

The cookbook's
[Outside intake from the public GitHub mirrors](/guides/routing-cookbook#outside-intake-from-the-public-github-mirrors)
puts all of this together for a repository anyone can file issues on: outsiders wait in quarantine,
and a maintainer's label promotes their report into a lane.

> **Upgrading:** every `github`, `gitea` and `cairn` webhook that existed before the trust gate was
> migrated to `{"allow_all": true}`, so it routes exactly as before. Replace it with a list:
> `set_trusted_actors {"webhook_id": "…", "trusted_actors": {"logins": ["you"], "match": "sender"}}`.
>
> Endpoints vended before the trust gate do **not** hold `set_trusted_actors` or
> `clear_trusted_actors`: endpoint scope never widens ([SPEC-0007](/specs/identity/spec)), and the
> upgrade does not grant new verbs to existing endpoints. Re-vend the endpoint with the webhook
> verbs (see [older endpoints](#before-you-start-older-endpoints)), or delete the webhook and create
> it again with `create_webhook {"trusted_actors": …}` (which mints a new ingest URL and secret for
> the producer). An older endpoint that creates a webhook
> without a list is told the same thing in `create_webhook`'s warning.

## Actions

| Action | Effect |
|---|---|
| `{"queue": "forge"}` | Create the todo in `forge` on **every** delivery target (owner + routes). |
| `{"queue": "handoff", "endpoints": ["<id>"]}` | Create it only on those targets — a subset of the webhook's existing delivery targets. |
| `{"drop": true}` | Record the event (visible in history, dedup slot spent) but create no todo and ring no doorbell. |
| `{"quarantine": true}` | Hold the delivery in the webhook owner's quarantine for a human (or classifier) to release or discard. No agent is handed it. |
| `{"queue": "lane-s", "exclusive": true}` | Create it on exactly **one** target: the first (owner first, then routes by grant time) whose endpoint scope includes the queue. |
| `{"queue": "lane-s", "once": true}` | At most once per subject (issue or cairn artifact) per queue: later deliveries about it are recorded with `"once": "repeat"` and answer `{"repeat": true}`. |
| `{"queue": "lane-s", "work_order": true}` | Attach a switchboard-authored, semi-trusted `work_order` (lane, verified provenance, authorizing rule, subject, authority) to each todo. |
| `{"queue": "lane-x", "payload_fields": ["issue.number", "repository.full_name"]}` | Create the todo as usual, but store only the named paths of the delivery body, so a 40 KB `push` or `pull_request` body costs the worker what it actually reads. Needs `queue`; the event keeps the full body. |

The last three combine, and are only valid with `queue`. They are what handoff lanes use — see
[guide 08](08-handoff-lanes.md).

`payload_fields` is a selector list, not jq: dot-separated keys with `[]` to walk a field's array
(`commits[].id`), at most 24 paths. A `[]` always follows a field name (`commits[][]` is refused),
and a selector does not descend into an element that is itself an array — nested arrays are outside
its reach. A walk keeps one slot per element, so `commits[].id` and `commits[].message` merge into one
array of `{id, message}` objects; an element missing the path stays as `{}` (or `null` if it isn't an
object), and an empty array stays `[]`. It is validated when you save the rule, and applied where the
todo is minted. If it matches nothing, resolves to something that isn't an object, or would grow the
payload past 256 KiB, the todo is stored **whole** and the trace carries `projection_cause` — a
mistyped path costs a worker context, never data. The same argument is accepted by `claim`,
`claim_next`, `get_todo` and `list_todos` (and `switchboard todo … --fields`) to project one response
without touching what is stored; omitting it everywhere is the escape hatch
([ADR-0062](/adrs/ADR-0062-payload-projection-is-a-field-selector.md)).

A rule can only **narrow** where a delivery lands, never widen it. The queue must be the webhook's
target queue or one of its owner's allowed webhook queues; every `endpoints` entry must already be a
delivery target — add it first, which carries its own ownership and friendship checks. Over MCP that
is `add_webhook_route` from the webhook's owning endpoint; as the human who owns the webhook it is
`switchboard webhook route add WEBHOOK_ID ENDPOINT` (or `PUT /api/v1/webhooks/{id}/routes/{endpoint_id}`),
which needs no endpoint credential. `webhook rules get` lists the current targets under
`grant.endpoints`. Both are re-checked on every delivery: if a route is revoked or the queue ceiling
shrinks after you saved a rule, a matching delivery takes the default instead (and the trace says
`rule_not_granted`).

A dropped delivery **stays dropped**: if the producer redelivers it after you changed the rules, it
is not re-processed into work. A held delivery likewise collapses onto its quarantine item.

## Quarantine

Three things hold a delivery instead of routing it: the trust gate finds its actor untrusted
(`untrusted_actor`), a rule faults (`rule_fault`), or a rule's action is `{"quarantine": true}`
(`rule_action`). A held delivery becomes exactly **one** todo on the webhook's **owner** endpoint,
whatever the fan-out, on the reserved queue `quarantine`, with the reason and its detail (the actor
verdict, or the fault):

- **No agent is handed it.** `list_todos`, `claim`, `claim_next` and every other agent verb act as
  if it did not exist. No doorbell rings, no wakeup fires, and no notify hook sends. The store
  enforces this for every read and lifecycle path.
- **It leaves only three ways.** A **release** routes it again through the webhook's current rules.
  The trust gate counts as satisfied, `.actor` keeps the original verdict, and `.release` is set.
  The todo keeps its id, and extra fan-out targets get their own. A release may instead name a
  queue within the webhook's allowed queues, which skips the rules. If the rules send it back to
  quarantine, fault, or drop it, the release is refused and the item stays held. A **discard**
  completes it with the reason. Otherwise it **expires** after 30 days (or sooner under the
  operator's retention bound). Each outcome is recorded on the todo with who, when and what.
- **Its owner sees it, read-only.** The Board lists it under the `quarantine` queue with no
  Claim, Complete or Retry control, and does not count it as awaiting a claim. Release and discard
  happen in the Quarantine view. Retention keeps the delivery's event while the item is held, so
  the item stays releasable.
- **The event keeps its intake outcome.** A released `rule_fault` delivery still lists as
  `disposition: "faulted"`: the disposition records what intake did, and the todo's
  `released_by` and `released_at` record the release.
- **`quarantine` is reserved.** It is refused as a webhook target queue, an endpoint scope or
  ceiling queue, and a rule's `queue`.

`list_webhooks` shows each webhook's open quarantine count.

### The Quarantine view

In the web UI, **Quarantine** in the left rail lists the held items on every one of your endpoints,
newest first, with a badge counting them. Each item shows its reason and detail (the sender and
author with their trust flags, the rule fault, or the rule that held it), the source, kind and
receiving webhook, and the title. Its payload is collapsed, and when you expand it, it is shown as
plain text: HTML, scripts and Markdown in it are never rendered. Three actions:

- **release** routes it through the webhook's rules, or straight to the queue you name (it must be
  the webhook's target queue or one of the endpoint's allowed webhook queues).
- **trust _name_ · release** adds the delivery's actor to the webhook's `trusted_actors`, then
  releases it through the rules. Which name it adds follows the list's `match`: the sender
  (`sender`, the default), the author (`author`), or both (`both`); on a Cairn webhook, the signed
  `actor_id`. The button names exactly who it adds. It is offered only for `untrusted_actor` items
  where that match mode names someone the list does not already trust, and refused for rule faults.
  Under `match: "author"`, a trusted maintainer's comment on an outsider's issue is held because the
  issue's author is untrusted; the maintainer is already on the list, so no trust button is shown.
  Release or discard it instead.

  The trust list is saved before the release runs. If the release then fails, the notice says the
  actor **was trusted** and the item stays listed: release it again, name a queue, or discard it.
- **discard** completes it with the reason you give (up to 500 characters).

A release that the rules send back to quarantine, fault on, or drop, or one that loses a race with
another release or discard, is shown as a **conflict**, and the item stays listed. Each webhook row
on its endpoint card shows the webhook's open quarantine count, its faulted deliveries over the
last 24 hours, and a warning when it trusts every sender (`allow_all`). You see only your own
endpoints' items; another person's item ids answer not found.

## What a rule sees

Rules evaluate against one JSON document, the **routing envelope**. Top-level fields are decided by
switchboard, so a producer cannot forge them; everything the producer sent lives under `.payload`
and `.headers`.

| Path | Value |
|---|---|
| `.source` | the webhook's source type: `github`, `gitea`, `cairn`, `generic`, … |
| `.kind` | event kind — cairn's signed body `kind`, else `X-GitHub-Event` / `X-Gitea-Event` / `X-Cairn-Event`, else `null` |
| `.webhook_id` | the receiving webhook |
| `.trust_mode` | `signed` or `token` |
| `.verified` | `true` only when the signature verified |
| `.content_type` | the request `Content-Type`, or `null` |
| `.size` | payload size in bytes |
| `.headers` | sanitized request headers, **lower-cased** names (secrets read `«redacted»`) |
| `.payload` | the body parsed as JSON, or `null` when it is not JSON |
| `.artifact` | cairn only (`null` otherwise): `event_id`, `kind`, `created_at`, `id`, `handle` (`mcp://cairn/<id>`), `url`, `title`, `share_type`, `channel`, `model`, `actor_id` (authenticated), `on_behalf_of` (client-reported `name/version`), `expires_at`, `tags` (cairn's string list), `metadata` (`null`: cairn sends none), `assignee` (assigned user's display handle, `null` until cairn sends it), `assignment` (`{previous}` on an `artifact.assigned` event, `null` otherwise) |
| `.issue` | Gitea/GitHub `issues` events only (`null` otherwise, pull requests included): `provider`, `action`, `event_type`, `repo`, `number`, `title`, `url`, `state`, `author`, `sender`, `labels` (names), `label` (GitHub's changed label), `body_size`, `label_event`, `key` |
| `.actor` | `{sender, author, sender_trusted, author_trusted, trusted}`: who acted, parsed from the verified body, and the trust gate's verdict. Names are `null` when the body has none (a push has no author). Every flag is `null` on sources with no trust gate (`generic`, `stripe`, `slack`), and the two per-actor flags are `null` under `allow_all`. A payload's own `actor` key stays under `.payload` and cannot reach `.actor`. |
| `.release` | `{by, at}` on a delivery released from quarantine (`by` is `human:<id>` or `classifier:<slug>`), `null` otherwise. Rules can treat a classifier's release more cautiously than a human's. |

`.issue` reads the same on both forges: Gitea's label change (`issue_label`, action `label_updated`)
and GitHub's (`labeled`) both set `.issue.label_event`, with the current labels in `.issue.labels`.

`.artifact.assignee` is the one cairn field a rule can re-route on after the fact: tags are fixed
when the artifact is shared, an assignee is not. On `artifact.assigned` the prior assignee is
`.artifact.assignment.previous` (`null` on a first assignment). Both are display handles and grant no
trust; while cairn sends neither field they are `null`, so an assignee rule simply does not match.

A rule never sees an untrusted delivery (the gate holds it first), so `.actor.trusted` is `true`
whenever a rule runs on a gated source. The per-actor flags are what rules use:
`.actor.author_trusted == false` picks out work a trusted maintainer moved on an outsider's behalf,
including a maintainer's comment or review on an outsider's thread.
Work orders carry the same verdict as `author_trusted`.

The first output of your filter decides the match with jq truthiness: anything except `false` and
`null` matches; a filter that outputs nothing does not.

Rules can also read **`$params`**, an object you save alongside the rules (`set_webhook_rules`'s
`params`, up to 16 KiB). Keep allowlists there instead of splicing names into every expression:
`.issue.author as $a | any($params.trusted_humans[]; . == $a)`. Only the webhook owner's verbs
change params — a delivery cannot. `set_webhook_rules` replaces params when you send them; omitting
`params` keeps the saved ones, and only an explicit `"params": {}` clears them. Every rules verb
echoes the params in force.

Rules are sandboxed. `env`/`$ENV`, `input`/`inputs`, `input_filename`, `debug`, `stderr`, `halt`,
`halt_error`, `now`, `localtime`, `strflocaltime`, and `import`/`include` are refused at save time.
Each rule gets 50 ms and a delivery's whole rule list 250 ms; evaluation runs in a separate,
memory-capped process. Limits: 32 rules, 4096-byte expressions.

**Routing fails closed.** A rule that errors, times out, runs out of budget, or no longer compiles
**stops evaluation**. No later rule runs, and the default does not apply. The delivery is recorded
with `disposition: "faulted"` and its trace, and is held in the owner's quarantine as `rule_fault`
(see Quarantine). A redelivery collapses onto that held item. Every faulted delivery increments
`switchboard_routing_faults_total{cause}` and logs one warning. Find them with
`list_webhook_events {"disposition": "faulted"}`. If the evaluator itself cannot run (the sandbox
failed to start, is saturated, or died), a webhook with rules answers `503 routing unavailable`,
persists nothing, and lets the producer retry. A webhook with no rules is unaffected.

To catch faults before they reach live traffic, `set_webhook_rules`, `add_webhook_rule`,
`update_webhook_rule` and `move_webhook_rule` dry-run the resulting rules against the webhook's 50
most recent deliveries that its trust gate passes today. If any rule faults on any of them, the save
is refused, naming the rule, the event ids and the cause. Deliveries the gate would hold are
skipped, since your rules never run on them: an outsider cannot block your saves with a payload
built to fault. The scan reads at most the newest 500 deliveries to find those 50. If more than 500
held deliveries have arrived since your last trusted one, fewer than 50 are checked, possibly none.
The save still goes through, so a flood cannot block your edits. Every save's result carries
`dry_run: {checked, skipped_held, warning}`, and `warning` is set when the bound cut the check
short. When you see it, run `test_webhook_rules` against a known trusted `event_id` before you rely
on the rules. `test_webhook_rules` on a
held delivery (`held: true`) reports the gate's decision, as live traffic records it, and puts
what your rules would do in `rules_would`. `params` values must be a string, a number, a boolean, or a list of
all strings or all numbers (`invalid_params` otherwise).

## The tools

All seven are webhook self-management verbs on your vended endpoint, gated by scope and by owning
the webhook: only the endpoint that owns a webhook may manage its rules. Your other endpoints get
`not_found`, exactly as for a webhook that does not exist.

| Tool | Does |
|---|---|
| `list_webhook_rules` | the rules in order, the default, and the queues/endpoints actions may reach (`grant`) |
| `set_webhook_rules` | replace the whole list (and default) atomically; `params` only when sent |
| `add_webhook_rule` | insert one rule at a `position` (default: last) |
| `update_webhook_rule` | change a rule's name, expression, or action |
| `move_webhook_rule` | reorder — order is precedence |
| `remove_webhook_rule` | delete a rule (idempotent) |
| `test_webhook_rules` | dry-run: route a sample `payload` or one of this webhook's stored `event_id`s, with the saved or candidate rules — saves nothing |

A save that fails — a typo, a forbidden function, a queue or endpoint the webhook cannot reach —
names the offending rule and leaves the previous rules in force.

The human who owns the endpoint can do the same from the CLI or the API, whatever the endpoint's
scope: `switchboard webhook rules get|test|set` over `/api/v1/webhooks/{id}/rules`, running the same
validation, dry run and save as the tools above. See
[Managing webhook routing rules](06-operator-cli.md#managing-webhook-routing-rules). One difference:
there, a replace without `params` keeps the stored params, where `set_webhook_rules` currently
clears them.

## Authoring loop

1. `list_webhook_rules` to see the `grant`.
2. Pull a real delivery id from `list_webhook_events` (the history now shows each event's
   `webhook_id` and `routing`).
3. `test_webhook_rules` with that `event_id` and your **candidate** `rules`. The result carries the
   `decision`, the `trace`, and the `envelope` the rules saw — write paths against that, not
   against a guess. Candidates are validated exactly like a save, so a dry-run that passes is a
   save that will pass.
4. `set_webhook_rules` with the list you tested.

Every todo a routed delivery creates carries the same trace in its `routing` field:

```json
{"stage": "rule", "rule_index": 7, "rule_id": "cairn-lane-m", "rule_name": "handoff pinned to lane:m",
 "action": {"queue": "lane-m", "exclusive": true, "once": true, "work_order": true}}
```

or, for the default, `{"stage": "default", "cause": "no_match_default", "action": {…}}`, with any
rule `faults` listed alongside.

## Worked example: cairn agent handoff

Cairn announces every artifact over one outbound webhook list, signed with **one** secret. Switchboard
mints a secret per signed webhook, so the shape that works is **one** cairn webhook with routes to
every lane pool, and rules that pick the pool. A handoff is an artifact tagged `handoff`, with
`lane:s|m|l|vision|auto` and `size:s|m|l|xl` choosing where it goes.

1. On the router endpoint, `create_webhook` with `source_type: "cairn"`. It is `signed`: keep the
   revealed `signing_secret` for cairn's `CAIRN_OUTBOUND_WEBHOOK_SECRET`, and the `ingest_url` for
   `CAIRN_OUTBOUND_WEBHOOK_URLS`.
2. Route that webhook to each lane pool endpoint: `add_webhook_route` from the router endpoint, or
   `switchboard webhook route add WEBHOOK_ID LANE_ENDPOINT` as its human.
3. `set_webhook_rules` — in full, that is the [fleet pack](https://github.com/stump-wtf/switchboard/blob/main/docs/routing/rule-packs/README.md); its cairn
   half looks like this:

```json
{
  "webhook_id": "<cairn webhook id>",
  "params": {"require_verified": true, "cairn_actors": ["joestump-agent"]},
  "rules": [
    {"id": "cairn-not-handoff", "expr": ".source == \"cairn\" and (any((.artifact.tags // [])[]; . == \"handoff\") | not)",
     "action": {"drop": true}},
    {"id": "cairn-untrusted-actor",
     "expr": ".source == \"cairn\" and ((.artifact.actor_id // \"\") as $a | any(($params.cairn_actors // [])[]; . == $a) | not)",
     "action": {"drop": true}},
    {"id": "cairn-lane-m", "expr": ".source == \"cairn\" and any((.artifact.tags // [])[]; . == \"lane:m\")",
     "action": {"queue": "lane-m", "exclusive": true, "once": true, "work_order": true}},
    {"id": "cairn-triage", "expr": ".source == \"cairn\"",
     "action": {"queue": "triage", "exclusive": true, "once": true, "work_order": true}}
  ],
  "default_action": {"drop": true}
}
```

An artifact by `joestump-agent` tagged `["handoff", "lane:m"]` becomes one todo, on the `lane-m`
pool only. The same tags from any other actor are recorded and dropped: tags choose a lane, they
never grant trust.

Cairn sends `data.tags` on `artifact.created` for artifacts created with tags. A Cairn that predates
tags, or an artifact created without them, leaves `.artifact.tags` `null`, and nothing routes as a
handoff. Allowlist `.artifact.actor_id`, which cairn derives from the
authenticated caller. Never allowlist `.artifact.on_behalf_of`: it is the MCP client's self-reported
`name/version` (e.g. `claude-code/2.1.0`), display text that any client can set.

Cairn deliveries verify strictly: the `X-Cairn-Signature` HMAC over the body, a signed `event_id`
(the dedup key — a replay collapses onto the original) and a signed `created_at` inside the
five-minute replay window. A tampered body, a stale replay, or an `X-Cairn-Event-Id` header that
disagrees with the body is a 401 and nothing is stored.

## Before you start: older endpoints

Endpoints vended before routing shipped were granted the verb list of their day: they lack the seven
rule verbs in their scope and `cairn` in their allowed source types. Endpoint scope is immutable
([SPEC-0007](/specs/identity/spec)) and there is no verb that widens it, so the endpoint itself can
never manage its webhook's rules over MCP. Its human can: `switchboard webhook rules set` (guide 06)
edits the rules of any webhook your endpoints own, validated and dry-run exactly like the MCP verb.
Re-vend only when the agent itself must manage its rules, or needs a source type its ceiling lacks.

> Deeper detail: [ADR-0024 — Event routing](/decisions/ADR-0024-event-routing-deterministic-and-llm),
> [ADR-0025 — Handoff work orders and difficulty lanes](/decisions/ADR-0025-handoff-work-orders-and-difficulty-lanes),
> the [event-routing spec](/specs/event-routing/spec), and [guide 08](08-handoff-lanes.md) for the
> lanes runbook.
