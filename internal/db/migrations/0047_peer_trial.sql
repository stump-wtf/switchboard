-- 0047_peer_trial — when a disabled A2A peer is tried again (stump.wtf/switchboard#705, SPEC-0040).
--
-- A peer the relay disabled stayed off until a human refreshed it. next_trial_at is when one waiting
-- todo is relayed to it to see whether it is back; trials is how many such relays in a row failed,
-- which the wait doubles on. Both are cleared when the peer is enabled.
--
-- Peers disabled before this migration are tried at the next sweep. Additive.
-- Governing: ADR-0060, SPEC-0040 REQ-5.
--
-- Rollback: drop the two columns; nothing else derives from them.
--
-- @joestump 12/29/2026 - Added for stump.wtf/switchboard#705.

ALTER TABLE a2a_peer_relay_health
    ADD COLUMN next_trial_at timestamptz,
    ADD COLUMN trials integer NOT NULL DEFAULT 0 CHECK (trials >= 0);

UPDATE a2a_peer_relay_health SET next_trial_at = now() WHERE disabled_reason = 'consecutive_failures';
