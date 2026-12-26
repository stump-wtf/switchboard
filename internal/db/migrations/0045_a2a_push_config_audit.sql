-- 0045_a2a_push_config_audit — the audit trail of A2A PushNotificationConfig writes.
--
-- SPEC-0019 REQ "Database Operation Standards" requires the config row and its audit record to
-- commit together or not at all. This table is that audit record: one row per successful
-- PushNotificationConfig write (create or delete), appended inside the same transaction as the
-- config row, following the webhook_secret_audit pattern (migration 0032) — the trail says which
-- vended endpoint wrote which config, what the webhook target was, and when.
--
-- config_id carries no foreign key on purpose: DeletePushConfig hard-deletes the config row in the
-- same transaction, so a cascading FK would take the whole trail with it and the 'deleted' entry —
-- the one that matters most for forensics — would never exist. task_id and endpoint_id cascade with
-- their parents, matching endpoint_scope_widenings (migration 0034): an operator who needs the
-- trail keeps the endpoint and the todo.
--
-- action is constrained to the two writes that move a row: 'created' (the config INSERT) and
-- 'deleted' (the config DELETE). url is the webhook target exactly as written, so the trail
-- survives the config row it describes.
--
-- Governing: ADR-0021 (A2A task-delegation transport),
-- SPEC-0019 REQ "PushNotificationConfig CRUD",
-- SPEC-0019 REQ "Database Operation Standards".
--
-- @joestump-agent 12/20/2026 - Added for stump.wtf/switchboard#66.
CREATE TABLE push_notification_config_audit (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    config_id   uuid NOT NULL,                                            -- the config row this entry concerns
    task_id     text NOT NULL REFERENCES todos(id) ON DELETE CASCADE,     -- the todo the config notifies for
    action      text NOT NULL CHECK (action IN ('created', 'deleted')),
    endpoint_id uuid NOT NULL REFERENCES endpoints(id) ON DELETE CASCADE, -- the vended endpoint that wrote it
    url         text NOT NULL,                                            -- the webhook target as written
    at          timestamptz NOT NULL DEFAULT now()
);

-- The two ways the trail is read: one task's write history, and one config's full lifecycle.
CREATE INDEX idx_push_notification_config_audit_task
    ON push_notification_config_audit (task_id, at DESC);
CREATE INDEX idx_push_notification_config_audit_config
    ON push_notification_config_audit (config_id, at DESC);