// Self-managed webhook receiver: POST /webhooks/w/{ingest_token}. This is the delivery endpoint an
// agent hands to its producer after create_webhook/rotate_webhook (SPEC-0006). Without it the
// ingest_url those verbs return would be a dead 404 and no delivery could ever become a todo.
//
// The unguessable 128-bit ingest token in the URL path routes a delivery to exactly one webhook
// (unique index). How the delivery is then verified is the webhook's switchboard-derived trust mode —
// the agent never chose it and cannot downgrade it:
//
//   - signed (github/stripe/slack): switchboard MINTED the HMAC signing secret and HOLDS the
//     plaintext, so the receiver recomputes the provider HMAC over the raw body and compares it in
//     constant time, EXACTLY as the operator-configured signed receivers do (verifyGitHub/
//     verifyStripe/verifySlack). A valid signature persists verified=true, trust_mode=signed —
//     indistinguishable from a human-configured signed webhook. A missing/invalid signature is a 401
//     and NOTHING is persisted (fail closed).
//   - token (generic): the unguessable ingest URL authenticates the caller, the body is not
//     signature-verified, so the delivery persists honestly with verified=false and an explicit
//     verify detail — never presented as `signed`, matching the generic token receiver.
//
// Duplicate deliveries collapse to a single todo: the idempotency key is scoped to this webhook (its
// id) plus the delivery id (GitHub's X-GitHub-Delivery where present) or a body hash, so a redelivery
// to the same webhook dedups while identical payloads to different webhooks stay distinct.
//
// Governing: ADR-0012 (agents self-manage webhooks within a vended ceiling),
// ADR-0003 / SPEC-0001 (per-provider trust model & signed-webhook verification),
// SPEC-0006 REQ "Switchboard Owns Secrets, Verification, and Idempotency" (mint/hold/verify → dedup → todo),
// SPEC-0001 REQ "Request Body Size Limits", REQ "Idempotency Key Extraction and Dedup",
// REQ "Header and Secret Sanitization Before Persist".
//
// Every delivery is counted: one verdict (accepted, rejected or dropped), one bounded reason for each
// refusal its own inputs caused, and one routing decision for each delivery that persisted.
// Governing: SPEC-0023 REQ-4 "Ingest and routing", ADR-0028.
//
// @joestump-agent 09/21/2026 - Added the SPEC-0023 delivery, verify-failure and routing counters (#273).
//
// @joestump-agent 09/23/2026 - Fail closed: a faulted delivery is recorded and routed nowhere, and an
// unavailable sandbox answers 503 with nothing persisted. Governing: ADR-0031, SPEC-0026 REQ-1,
// REQ-2, REQ-13 (#212).
package ingest

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/switchboard/internal/routing"
	"github.com/stump-wtf/switchboard/internal/sourcekind"
	"github.com/stump-wtf/switchboard/internal/store"
)

// Intake stages named on every receiver error log, with the webhook id, so one grep follows a
// delivery through the gate. Governing: SPEC-0026 REQ-13 "Error Handling".
const (
	stageVerify     = "verify"
	stageTrustGate  = "trust gate"
	stageRoute      = "route"
	stageQuarantine = "quarantine"
	stageRelease    = "release"
)

// quarantineDetail is todos.quarantine_detail: the structured why of a held delivery. Actor is the
// trust gate's verdict, which a release carries unchanged (.actor), Fault is the rule fault for
// rule_fault, and RuleID is the quarantining rule for rule_action. Governing: SPEC-0026 REQ-6, REQ-7.
type quarantineDetail struct {
	Actor  *routing.ActorTrust `json:"actor,omitempty"`
	Fault  *routing.RuleFault  `json:"fault,omitempty"`
	RuleID string              `json:"rule_id,omitempty"`
}

func quarantineRuleID(d routing.Decision) string {
	if d.Quarantine {
		return d.Trace.RuleID
	}
	return ""
}

