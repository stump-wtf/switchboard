-- 0038_a2a_peers — the transport marker that lets an endpoint be an external A2A peer
-- (stump.wtf/switchboard#642, the first schema story of the #640 epic).
--
-- SPEC-0039 / ADR-0059 make an external A2A agent first-class by registering it as an ordinary
-- `agents` row plus an `endpoints` row: a peer inherits routing, fan-out grants, exclusive
-- delivery, notify hooks and leases by BEING an endpoint, not by growing a parallel target table.
-- The one piece of state an endpoint lacks for that is how it is woken. An `mcp` endpoint rings the
-- Channels doorbell; an `a2a` peer is relayed to over its card URL (SPEC-0040). This column is that
-- marker and nothing else: one `text` column, `mcp` or `a2a`, defaulting to `mcp`.
--
-- Additive with no backfill: every endpoint vended before this migration was an MCP endpoint, and
-- the column default states that for every existing row in one place rather than rewriting them.
-- The default is also what the rollback leans on — dropping `transport` loses only the marker, and
-- every peer row remains a valid endpoint afterwards.
--
-- The CHECK is a named constraint so a rejected write names it, and the store refuses an unknown
-- value before it reaches the database; the constraint is the backstop, not the validation message.
-- Changing the marker mutates no todo: todos carry `endpoint_id`, not a copy of the transport, and
-- the wake path reads the live column when it runs.
--
-- Registration, card refresh, the human API, the board UI and the relay are later stories
-- (#643 onward); this migration only gives the marker its home.
--
-- Governing: ADR-0059 (external A2A agents register by agent card), SPEC-0039 REQ "Transport
-- Marker"; ADR-0008 (an endpoint is the vended capability), ADR-0022 (todos are endpoint-scoped).
--
-- Rollback: drop the constraint and the column; no row is rewritten and no data is derived from
-- another table.
--
-- @joestump-agent 12/19/2026 - Added for stump.wtf/switchboard#642.

ALTER TABLE endpoints
    ADD COLUMN transport text NOT NULL DEFAULT 'mcp';

ALTER TABLE endpoints
    ADD CONSTRAINT endpoints_transport_check CHECK (transport IN ('mcp', 'a2a'));
