// Admission: the stages a delivery and a synthesis share.
//
// A delivery a producer sent and a delivery the reconcile pass built from a provider read (#616,
// ADR-0063) are admitted by one code path from target resolution on: trust gate, routing, work
// order, payload projection, issue dependencies, and the one transaction that writes the event and
// its todos. They differ only in what came before — a producer's delivery was verified against a
// secret, a synthesis never is — and in what the caller does with the answer: the receiver answers
// the producer and rings the board's received lane, the pass reports and counts.
//
// Governing: ADR-0022 (a delivery mints todos for the webhook's own targets and nowhere else,
// whichever caller asks), ADR-0024 (routing), ADR-0025 (work orders), ADR-0031 (fail closed),
// ADR-0052 Decision 2 and ADR-0063 (what a synthesis may and may not claim).
package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/stump-wtf/switchboard/internal/projection"
	"github.com/stump-wtf/switchboard/internal/routing"
	"github.com/stump-wtf/switchboard/internal/store"
)

// deliveryOrigin says who is asking for a delivery to be admitted.
type deliveryOrigin int

const (
	// originDelivery is a delivery a producer sent to a self-managed ingest URL.
	originDelivery deliveryOrigin = iota
	// originProviderRead is a delivery the reconcile pass synthesized from a provider listing (#616).
	originProviderRead
)

// originHeader is how switchboard marks a body's provenance on the headers it admits: a synthesis
// carries "reconcile". It is stripped from every producer delivery before the headers are
// sanitized, so only switchboard can set it — a rule that reads .headers["X-Switchboard-Origin"] is
// reading where the body came from, not a producer's claim about it.
const (
	originHeader    = "X-Switchboard-Origin"
	originReconcile = "reconcile"
)

// intakeDelivery is one delivery's admission request: everything the shared stages read, gathered
// before any of them runs.
type intakeDelivery struct {
	webhook      store.Webhook
	key          string
	body         []byte
	verified     bool
	verifyDetail string
	contentType  string
	// event is the forge event header that titles the todo (X-GitHub-Event, else X-Gitea-Event);
	// headers are the raw request headers, sanitized inside. sourceIP is "" when no client sent it.
	event    string
	headers  http.Header
	sourceIP string
	origin   deliveryOrigin
}

// label is the subject of the stage error lines, so a grep follows a delivery or a redrive.
func (d intakeDelivery) label() string {
	if d.origin == originProviderRead {
		return "reconcile redrive"
	}
	return "self-managed webhook"
}

// persistMsg is the persist failure line, kept as the receiver has always worded it for a delivery.
func (d intakeDelivery) persistMsg() string {
	if d.origin == originProviderRead {
		return "ingest reconcile redrive delivery"
	}
	return "ingest self-managed delivery"
}

// admission is what admitting one delivery produced. refused is non-empty when nothing was
// persisted and the answer is "try again later": the webhook has no resolvable target, or routing
// could not run. Neither is a property of the delivery, so neither is recorded.
type admission struct {
	refused  string
	record   store.IntakeResult
	decision routing.Decision
	kind     string
}