// trustGate evaluates the webhook's trusted_actors for a delivery. It returns nil for a source with
// no actor projection, which has no gate. A missing or unreadable stored list is reported as an
// error for the log, and evaluated as the empty list, so the delivery is untrusted: the gate never
// fails open. An unverified body is untrusted whatever it claims.
//
// A synthesis is the one unverified body gated on the stored list (ADR-0052 Decision 2, ADR-0063):
// no producer wrote it — switchboard read the item back from the provider, so the account it names
// is the provider's — and the webhook's list decides whether that account is trusted. The synthesis
// is recorded unverified all the same, and an unreadable list still trusts no one.
// Governing: ADR-0031, SPEC-0026 REQ-5 "Evaluation", REQ-13.
func (i *Ingest) trustGate(d intakeDelivery) (*routing.ActorTrust, error) {
	wh := d.webhook
	if !routing.HasActorProjection(wh.SourceType) {
		return nil, nil
	}
	ta, ok := routing.DecodeTrustedActors(wh.SourceType, wh.TrustedActors)
	var err error
	if !ok {
		err = errors.New("stored trusted_actors is missing or unreadable; trusting no one")
	}
	if !d.verified && d.origin != originProviderRead {
		ta, _ = routing.DefaultTrustedActors(wh.SourceType)
	}
	return routing.EvaluateTrust(wh.SourceType, ta, d.body), err
}

