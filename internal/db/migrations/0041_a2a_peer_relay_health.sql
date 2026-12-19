-- 0041_a2a_peer_relay_health — the relay health of an A2A peer (stump.wtf/switchboard#650,
-- SPEC-0040 REQ-5).
--
-- Every finished relay reports its outcome here, for the peer endpoint it was sent to: when the
-- last relay finished, the HTTP status it last answered (NULL when the attempt failed before a
-- response), a classified word for the last error (timeout, tls, rejected_ssrf, network, 5xx —
-- never a response body or a URL), and how many relays failed in a row. A delivered relay resets
-- the run.
--
-- At ten in a row the peer is disabled: `disabled_reason` becomes 'consecutive_failures' and the
-- relay trigger sends nothing more to it. Its todos are untouched — still pending and claimable —
-- because disabling only removes the relay. Nothing clears the reason on its own: a SUCCESSFUL
-- manual refresh_a2a_peer does, and so does an owner edit.
--
-- This is its own table, one row per peer and written on a peer's first finished relay, rather
-- than columns on `endpoints`: every MCP endpoint would else carry four empty relay columns, and
-- the relay health is a fact about the peer's relays, not about the grant the endpoint is.
--
-- Governing: ADR-0060 (agent relay), SPEC-0040 REQ-5 "Peer Health and Auto-Disable"; SPEC-0039
-- REQ "Peer Health and Visibility".
--
-- Rollback: drop the table; no other table derives from it.
--
-- @joestump-agent 12/19/2026 - Added for stump.wtf/switchboard#650.

CREATE TABLE a2a_peer_relay_health (
    endpoint_id           uuid        PRIMARY KEY REFERENCES endpoints(id) ON DELETE CASCADE,
    last_relay_at         timestamptz NOT NULL DEFAULT now(),
    last_status           integer,
    last_error            text        NOT NULL DEFAULT '',
    consecutive_failures  integer     NOT NULL DEFAULT 0 CHECK (consecutive_failures >= 0),
    disabled_reason       text        CHECK (disabled_reason IS NULL OR disabled_reason = 'consecutive_failures'),
    disabled_at           timestamptz
);
