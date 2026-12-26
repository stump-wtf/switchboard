-- 0044_relay_ignore_presence — the relay's presence opt-out on the endpoint (issue #651,
-- SPEC-0040 REQ-6 "Presence"; ADR-0060 "Presence").
--
-- A peer endpoint (transport `a2a`) holds its relays while its effective presence is `out`, the
-- way a notify hook holds its notifications (SPEC-0024 REQ-9). Where a hook carries
-- `ignore_presence` on its own row (0027_notify_hooks), a peer has no row of its own: a peer IS an
-- endpoint plus an agent (SPEC-0039), so the flag lives on the endpoint's row, in the same shape
-- the hook's does: a boolean, false by default, read only by the agent relay. It opts nothing
-- else out — the channel doorbell's hold (SPEC-0022 REQ-5) does not read it.
--
-- Default false, so an endpoint from before this migration is held exactly as before and an `mcp`
-- endpoint, which is never relayed, is unaffected by it altogether. No verb or route writes it in
-- this story; the store's setter is the surface later stories build on.
--
-- Governing: ADR-0060 ("Presence"), SPEC-0040 REQ-6; SPEC-0024 REQ-9 (the flag's shape).
--
-- Rollback: drop the column; nothing else references it.

ALTER TABLE endpoints
  ADD COLUMN ignore_presence boolean NOT NULL DEFAULT false;