func derefOr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// SelfManaged is the receiver for agent self-managed webhooks: POST /webhooks/w/{token}.
func (i *Ingest) SelfManaged(w http.ResponseWriter, r *http.Request) {
	// One delivery, one verdict: the deferred record counts this delivery exactly once on every
	// return path, as rejected unless a committed outcome below says otherwise (deliveryCount,
	// ingest.go). Governing: SPEC-0023 REQ-4 "Ingest and routing", ADR-0028.
	m := i.metricsOrNop()
	count := newDeliveryCount()
	defer count.record(m)

	// Bound the body first (413, nothing persisted) — same contract as every other receiver.
	body, reason, ok := i.readBody(w, r)
	if !ok {
		count.verifyFailed(m, reason)
		return
	}

	token := chi.URLParam(r, "token")
	if token == "" {
		count.verifyFailed(m, reasonUnknownWebhook)
		writeErr(w, http.StatusNotFound, "unknown webhook")
		return
	}
	// Resolve the routing token to its webhook AND the signing secret switchboard holds for it. The
	// secret never travels on the metadata struct; it is read here solely to recompute the HMAC.
	wh, secret, err := i.store.GetWebhookSecretByToken(r.Context(), token)
	if errors.Is(err, store.ErrNotFound) {
		// An unknown token is indistinguishable from a guess; 404 without persisting.
		i.log.Warn("self-managed webhook unknown token", "remote", clientIP(r))
		count.verifyFailed(m, reasonUnknownWebhook)
		writeErr(w, http.StatusNotFound, "unknown webhook")
		return
	}
	if err != nil {
		i.log.Error("self-managed webhook lookup", "err", err, "remote", clientIP(r))
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	count.resolved(wh)
	// Teach the throttle-attribution index this token→webhook pairing (rejects.go): a later 429 on
	// this URL is then counted against this webhook instead of the overflow bucket. No extra read —
	// the pairing is whatever this request just resolved.
	i.noteIngestToken(token, wh.ID)

	// Idempotency key scoped to this webhook so a redelivery to the SAME webhook dedups but identical
	// payloads to different self-managed webhooks (which share a source namespace like "github") never
	// collide. Prefer a provider delivery id where one exists; fall back to a body hash otherwise.
	// Gitea uses X-Gitea-Delivery; GitHub uses X-GitHub-Delivery. Cairn's id is the event_id inside
	// its SIGNED body, never an unsigned header, so a replay cannot mint a fresh key (routing.go).
	// Token-trust generic and telemetry webhooks honour the sender's own X-Delivery-Id / Webhook-Id
	// (genericDeliveryID): retries collapse even when the body is re-serialized, and the key is bounded.
	var deliveryID string
	switch wh.SourceType {
	case routing.SourceCairn:
		deliveryID = cairnEventID(body)
	case "telemetry":
		deliveryID = genericDeliveryID(r.Header)
	default:
		deliveryID = r.Header.Get("X-GitHub-Delivery")
		if deliveryID == "" {
			deliveryID = r.Header.Get("X-Gitea-Delivery")
		}
		if deliveryID == "" && wh.SourceType == "generic" {
			deliveryID = genericDeliveryID(r.Header)
		}
	}
	key := wh.ID + ":" + idempotencyKey(deliveryID, body)
	// The routed line is in flight: surface it on the board's ephemeral received lane (SPEC-0015).
	// Unknown tokens (the 404s above) never ring the board — a guess is not a line.
	i.observeReceived(wh.SourceType, "webhook", wh.TrustMode, key)

	// Verify per the webhook's trust mode. signed → provider HMAC over the raw body against the stored
	// secret (fail closed on a bad/missing signature); token → caller authenticated by the unguessable
	// URL, body not verified. No trust downgrade is possible: the mode is switchboard's, fixed at create.
	verified := false
	verifyDetail := "self-managed " + wh.TrustMode + " webhook; caller authenticated by unguessable ingest URL; body not verified"
	if wh.TrustMode == "signed" {
		if secret == "" {
			// A signed webhook with no stored secret cannot be verified — refuse rather than fake
			// trust. A provider-origin webhook is in the state SPEC-0032 REQ-2 calls awaiting_secret:
			// nobody has pasted the secret the producer actually signs with, so the body names that
			// state and the reason counts awaiting_secret, and the provider retries once its owner sets
			// it. A minted-origin webhook with no secret is a misconfiguration, and says so. Either way
			// nothing is persisted. Governing: SPEC-0032 REQ-2, REQ-12; SPEC-0006 REQ "Switchboard Owns
			// Secrets, Verification, and Idempotency".
			msg, reason := "webhook awaiting signing secret", reasonAwaitingSecret
			missing := fmt.Errorf("webhook %s: %w", wh.ID, store.ErrAwaitingSecret)
			if wh.SecretOrigin != sourcekind.OriginProvider {
				// Nothing is waiting to be pasted here: switchboard mints this webhook's secret, so an
				// empty one is a broken row, and the log says so instead of pointing at a provider.
				msg, reason = "webhook not configured", reasonNotConfigured
				missing = fmt.Errorf("webhook %s holds no signing secret, and switchboard mints its secret", wh.ID)
			}
			i.log.Error("self-managed signed webhook missing secret", "webhook", wh.ID, "stage", stageVerify,
				"source", wh.SourceType, "remote", clientIP(r), "err", missing)
			i.observeRejected(wh.SourceType, "webhook", wh.TrustMode, key, msg)
			count.verifyFailed(m, reason)
			writeErr(w, http.StatusServiceUnavailable, msg)
			return
		}
		valid, err := i.verifySelfManagedSigned(r, wh.SourceType, secret, body)
		if err != nil {
			// An unsupported signed source type is a server-side misconfiguration, not a client fault.
			i.log.Error("self-managed signed webhook verify", "webhook", wh.ID, "stage", stageVerify, "source", wh.SourceType,
				"err", fmt.Errorf("webhook %s: %s: %w", wh.ID, stageVerify, err))
			i.observeRejected(wh.SourceType, "webhook", wh.TrustMode, key, "verification unavailable")
			count.verifyFailed(m, reasonUnsupportedSource)
			writeErr(w, http.StatusInternalServerError, "internal error")
			return
		}
		if !valid {
			// Reject without persisting; log a redacted line (never the signature value or secret) —
			// exactly like the operator-configured signed receivers.
			i.log.Warn("self-managed webhook signature rejected", "webhook", wh.ID, "stage", stageVerify, "source", wh.SourceType,
				"delivery", deliveryID, "remote", clientIP(r))
			i.observeRejected(wh.SourceType, "webhook", wh.TrustMode, key, "signature verification failed")
			// The counter gets the bounded failure mode, never the client-safe message above.
			count.verifyFailed(m, verifyFailureReason(wh.SourceType, secret, r.Header, body, i.now(), i.tolerance))
			writeErr(w, http.StatusUnauthorized, "signature verification failed")
			return
		}
		// Valid HMAC: identical trust posture to a human-configured signed webhook.
		verified = true
		verifyDetail = "hmac-sha256 ok"
	}

	// Everything from target resolution to the committed event and its todos is shared with the
	// reconcile pass's re-drive (admit.go): a producer's delivery and a synthesis are admitted by
	// the same stages, and differ only in how they were verified and who is answered.
	adm, err := i.admit(r.Context(), intakeDelivery{
		webhook: wh, key: key, body: body, verified: verified, verifyDetail: verifyDetail,
		contentType: r.Header.Get("Content-Type"), event: selfManagedEvent(r), headers: r.Header.Clone(),
		sourceIP: clientIP(r), origin: originDelivery,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	if adm.refused != "" {
		// Nothing persisted: the webhook has no resolvable target, or routing could not run. Either
		// is answered 503 so the producer retries once the instance is coherent again (admit.go).
		i.observeRejected(wh.SourceType, "webhook", wh.TrustMode, key, adm.refused)
		writeErr(w, http.StatusServiceUnavailable, adm.refused)
		return
	}
	// The event committed, so the delivery's verdict is accepted. The routing decision (or the
	// fault) was counted by admit with the committed record.
	count.verdict = verdictAccepted
	rec := adm.record
	todos, disposition := rec.Todos, rec.Disposition
	if len(todos) == 1 && todos[0].Todo.Queue == store.QueueQuarantine {
		// Held: quarantined now, or a redelivery collapsing onto the item it already is. Nothing is
		// published, rung or woken. The reason is not described to the producer: the owner's trust
		// list and rules are the owner's business. Governing: SPEC-0026 REQ-6.
		created := 0
		if todos[0].New {
			created = 1
		}
		i.observeDeduped(wh.SourceType, "webhook", wh.TrustMode, key)
		writeJSON(w, http.StatusAccepted, map[string]any{
			"todos": []map[string]any{}, "created": created, "quarantined": true,
			"verified": verified, "trust_mode": wh.TrustMode,
		})
		return
	}
	if disposition == store.DispositionFaulted && len(todos) == 0 {
		// A redelivery of a delivery that faulted before quarantine existed: recorded, not work, and
		// its dedup slot stays spent. Governing: SPEC-0026 REQ-1.
		i.observeDeduped(wh.SourceType, "webhook", wh.TrustMode, key)
		writeJSON(w, http.StatusAccepted, map[string]any{
			"todos": []map[string]any{}, "created": 0, "faulted": true,
			"verified": verified, "trust_mode": wh.TrustMode,
		})
		return
	}
	if disposition == store.DispositionDropped {
		count.verdict = verdictDropped
		// Recorded, not work: the event row and its trace persist and the dedup slot is spent, but
		// there is no todo, no hub publish, and no doorbell. The in-flight card resolves without a
		// lane advance, as a deduped redelivery's does. The trace is NOT echoed to the producer — the
		// owner's rule names are the owner's business. Governing: SPEC-0020 REQ "Drop Action
		// Semantics".
		i.observeDeduped(wh.SourceType, "webhook", wh.TrustMode, key)
		writeJSON(w, http.StatusAccepted, map[string]any{
			"todos": []map[string]any{}, "created": 0, "dropped": true,
			"verified": verified, "trust_mode": wh.TrustMode,
		})
		return
	}
	if len(todos) == 0 {
		// A repeat work order: an earlier delivery about the same subject already claimed this
		// (subject, queue), so this one is recorded (its event trace says "once":"repeat") and mints
		// nothing — the relabel that re-routes an issue does not also re-run it. Governing: ADR-0025,
		// SPEC-0020 REQ "At-Most-Once Work Orders".
		i.observeDeduped(wh.SourceType, "webhook", wh.TrustMode, key)
		writeJSON(w, http.StatusAccepted, map[string]any{
			"todos": []map[string]any{}, "created": 0, "repeat": true,
			"verified": verified, "trust_mode": wh.TrustMode,
		})
		return
	}

	// Response body (SPEC-0001): a delivery now yields N todos, so the payload reports the set.
	//
	//	{"todos": [{"id":…, "endpoint_id":…, "queue":…, "created": true|false, "state": "pending"|"blocked"}, …],
	//	 "created": <count of newly-minted todos>,
	//	 "id": …, "queue": …,            // the first target's todo — retained for compatibility
	//	 "verified": …, "trust_mode": …}
	//
	// `id`/`queue` name the first target's todo. Targets keep ResolveWebhookTargets' owner-first
	// order, so that is the owner's todo unless a routing rule narrowed the owner out — and a
	// single-target webhook with no rules sees byte-identical fields to the pre-fan-out response.
	// `created` changes shape from nothing to a count; it was never in the old body, so no existing
	// reader loses a field. A dropped delivery answers {"dropped": true} with an empty todo set.
	// endpoint_id is deliberately included: the producer already knows the webhook it posted to,
	// and the fan-out is only auditable if the response says where the work actually landed.
	i.publishCreated(todos)
	newTodos := 0
	items := make([]map[string]any, 0, len(todos))
	for _, ct := range todos {
		if ct.New {
			newTodos++
		}
		items = append(items, map[string]any{
			"id": ct.Todo.ID, "endpoint_id": ct.Todo.EndpointID,
			"queue": ct.Todo.Queue, "created": ct.New, "state": ct.Todo.State,
		})
	}
	if newTodos == 0 {
		// Every target collapsed onto an existing live todo: a wholly idempotent redelivery.
		// Resolve the in-flight card without a lane advance (SPEC-0015).
		i.observeDeduped(wh.SourceType, "webhook", wh.TrustMode, key)
	}
	owner := todos[0].Todo // owner-first target order; see the response-body note above
	writeJSON(w, http.StatusAccepted, map[string]any{
		"todos": items, "created": newTodos,
		"id": owner.ID, "queue": owner.Queue,
		"verified": verified, "trust_mode": wh.TrustMode,
	})
}

// verifySelfManagedSigned recomputes the provider HMAC for a signed self-managed webhook, dispatching
// on the switchboard-derived source type to the same verifiers the operator-configured receivers use.
// The stored signing secret is the plaintext switchboard minted and holds. An unsupported signed
// source type is an error (server-side), not a silent false. Governing: SPEC-0001 REQ "Signed Webhook
// Verification", REQ "Replay-Window Enforcement for Timestamped Signatures", ADR-0003.
func (i *Ingest) verifySelfManagedSigned(r *http.Request, sourceType, secret string, body []byte) (bool, error) {
	switch sourceType {
	case "github":
		return verifyGitHub(secret, body, r.Header.Get("X-Hub-Signature-256")), nil
	case "gitea":
		// Gitea signs the raw body with HMAC-SHA256 and presents it TWICE: natively as
		// `X-Gitea-Signature: <hex>` and, for GitHub compatibility, as
		// `X-Hub-Signature-256: sha256=<hex>`. The operator-configured receiver (Gitea, signed.go)
		// verifies the latter, so accept either here rather than leaving the two Gitea paths
		// disagreeing about which header is authoritative.
		if sig := r.Header.Get("X-Gitea-Signature"); sig != "" {
			return verifyGitea(secret, body, sig), nil
		}
		return verifyGitHub(secret, body, r.Header.Get("X-Hub-Signature-256")), nil
	case "stripe":
		return verifyStripe(secret, body, r.Header.Get("Stripe-Signature"), i.now(), i.tolerance), nil
	case "slack":
		return verifySlack(secret, body, r.Header.Get("X-Slack-Request-Timestamp"),
			r.Header.Get("X-Slack-Signature"), i.now(), i.tolerance), nil
	case routing.SourceCairn:
		// Body HMAC plus signed event_id/created_at replay defenses (routing.go verifyCairn).
		return verifyCairn(secret, body, r.Header.Get("X-Cairn-Signature"), r.Header.Get("X-Cairn-Event-Id"),
			i.now(), i.tolerance), nil
	default:
		return false, fmt.Errorf("unsupported signed source type %q", sourceType)
	}
}

// verifyGitea checks X-Gitea-Signature (bare hex HMAC-SHA256) over the raw body in constant time.
// Gitea's self-managed webhook signing uses a bare hex digest without the "sha256=" prefix that
// GitHub uses. Governing: SPEC-0001 REQ "Signed Webhook Verification", ADR-0003.
func verifyGitea(secret string, body []byte, sig string) bool {
	if sig == "" {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	expected := hex.EncodeToString(mac.Sum(nil))
	return hmac.Equal([]byte(expected), []byte(sig))
}

// summarizeTelemetry builds a legible todo title from a telemetry/error-logging delivery. The
// station's relay posts a small, well-known envelope (service, signal, severity, summary), so the
// title carries what the board and the doorbell need without unpacking the todo. It degrades to
// "telemetry delivery" for a body that does not parse or has no fields.
func summarizeTelemetry(body []byte) string {
	var t struct {
		Service  string `json:"service"`
		Signal   string `json:"signal"`
		Severity string `json:"severity"`
		Summary  string `json:"summary"`
		Message  string `json:"message"`
	}
	if json.Unmarshal(body, &t) != nil {
		return "telemetry delivery"
	}
	label := "telemetry"
	for _, p := range []string{t.Service, t.Signal, t.Severity} {
		if p != "" {
			label += " " + p
		}
	}
	if t.Summary != "" {
		return label + ": " + t.Summary
	}
	if t.Message != "" {
		return label + ": " + t.Message
	}
	return label + " delivery"
}

// summarizeSelfManaged builds a one-line, legible todo title for a self-managed webhook delivery.
func summarizeSelfManaged(sourceType string) string {
	if sourceType == "" {
		return "self-managed webhook delivery"
	}
	return "self-managed " + sourceType + " delivery"
}

// selfManagedEvent reads the forge event type off the delivery. Gitea sends X-Gitea-Event and, for
// GitHub compatibility, X-GitHub-Event; GitHub sends only the latter.
func selfManagedEvent(r *http.Request) string {
	if event := r.Header.Get("X-GitHub-Event"); event != "" {
		return event
	}
	return r.Header.Get("X-Gitea-Event")
}

// summarizeSelfManagedTitle builds a legible todo title for a self-managed webhook delivery. The
// forge sources (gitea, github) share GitHub's payload shape, so they reuse summarizeForge — the
// SAME summarizer the operator-configured receivers feed — and the board reads identically whether
// a delivery arrived on /webhooks/gitea or on a vended self-managed URL. That also buys issue
// events a real title, not just pull requests.
//
// A "generic" webhook carrying a forge event header gets the same treatment, and that case is not
// hypothetical: `endpoint vend` mints exactly one generic webhook, so the ordinary way to wire a
// forge at a vended endpoint produces one. Titling those "self-managed generic delivery" is a real
// cost, not a cosmetic one — the title is what the doorbell says, so an agent woken by an issue
// assigned to it was told only that *something* arrived, and had to claim the todo and unpack the
// payload to discover what. Every forge delivery to that endpoint looked identical.
//
// The event header is what makes this safe to infer rather than guess: X-Gitea-Event and
// X-GitHub-Event are set by the forge itself, and nothing else sends them. A body that does not
// parse as a forge payload still yields a title (summarizeForge falls back to "<label> <event>"),
// so a mislabelled delivery degrades to today's behaviour instead of erroring. Trust is untouched:
// this reads the body a token-trust delivery already stores, exactly as the gitea/github
// self-managed path does, and titles are escaped at render.
//
// The inference is deliberately limited to "generic", which means "unlabelled". An explicitly
// non-forge source type is taken at its word — a stripe webhook does not become a forge delivery
// because a header looked like one.
func summarizeSelfManagedTitle(sourceType, event string, body []byte) string {
	if sourceType == routing.SourceCairn {
		return summarizeCairn(body)
	}
	if sourceType == "telemetry" {
		return summarizeTelemetry(body)
	}
	if event == "" {
		// No event header, but the body usually names itself: every sbpush, the Telegram bridge and
		// the scheduled sweeps all carry a title or a sender and their text. Read those two shapes,
		// and keep the literal fallback when the body says nothing this package can read.
		if derived := summarizeBodyTitle(body); derived != "" {
			return derived
		}
		return summarizeSelfManaged(sourceType)
	}
	switch sourceType {
	case "gitea", "github":
		return summarizeForge(sourceType, event, body)
	case "generic":
		// Label the fallback with the source type so a generic webhook is still distinguishable on
		// the board from one declared as a forge.
		//
		// A header naming an event this package cannot read — a vendor's own X-GitHub-Event-alike, or
		// a forge event summarizeForge does not title — leaves the fallback as the only title, and the
		// fallback says nothing about the work. There the sender's own name for the delivery wins, the
		// same body title an unlabelled delivery gets; with no name, the fallback stands.
		if !forgeEventTitled(event) {
			if title := summarizeBodyTitle(body); title != "" {
				return title
			}
		}
		return summarizeForge(summarizeSelfManaged(sourceType), event, body)
	}
	// An explicitly non-forge source (stripe, slack, docker, ...) is taken at its word: its payload
	// is not a forge payload, and a header that happens to look like one does not change that.
	return summarizeSelfManaged(sourceType)
}

// bodyTitleMax bounds a title taken from a delivery body. The titles built elsewhere in this file
// are short by construction; a body's own text is not, and a message that runs for a page should
// not become the board row. 120 characters keeps a sentence or two and leaves the rest to the todo.
const bodyTitleMax = 120

// summarizeBodyTitle reads a title out of a self-managed delivery's own body, when one is plainly
// there, and returns "" when it is not. Two shapes are read:
//
//   - a top-level "title" string, which is what sbpush and the scheduled sweeps send;
//   - a sender with a "text" string, which is what the Telegram bridge sends, titled
//     "Justin: no more hyper. update what's needed" so the row says who said it and what.
//
// Nothing is assumed. Each key is read only when it is a string, a body that carries neither (or
// that is not a JSON object at all) returns "", and the caller keeps its literal fallback — an
// unlabelled delivery is not guessed at, which is the caution ADR-0003 asks for. There is no error
// path: a delivery that cannot be titled is still a delivery.
//
// Governing: webhook-ingestion REQ "Enqueue Accepted Delivery as Endpoint-Owned Todo" — an accepted
// delivery MUST carry a human-legible title, and a queue of sixty rows all named "self-managed
// generic delivery" does not carry one.
func summarizeBodyTitle(body []byte) string {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return ""
	}
	if title, ok := m["title"].(string); ok {
		if one := oneLine(title, bodyTitleMax); one != "" {
			return one
		}
	}
	from, _ := m["from"].(string)
	text, _ := m["text"].(string)
	one := oneLine(text, bodyTitleMax)
	if from == "" || one == "" {
		return ""
	}
	return oneLine(from+": "+one, bodyTitleMax)
}

// oneLine collapses runs of whitespace into single spaces — a chat message and a pasted log line
// both arrive with newlines a board row cannot show — and bounds the result to max runes, marking
// the cut with an ellipsis so a truncated title does not read as the whole thing. max must be at
// least 2; nothing here errors.
func oneLine(s string, max int) string {
	s = strings.TrimSpace(strings.Join(strings.Fields(s), " "))
	if s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return strings.TrimSpace(string(r[:max-1])) + "…"
}