// admit runs the shared stages and returns what was committed. The error is a server fault
// (nothing persisted); the stage error line is logged here, where the stage is known, and the
// caller answers its own caller.
func (i *Ingest) admit(ctx context.Context, d intakeDelivery) (admission, error) {
	wh, label := d.webhook, d.label()
	var adm admission

	// Resolve the delivery's target endpoints: {owning endpoint} ∪ every explicit webhook_routes
	// target, de-duplicated, owner first. This is the token-free fan-out — routes are populated by
	// human-approved actions (friending, the MCP routing verbs), never by a per-delivery decision in
	// the payload, so a producer cannot steer a delivery at an endpoint it was not granted. The same
	// holds for a synthesis: it is admitted as the webhook's own, so it can mint work only where a
	// delivery to that webhook would (ADR-0022).
	// Governing: ADR-0022, SPEC-0001 REQ "Deterministic Route Fan-Out (Token-Free)".
	targets, err := i.store.ResolveWebhookTargets(ctx, wh.ID, wh.EndpointID)
	if err != nil {
		err = fmt.Errorf("webhook %s: %s: resolve targets: %w", wh.ID, stageRoute, err)
		i.log.Error(label+" resolve targets", "webhook", wh.ID, "stage", stageRoute, "err", err)
		return adm, err
	}
	if len(targets) == 0 {
		// Per the ResolveWebhookTargets contract an empty target set means the owner endpoint is not
		// resolvable, so this delivery would produce NO work. That is a misconfiguration, not a
		// no-op: refuse (nothing persisted) so a producer retries once the webhook is coherent again,
		// and a pass finds the item still stranded, rather than a 202 that silently drops the delivery
		// on the floor.
		i.log.Error(label+" has no target endpoints; refusing delivery", "webhook", wh.ID, "endpoint", wh.EndpointID)
		adm.refused = "webhook not configured"
		return adm, nil
	}

	// Route (ADR-0024, SPEC-0020): after the idempotency key and the fan-out targets, before any
	// write. Rules pick a queue — optionally narrowing the targets — or drop; a webhook with no rules
	// takes its target queue on every target, exactly as before routing existed. The trace is
	// written with the event and every todo so each one can explain why it exists.
	kind := routing.EventKind(wh.SourceType, d.headers.Get, d.body)
	if d.origin == originDelivery {
		d.headers.Del(originHeader)
	}
	headers := sanitizeHeaders(d.headers)

	// Trust gate (ADR-0031, SPEC-0026 REQ-5): after verification and target resolution, before any
	// rule. It runs on every github, gitea and cairn webhook, from the verified body only. A missing
	// or unreadable trust list trusts no one, and so does an unverified body, whose actor anyone
	// could write — with one exception, a synthesis, which trustGate documents. An untrusted delivery
	// never reaches the rules: it is quarantined on the owner endpoint as untrusted_actor.
	actor, err := i.trustGate(d)
	if err != nil {
		i.log.Error(label+" trust gate", "webhook", wh.ID, "stage", stageTrustGate,
			"err", fmt.Errorf("webhook %s: %s: %w", wh.ID, stageTrustGate, err))
	}
	var (
		decision routing.Decision
		envIn    routing.EnvelopeInput
	)
	if actor != nil && !actor.IsTrusted() {
		decision = routing.UntrustedDecision(actor)
		envIn = routing.EnvelopeInput{Source: wh.SourceType, Kind: kind, WebhookID: wh.ID, TrustMode: wh.TrustMode,
			Verified: d.verified, Body: d.body, Actor: actor}
		_ = json.Unmarshal(headers, &envIn.Headers)
		i.log.Warn("delivery from an untrusted actor; quarantined",
			"webhook", wh.ID, "stage", stageTrustGate, "sender", derefOr(actor.Sender), "author", derefOr(actor.Author))
	} else {
		decision, envIn, err = i.routeDelivery(ctx, wh, targets, kind, d.verified, headers, d.contentType, d.body, actor)
		if err != nil {
			err = fmt.Errorf("webhook %s: %s: %w", wh.ID, stageRoute, err)
			i.log.Error(label+" routing", "webhook", wh.ID, "stage", stageRoute, "err", err)
			return adm, err
		}
	}
	// Routing fails closed (ADR-0031, SPEC-0026). These outcomes route nowhere:
	//
	//   - Unavailable: the evaluator could not run at all (no sandbox, no free slot, a dead child).
	//     That is a server fault, not a property of the delivery, so nothing is persisted and the
	//     producer gets a 503 and retries once the instance is healthy. It is never routed by default
	//     (REQ-2). A refused redrive is simply not recorded, so the next pass finds the item still
	//     stranded and tries again.
	//   - Faulted: a rule errored, timed out, no longer compiles, or found the budget spent.
	//     Evaluation stopped there, so no later rule and no default ran. The delivery is quarantined
	//     as rule_fault (its event keeps the faulted disposition), and is counted and logged once so
	//     the owner can find it (REQ-1).
	//   - Untrusted, or a rule's {"quarantine": true}: quarantined as untrusted_actor or rule_action.
	//
	// A quarantined delivery is exactly ONE todo on the webhook's owner endpoint, whatever the
	// fan-out, on the reserved quarantine queue: no wakeup, no doorbell, no hook, and not claimable
	// by any agent (REQ-6).
	if decision.Unavailable {
		f := decision.Fault
		if d.origin == originProviderRead {
			i.log.Error("routing unavailable; redrive refused, the next pass tries again",
				"webhook", wh.ID, "stage", stageRoute, "cause", f.Cause, "detail", f.Detail)
		} else {
			i.log.Error("routing unavailable; delivery refused for the producer to retry",
				"webhook", wh.ID, "stage", stageRoute, "cause", f.Cause, "detail", f.Detail)
		}
		adm.refused = "routing unavailable"
		return adm, nil
	}
	// Work orders (ADR-0025). The subject — the issue or artifact this delivery is about — is parsed
	// here in Go from the verified body, never taken from a rule: it keys at-most-once delivery and
	// populates the work order, and neither may depend on tenant-written jq.
	subject := routing.SubjectOf(wh.SourceType, envIn.Headers, d.body)
	var onceKey string
	if decision.Once && !decision.Drop && !decision.Faulted {
		onceKey = routing.OnceKey(subject, decision.Queue)
		decision.Trace.OnceKey = onceKey
	}
	var workOrder []byte
	if decision.WorkOrder && !decision.Drop && !decision.Faulted {
		if workOrder, err = json.Marshal(routing.BuildWorkOrder(decision, envIn, subject)); err != nil {
			i.log.Error(label+" work order", "webhook", wh.ID, "err", err)
			return adm, err
		}
	}
	targetsFor, reason := decision.Endpoints, decision.QuarantineReason()
	if decision.Decider != "" {
		// One judge per delivery: a decider route mints exactly ONE todo, on the webhook's owner
		// endpoint (the same narrowing a quarantine applies), so a fan-out cannot run the same
		// decision N times. The todo's queue is the decider's reserved queue (routing.DeciderQueue),
		// which no endpoint scope grants and no agent claims — only the decider's runner does.
		targetsFor = []string{wh.EndpointID}
	}
	var detail []byte
	if reason != "" {
		targetsFor = []string{wh.EndpointID} // the owner holds it, never a fan-out target (REQ-6)
		if detail, err = json.Marshal(quarantineDetail{Actor: envIn.Actor, Fault: decision.Fault, RuleID: quarantineRuleID(decision)}); err != nil {
			i.log.Error(label+" quarantine detail", "webhook", wh.ID, "stage", stageQuarantine, "err", err)
			return adm, err
		}
	}
	// Payload projection (ADR-0062): a rule action may declare the fields its consumers read, and then
	// the todo it mints stores only those. The event record keeps the body whole, so replay, the
	// Board and debugging are untouched — only what a claim returns gets leaner. A projection that
	// yields nothing usable stores the body as it always was and records why: bytes are never worth
	// losing the delivery over. A quarantined todo is held for a human to read whole, so it is never
	// projected.
	todoBody := d.body
	if fields := decision.Trace.Action.PayloadFields; len(fields) > 0 && reason == "" && !decision.Drop {
		projected, ok, why := projection.Apply(d.body, fields)
		if ok {
			if raw, merr := json.Marshal(projected); merr == nil {
				todoBody = raw
				decision.Trace.PayloadFields = fields
			} else {
				why = projection.CauseNotApplied + ": the projection does not encode"
			}
		}
		if why != "" {
			decision.Trace.ProjectionCause = why
			i.log.Warn("payload projection not applied; storing the body whole",
				"webhook", wh.ID, "rule", decision.Trace.RuleID, "cause", why)
		}
	}
	trace, err := json.Marshal(decision.Trace)
	if err != nil {
		i.log.Error(label+" routing trace", "webhook", wh.ID, "err", err)
		return adm, err
	}

	// Issue dependencies: a delivery whose issue names open blockers mints a hold instead of work, and
	// a delivery that closes an issue releases whatever was waiting behind it (dependencies.go). A
	// delivery that mints nothing — quarantined, dropped, or refused for a routing fault — asks nothing:
	// there is no todo to hold, and the close release is deliberately still done for a closed issue
	// because the dependents waiting on it are a separate row each.
	var depHold hold
	if reason == "" && !decision.Drop && !decision.Faulted && !decision.Unavailable {
		depHold = i.dependencyVerdict(ctx, wh.ID, d.body)
	}

	// Governing: SPEC-0002/0004 REQ atomic ingestion, generalized to N targets (ADR-0022) — the
	// event and ALL of its per-target todos commit in one transaction, so a fan-out is never
	// partial. Every target's todo carries the SAME idempotency key the caller computed,
	// "<webhook-id>:<delivery-or-body-hash>" — which is also the event's external_id, the equality
	// the Board's dedup count and received-card retirement both join on. Per-target separation
	// comes from the (endpoint_id, idempotency_key) dedup index, not from rewriting the key: a
	// redelivery collapses independently within each target, while two targets of the SAME delivery
	// never collapse onto each other. Governing: SPEC-0003 REQ "Per-Endpoint Idempotency and Dedup".
	rec, err := i.store.RecordIntake(ctx,
		store.EventInput{
			Source: wh.SourceType, Family: "webhook", EventType: kind, ExternalID: d.key,
			TrustMode: wh.TrustMode, Verified: d.verified, VerifyDetail: d.verifyDetail,
			ContentType: d.contentType, Headers: headers,
			Payload: d.body, SourceIP: d.sourceIP,
			WebhookID: wh.ID, RoutingTrace: trace, Disposition: decision.Disposition(),
			EndpointID: wh.EndpointID,
		}, targetsFor,
		store.CreateTodoParams{
			Queue: decision.Queue, Source: wh.SourceType, Kind: "webhook",
			Title:   d.title(),
			Payload: todoBody, IdempotencyKey: d.key, RoutingTrace: trace,
			OnceKey: onceKey, WorkOrder: workOrder,
			QuarantineReason: reason, QuarantineDetail: detail,
			IssueRef: depHold.issueRef, Blockers: depHold.blockers,
		})
	if err != nil {
		stage := stageRoute
		if reason != "" {
			stage = stageQuarantine
		}
		i.log.Error(d.persistMsg(), "webhook", wh.ID, "stage", stage,
			"err", fmt.Errorf("webhook %s: %s: persist: %w", wh.ID, stage, err))
		return adm, err
	}
	adm = admission{record: rec, decision: decision, kind: kind}
	i.countCommittedDecision(d, rec, decision)
	return adm, nil
}

