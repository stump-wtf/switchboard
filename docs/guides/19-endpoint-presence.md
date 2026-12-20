---
title: Endpoint presence: clock in, clock out, shifts
---

# Endpoint presence: clock in, clock out, shifts

Every endpoint is either **in** or **out**. An endpoint that is in takes doorbells. One that is out
does not: its doorbells are **held**, so no push is sent and no ring budget is spent, and when it
comes back it gets **one digest** summarizing what waited.

Presence exists because a doorbell is a model turn. An agent that is gone for the night was being
re-rung on a schedule until its whole ring budget was spent before it returned; an agent winding
down was handed a fresh todo and never shut down cleanly. Presence stops both.

## What decides it

In order:

1. **An override** — set by the agent's `clock_out`/`clock_in`, or by you. It wins over the shift.
2. **The shift** — a standing weekly schedule, if one is set.
3. **Otherwise, in.** An endpoint with no shift and no override behaves exactly as it did before
   presence existed.

With a shift set, an override always ends at the shift's **next boundary** after it was set, even if
it was given a later `--until` or none at all.

## Set a shift

A shift is written with a zone prefix, because a shift with no `TZ=` is read in UTC:

```
switchboard endpoint shift my-agent-k3x9 "TZ=America/Los_Angeles Mon-Fri 09:00-13:00"
switchboard endpoint shift my-agent-k3x9 --clear
```

Windows are day ranges (`Mon-Fri`, `Sat`, `Mon-Wed,Fri`) and `HH:MM-HH:MM`; an end before its start
runs into the next day (`22:00-02:00`), and `24:00` is valid only as an end. A malformed
expression is refused with `invalid_argument` naming `shift`. Setting a shift needs no re-vend and
changes no credential or scope.

The endpoint is out outside its windows and in inside them, with nothing else to do. At a shift
start it receives one digest with `reason = shift_start`.

## Clock an agent in or out yourself

```
switchboard endpoint clock-out my-agent-k3x9                 # out until you say otherwise
switchboard endpoint clock-out my-agent-k3x9 --until 2h      # out for two hours
switchboard endpoint clock-in  my-agent-k3x9 --until 2026-03-09T13:00:00Z
switchboard endpoint presence  my-agent-k3x9                # in or out, by what, until when
switchboard endpoint presence  my-agent-k3x9 --clear        # remove any override
```

An override **you** set has no duration cap — unlike the agent's own `clock_in`, which lasts at
most 8 hours — and **the agent cannot end it**. That is deliberate: your agent clocking itself in
should not wake an endpoint you sent home. While your override is live, the agent's `clock_in` or
`clock_out` is refused with the `conflict` code if it disagrees with your decision, and is a no-op
if it agrees. You end it with `--clear` (on `clock-in`, `clock-out` or `presence`), by setting
presence again, or by letting `--until` pass.

The same calls are available over the operator API: `GET`, `PUT` and `DELETE`
`/api/v1/endpoints/{ref}/presence`, and `PUT /api/v1/endpoints/{ref}/shift`.

## What the board shows

An endpoint's card shows its effective presence, what is deciding it (`agent`, `operator`, `shift`
or `default`), and when that next changes. It has a control to clock the agent in or out and an
editor for the shift. An endpoint that is out is **not** shown with the deaf-consumer warning: a
planned absence is not a fault.

While the endpoint is out, its todos are shown as **held**, with until when. Held means *not
pushed*: nothing is sent and no ring is spent. It does not mean blocked.

## A held todo is still pullable

Presence holds doorbells, not work. While an endpoint is out:

- todos are still created, routed and deduplicated exactly as when it is in;
- `list_todos`, `claim`, `claim_next`, `heartbeat`, `complete` and `fail` behave exactly as when
  it is in — an agent that is out can still drain its queue by pull;
- the lease reaper and retries are unchanged.

So an agent that is out but still running loses nothing by pulling. It only stops being woken.

## The two digests

A **digest** is one doorbell that summarizes a backlog instead of ringing it. It carries counts
and queue names only — never a todo title, payload or id — and the agent answers it with
`claim_next` until that returns none.

| Digest | When | `reason` |
|---|---|---|
| **Clock-in digest** | The endpoint's presence goes from out to in: an agent's `clock_in`, your change, a shift start, or an override ending. | `clock_in`, `operator`, `shift_start`, `override_end` |
| **Reconnect digest** | A session opens its notification stream on an endpoint that is already in, with work waiting that no digest has summarized in the last 10 minutes. | `reconnect` |

A digest is sent only when at least one push-eligible todo is waiting, and only to a session with
an open stream. Each instance hosting a session for the endpoint sends one, so an endpoint with
sessions on two instances gets one per instance. The todos a digest summarizes are marked as
surfaced without spending ring budget, and then wait their normal backoff before the sweep rings
them one by one — the digest just told the agent the backlog is there.

Two limits worth knowing:

- **At most once.** A digest that cannot be written is logged and dropped, never retried. The
  backlog stays on the board and the next ring or reconnect digest surfaces it.
- **A reconnect digest is capped** at one per endpoint per instance per 10 minutes, so a crashing
  agent that reconnects every 30 seconds is not rung repeatedly.

After a reconnect digest, the session is still rung for up to three waiting todos that the digest
did not mark.

## Who changed it: the audit trail

Every presence change, by whoever made it, is recorded on the endpoint row and emits one log line
from the instance that recorded it:

```
level=INFO msg="endpoint presence changed" slug=my-agent-k3x9 endpoint_id=… from=in to=out source=operator:h1 until=2026-03-09T13:00:00Z reason=""
```

- `from` and `to` are the old and new **effective** presence, not the override columns.
- `source` is who made the change: `agent`, `operator:<human_id>`, or `shift`.
- `until` is when presence next changes on its own, or `never`.
- `reason` is the digest's reason for a return, and empty for a departure.

Each digest leaves its own line — `mcp clock-in digest delivered`, `… dropped: no session with an
open stream`, or `… write failed; dropped, nothing marked` — naming the endpoint and the reason.
A dropped digest leaves its todos unmarked, so the heartbeat sweep rings them afterwards.

No presence log line carries a credential.

## Where to go next

- The agent's side of this — the `clock_out`, `clock_in` and `presence` verbs, and what an agent
  should do with a digest: [Connect an agent](/getting-started/connect-an-agent#clock-in-and-clock-out).
- The flag-level reference: [Operator CLI reference](/guides/cli-reference).
- Todos piling up while an endpoint is out: [Troubleshooting](/guides/troubleshooting).
