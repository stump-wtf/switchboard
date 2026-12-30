-- 0046_relay_after — when an undelivered relay is sent again (stump.wtf/switchboard#704, SPEC-0040).
--
-- A relay its peer did not take gives its claim back and the todo is `pending` again. Nothing woke
-- it after that: a release is not a transition the ready hook fires for, so a todo whose only
-- worker is an A2A peer waited until somebody pulled it. relay_after is when it is relayed again,
-- NULL when no re-send is owed; every claim clears it. relay_deferrals is how many re-sends in a
-- row were put off, which is what the delay doubles on; a delivery that starts a task resets it.
--
-- Additive: existing todos owe no re-send. Governing: ADR-0060, SPEC-0040 REQ-4.
--
-- Rollback: drop the index and the two columns; nothing else derives from them.
--
-- @joestump 12/29/2026 - Added for stump.wtf/switchboard#704.

ALTER TABLE todos
    ADD COLUMN relay_after timestamptz,
    ADD COLUMN relay_deferrals integer NOT NULL DEFAULT 0 CHECK (relay_deferrals >= 0);

CREATE INDEX idx_todos_relay_after ON todos (relay_after) WHERE state = 'pending' AND relay_after IS NOT NULL;