// title is the todo title. A synthesis is titled like the delivery it stands in for, and marked:
// the title is what the board shows and the doorbell says, so an agent woken by a re-driven item is
// told it is a recovery rather than a fresh event.
func (d intakeDelivery) title() string {
	title := summarizeSelfManagedTitle(d.webhook.SourceType, d.event, d.body)
	if d.origin == originProviderRead {
		return originReconcile + ": " + title
	}
	return title
}

// countCommittedDecision counts the routing decision the committed event was routed on, or the
// fault that stopped it. Counting here rather than where the decision is made means every counted
// decision belongs to a persisted event that carries its trace: a delivery refused after routing (a
// 500 the producer retries) counts none, and the retry that lands counts it once. The decision
// follows the RECORDED outcome, not today's evaluation. A fault is counted and logged only when
// this call recorded the delivery as faulted, so a producer's retry of a delivery that still faults
// counts and logs nothing new: one delivery, one increment, one warning. No routing decision is
// counted for a delivery recorded as faulted (a redelivery stays faulted, whatever today's rules
// say), nor for a redelivery of a routed or dropped one that faults today. A held delivery counts
// neither: the store counts it as held (switchboard_quarantine_items_total) once it commits, so a
// redelivery collapsing onto its item is not counted twice.
// Governing: SPEC-0023 REQ-4, SPEC-0026 REQ-1, REQ-11.
func (i *Ingest) countCommittedDecision(d intakeDelivery, rec store.IntakeResult, decision routing.Decision) {
	m := i.metricsOrNop()
	switch {
	case decision.Untrusted, decision.Quarantine:
	case rec.Disposition == store.DispositionFaulted:
		if rec.Inserted && decision.Faulted {
			f := decision.Fault
			m.RoutingFault(f.Cause)
			i.log.Warn("routing rule faulted; delivery quarantined",
				"webhook", d.webhook.ID, "rule_id", f.RuleID, "rule_index", f.RuleIndex,
				"cause", f.Cause, "detail", f.Detail)
		}
	case decision.Faulted:
		// A redelivery of a delivery that was routed or dropped before today's rules started to
		// fault on it. Its recorded outcome stands, and today's fault describes nothing that
		// happened to it.
	default:
		countRoutingDecision(m, d.webhook.ID, decision)
	}
}

