---
title: Operator CLI reference
---

# Operator CLI reference

Every `switchboard` subcommand and flag, as the binary prints it. This page tracks
`switchboard help` — when this page and your binary disagree, your binary is older.

For the OAuth model behind these commands (dynamic client registration, the operator grant, where
credentials live), start with [Operator CLI and API](/guides/operator-cli). This page is the
flag-level reference.

```sh
switchboard help          # the command tree
switchboard endpoint -h   # a resource's verbs
switchboard endpoint vend -h   # one verb's flags
```

Verbs are grouped under the resource they manage: `switchboard <resource> <verb>`. The
pre-grouping spellings (`switchboard vend`, `endpoints`, `agents`) still work for existing scripts
but are no longer advertised.

`switchboard serve` is the same binary running the service — see
[Run your own switchboard](/guides/self-hosting).

## Commands at a glance

| Command | What it does |
|---|---|
| `switchboard serve` | Run the service (the default; configured from the environment). |
| `switchboard login [URL]` | Sign in to a deployment over OAuth (opens your browser). |
| `switchboard status` | Show where you are logged in and whether the credentials are live. |
| `switchboard logout` | Forget the local credentials. |
| `switchboard version` | Print the build version. |
| `switchboard endpoint list` | List the vended endpoints you own. |
| `switchboard endpoint vend NAME` | Register an agent and vend its endpoint in one call. |
| `switchboard endpoint edit SLUG\|ID` | Change an endpoint's default claim lease (`--lease-ttl DUR\|default`). |
| `switchboard endpoint scope widen SLUG\|ID` | Add to an endpoint's scope — a queue, an ingest source type, a verb, a bigger webhook ceiling — without re-vending it. |
| `switchboard endpoint scope add-queue SLUG\|ID QUEUE` | Give an endpoint one more ingest queue. |
| `switchboard endpoint scope history SLUG\|ID` | Print the scope widenings an endpoint has had, newest first. |
| `switchboard endpoint clock-in SLUG\|ID` | Clock an endpoint you own in, with no cap (`--until T`); the agent's own verbs cannot end it. `--clear` removes the override instead. |
| `switchboard endpoint clock-out SLUG\|ID` | Clock an endpoint you own out (`--until T`, or no end); the agent's own verbs cannot end it. `--clear` removes the override instead. |
| `switchboard endpoint presence SLUG\|ID` | Show whether an endpoint is in or out, by what, until when (`--clear` removes the override). |
| `switchboard endpoint shift SLUG\|ID [EXPR]` | Set an endpoint's standing weekly shift, or clear it (`--clear`). |
| `switchboard endpoint revoke SLUG\|ID` | Kill an endpoint; its credential stops working immediately. |
| `switchboard agent list` | List your registered agents. |
| `switchboard todo push ENDPOINT TITLE` | Mint a todo on an endpoint you own and ring its doorbell. |
| `switchboard todo list` | List the endpoint's granted queues (endpoint credential). |
| `switchboard todo next` | Claim the oldest available todo; empty queue prints `{"empty": true}`, exit `3`. |
| `switchboard todo claim ID` | Claim one todo by id (payload hidden unless `--payload`). |
| `switchboard todo get ID` | Read one todo without claiming it (payload hidden unless `--payload`). |
| `switchboard todo heartbeat ID` | Extend this attempt's lease before a slow or irreversible step. |
| `switchboard todo complete ID` | Close a claimed todo as done (`--result` is a JSON object or `@file`). |
| `switchboard todo fail ID` | Fail a claimed todo: retried while attempts remain. |
| `switchboard todo release ID` | Hand a claimed todo back to the queue without a verdict. |
| `switchboard webhook list` | List the webhooks your endpoints own. |
| `switchboard webhook rules get WEBHOOK_ID` | Show a webhook's rules, default, params and grant. |
| `switchboard webhook rules test WEBHOOK_ID` | Dry-run rules against a stored event or a sample payload; saves nothing. |
| `switchboard webhook rules set WEBHOOK_ID` | Replace a webhook's rules from a file (the `get --json` shape). |
| `switchboard webhook route list WEBHOOK_ID` | Show the endpoints a webhook delivers to: its owner and its routes. |
| `switchboard webhook route add WEBHOOK_ID ENDPOINT` | Also deliver a webhook to an endpoint (slug or id). |
| `switchboard webhook route remove WEBHOOK_ID ENDPOINT` | Stop delivering a webhook to an endpoint (slug or id). |

Exit codes, everywhere: `0` success, `1` the deployment or your credentials refused, `2` a usage
mistake (usage printed on stderr), and `3` from `switchboard todo next` when no work was available.

## Worker verbs and the endpoint credential

