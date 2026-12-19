-- 0039_relay_state — the two relay facts a todo carries (stump.wtf/switchboard#648, SPEC-0040).
--
-- A relayed todo records what its message/send produced: the id of the peer's Task, read from the
-- 2xx response, and a hash of the per-relay callback token. The token itself is never stored: it
-- rides in the callback URL the peer was given (and in the push config's `token` member), exactly
-- as a vended credential is hashed and never kept, so a read of this table cannot forge a callback.
-- The hash is what lets the callback route (#649) resolve a frame to its todo through the store on
-- any instance. It is unique per relay: each requeue re-fire writes a fresh one.
--
-- Additive and nullable: a todo that was never relayed carries neither, and a relay that timed out
-- carries a token hash and no task id. Both die with the todo.
--
-- Governing: ADR-0060 (agent relay), SPEC-0040 REQ-2 "The Relay POST", REQ-3 "The Callback Route",
-- REQ-10 (parameterized writes only).
--
-- Rollback: drop the index and the two columns; nothing else derives from them.
--
-- @joestump-agent 12/19/2026 - Added for stump.wtf/switchboard#648.

-- The Task id is capped at 256 bytes because that is the longest id the sender records
-- (a2a.MaxTaskIDLen): a wider CHECK would let a row hold a value the code would never write.

ALTER TABLE todos
    ADD COLUMN a2a_task_id text,
    ADD COLUMN relay_token_hash text;

ALTER TABLE todos
    ADD CONSTRAINT todos_a2a_task_id_check CHECK (octet_length(a2a_task_id) <= 256);

CREATE UNIQUE INDEX idx_todos_relay_token_hash ON todos (relay_token_hash) WHERE relay_token_hash IS NOT NULL;
