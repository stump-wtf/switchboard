-- 0043_endpoint_presence — the presence columns on endpoints (issue #463, epic #462,
-- SPEC-0022 REQ-1 "Presence Model"; ADR-0027).
--
-- An endpoint is `in` (taking doorbells) or `out`. What decides that is stored here, on the
-- endpoint's own row, so effective presence is computable from these columns and the clock alone
-- and every instance reaches the same answer without coordinating (internal/presence.Effective):
--
--   shift                the optional weekly schedule, in the operating_hours grammar
--   presence_override    an `in`/`out` override set by the agent or its operator, or NULL
--   override_until       the override's optional fixed end
--   override_set_at      when it was set: the anchor its end at the next shift boundary uses
--   override_by          `agent` or `operator:<human_id>`
--   presence_seen        the effective presence last acted upon (the clock-in digest claims a
--                        transition by moving it conditionally)
--   presence_changed_at  when effective presence last changed
--   presence_changed_by  who or what changed it (`agent`, `operator:<human_id>` or `shift`)
--
-- Presence is one value per endpoint, read wherever the endpoint is already read, so there is no
-- separate table and no new join. Every column is nullable or defaulted to "in, unchanged": an
-- endpoint that existed before this migration has no shift and no override, reads back as `in`,
-- and behaves exactly as it did. This story adds the columns only; the verbs, the operator
-- routes, the held-doorbell filter and the digest arrive in later stories of the epic.
--
-- The epic numbered this migration 0021; migrations had reached 0042 by the time this landed
-- (#660 took 0041 and 0042), so it lands as 0043.
--
-- Governing: ADR-0027 ("Endpoint Presence"), SPEC-0022 REQ-1 "Presence Model".
--
-- Rollback: drop the eight columns; no other table references them.

ALTER TABLE endpoints
  ADD COLUMN shift               text,
  ADD COLUMN presence_override   text CHECK (presence_override IN ('in', 'out')),
  ADD COLUMN override_until      timestamptz,
  ADD COLUMN override_set_at     timestamptz,
  ADD COLUMN override_by         text,
  ADD COLUMN presence_seen       text NOT NULL DEFAULT 'in' CHECK (presence_seen IN ('in', 'out')),
  ADD COLUMN presence_changed_at timestamptz,
  ADD COLUMN presence_changed_by text;