`todo next|claim|heartbeat|complete|fail|release|list|get` do not use the operator login. They
authenticate with an **endpoint credential** — the `sbk_…` token vend prints — and act as that
endpoint, with exactly its verb scope; the server enforces the same scope as the MCP tools. They
never fall back to operator credentials: with no endpoint credential set they refuse.

Set them once in the worker's environment:

```sh
export SWITCHBOARD_URL=https://switchboard.example/mcp/lane-worker   # the vend response's mcp_url
export SWITCHBOARD_API_KEY=sbk_…                                     # shown once at vend
switchboard todo next --lease-ttl 7200
```

`--url`/`--key`/`--slug` override per call (`--url` may name the deployment base when `--slug`
names the endpoint). All verbs take `--json`; `next` and `claim` print the todo **without** the
payload unless `--payload` is passed, and `next` on an empty queue prints `{"empty": true}` and
exits `3`, so a one-shot can branch without reading a body.

## Session

### `switchboard login [URL]`

Sign in over OAuth; opens your browser.

| Flag | Meaning |
|---|---|
| `--no-browser` | Print the login URL instead of opening a browser (headless boxes, SSH). |

The URL may also come from `$SWITCHBOARD_URL`, or from the saved credentials when logging in
again. `$BROWSER` names the opener when the platform default is wrong, and
`$SWITCHBOARD_CREDENTIALS` relocates the credentials file — one identity per file.

### `switchboard status`

Show where you are logged in and whether the local credentials are live. No flags.

### `switchboard logout`

Forget the local credentials. The grant itself stays valid until it expires or the deployment
revokes it; logging out only removes the tokens from this machine. No flags.

### `switchboard version`

Print the build version. No flags.

## Endpoints

### `switchboard endpoint list`

