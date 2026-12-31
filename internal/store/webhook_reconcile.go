package store

// Reads for the reconcile pass (#616): which webhooks a pass may read a provider for, and what the
// pass compares a provider's listing against.
//
// The pass diffs a provider's "recently updated" listing against what intake recorded for the
// webhook. "Recorded" means an event row exists, whatever its disposition: a delivery a rule
// dropped or the trust gate quarantined was seen, and re-driving it would mint the same outcome
// again — or a different one only because the rules changed since — so every recorded event
// counts, and only an item whose update intake never recorded is stranded.
//
// Both reads are bounded, and both are reads of one webhook's own rows. The listing selects no
// credential (webhookRowColumns); the pass opens it per webhook through ProviderReadConnection,
// the one accessor that returns it, and finds an awaiting_credential webhook there. The intake
// read is one indexed range per webhook, newest first, under a row cap the read enforces: a
// webhook that recorded more events than the cap since the window opened is an error, not a
// prefix, because diffing against a prefix would call seen items stranded and re-drive them.
//
// Governing: stump.wtf/switchboard#616; ADR-0022 (per-webhook ownership), ADR-0052 (the
// connection config), ADR-0063 (the pass).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ProviderConnectedWebhooks lists the webhooks a reconcile pass can read a provider for: a forge
// source (github or gitea) with an address and repository configured, oldest first so a pass
// walks a stable order. Whether each one is ready (a credential stored) or still
// awaiting_credential is on the rows (ProviderConnectionState) and decided by the pass.
func (s *Store) ProviderConnectedWebhooks(ctx context.Context) ([]Webhook, error) {
	rows, err := s.pool.Query(ctx, `SELECT `+webhookRowColumns+`
		FROM endpoint_webhooks w
		WHERE w.source_type IN ('github', 'gitea')
		  AND w.provider_base_url IS NOT NULL AND w.provider_repo IS NOT NULL
		ORDER BY w.created_at, w.id`)
	if err != nil {
		return nil, fmt.Errorf("store: provider-connected webhooks: %w", err)
	}
	defer rows.Close()
	var out []Webhook
	for rows.Next() {
		var w Webhook
		if err := rows.Scan(w.scanTargets()...); err != nil {
			return nil, fmt.Errorf("store: provider-connected webhooks scan: %w", err)
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: provider-connected webhooks rows: %w", err)
	}
	return out, nil
}

// ErrIntakeWindowTooLarge is RecentIntakeForWebhook's answer when a webhook recorded more events
// than the caller's cap since the window opened. It is an error rather than a flag so no caller
// can diff against the prefix by accident: the pass treats the webhook as unreadable and drives
// nothing for it until the window is narrowed or the cap raised.
var ErrIntakeWindowTooLarge = errors.New("store: webhook recorded more events than the reconcile read cap since the window opened")

// RecentIntakeForWebhook returns, per item number, the latest time intake recorded a delivery the
// webhook received about that item since. Items are keyed by number alone: a forge numbers issues
// and pull requests from one sequence, so a number names one item whatever its kind, and a
// delivery says which item it is about with issue.number or pull_request.number. An event about
// no item (a ping, a push) contributes nothing.
//
// The scan is the newest maxEvents rows of the webhook's index range and stops there; a webhook
// that fills the cap answers ErrIntakeWindowTooLarge, because a partial answer looks exactly like
// a list of stranded items.
func (s *Store) RecentIntakeForWebhook(ctx context.Context, webhookID string, since time.Time, maxEvents int) (map[int]time.Time, error) {
	if maxEvents <= 0 {
		return nil, fmt.Errorf("%w: the reconcile read cap must be positive", ErrInvalidArgument)
	}
	if !isUUID(webhookID) {
		return nil, ErrNotFound
	}
	rows, err := s.pool.Query(ctx, `
		SELECT received_at, COALESCE(payload, ''::bytea) FROM events
		WHERE webhook_id = $1 AND received_at >= $2
		ORDER BY received_at DESC
		LIMIT $3`, webhookID, since, maxEvents+1)
	if err != nil {
		return nil, fmt.Errorf("store: recent intake for webhook: %w", err)
	}
	defer rows.Close()
	type recorded struct {
		at      time.Time
		payload []byte
	}
	var scanned []recorded
	for rows.Next() {
		var r recorded
		if err := rows.Scan(&r.at, &r.payload); err != nil {
			return nil, fmt.Errorf("store: recent intake for webhook scan: %w", err)
		}
		scanned = append(scanned, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: recent intake for webhook rows: %w", err)
	}
	if len(scanned) > maxEvents {
		return nil, ErrIntakeWindowTooLarge
	}
	seen := make(map[int]time.Time)
	for _, r := range scanned {
		number, ok := intakeItemNumber(r.payload)
		if !ok {
			continue
		}
		if _, have := seen[number]; !have { // newest first: the first row for a number is its latest
			seen[number] = r.at
		}
	}
	return seen, nil
}

// intakeItemNumber reads the item a recorded delivery is about: issue.number, else
// pull_request.number. It decodes only enough of the body to find them; a body that is not a JSON
// object, or names no item, is about nothing.
func intakeItemNumber(payload []byte) (int, bool) {
	var body struct {
		Issue *struct {
			Number *int `json:"number"`
		} `json:"issue"`
		PullRequest *struct {
			Number *int `json:"number"`
		} `json:"pull_request"`
	}
	if err := json.Unmarshal(payload, &body); err != nil {
		return 0, false
	}
	switch {
	case body.Issue != nil && body.Issue.Number != nil && *body.Issue.Number > 0:
		return *body.Issue.Number, true
	case body.PullRequest != nil && body.PullRequest.Number != nil && *body.PullRequest.Number > 0:
		return *body.PullRequest.Number, true
	}
	return 0, false
}
