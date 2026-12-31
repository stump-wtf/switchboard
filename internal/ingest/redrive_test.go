package ingest

// Redrive: the reconcile pass's re-drive of a stranded item, through the shared admission path
// (admit.go). A synthesis is a delivery, not a shortcut (ADR-0052 Decision 2): it is never verified,
// its trust gate reads the webhook's stored list rather than failing closed on an unverified body,
// it mints todos only where a delivery to the same webhook would (ADR-0022), it collapses onto
// itself however many passes re-drive the same update, and a refusal writes nothing so the next pass
// finds the item still stranded. Skip cleanly without SWITCHBOARD_TEST_DATABASE_URL.
//
// Governing: stump.wtf/switchboard#616; ADR-0022, ADR-0052, ADR-0063.

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stump-wtf/switchboard/internal/routing"
	"github.com/stump-wtf/switchboard/internal/store"
)

// redriveGitHub is what the pass hands intake for a GitHub issue row: the forge-shaped body, the
// headers the forge sends with that event, and the pass's delivery id for the item's update.
func redriveGitHub(wh store.Webhook, deliveryID, body string) Synthesis {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("X-GitHub-Event", "issues")
	h.Set("X-GitHub-Delivery", deliveryID)
	return Synthesis{Webhook: wh, DeliveryID: deliveryID, Body: []byte(body), Headers: h, Event: "issues"}
}

// recordedEvent is the one event a delivery or a synthesis recorded, by the idempotency key's suffix.
type recordedEvent struct {
	verified     bool
	verifyDetail string
	trustMode    string
	disposition  string
	headers      map[string]string
	title        string // the first todo's title
}

func eventByKey(t *testing.T, ctx context.Context, pool *pgxpool.Pool, key string) recordedEvent {
	t.Helper()
	var e recordedEvent
	var headers []byte
	if err := pool.QueryRow(ctx, `
		SELECT e.verified, COALESCE(e.verify_detail, ''), e.trust_mode, e.disposition, COALESCE(e.headers, '{}'::jsonb),
		       (SELECT t.title FROM todos t WHERE t.endpoint_id = e.endpoint_id ORDER BY t.created_at, t.id LIMIT 1)
		FROM events e WHERE e.external_id LIKE '%' || $1`, key).
		Scan(&e.verified, &e.verifyDetail, &e.trustMode, &e.disposition, &headers, &e.title); err != nil {
		t.Fatalf("read event %s: %v", key, err)
	}
	if err := json.Unmarshal(headers, &e.headers); err != nil {
		t.Fatalf("decode headers %s: %v", headers, err)
	}
	return e
}

func mustRedrive(t *testing.T, ctx context.Context, ing *Ingest, s Synthesis) RedriveOutcome {
	t.Helper()
	out, err := ing.Redrive(ctx, s)
	if err != nil {
		t.Fatalf("redrive %s: %v", s.DeliveryID, err)
	}
	return out
}