// publishCreated rings the agent-facing doorbell for every todo this call newly minted that an agent
// may start. Hub fan-out is endpoint-scoped (ADR-0022); publishing per-todo hands each target's
// subscribers only their own row. Redeliveries are skipped: an already-live todo is not news, and
// ringing again would double-count on the board. A held todo is skipped too: work nobody may start
// yet rings nothing (ADR-0055, the same rule store.fireDoorbell enforces on the other wake path).
func (i *Ingest) publishCreated(todos []store.CreatedTodo) {
	for _, ct := range todos {
		if ct.New && ct.Todo.State != store.StateBlocked && ct.Todo.Queue != store.QueueQuarantine {
			i.hub.Publish(ct.Todo)
		}
	}
}

// Synthesis is a delivery the reconcile pass built from a provider read (internal/reconcile): the
// forge-shaped body, the headers that name its event, and a delivery id derived from the item and
// the update it stands for, so a second pass over the same update collapses onto the first.
type Synthesis struct {
	Webhook    store.Webhook
	DeliveryID string
	Body       []byte
	Headers    http.Header
	// Event is the forge event the headers name (issues, pull_request); it titles the todo.
	Event string
}

// RedriveOutcome is what intake did with a synthesis.
type RedriveOutcome struct {
	// Disposition is the recorded outcome (routed, dropped, quarantined or faulted); "" when Refused.
	Disposition string
	// Inserted reports whether this call recorded the event; false when an earlier pass already had.
	Inserted bool
	// Todos are the recorded todos, new and collapsed alike.
	Todos []store.CreatedTodo
	// Refused is set when nothing was recorded: the webhook has no resolvable target, or routing
	// could not run. The item is still stranded as far as intake is concerned.
	Refused bool
}