List the vended endpoints you own. Credentials are never shown: a token is revealed exactly once,
at vend time. The LEASE column is each endpoint's default claim lease, or the server default. The
VERBS column is each endpoint's grant: a verb count, with the webhook-admin verbs called out — `29
(19 webhook-admin)` — so an operator can see at a glance which lanes hold credentials that can rewrite
routing.

| Flag | Meaning |
|---|---|
| `-v` (long `--verbose`) | Print each endpoint's verbs by name instead of counting them. |
| `--json` | Print the raw API response. |

### `switchboard endpoint vend NAME`

Register an agent and vend its scoped MCP endpoint, its queue, and a token-trust ingestion webhook
in one call. The credential is printed **once** — store it now (see
[Store the credential without printing it](/guides/vend-an-endpoint#store-the-credential-without-printing-it)).

With no verb flags the endpoint is granted the eight todo verbs plus its own two default-lease verbs,
and nothing else: that is what a worker lane does, and a leaked or injected lane credential should not
be able to rotate a webhook, rewrite routing or replay an event (ADR-0047). The ingestion webhook the
call mints still feeds the queue whatever the grant is.

| Flag | Meaning |
|---|---|
| `--queue` (short `-q`) | The queue the endpoint drains and the webhook feeds. Default `inbox`. |
| `--verbs` | The verbs to grant: verb names and/or the presets `todo` (the eight todo verbs), `webhook-admin` (webhook lifecycle, routing, rules, trusted actors, event history) and `all` (every default-grantable verb). Comma-separated, case-insensitive. A name that is neither a verb nor a preset is refused before anything is minted. Notify-hook verbs belong to no preset: name them. Default: the todo verbs plus `get_default_lease`, `set_default_lease`. |
| `--allow-webhook-admin` | Add the `webhook-admin` preset to the grant. The explicit opt-in for a lane that administers its own webhooks; the reveal then prints how many verbs are administration. |
| `--lease-ttl` | The endpoint's default claim lease: a duration (`45m`, `1h`) or whole seconds, 60 to 86400. What a claim or heartbeat without `lease_ttl_seconds` gets. Default: the server's 300 seconds. |
| `--json` | Print the raw API response. |

### `switchboard endpoint edit SLUG|ID`

Change an endpoint's default claim lease without re-vending it. New claims and heartbeats that pass
no `lease_ttl_seconds` get it; leases already granted keep their expiry. Names by the slug
`endpoint list` prints, or by the id.

| Flag | Meaning |
|---|---|
| `--lease-ttl` | Required. A duration (`45m`, `1h`) or whole seconds, 60 to 86400; `default` resets it to the server default. The deployment refuses a value out of range. |
| `--json` | Print the raw API response. |

### `switchboard endpoint scope widen SLUG|ID`

Add to an endpoint's scope without re-vending it (ADR-0049). Use it when a lane that already works needs
one more ingest queue, one more source type, one more verb, or room for more webhooks: re-vending would
mint a new endpoint with a new ingest URL and signing secret, and the producer's hook configuration would
have to be edited to match, for a change that breaks nothing.

The call shows you the diff first and asks. What it prints is the old value and the new value of every
field it would move; nothing is written until you answer `y`, pass `--yes`, or the API call itself passes
`confirm: true`. Naming a value the endpoint already has is fine — it succeeds, changes nothing, and
writes nothing to the audit trail.

This command can only **add**. A removal has no spelling here on purpose: dropping a queue or a verb can
break a route that works today, so that stays a revoke and a re-vend. A `--webhook-max` lower than the
endpoint's current ceiling is refused rather than clamped. An endpoint's `scope_queues` — the queues it
may *claim* — are not reachable from here either: that changes which work the lane can take.

| Flag | Meaning |
|---|---|
| `--add-queue` | Queue names to add to the endpoint's allowed ingest `webhook_queues`. Comma-separated. The routing grant is a union computed on read, so the next delivery on the new queue is honored without a restart. |
| `--add-source-type` | Ingest source types to add (`github`, …), validated against the server's set. |
| `--add-verb` | MCP verbs to add, resolved by the same resolver `endpoint vend --verbs` uses, so a widen cannot name a verb the vend path would refuse. |
| `--webhook-max` | A webhook ceiling **above** the endpoint's current one. A decrease is refused. |
| `--yes` | Apply without asking, after showing the change (for scripts). |
| `--json` | Print the raw API response — the preview, and then the applied result. |

The endpoint's credential is never touched: the token revealed at vend keeps working, which is the whole
point of widening instead of re-vending.

### `switchboard endpoint scope add-queue SLUG|ID QUEUE`

The one-flag form of the command above, for the case that prompted it: a delivery arrives on a queue the
endpoint is not granted, and the fix is to grant it. Same preview, same prompt, `--yes` and `--json`
work the same way.

### `switchboard endpoint scope history SLUG|ID`

Print what was added to an endpoint after it was vended, newest first: the field, the value it replaced,
the value it became, and when. A widen that changed nothing is not recorded, so this reads as a list of
changes rather than a list of calls — and an endpoint with no rows here still has exactly the scope it
was vended with.

| Flag | Meaning |
|---|---|
| `--json` | Print the raw API response. |

### `switchboard endpoint revoke SLUG|ID`

Kill an endpoint: its stored credential stops authenticating immediately and any live MCP session
on it is torn down. This cannot be undone — vend a new endpoint instead. Names by the slug
`endpoint list` prints, or by the id.

| Flag | Meaning |
|---|---|
| `-y` | Skip the confirmation prompt. |
| `--json` | Print the raw API response. |

### `switchboard endpoint clock-in SLUG|ID`, `switchboard endpoint clock-out SLUG|ID`

Clock an endpoint you own in or out without touching its agent. An override set here has **no
duration cap**, unlike the agent's `clock_in`, and the agent's own `clock_in` or `clock_out`
cannot end it: you end it, by running the other verb, with `--clear` on any of `clock-in`,
`clock-out` or `presence`, or by letting `--until` pass. With a shift set, the override still ends at the shift's next boundary.
An endpoint that is out is not rung: its todos wait, and it can still pull them.

| Flag | Meaning |
|---|---|
| `--until T` | When the override ends: an RFC 3339 time, or a duration from now such as `90m` or `2h`. Omitted means no end. |
| `--clear` | Remove any override on the endpoint instead of setting one, whoever set it: the shift or the default decides again. Cannot be combined with `--until`. |
| `--json` | Print the raw API response. |

### `switchboard endpoint presence SLUG|ID`

Show whether an endpoint you own is `in` or `out`, what decided it (`shift`, `agent`, `operator`
or `default`), when that next changes, its shift and the zone that shift is read in, and how many
todos are waiting for a doorbell.

| Flag | Meaning |
|---|---|
| `--clear` | Remove any override on the endpoint, the agent's included: the shift or the default decides again. |
| `--json` | Print the raw API response. |

### `switchboard endpoint shift SLUG|ID [EXPR]`

Set the standing weekly shift of an endpoint you own, or clear it. While the shift puts the
endpoint out it is not rung, and it is back in at the shift's start. No re-vend: the credential
and the scope are unchanged. Write the expression as
`TZ=America/Los_Angeles Mon-Fri 09:00-13:00` — **a shift with no `TZ=` prefix is read in UTC**,
not in your zone or the server's.

| Flag | Meaning |
|---|---|
| `--clear` | Clear the shift instead of setting one. |
| `--json` | Print the raw API response. |

## Agents

### `switchboard agent list`

List your registered agents.

| Flag | Meaning |
|---|---|
| `--json` | Print the raw API response. |

## Todos

### `switchboard todo push ENDPOINT TITLE`

Hand a todo to an endpoint you own and ring its doorbell, the way a verified delivery does. Name
the endpoint by the slug `endpoint list` prints, or by its id. `TITLE` is the doorbell's one line;
put the detail in `--payload`.

| Flag | Meaning |
|---|---|
| `--queue` (short `-q`) | The queue to put it on. Needed unless the endpoint drains exactly one; must be one of its vended queues. |
| `--payload` | JSON handed to the agent with the todo: inline, `@file`, or `@-` for stdin. |
| `--kind` | The todo's kind, as `list_todos` reports it. Default: operator. |
| `--key` | Idempotency key: the same key on the same endpoint returns the existing todo. |
| `--json` | Print the raw API response. |

## Webhooks

### `switchboard webhook list`

List the webhooks your endpoints own, with their routing-rule counts. Ingest URLs and signing
secrets are never shown: they are revealed once, at create or rotate.

| Flag | Meaning |
|---|---|
| `--json` | Print the raw API response. |

### `switchboard webhook rules get WEBHOOK_ID`

Show a webhook's routing rules in evaluation order (first match wins), its default action, its
params, and the grant: the queues and endpoints its rules may name.

| Flag | Meaning |
|---|---|
| `--json` | Print the raw API response — a document `webhook rules set --file` accepts as it stands. |

### `switchboard webhook rules test WEBHOOK_ID`

Dry-run routing: evaluate candidate rules (`--file`), or the saved ones, against one of the
webhook's stored deliveries (`--event`) or a sample payload (`--payload`), and print where it
would go and why. Saves nothing. A `FAULTED (blocking)` result means that delivery would be
recorded and routed nowhere. Exactly one of `--event` or `--payload`.

| Flag | Meaning |
|---|---|
| `--event` | Route this stored delivery of the webhook (its event id). |
| `--payload` | Route this sample body instead: a path, `@path`, or `-` for stdin. |
| `--header` | A sample request header for `--payload`, `Name: value` (repeatable; e.g. `X-GitHub-Event: issues`). |
| `--file` (short `-f`) | Candidate rules document (the `rules get --json` shape): a path, `@path`, or `-` for stdin. Omit to test the saved rules. |
| `--envelope` | Also print the envelope the rules evaluated. |
| `--json` | Print the raw API response. |

### `switchboard webhook rules set WEBHOOK_ID`

Replace a webhook's whole routing configuration from a file:
`{"rules": [...], "default_action": {...}, "params": {...}}` — the shape
`webhook rules get --json` prints. The save is validated, dry-run against the webhook's 50 latest
deliveries, and refused (keeping the current rules) if anything fails. A file without a `params`
key **keeps** the stored params; `"params": null` clears them.

| Flag | Meaning |
|---|---|
| `--file` (short `-f`) | The rules document: a path, `@path`, or `-` for stdin. Required. |
| `--json` | Print the raw API response. |

For the safe way to run this loop end to end — backup, dry-run, apply, verify, roll back — see
[Change webhook routing safely](/guides/webhook-routing-safely). Rule syntax is
[routing rules](/guides/routing-rules); tested rule recipes are in the
[routing cookbook](/guides/routing-cookbook).

### `switchboard webhook route list WEBHOOK_ID`

Show every endpoint a webhook delivers to: its owning endpoint, which is always a target, then its
routes in grant order (the order an `exclusive` rule picks from), with the slug of each endpoint
of yours. These are the endpoints a rule's `endpoints` may name.

| Flag | Meaning |
|---|---|
| `--json` | Print the raw API response (`list_webhook_routes`' shape: routes newest grant first). |

### `switchboard webhook route add WEBHOOK_ID ENDPOINT`

Make `ENDPOINT` one of the webhook's delivery targets, beside its owning endpoint, so the webhook's
rules may name it. `ENDPOINT` is one of your endpoints, by the slug `endpoint list` prints or by
id, or another human's endpoint by id, when an approved friend request lets you deliver to them.
Every refused target (unknown, revoked, or not yours to reach) is the same `forbidden`. Adding a
route that exists changes nothing. You do not need the owning endpoint's credential: any webhook of
any of your endpoints is yours to route, but one whose endpoint is revoked takes no new route
(`409`).

| Flag | Meaning |
|---|---|
| `--json` | Print the raw API response. |

### `switchboard webhook route remove WEBHOOK_ID ENDPOINT`

Stop delivering the webhook to `ENDPOINT` (slug or id). Removing a route that is not there
succeeds, and the owning endpoint always stays a target. A rule that still names the endpoint takes
the default action until you change it. Works on a revoked endpoint's webhook too.

| Flag | Meaning |
|---|---|
| `--json` | Print the raw API response. |