// A synthesis is never verified whatever the webhook's trust mode says, says where it came from, is
// marked as the pass's on the headers the rules read, and passes the trust gate on the webhook's
// stored list: held while the list trusts no one, routed for a trusted account, held again for an
// outsider. The todo is titled like the delivery it stands in for, and marked.
func TestRedriveIsNeverVerifiedAndGatedOnTheStoredList(t *testing.T) {
	ing, pool, ctx, _ := ingestWithLogCapture(t, Config{})
	ing.SetRouter(routing.InProcess{})
	st := store.New(pool)
	_, owner, wh := seedWebhook(t, st, ctx, "github", "signed", "reviews", "tok-redrive-trust", "whsec_redrive_trust")
	// The seeded list is allow_all; start from the fail-closed list a new webhook has.
	setTrust(t, ctx, st, wh, `{"logins":[]}`)
	setRules(t, ctx, st, wh.ID, routing.Config{Default: &routing.Action{Queue: "reviews"}})

	out := mustRedrive(t, ctx, ing, redriveGitHub(wh, "reconcile:issue:7:1", githubIssueBody("opened", "joestump", "joestump")))
	if out.Refused || out.Disposition != store.DispositionQuarantined || !out.Inserted || len(out.Todos) != 1 {
		t.Fatalf("no-list redrive = %+v, want one quarantined todo on the owner", out)
	}
	assertHeld(t, ctx, pool, owner.ID, routing.QuarantineUntrustedActor, `"sender": "joestump"`)

	setTrust(t, ctx, st, wh, `{"logins":["joestump"],"match":"sender"}`)
	out = mustRedrive(t, ctx, ing, redriveGitHub(wh, "reconcile:issue:8:1", githubIssueBody("opened", "joestump", "joestump")))
	if out.Refused || out.Disposition != store.DispositionRouted || !out.Inserted || len(out.Todos) != 1 {
		t.Fatalf("trusted redrive = %+v, want one routed todo", out)
	}
	if ct := out.Todos[0]; ct.New != true || ct.Todo.EndpointID != owner.ID || ct.Todo.Queue != "reviews" {
		t.Fatalf("trusted todo = %+v, want a new todo on the owner's reviews queue", ct.Todo)
	}
	e := eventByKey(t, ctx, pool, "reconcile:issue:8:1")
	if e.verified || e.verifyDetail != redriveVerifyDetail || e.trustMode != "signed" {
		t.Fatalf("event = verified %v, detail %q, trust mode %q; want unverified, the reconcile detail, the webhook's mode",
			e.verified, e.verifyDetail, e.trustMode)
	}
	if e.headers["X-Switchboard-Origin"] != originReconcile || e.headers["X-GitHub-Event"] != "issues" {
		t.Fatalf("headers = %v, want the origin marked reconcile and the forge event kept", e.headers)
	}
	if want := originReconcile + ": Issue #7 opened in o/r"; !strings.HasPrefix(e.title, want) {
		t.Fatalf("title = %q, want the reconcile prefix on the delivery's own title %q", e.title, want)
	}

	// mallory's item: the provider's own account of who acted says outsider, so it is held — the same
	// as a delivery from mallory, with the actor on the trace and the detail.
	out = mustRedrive(t, ctx, ing, redriveGitHub(wh, "reconcile:issue:9:1", githubIssueBody("opened", "mallory", "mallory")))
	if out.Disposition != store.DispositionQuarantined || len(out.Todos) != 1 || out.Todos[0].Todo.Queue != store.QueueQuarantine {
		t.Fatalf("outsider redrive = %+v, want one held todo", out)
	}
	_, tr := eventRow(t, ctx, pool, "reconcile:issue:9:1")
	if tr.Stage != routing.StageTrustGate || tr.Actor == nil || *tr.Actor.Sender != "mallory" || *tr.Actor.SenderTrusted {
		t.Fatalf("outsider trace = %+v, want held at the trust gate with mallory untrusted", tr)
	}
	if n := countWhere(t, ctx, pool, `SELECT count(*) FROM todos WHERE endpoint_id = $1 AND queue <> 'quarantine'`, owner.ID); n != 1 {
		t.Fatalf("work todos = %d, want only the trusted one", n)
	}
}

// However many passes re-drive the same update, intake records it once: the second redrive collapses
// onto the first's event and todos, is reported as not inserted, and rings the doorbell no second
// time. Its routing decision is counted as a redelivery's is on the receiver — one per admission,
// since each was admitted — and no delivery is counted on the board's instrument. An item updated
// again is a new delivery, and rings.
func TestRedriveRepeatCollapsesAndRingsOnce(t *testing.T) {
	ing, hub, pool, ctx, _ := testIngestDeps(t, Config{})
	ing.SetRouter(routing.InProcess{})
	rec := &recordingMetrics{}
	ing.SetMetrics(rec)
	st := store.New(pool)
	_, owner, wh := seedWebhook(t, st, ctx, "github", "signed", "reviews", "tok-redrive-once", "whsec_redrive_once")
	bell, cancel := hub.Subscribe(owner.ID, []string{"reviews"})
	defer cancel()

	first := mustRedrive(t, ctx, ing, redriveGitHub(wh, "reconcile:issue:7:100", githubIssueBody("opened", "joestump", "joestump")))
	second := mustRedrive(t, ctx, ing, redriveGitHub(wh, "reconcile:issue:7:100", githubIssueBody("opened", "joestump", "joestump")))
	if !first.Inserted || second.Inserted || first.Disposition != second.Disposition || len(second.Todos) != 1 ||
		second.Todos[0].Todo.ID != first.Todos[0].Todo.ID || second.Todos[0].New {
		t.Fatalf("first = %+v, second = %+v; want the second collapsed onto the first", first, second)
	}
	if n := countWhere(t, ctx, pool, `SELECT count(*) FROM events WHERE webhook_id = $1`, wh.ID); n != 1 {
		t.Fatalf("events = %d, want one for one update however many passes re-drove it", n)
	}
	// One event, two admissions: the decision is counted once per admission, as a redelivery's is
	// (TestSelfManagedMetricsDedupIsAcceptedOncePerDelivery) — and no delivery is counted on the
	// board's instrument, which only the receiver rings for a card that appeared.
	expectCalls(t, rec, nil, nil, []recordedDecision{{wh.ID, "", actionQueue}, {wh.ID, "", actionQueue}})

	got := waitForTodo(t, bell)
	if got.ID != first.Todos[0].Todo.ID {
		t.Fatalf("doorbell rang %s, want the one todo %s", got.ID, first.Todos[0].Todo.ID)
	}
	select {
	case extra := <-bell:
		t.Fatalf("doorbell rang again for the collapsed redrive: %s", extra.ID)
	default:
	}

	// The item is updated again: a new delivery about a new update, recorded and rung.
	third := mustRedrive(t, ctx, ing, redriveGitHub(wh, "reconcile:issue:7:200", githubIssueBody("edited", "joestump", "joestump")))
	if !third.Inserted || len(third.Todos) != 1 || third.Todos[0].Todo.ID == first.Todos[0].Todo.ID {
		t.Fatalf("new update = %+v, want a new todo", third)
	}
	if got := waitForTodo(t, bell); got.ID != third.Todos[0].Todo.ID {
		t.Fatalf("doorbell rang %s, want the new update's todo %s", got.ID, third.Todos[0].Todo.ID)
	}
}

