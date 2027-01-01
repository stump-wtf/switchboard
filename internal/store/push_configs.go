package store

// A2A PushNotificationConfig storage: a caller-registered webhook switchboard POSTs task updates to
// over authenticated HTTP. This file lands the durable storage and the write-path audit trail; the
// CRUD tool/HTTP handlers, the SSRF-guarded delivery dispatcher, and the retry/sequence machinery
// arrive in the follow-up push stories. The webhook target URL is validated by the shared
// internal/push SSRF guard at the layer above before CreatePushConfig is ever called (and
// re-validated immediately before each delivery attempt); this store deliberately does no network
// work. task_id is the todo id (todos.id is text); the ON DELETE CASCADE FK means a config never
// outlives the work it notifies for.
//
// Writes run in one transaction each — the config row and its audit row commit together or not at
// all (SPEC-0019 REQ "Database Operation Standards") — under an explicit per-call timeout, so a
// stuck connection cannot hold the row lock past the request. The audit table follows the
// webhook_secret_audit pattern (migration 0032): one append-only row per successful write, keyed on
// the row it concerns, carrying the acting vended endpoint.
//
// Governing: ADR-0021 (A2A task-delegation transport),
// SPEC-0019 REQ "PushNotificationConfig CRUD",
// SPEC-0019 REQ "Webhook Target Validation (SSRF Guard)",
// SPEC-0019 REQ "Database Operation Standards".

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// pushConfigTimeout bounds one push-config call — read or write — so a stuck connection cannot hold
// a transaction open indefinitely. Shaped like relay_frame.go's frameTimeout but kept tighter: these
// are single-row calls with no row lock held against a lease, so they have no reason to wait out a
// loaded database the way a frame does.
const pushConfigTimeout = 5 * time.Second

// PushConfig is one registered A2A push-notification webhook for a task. id is server-assigned;
// TaskID is the todo id. Token and Authentication are optional: Token is a caller-supplied value
// echoed back on delivery so the caller can correlate/verify, and Authentication is the descriptor
// switchboard applies (e.g. bearer, API key) when calling the webhook. Authentication is stored as
// raw JSON (jsonb) and carried through untouched; the delivery story interprets it.
type PushConfig struct {
	ID             string
	TaskID         string
	URL            string
	Token          *string // nil when the caller supplied none
	Authentication []byte  // raw JSON descriptor; nil when the caller supplied none
	CreatedAt      time.Time
}

