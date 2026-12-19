-- 0042_relay_task_id_cap — brings the relay Task id cap to 256 bytes on a database that already
-- ran 0039_relay_state in its first form (stump.wtf/switchboard#650).
--
-- 0039 caps `todos.a2a_task_id` at the longest id the sender records (a2a.MaxTaskIDLen, 256
-- bytes). It first shipped with 1024 and was corrected in place, but the migration runner keeps
-- no checksum, so a database migrated before the correction still enforces 1024 and never runs
-- the file again. This forward migration alters that CHECK to 256 for every database: one that
-- already has it is changed from nothing to the same thing. No row is rewritten — the sender
-- never wrote an id past 256, so none can violate the tighter constraint.
--
-- Governing: ADR-0060 (agent relay), SPEC-0040 REQ-2 "The Relay POST".
--
-- Rollback: drop and re-add the CHECK at 1024.
--
-- @joestump-agent 12/19/2026 - Added for stump.wtf/switchboard#650.

ALTER TABLE todos DROP CONSTRAINT IF EXISTS todos_a2a_task_id_check;

ALTER TABLE todos ADD CONSTRAINT todos_a2a_task_id_check CHECK (octet_length(a2a_task_id) <= 256);