// redriveVerifyDetail is what a synthesis's event says about itself: never "hmac ok", never signed.
const redriveVerifyDetail = "reconcile: synthesized from a provider read, not a delivery; body not verified"

// Redrive admits a synthesis exactly as a delivery to the webhook would be admitted (admit), with
// three things a synthesis can never claim. It is never verified: the event is recorded with
// verified=false and a verify detail that says where the body came from, whatever the webhook's
// trust mode. Its trust gate reads the webhook's stored trusted_actors — the provider's own account
// of who acted, not a sender's — and an untrusted account is quarantined like any other. And it
// mints todos only on the webhook's own targets, through the same ResolveWebhookTargets a delivery
// gets (ADR-0022): a pass reading a provider on a webhook's behalf can re-drive that webhook's
// work, never another endpoint's.
//
// The board's received lane is not rung: no card ever appeared for a synthesis (observeReceived),
// so nothing resolves one. The routing decision and any fault are counted as for any persisted
// event, and newly minted work is published to the hub so the owner's agents wake.
// Governing: ADR-0052 Decision 2, ADR-0063.
func (i *Ingest) Redrive(ctx context.Context, s Synthesis) (RedriveOutcome, error) {
	// Re-read the webhook's current row rather than trusting the snapshot the pass loaded: the
	// stored trust list and trust mode can change while the pass runs, and the trust gate must read
	// what is stored now (ADR-0052 Decision 2). The receiver resolves its webhook fresh on every
	// delivery for the same reason. A webhook deleted since the pass listed it has nowhere a todo
	// could go, so the redrive is refused and nothing is recorded.
	wh, err := i.store.WebhookForEndpoint(ctx, s.Webhook.ID, s.Webhook.EndpointID)
	if errors.Is(err, store.ErrNotFound) {
		i.log.Warn("reconcile redrive webhook no longer exists; refused", "webhook", s.Webhook.ID)
		return RedriveOutcome{Refused: true}, nil
	}
	if err != nil {
		return RedriveOutcome{}, fmt.Errorf("reconcile redrive webhook %s: %w", s.Webhook.ID, err)
	}
	headers := http.Header{}
	for k, v := range s.Headers {
		headers[k] = v
	}
	headers.Set(originHeader, originReconcile)
	d := intakeDelivery{
		webhook: wh, key: wh.ID + ":" + idempotencyKey(s.DeliveryID, s.Body),
		body: s.Body, verified: false, verifyDetail: redriveVerifyDetail,
		contentType: "application/json", event: s.Event, headers: headers, origin: originProviderRead,
	}
	adm, err := i.admit(ctx, d)
	if err != nil {
		return RedriveOutcome{}, err
	}
	if adm.refused != "" {
		return RedriveOutcome{Refused: true}, nil
	}
	i.publishCreated(adm.record.Todos)
	return RedriveOutcome{
		Disposition: adm.record.Disposition, Inserted: adm.record.Inserted, Todos: adm.record.Todos,
	}, nil
}