// appendPushConfigAudit inserts one audit row inside the transaction that is writing the config.
// Call it only from the write paths that actually moved a row, so the trail records state changes
// and nothing else. The row carries the acting vended endpoint and the webhook target exactly as
// written — the config row itself may be gone by the time the trail is read (a deleted config
// leaves only its 'deleted' entry behind).
func appendPushConfigAudit(ctx context.Context, tx pgx.Tx, configID, taskID, action, endpointID, url string) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO push_notification_config_audit (config_id, task_id, action, endpoint_id, url)
		VALUES ($1::uuid, $2, $3, $4::uuid, $5)`,
		configID, taskID, action, endpointID, url)
	if err != nil {
		return fmt.Errorf("store: append push config audit: %w", err)
	}
	return nil
}

// CreatePushConfig persists a validated push-notification config for a task and returns the stored
// row (with its server-assigned id and created_at). The caller MUST have already run the SSRF-guard
// validator (internal/push) against url — this store does not validate the URL, matching the layering
// where the tool/HTTP handler owns request validation. endpointID is the vended endpoint making the
// write, recorded on the audit row. token == "" persists NULL (no correlation token); auth == nil
// persists NULL (no auth descriptor).
//
// The config row and its 'created' audit row commit in one transaction: a commit failure leaves
// neither behind. A task_id that references no todo violates the FK and surfaces as ErrNotFound so
// the caller can map it to the A2A "task not found" shape rather than leaking a raw constraint
// error. Governing: SPEC-0019 REQ "PushNotificationConfig CRUD", REQ "Database Operation Standards".
func (s *Store) CreatePushConfig(ctx context.Context, endpointID, taskID, url, token string, auth []byte) (PushConfig, error) {
	if err := endpointScope(endpointID); err != nil {
		return PushConfig{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, pushConfigTimeout)
	defer cancel()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PushConfig{}, fmt.Errorf("store: create push config: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var c PushConfig
	err = tx.QueryRow(ctx, `
		INSERT INTO push_notification_configs (task_id, url, token, authentication)
		VALUES ($1, $2, NULLIF($3, ''), $4)
		RETURNING id::text, task_id, url, token, authentication, created_at`,
		taskID, url, token, nullableJSON(auth),
	).Scan(&c.ID, &c.TaskID, &c.URL, &c.Token, &c.Authentication, &c.CreatedAt)
	if err != nil {
		// 23503 = foreign_key_violation: the referenced todo does not exist.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return PushConfig{}, ErrNotFound
		}
		return PushConfig{}, fmt.Errorf("store: create push config: %w", err)
	}

	if err := appendPushConfigAudit(ctx, tx, c.ID, c.TaskID, "created", endpointID, c.URL); err != nil {
		return PushConfig{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return PushConfig{}, fmt.Errorf("store: create push config: commit: %w", err)
	}
	return c, nil
}

// GetPushConfig returns a single config by id scoped to its task: the task_id guard is the scoping
// check so a caller cannot read a config for a task outside the id/task pair it presents. An id that
// matches no row (or a mismatched task) returns ErrNotFound with no detail leaked. A malformed (non-
// UUID) id is ErrNotFound too, via isUUID, rather than a Postgres 22P02 cast error that would
// surface as an internal error and tell "malformed" apart from "not yours" — the same posture
// notify_hooks.go takes for its hook ids. Governing: SPEC-0019 REQ "PushNotificationConfig CRUD"
// (scoped to the caller's own tasks).
func (s *Store) GetPushConfig(ctx context.Context, id, taskID string) (PushConfig, error) {
	if !isUUID(id) {
		return PushConfig{}, ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, pushConfigTimeout)
	defer cancel()

	var c PushConfig
	err := s.pool.QueryRow(ctx, `
		SELECT id::text, task_id, url, token, authentication, created_at
		FROM push_notification_configs WHERE id = $1 AND task_id = $2`,
		id, taskID,
	).Scan(&c.ID, &c.TaskID, &c.URL, &c.Token, &c.Authentication, &c.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return PushConfig{}, ErrNotFound
	}
	if err != nil {
		return PushConfig{}, fmt.Errorf("store: get push config: %w", err)
	}
	return c, nil
}

// ListPushConfigs returns a task's registered push configs, newest first. This is both the
// ListTaskPushNotificationConfigs read and the delivery-dispatch read (the follow-up delivery story
// re-validates each URL before dialing). Governing: SPEC-0019 REQ "PushNotificationConfig CRUD".
func (s *Store) ListPushConfigs(ctx context.Context, taskID string) ([]PushConfig, error) {
	ctx, cancel := context.WithTimeout(ctx, pushConfigTimeout)
	defer cancel()

	rows, err := s.pool.Query(ctx, `
		SELECT id::text, task_id, url, token, authentication, created_at
		FROM push_notification_configs WHERE task_id = $1 ORDER BY created_at DESC`, taskID)
	if err != nil {
		return nil, fmt.Errorf("store: list push configs: %w", err)
	}
	defer rows.Close()
	var out []PushConfig
	for rows.Next() {
		var c PushConfig
		if err := rows.Scan(&c.ID, &c.TaskID, &c.URL, &c.Token, &c.Authentication, &c.CreatedAt); err != nil {
			return nil, fmt.Errorf("store: list push configs scan: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// DeletePushConfig tears down a config scoped to its task, and is idempotent: deleting an id that
// matches no row (already deleted, or never existed) returns nil, not ErrNotFound — matching
// DeleteTaskPushNotificationConfig's required idempotency. The task_id guard is the scoping check.
// A malformed (non-UUID) id is the same idempotent no-op: it matches no row, so the delete succeeds
// without appending an audit entry, rather than tripping a Postgres 22P02 cast error.
//
// The DELETE and its 'deleted' audit row commit in one transaction; the audit row records the
// webhook target as it was at delete time, so the trail outlives the config row. A no-op delete
// (the row was already gone) appends no audit entry — there is no state change to record — and
// still succeeds. endpointID is the vended endpoint making the write, recorded on the audit row.
// Governing: SPEC-0019 REQ "PushNotificationConfig CRUD" (Delete is idempotent),
// REQ "Database Operation Standards".
func (s *Store) DeletePushConfig(ctx context.Context, endpointID, id, taskID string) error {
	if err := endpointScope(endpointID); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, pushConfigTimeout)
	defer cancel()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("store: delete push config: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var deletedURL string
	var found bool
	if isUUID(id) {
		err = tx.QueryRow(ctx,
			`DELETE FROM push_notification_configs WHERE id = $1 AND task_id = $2 RETURNING url`,
			id, taskID).Scan(&deletedURL)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("store: delete push config: %w", err)
		}
		found = err == nil
	}

	// Only a delete that actually removed a row appends an audit entry; the idempotent repeat finds
	// nothing left to record.
	if found {
		if err := appendPushConfigAudit(ctx, tx, id, taskID, "deleted", endpointID, deletedURL); err != nil {
			return err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: delete push config: commit: %w", err)
	}
	return nil
}

// nullableJSON returns b for a non-empty JSON payload and nil otherwise, so an absent auth descriptor
// persists SQL NULL rather than an empty-bytes value pgx would reject as invalid jsonb.
func nullableJSON(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}
