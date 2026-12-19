-- 0040_relay_frames — the audit trail of the frames a peer posts to a relay's callback
-- (stump.wtf/switchboard#649, SPEC-0040).
--
-- The callback route (/relay/{token}) closes a relayed todo from the peer's task-state frames:
-- `completed` to done with the artifacts, `failed` to failed, the interrupt states, `canceled` and
-- `rejected`, and `working` as progress. Every frame it accepts is recorded here, applied or not,
-- in the same transaction as the transition it caused (REQ-10), so the todo's row and this trail
-- never disagree. A frame for a todo that is already terminal, or already in the frame's state, is
-- recorded and answered without touching the todo (REQ-3): this row is what "recorded" means.
--
-- What is kept is what explains the outcome and nothing a peer could use to park a blob: the frame's
-- kind and state, the peer's task id, the todo's state before and after, the outcome, and the
-- artifacts and status message text the route bounded before writing. The token is NOT here — only
-- its hash lives on the todo (0039) — and neither is the raw body.
--
-- Additive, and every row dies with its todo.
--
-- Governing: ADR-0060 ("The push callback is switchboard's own route"), SPEC-0040 REQ-3, REQ-10.
--
-- Rollback: drop the table; the todos it describes are untouched by its absence.
--
-- @joestump-agent 12/19/2026 - Added for stump.wtf/switchboard#649.

CREATE TABLE todo_relay_frames (
    id                bigserial PRIMARY KEY,
    todo_id           text        NOT NULL REFERENCES todos(id) ON DELETE CASCADE,
    endpoint_id       uuid        NOT NULL,
    kind              text        NOT NULL,
    state             text        NOT NULL,
    task_id           text        NOT NULL DEFAULT '',
    status_message    text        NOT NULL DEFAULT '',
    artifacts         jsonb       NOT NULL DEFAULT '[]'::jsonb,
    outcome           text        NOT NULL,
    state_before      text        NOT NULL,
    state_after       text        NOT NULL,
    created_at        timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT todo_relay_frames_kind_check CHECK (kind IN ('task', 'status-update', 'artifact-update')),
    CONSTRAINT todo_relay_frames_outcome_check CHECK (outcome IN
        ('applied', 'progress', 'duplicate', 'terminal', 'not_held'))
);

-- The trail is read newest-first per todo (the Board's attempt history shape).
CREATE INDEX idx_todo_relay_frames_todo ON todo_relay_frames (todo_id, id DESC);