// ADR-0022, from the pass's side: a synthesis is admitted as the webhook's own, so it fans out to
// the webhook's targets — the owner first, then its routes — and nowhere else. A held synthesis is
// exactly one todo on the owner, whatever the fan-out.
func TestRedriveMintsOnlyWhereADeliveryWould(t *testing.T) {
	ing, pool, ctx, _ := ingestWithLogCapture(t, Config{})
	ing.SetRouter(routing.InProcess{})
	st := store.New(pool)
	h, owner, wh := seedWebhook(t, st, ctx, "github", "signed", "reviews", "tok-redrive-fanout", "whsec_redrive_fanout")
	other := secondEndpoint(t, ctx, st, h.ID, "redrive-f", []string{"reviews"})
	if err := st.AddWebhookRoute(ctx, wh.ID, other.ID, h.ID); err != nil {
		t.Fatalf("route: %v", err)
	}
	stranger, _ := seedEndpoint(t, st, ctx, "redrive-stranger", []string{"reviews"})

	out := mustRedrive(t, ctx, ing, redriveGitHub(wh, "reconcile:issue:7:300", githubIssueBody("opened", "joestump", "joestump")))
	if out.Disposition != store.DispositionRouted || len(out.Todos) != 2 {
		t.Fatalf("routed redrive = %+v, want the owner's and the route's todos", out)
	}
	for i, id := range []string{owner.ID, other.ID} {
		if ct := out.Todos[i]; !ct.New || ct.Todo.EndpointID != id || ct.Todo.Queue != "reviews" {
			t.Fatalf("todo %d = %+v, want a new reviews todo on %s", i, ct.Todo, id)
		}
	}
	if n := countWhere(t, ctx, pool, `SELECT count(*) FROM todos WHERE endpoint_id = $1`, stranger.ID); n != 0 {
		t.Fatalf("a stranger to the webhook holds %d todos, want none", n)
	}

	setTrust(t, ctx, st, wh, `{"logins":["joestump"],"match":"sender"}`)
	out = mustRedrive(t, ctx, ing, redriveGitHub(wh, "reconcile:issue:7:400", githubIssueBody("opened", "mallory", "mallory")))
	if out.Disposition != store.DispositionQuarantined || len(out.Todos) != 1 || out.Todos[0].Todo.EndpointID != owner.ID {
		t.Fatalf("held redrive = %+v, want exactly one todo on the owner", out)
	}
	if n := countWhere(t, ctx, pool, `SELECT count(*) FROM todos WHERE endpoint_id = $1`, other.ID); n != 1 {
		t.Fatalf("fan-out target holds %d todos, want only the routed one", n)
	}
}

// A refusal is not a record. An evaluator that cannot run refuses the delivery, which leaves the
// item stranded — nothing persisted, no decision counted — so the next pass tries again, and the
// retry lands once the fault is gone.
func TestRedriveRefusalWritesNothingAndTheNextPassLands(t *testing.T) {
	ing, pool, ctx, _ := ingestWithLogCapture(t, Config{})
	ing.SetRouter(routing.Unavailable{})
	rec := &recordingMetrics{}
	ing.SetMetrics(rec)
	st := store.New(pool)
	_, _, wh := seedWebhook(t, st, ctx, "github", "signed", "reviews", "tok-redrive-refused", "whsec_redrive_refused")
	setRules(t, ctx, st, wh.ID, routing.Config{Rules: []routing.Rule{
		{ID: "ok", Expr: `true`, Action: routing.Action{Queue: "reviews"}},
	}})
	s := redriveGitHub(wh, "reconcile:issue:7:500", githubIssueBody("opened", "joestump", "joestump"))

	out := mustRedrive(t, ctx, ing, s)
	if !out.Refused || out.Inserted || out.Disposition != "" || len(out.Todos) != 0 {
		t.Fatalf("unavailable redrive = %+v, want refused with nothing recorded", out)
	}
	if n := countWhere(t, ctx, pool, `SELECT count(*) FROM events WHERE webhook_id = $1`, wh.ID); n != 0 {
		t.Fatalf("events = %d, want nothing persisted for a refusal", n)
	}
	if f := rec.takeFaults(); len(f) != 0 {
		t.Fatalf("routing faults = %v, want none: an outage is not a faulted delivery", f)
	}

	// The evaluator is back; the next pass re-drives the same update and it lands.
	ing.SetRouter(routing.InProcess{})
	out = mustRedrive(t, ctx, ing, s)
	if out.Refused || !out.Inserted || out.Disposition != store.DispositionRouted || len(out.Todos) != 1 {
		t.Fatalf("retried redrive = %+v, want it recorded and routed", out)
	}
	// One refusal, one landing, one decision counted — the landing's, not the refusal's.
	if _, _, decisions := rec.snapshot(); len(decisions) != 1 || decisions[0].webhookID != wh.ID || decisions[0].action != actionQueue {
		t.Fatalf("decisions = %+v, want exactly one queue decision on the webhook", decisions)
	}
}

// A webhook whose owner is revoked resolves no target, so there is nowhere a todo could be minted:
// the redrive is refused, nothing is recorded and nothing counted, and the item stays stranded for a
// human to find rather than being dropped as if it had been seen.
func TestRedriveRefusedWhenTheWebhookHasNoTarget(t *testing.T) {
	ing, pool, ctx, _ := ingestWithLogCapture(t, Config{})
	ing.SetRouter(routing.InProcess{})
	rec := &recordingMetrics{}
	ing.SetMetrics(rec)
	st := store.New(pool)
	h, owner, wh := seedWebhook(t, st, ctx, "github", "signed", "reviews", "tok-redrive-notarget", "whsec_redrive_notarget")
	if err := st.RevokeEndpoint(ctx, owner.ID, h.ID); err != nil {
		t.Fatalf("revoke owner: %v", err)
	}

	out := mustRedrive(t, ctx, ing, redriveGitHub(wh, "reconcile:issue:7:700", githubIssueBody("opened", "joestump", "joestump")))
	if !out.Refused || out.Inserted || out.Disposition != "" || len(out.Todos) != 0 {
		t.Fatalf("no-target redrive = %+v, want refused with nothing recorded", out)
	}
	if n := countWhere(t, ctx, pool, `SELECT count(*) FROM events WHERE webhook_id = $1`, wh.ID); n != 0 {
		t.Fatalf("events = %d, want nothing persisted for a refusal", n)
	}
	expectCalls(t, rec, nil, nil, nil)
}

// Only switchboard can mark a body as the pass's. A producer that sends X-Switchboard-Origin itself
// gets it stripped before the rules or the record see it, and its todo is titled as any delivery's.
func TestProducerCannotClaimTheReconcileOrigin(t *testing.T) {
	ing, pool, ctx, _ := ingestWithLogCapture(t, Config{})
	ing.SetRouter(routing.InProcess{})
	st := store.New(pool)
	const secret = "whsec_redrive_claim"
	_, _, wh := seedWebhook(t, st, ctx, "github", "signed", "reviews", "tok-redrive-claim", secret)

	body := githubIssueBody("opened", "joestump", "joestump")
	hdr := map[string]string{
		"X-GitHub-Event": "issues", "X-GitHub-Delivery": "d-claims-reconcile",
		"X-Hub-Signature-256": githubSig(secret, body), originHeader: originReconcile,
	}
	if code := postSelfManaged(ing, "tok-redrive-claim", body, hdr).Code; code != 202 {
		t.Fatalf("marked delivery = %d, want 202", code)
	}
	e := eventByKey(t, ctx, pool, "d-claims-reconcile")
	if !e.verified || e.verifyDetail == redriveVerifyDetail {
		t.Fatalf("producer's event = verified %v, detail %q; want it verified as signed", e.verified, e.verifyDetail)
	}
	if _, claimed := e.headers[originHeader]; claimed {
		t.Fatalf("headers = %v, want the producer's origin claim stripped", e.headers)
	}
	if strings.HasPrefix(e.title, originReconcile+": ") {
		t.Fatalf("title = %q, want a delivery's title, not a synthesis's", e.title)
	}
	// And the pass's own marker does survive, on the pass's record.
	mustRedrive(t, ctx, ing, redriveGitHub(wh, "reconcile:issue:7:600", body))
	if e := eventByKey(t, ctx, pool, "reconcile:issue:7:600"); e.headers[originHeader] != originReconcile {
		t.Fatalf("redrive headers = %v, want the origin marked reconcile", e.headers)
	}
}

// waitForTodo reads the one doorbell ring a test expects, and fails if none comes.
func waitForTodo(t *testing.T, ch <-chan store.Todo) store.Todo {
	t.Helper()
	select {
	case todo := <-ch:
		return todo
	case <-time.After(2 * time.Second):
		t.Fatalf("doorbell did not ring")
		return store.Todo{}
	}
}
