// Package server wires the switchboard HTTP surface: webhooks, the human web UI, the vended MCP
// endpoints (Streamable HTTP; ADR-0017), static assets, and background workers (lease reaper,
// retention pruner, dependency recheck, reconcile pass) — one chi router, one PostgreSQL layer.
//
// @joestump 12/21/2026 - The peer registrar hands the oidc descriptor's two ends (#679).
//
// @joestump 12/25/2026 - Run waits for the requests in flight before it returns (shutdown.go).
package server

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	switchboard "github.com/stump-wtf/switchboard"
	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/auth"
	"github.com/stump-wtf/switchboard/internal/config"
	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/db"
	"github.com/stump-wtf/switchboard/internal/decision"
	"github.com/stump-wtf/switchboard/internal/deps"
	"github.com/stump-wtf/switchboard/internal/ingest"
	mcpsrv "github.com/stump-wtf/switchboard/internal/mcp"
	"github.com/stump-wtf/switchboard/internal/metrics"
	"github.com/stump-wtf/switchboard/internal/notifyhook"
	"github.com/stump-wtf/switchboard/internal/oauthsrv"
	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/reconcile"
	"github.com/stump-wtf/switchboard/internal/relay"
	"github.com/stump-wtf/switchboard/internal/routing"
	"github.com/stump-wtf/switchboard/internal/store"
	"github.com/stump-wtf/switchboard/internal/web"
)

// Run connects to Postgres, migrates, builds the router, and serves until ctx is cancelled.
func Run(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	// Configuration that would otherwise run degraded (a guessable scrape token) fails here, before
	// anything connects or listens.
	if err := cfg.Validate(); err != nil {
		return err
	}
	pool, err := db.Connect(ctx, cfg.DatabaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		return err
	}
	log.Info("database ready")

	// When SWITCHBOARD_SECRET_ENCRYPTION_KEY is set, hold self-managed webhook signing secrets as
	// AES-256-GCM ciphertext at rest (key held outside the DB). A malformed key fails startup loudly
	// rather than silently persisting plaintext. Governing: SPEC-0006 REQ "Switchboard Owns Secrets,
	// Verification, and Idempotency".
	var storeOpts []store.Option
	encryptionEnabled := false
	if key, err := cred.ParseSecretBoxKey(cfg.SecretEncryptionKey); err != nil {
		return err
	} else if len(key) > 0 {
		box, err := cred.NewSecretBox(key)
		if err != nil {
			return err
		}
		storeOpts = append(storeOpts, store.WithSecretCipher(box))
		encryptionEnabled = true
		log.Info("webhook signing secrets encrypted at rest")
	}
	// The logger is what makes a plaintext signing-secret write audible at the moment it happens;
	// without it the store stays silent exactly as before.
	storeOpts = append(storeOpts, store.WithLogger(log))
	st := store.New(pool, storeOpts...)

	// An empty key is a supported configuration, but it must not be a silent one when the deployment
	// is already holding signing secrets in the clear. This covers the webhooks that exist at boot;
	// one created later is caught by the per-write warning in the store, because a startup-only check
	// is correct when it fires and silent when it does not.
	if !encryptionEnabled {
		if n, err := st.CountSignedWebhooks(ctx); err != nil {
			log.Warn("could not check for signed webhooks at startup", "err", err)
		} else if n > 0 {
			log.Warn("webhook signing secrets are stored in plaintext",
				"signed_webhooks", n,
				"reason", "SWITCHBOARD_SECRET_ENCRYPTION_KEY is empty",
				"impact", "anyone who can read the database can read the HMAC signing secrets",
				"fix", "set SWITCHBOARD_SECRET_ENCRYPTION_KEY to a 32-byte key (openssl rand -base64 32)",
			)
		}
	}
	// A human migration 0047 could not attribute is keyed on issuer '', which no login can reach:
	// its owner signs in to a fresh human and finds none of their own agents, endpoints or todos. Said
	// at boot, with the repair, rather than noticed as missing data (ADR-0038, SPEC-0033 REQ "Closing
	// the Audited Surfaces", scenario "Same subject at two issuers").
	if n, err := st.CountIssuerlessHumans(ctx); err != nil {
		log.Warn("could not check for humans without an issuer at startup", "err", err)
	} else if n > 0 {
		log.Warn("humans without an issuer cannot sign in",
			"humans", n,
			"reason", "migration 0047 found no session provenance to attribute them to",
			"impact", "their agents, endpoints and todos are in the database but no login reaches them",
			"fix", "docs/guides/15-upgrading.md — attribute each row: UPDATE humans SET issuer = '<issuer>' WHERE id = '<id>'",
		)
	}
	// The ingest Hub is the accept-path's lossy, in-process new-todo doorbell (ingest.Hub); the
	// production channel push to live MCP sessions flows through the store doorbell hook wired below.
	// (The stdio adapter and the /agent REST surface — and their agentapi.Hub — were retired in the
	// SPEC-0014 cutover; MCP is served exclusively over HTTP at /mcp/{endpoint}.)
	hub := ingest.NewHub()
	authr, err := auth.New(ctx, cfg, st, log)
	if err != nil {
		return err
	}
	webh, err := web.New(st, cfg, log)
	if err != nil {
		return err
	}
	// Enable the SPEC-0013 Personas view only when the capability flag is on (ADR-0023: personas
	// are an advanced surface, hidden by default — the flag flip brings the rail entry, the
	// /personas routes, and the vend wizard's persona slot back).
	// Governing: SPEC-0013 REQ "Personas View" (capability-gated), ADR-0023 REQ "Feature Flags
	// Hide Advanced Surfaces".
	webh.SetPersonasEnabled(cfg.PersonasEnabled)
	// Feed the web SSE hub from committed transitions (process-local publish hooks): todo
	// lifecycle changes, newly accepted inbound events, and endpoint last-seen stamps become
	// the SPEC-0013 typed event stream. Best-effort by design: the hub drops on full buffers
	// and PostgreSQL stays authoritative. Governing: SPEC-0012 REQ "Live Updates via SSE",
	// SPEC-0013 REQ "Live Updates and Toasts".
	//
	// Committed todo transitions have three consumers, each subscribed on its own with
	// AddTodoTransitionHook: the web board and the A2A task streams (ADR-0021, SPEC-0018) here, and the
	// A2A push dispatcher once the metrics registry exists (startPushDispatcher, below). They share the
	// one hook rather than each detecting transitions for itself — SPEC-0018's design decision
	// "Streaming reuses the existing doorbell commit hook" — and are called in the order they were
	// added. Governing: SPEC-0018 REQ "Streaming via SendStreamingMessage and SubscribeToTask".
	a2aStreams := a2a.NewStreamHub(log)
	st.AddTodoTransitionHook(webh.PublishTodoTransition)
	st.AddTodoTransitionHook(a2aStreams.Observe)
	st.SetEventHook(webh.PublishEventReceived)
	st.SetEndpointSeenHook(webh.PublishEndpointSeen)

	// The MCP mount owns live Streamable HTTP sessions; Close tears them (and their goroutines)
	// down on shutdown. Governing: SPEC-0014 REQ "Concurrency Safety".
	mcph := mcpsrv.New(st, log)
	// The instance's deciders, so the MCP rule verbs validate {"decider": "…"} actions against
	// the judges that actually run (the same list every routing grant carries).
	mcph.SetDeciders(cfg.DeciderNames())
	defer mcph.Close()
	// The externally-reachable origin the webhook self-management verbs build ingest URLs from
	// (SPEC-0006 create_webhook/rotate_webhook return an ingest_url).
	mcph.SetBaseURL(cfg.BaseURL)
	// ADR-0023: the A2UI resource surface is an advanced capability — registered on live sessions
	// only when the flag is on; a default deployment's tools/list and resources/list never show it.
	mcph.SetA2UIEnabled(cfg.A2UIEnabled)
	// SPEC-0034 REQ-5: deriving an attempt summary from result is an operator opt-in, off by default.
	mcph.SetAttemptSummaryFromResult(cfg.AttemptSummaryFromResult)
	// SPEC-0032 REQ-1: accepting a caller-supplied secret for a minted-origin webhook is an operator
	// opt-in too, off by default. Provider-origin types (stripe, slack) take one either way, because
	// those sign with a secret only the provider knows.
	mcph.SetAllowSuppliedSecret(cfg.WebhookAllowSuppliedSecret)
	// Same committed-transition publish source as the web SSE hub, one consumer per surface:
	// the store's doorbell hook fans verified todo creations out to in-scope MCP sessions as
	// notifications/claude/channel doorbells. Governing: SPEC-0014 REQ "Channels Push over the
	// HTTP Stream", SPEC-0011 (push semantics; queue stays the ledger). The doorbellGate is
	// shared with the todo_ready LISTEN loop below so the two wakeup paths (in-process hook,
	// in-database notification) never double-ring the same todo.
	doorbells := newDoorbellGate(doorbellGateTTL)
	wireDoorbells(st, doorbells, mcph.PublishTodoReady)
	// SPEC-0024 notify hooks: the verbs validate every hook URL with the shared SSRF guard, built once
	// here with the operator's http opt-in, CIDR allowlist and this server's own listen address, so
	// the dispatcher can reuse the same Validator. Both risky knobs are off by default and WARN when
	// on. Governing: SPEC-0024 REQ-1, REQ-3; design.md "Configuration".
	hookValidator, hookAllow, err := notifyHookValidator(cfg)
	if err != nil {
		return err // Validate already refused a malformed list; kept for defence in depth
	}
	mcph.SetNotifyHooks(mcpsrv.NotifyHookConfig{Store: st, Validator: hookValidator, Max: cfg.NotifyHookMax})
	switch {
	case cfg.NotifyHookMax == 0:
		log.Info("notify hooks disabled", "reason", "SWITCHBOARD_NOTIFY_HOOK_MAX=0")
	case !encryptionEnabled:
		log.Warn("notify hooks unavailable", "reason", "SWITCHBOARD_SECRET_ENCRYPTION_KEY is empty",
			"impact", "create_notify_hook and rotate_notify_hook are refused; a hook secret is never stored in plaintext")
	}
	if cfg.A2ACardFetchAllowCIDRs != "" {
		// Its own list, set or not beside the notify-hook one: same blast radius, same warning. (The
		// fallback case is warned below, under the notify-hook line that would understate it.)
		log.Warn("a2a peer card fetch SSRF allowlist is set", "cidrs", cfg.A2ACardFetchAllowCIDRs,
			"impact", "every tenant can point a peer card URL at these ranges")
	}
	if len(hookAllow) > 0 {
		log.Warn("notify hook SSRF allowlist is set", "cidrs", cfg.NotifyHookAllowCIDRs,
			"impact", "every tenant can point a notify hook at these ranges")
		if cfg.A2ACardFetchAllowCIDRs == "" {
			// The fallback (config.CardFetchAllowCIDRs): say so, because the line above understates
			// what the list opens once peers exist.
			log.Warn("a2a peer card fetches use the notify-hook SSRF allowlist",
				"impact", "every tenant can also point a peer card URL at these ranges; set SWITCHBOARD_A2A_CARD_FETCH_ALLOW_CIDRS to split them")
		}
	}
	if cfg.PushAllowHTTP {
		log.Warn("plain http push and notify hook targets are allowed", "reason", "SWITCHBOARD_PUSH_ALLOW_HTTP=1",
			"impact", "notifications travel unencrypted; never enable in production")
	}
	// Revoking an endpoint in the web UI also closes its live notification streams promptly
	// (SPEC-0014 scenario "Revocation closes live streams").
	webh.SetEndpointRevokedHook(mcph.CloseEndpointSessions)
	// Editing an endpoint's default lease in the web UI re-registers the lease-bound tools on its
	// live MCP sessions, so their descriptions state the new default (ADR-0043).
	webh.SetEndpointLeaseChangedHook(mcph.RefreshEndpointLease)
	icfg := ingest.Config{Deciders: cfg.DeciderNames()}.Normalized()
	ing := ingest.New(st, hub, log, icfg)
	// Ephemeral received-lane instrumentation (SPEC-0015 REQ "Patch Panel Board"): the receivers
	// report in-flight deliveries — arrival, redacted rejection, dedup collapse — so the board's
	// received lane renders the moment of verification live. SSE-only; nothing new is persisted,
	// and the SPEC-0001 rejection doctrine is unchanged.
	ing.SetInstrument(webh)

	// Issue-dependency holds (issue #583): intake asks the tracker whether the issue a delivery is
	// about waits on any open issue, and a delivery that closes an issue releases whatever was waiting
	// behind it. The read goes through each webhook's own stored connection (an address and a
	// read-only credential its owner configured, never anything the payload names), and every unknown
	// answer fails open: an instance with no connection wired holds nothing and behaves as it did
	// before. The sweep below is the safety net for what no webhook announces — a dependency link
	// added or removed, or a blocker reopened after its dependent was released.
	depChecker := deps.New(st, log, deps.Config{}, deps.NewResolver(st))
	ing.SetDependencyGate(depChecker)
	go recheckDependents(ctx, depChecker, depChecker.RecheckInterval(), log)

	// Prometheus metrics (SPEC-0023, ADR-0028): one dedicated registry for the process. The store
	// and the ingest receivers increment their lifecycle and routing counters inline, after commit,
	// through the narrow seams they declare (store.Metrics, ingest.Metrics); scrape-time collectors
	// register on mtr.Registry(). GET /metrics is mounted in newRouter behind the scrape token.
	// Governing: SPEC-0023 REQ-1, REQ-3, REQ-4; design.md "Shape".
	mtr := metrics.New(metrics.Options{Log: log})
	st.SetMetrics(mtr)
	ing.SetMetrics(mtr)
	mtr.RegisterQueueStats(st) // REQ-2 queue-liveness gauges, computed at scrape time
	// The endpoint card reads its "rejected before intake" count from the same ledger /metrics
	// exposes, so the card and a scrape can never disagree (ADR-0051, issue #612). A webhook folded
	// into the cardinality overflow bucket reports nothing rather than another webhook's number.
	webh.SetPreIntakeRejectReader(func(webhookID string) (int, int, bool) {
		totals := mtr.PreIntakeRejects(webhookID)
		return int(totals.Total), int(totals.ByReason[metrics.RejectReasonRateLimited]), totals.Tracked
	})
	// The reconcile pass (issue #616, ADR-0063): every SWITCHBOARD_RECONCILE_INTERVAL it reads each
	// provider-connected webhook's recently-updated items from that webhook's own stored connection
	// and re-drives the ones intake never recorded — synthesized as forge-shaped deliveries and
	// admitted by the same trust gate, rules and transaction above, so they can mint work only where
	// a delivery to that webhook would (ADR-0022). It is a dry run until the operator sets
	// SWITCHBOARD_RECONCILE_APPLY, so it is safe before any read token exists (#615), and it starts
	// after mtr exists so its counters land in the process registry. The origin allowlist is the one
	// the address was stored under, re-checked at read time.
	reconciler := reconcile.New(st, ing, log, reconcile.Config{Apply: cfg.ReconcileApply}, cfg.ProviderReadOrigins())
	reconciler.SetMetrics(mtr)
	if cfg.ReconcileApply {
		log.Warn("reconcile pass will re-drive stranded items", "reason", "SWITCHBOARD_RECONCILE_APPLY=1",
			"interval", cfg.ReconcileIntervalOrDefault(),
			"impact", "an item the provider updated and intake never recorded is synthesized from a provider read and admitted through its webhook's trust gate and rules")
	} else {
		log.Info("reconcile pass running as a dry run", "reason", "SWITCHBOARD_RECONCILE_APPLY is unset",
			"interval", cfg.ReconcileIntervalOrDefault(), "impact", "stranded items are logged and counted, not re-driven")
	}
	go reconcileLoop(ctx, reconciler, cfg.ReconcileIntervalOrDefault(), log)

	// The delivery dispatcher subscribes to the store's ready hook: sender-gated creations and
	// requeues, fired once per transition on the instance that performed it. It is deliberately NOT
	// behind the doorbellGate above: that gate suppresses re-rings of the channel doorbell for a
	// minute, and a requeue inside that window must still reach a hook (SPEC-0024 REQ-6). With the
	// ceiling at 0 nothing subscribes, so existing hooks receive nothing (the REQ-1 kill switch).
	// It is started after mtr exists so it counts into the process registry (REQ-11).
	startNotifyDispatcher(ctx, st, hookValidator, cfg.NotifyHookMax, mtr, log)
	if cfg.NotifyHookMax > 0 {
		wireNotifyHookMetrics(webh, mtr)
	}
	// The agent-relay trigger and its delivery worker (SPEC-0040 REQ-1, REQ-4) branch at the same
	// ready hook, beside the dispatcher, and stop on this same lifecycle context. Its sender is the
	// message/send POST (SPEC-0040 REQ-2), behind the same SSRF guard the notify hooks use.
	// A delivery failure against a peer is the third card-refresh trigger (SPEC-0039 REQ "Card
	// Cache and Refresh"): the peer may have moved, and its card is where the new url would be.
	// peerGuard is also handed to the router, so its registration path refreshes through the
	// very guard the relay failed against.
	peerGuard := newPeerGuard(cfg, log)
	cardRefresher := newPeerRefresher(st, peerGuard, nil, cfg, log)
	relaySender := relayPoster(cfg.BaseURL, hookValidator, st)
	relayTrigger := startRelayWorker(ctx, cfg, relaySender, st, mtr, log,
		refreshAfterRelayFailure(cardRefresher, log), cardRefresher)

	// The decider runner branches at the same ready hook, beside the relay and the notify-hook
	// dispatcher: a todo a routing rule's {"decider": "…"} action minted on a decider's reserved
	// queue is claimed, asked the decider's provider, and its configured actions executed
	// through its service adapters with the decider's own credentials. With no deciders
	// configured — the default — nothing subscribes and no rule can target a judge.
	deciderRunner := startDeciders(ctx, cfg, st, log)
	// The A2A push delivery dispatcher (SPEC-0019) is the third subscriber to the store's
	// committed-transition hook, beside the web board and the A2A task streams added above. It is
	// started after mtr exists so its counters land in the process registry, and runs on this same
	// lifecycle context.
	pushDisp := startPushDispatcher(ctx, cfg, st, hookValidator, mtr, log)
	r := newRouter(routerDeps{
		st:          st,
		peerGuard:   peerGuard,
		peerRefresh: cardRefresher,
		cfg:         cfg,
		authr:       authr,
		webh:        webh,
		ing:         ing,
		mcp:         mcph,
		// The A2A task surface (ADR-0021, SPEC-0018) authenticates against the SAME vended-endpoint
		// credential the MCP surface uses — *store.Store satisfies both EndpointStore interfaces, so an
		// A2A call and an MCP call resolve a credential identically. Its method handlers are registered
		// here, at wiring time, over the foundation's stubs. a2aStreams is the committed-transition
		// fan-out the streaming methods ride (subscribed to the store's transition hook above).
		a2a:     newA2ASurface(st, log, cfg, hookValidator, a2aStreams),
		oauth:   oauthsrv.New(st, cfg.BaseURL, log),
		friends: newFriendIntake(st, authr, log),
		metrics: mtr,
		ping:    pool.Ping,
		log:     log,
	})
	// (The operator API is mounted inside newRouter — the route table's single owner.)

	// The reaper also enforces vend-time credential lifetimes: an endpoint whose expires_at has
	// passed is flipped to revoked in the store and its live MCP sessions are torn down through the
	// SAME CloseEndpointSessions path the web UI's revoke uses — expiry IS revocation, not a
	// parallel lifecycle. Governing: SPEC-0016 REQ "Credential Lifetime", ADR-0019.
	//
	// The sweep's receiver list is Receivers, not AttachedEndpoints: only endpoints with a session
	// here AND effectively in, so an out endpoint's todos are neither selected nor charged while
	// its agent is away (SPEC-0022 REQ-5 "Held Doorbells", ADR-0027).
	go reaper(ctx, &relayReapStore{Store: st, poster: relaySender}, log, mcph.CloseEndpointSessions, mcph.PublishTodoReady, mcph.Receivers, reapInterval)
	// Retention pruner: the periodic task SPEC-0004 mandates so events and terminal todos cannot
	// grow unbounded. Same lifecycle pattern as the reaper — context-managed, exits on shutdown.
	go pruner(ctx, st, log, pruneInterval)
	// todo_ready LISTEN loop (SPEC-0004 "In-Database Wakeups via LISTEN/NOTIFY"): the consumer
	// for the pg_notify the store already emits on every committed enqueue. Each notification
	// nudges the web SSE hub (count regions re-render from the database) and re-rings the MCP
	// channel doorbell for push-eligible pending todos owned by the endpoint the notification
	// names — so wakeups no longer depend on this process's HTTP-path store hooks alone.
	// Context-managed like the reaper; reconnects with backoff inside (listen.go).
	//
	// The payload is "<endpoint_id>:<queue>" (store.TodoReadyPayload, ADR-0022). nudgeDoorbells
	// parses it and scopes its read to that endpoint. The web SSE nudge wants only the queue name:
	// its count regions re-render from the database under the viewing human's own session scope, so
	// it is told WHICH queue moved, never whose todo moved.
	go listenTodoReady(ctx, cfg.DatabaseURL, log, func(nctx context.Context, payload string) {
		queue := payload
		if _, after, ok := strings.Cut(payload, ":"); ok {
			queue = after
		}
		webh.PublishQueueNudge(queue)
		nudgeDoorbells(nctx, st, doorbells, mcph.PublishTodoReady, payload, log)
	})
	// Endpoint presence (SPEC-0022 REQ-5 "Held Doorbells", ADR-0027): every presence write notifies
	// endpoint_presence with the endpoint id; this loop refreshes the MCP handler's cached copy for
	// that endpoint, so an out endpoint on another instance holds its doorbells here within seconds.
	// The timer is the fallback for a notification this instance never received.
	//
	// The payload is a bare endpoint id after a presence write — refresh, then evaluate that
	// endpoint now — or a claimed transition's broadcast "<id>|<to>|<changed_at>|<reason>", on
	// which a return also delivers this instance's clock-in digest (presence_evaluator.go).
	evaluator := newPresenceEvaluator(st, log, onReturn(ctx, mcph, relayTrigger))
	go listenEndpointPresence(ctx, cfg.DatabaseURL, log, func(nctx context.Context, payload string) {
		onPresenceNotification(nctx, payload, mcph, evaluator)
	})
	go presenceRefresher(ctx, log, func(rctx context.Context) { mcph.RefreshPresence(rctx) }, presenceRefreshInterval)
	// Presence transition evaluator (SPEC-0022 REQ "Clock-In Digest", ADR-0027): claims the
	// out-to-in and in-to-out changes nobody triggered — a shift start, an override expiry —
	// once across instances, by a conditional update of presence_seen. The claimant logs it and,
	// for a return, sends its digest; the broadcast above tells every other instance to.
	go runPresenceEvaluator(ctx, evaluator, presence.MinEvaluateInterval)

	srv := &http.Server{Handler: r, ReadHeaderTimeout: 5 * time.Second}
	// Every long-lived stream ends when the shutdown begins; left open, any one of them would hold
	// it for the whole grace (shutdown.go). A new kind of stream needs a line here.
	srv.RegisterOnShutdown(webh.CloseStreams)
	srv.RegisterOnShutdown(mcph.CloseStreams)
	srv.RegisterOnShutdown(a2aStreams.CloseStreams)
	ln, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return err
	}

	log.Info("switchboard listening", "addr", cfg.Addr, "base_url", cfg.BaseURL,
		"oidc", cfg.OIDCConfigured(), "dev_login", cfg.DevLogin, "metrics", cfg.MetricsToken != "")
	if err := serve(ctx, srv, ln, shutdownGrace, log); err != nil {
		return err
	}
	// The HTTP surface is down and its requests are answered; let the relay worker finish the
	// attempt it is on before the process goes, so a relay is not cut off mid-dial (SPEC-0040 REQ-4).
	if relayTrigger != nil {
		relayTrigger.Stop()
	}
	// The decider runner's staged todos settle the same way before the process goes: a notice
	// already claimed closes, and one still staged stays pending for the next instance.
	if deciderRunner != nil {
		deciderRunner.Stop()
	}
	// Let the push dispatcher's workers finish before the process goes (SPEC-0019 REQ
	// "Concurrency Safety"): Run returns once every worker has exited, joining any attempt in
	// flight and its bounded backoff wait.
	<-pushDisp.Stopped()
	return nil
}

// wireNotifyHookMetrics counts an operator disable from the endpoint card as
// switchboard_notify_hooks_disabled_total{reason="operator"}. Run calls it only when the dispatcher
// runs (ceiling > 0), after startNotifyDispatcher has created the series at zero. Initialising them
// again here is idempotent, so the server suite can drive exactly this wiring on its own.
// Governing: SPEC-0024 REQ-11.
func wireNotifyHookMetrics(webh *web.Handler, mtr *metrics.Metrics) {
	mtr.InitNotifyHookSeries()
	webh.SetNotifyHookDisabledCounter(func() { mtr.NotifyHookDisabled(metrics.NotifyDisabledByOp) })
}

// routerDeps carries the wired components newRouter assembles into the HTTP surface. Extracted from
// Run so tests can build the REAL route table (auth grouping included) without a database.
type routerDeps struct {
	st      *store.Store
	cfg     config.Config // capability gates (ADR-0023): personas / A2A / A2UI / API token
	authr   *auth.Authenticator
	webh    *web.Handler
	ing     *ingest.Ingest
	mcp     *mcpsrv.Handler             // the Run-wired MCP handler (doorbell + revocation hooks attached)
	a2a     *a2a.Handler                // the A2A JSON-RPC task surface (ADR-0021, SPEC-0018); same vended-endpoint auth as MCP
	oauth   *oauthsrv.Handler           // OAuth AS surface: discovery metadata + dynamic client registration (ADR-0019)
	friends *friendIntake               // A2A friend-request intake (OIDC-provenance authenticated)
	metrics *metrics.Metrics            // SPEC-0023 metric surface; nil leaves GET /metrics closed (401)
	ping    func(context.Context) error // /healthz DB probe
	log     *slog.Logger
	// rulesRouter overrides the evaluator the human API's rule routes use (tests install
	// routing.InProcess); nil shares the MCP handler's sandbox. See apiRulesRouter.
	rulesRouter routing.Router
	// writeRL overrides the operator API's per-human write limiter; a DB suite installing a
	// deterministic clock on it can assert 429s without racing bucket refill against runner speed
	// (issue #598). nil keeps the production default.
	writeRL *rateLimiter
	// peerGuard overrides the operator API's peer-card SSRF guard (api_a2a_peers.go). A DB suite
	// installs a validator with an injected resolver to drive the private-address refusal
	// deterministically; nil keeps the production guard built from cfg.
	peerGuard *push.Validator
	// peerFetch overrides the API's card fetcher wholesale (the dial seam); nil builds it on the guard.
	peerFetch *a2a.CardFetcher
	// peerRefresh overrides the card refresher wholesale (api_a2a_peers.go). Nil builds it on the
	// guard, the fetcher and the configured TTL.
	peerRefresh *a2a.Refresher
}

// newRouter builds the full switchboard route table. Route grouping is the security baseline:
// everything not explicitly registered as a public route sits behind bearer auth (/mcp) or
// auth.RequireHuman (the web UI, including the Board landing at GET /).
// Governing: SPEC-0012 REQ "Screen Set and Routes", REQ "Authentication Boundary";
// SPEC-0013 REQ "Information Architecture and Navigation".
func newRouter(d routerDeps) chi.Router {
	// The Quarantine view's actions release and discard through the same intake service that holds
	// deliveries, so reroutes use the receiver's own router and grant (SPEC-0026 REQ-7, REQ-9).
	// Without one (route-table tests build the router bare) the actions answer "unavailable".
	if d.webh != nil && d.ing != nil {
		d.webh.SetQuarantineService(d.ing)
	}
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)
	// Governing: SPEC-0001/0005/0006/0007/0008/0012 REQ "Security headers on all responses". Applied
	// as the outermost app middleware so every surface (webhook, /agent, MCP, web, errors) carries them.
	r.Use(secureHeaders)

	// Rate limiters (SPEC-0001 inbound webhook; SPEC-0009 persona card). The inbound webhook gets an
	// IP throttle; the durable queue stays the source of truth, so throttling only bounds abuse, never
	// drops work — but that last clause only holds for senders that retry a 429, and some (Gitea
	// deliveries among them) do not, so the rate and burst are operator settings (#586):
	// SWITCHBOARD_WEBHOOK_RATE_RPS / SWITCHBOARD_WEBHOOK_BURST, defaulting to the old hardcoded
	// 10/20. The vended MCP surface carries its own per-endpoint limiter inside internal/mcp.
	webhookRL := newRateLimiter(d.cfg.WebhookLimiterBounds())
	// A throttled delivery never reaches a receiver, so the limiter is the only place it can be
	// counted: the hook attributes the 429 to the webhook the URL names, from the pairing the
	// receiver recorded when it last resolved that token (ingest rejects.go, ADR-0051).
	if d.ing != nil {
		webhookRL.onReject = d.ing.ObserveThrottled
	}
	// Public A2A Agent Card endpoint (SPEC-0009): per-IP throttle to blunt enumeration of persona ids.
	// RECOMMENDED default is 60 req/min ≈ 1 req/s; burst 30 absorbs legitimate discovery tooling.
	cardRL := newRateLimiter(1, 30)

	// Static assets + health.
	r.Handle("/static/*", staticHandler())
	r.Get("/healthz", func(w http.ResponseWriter, req *http.Request) {
		// The build version rides the response header so an operator can confirm which build is
		// running over HTTP — the Upgrading guide's verify step — without a shell in the container.
		// The body stays bare "ok": existing probes match on it, and a plain-text "ok" is honest
		// about a probe that only answers liveness. An unstamped (go build without -ldflags) build
		// carries "dev"; an empty Version (test harnesses) omits the header rather than sending "".
		if d.cfg.Version != "" {
			w.Header().Set("X-Switchboard-Version", d.cfg.Version)
		}
		if err := d.ping(req.Context()); err != nil {
			http.Error(w, "db down", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})

	// Prometheus scrape endpoint (ADR-0028; SPEC-0023 REQ-1). An operator surface, not an agent one,
	// so it sits outside every endpoint-scoped and human-session group and authenticates with its own
	// credential class: the dedicated scrape token (SWITCHBOARD_METRICS_TOKEN), compared in constant
	// time inside the handler. A vended endpoint token, an OAuth access token, and a session cookie
	// all get the same 401 with an empty body as no credential at all, and an unset token closes the
	// endpoint outright. GET-only, no request body is read, and a per-IP throttle bounds probing —
	// a real scraper asks once every 15-60s, so 1 req/s with burst 20 never touches it.
	// Governing: SPEC-0023 REQ-1 "The endpoint", design.md "Auth".
	metricsRL := newRateLimiter(1, 20)
	r.With(metricsRL.middleware).Method(http.MethodGet, "/metrics", d.metrics.Handler(d.cfg.MetricsToken))

	// Inbound ingestion (verified per-provider; ADR-0003). MaxBytesReader inside each receiver
	// bounds the body to 5 MiB → 413 before HMAC verification (SPEC-0001). Stripe/Slack add a
	// replay window over the signed timestamp; GitHub's scheme signs no timestamp, so none is
	// fabricated (SPEC-0001 REQ "Replay-Window Enforcement for Timestamped Signatures").
	r.Group(func(wr chi.Router) {
		wr.Use(webhookRL.middleware)
		// Agent self-managed webhooks (SPEC-0006): the ingest_url create_webhook/rotate_webhook hand
		// back. The unguessable 128-bit path token routes to exactly one webhook; an unknown token
		// 404s. Delivery → dedup → todo. Governing: ADR-0012.
		wr.Post("/webhooks/w/{token}", d.ing.SelfManaged)
	})
	r.Post("/dev/todos", d.ing.DevCreateTodo)

	// Public A2A Agent Card endpoint (ADR-0009; SPEC-0009). A2A-flag-gated (ADR-0023: the whole
	// A2A surface is advanced and hidden unless SWITCHBOARD_A2A=1). This is a DELIBERATE public route — the
	// only one in the personas capability — registered outside auth.RequireHuman: A2A discovery
	// requires peers to read a persona's card before any friendship exists, and the card grants
	// nothing, exposing only owner-approved discovery metadata (name, description, derived skills,
	// owner display name). It is served ONLY for personas the owner marked discoverable; every other
	// slug 404s without leaking existence. GET-only (a state-changing method 405s at the router), per
	// the read-only requirement, with a per-IP throttle and a default-src 'none' CSP set in the
	// handler. Governing: SPEC-0009 REQ "Well-Known Card Endpoint", REQ "Discoverability Is
	// Owner-Controlled", "Security Requirements → Authentication / Rate Limiting".
	if d.cfg.A2AEnabled {
		r.With(cardRL.middleware).Get("/a/{persona_id}/.well-known/agent-card.json", d.webh.AgentCard)
	}

	// OAuth authorization-server surface (ADR-0019; SPEC-0016): RFC 8414 AS metadata, RFC 9728
	// protected-resource metadata per MCP mount, and RFC 7591 dynamic client registration. All three
	// are DELIBERATELY public — discovery documents are how an unauthenticated MCP client learns to
	// authorize at all, and DCR is anonymous by design (public clients + PKCE; the flow's human gate
	// is the consent screen behind the session, not registration). The metadata GETs read nothing
	// from the store; registration validates every field (exact redirect-URI rules) and its body is
	// bounded at 64 KiB — a registration is a handful of URIs and a name, never a blob. One per-IP
	// throttle covers the surface, same limiter shape as the other public groups.
	// Governing: SPEC-0016 REQ "Protected Resource Metadata", REQ "Authorization Server Metadata",
	// REQ "Dynamic Client Registration", "Security notes" (rate limiting on /oauth/* consistent with
	// the existing limiter).
	oauthRL := newRateLimiter(5, 20)
	r.Group(func(or chi.Router) {
		or.Use(oauthRL.middleware)
		or.Get(oauthsrv.ASMetadataPath, d.oauth.ASMetadata)
		or.Get(oauthsrv.ProtectedResourcePrefix+"/mcp/{endpoint}", d.oauth.ProtectedResourceMetadata)
		or.Get(oauthsrv.ProtectedResourcePrefix+"/api", d.oauth.OperatorResourceMetadata)
		or.With(maxBytes(64<<10)).Post(oauthsrv.RegisterPath, d.oauth.Register)
		// The token endpoint (SPEC-0016 REQ "Token Issuance And Refresh") is public like the rest of
		// the AS surface: clients are public (no client secret), so the proof is PKCE possession on
		// the code grant and the rotating refresh token on the refresh grant — never a session. Same
		// per-IP throttle, same 64 KiB bound (a token request is a handful of short form fields).
		or.With(maxBytes(64<<10)).Post(oauthsrv.TokenPath, d.oauth.Token)
		// The device-authorization endpoint (RFC 8628, issue #308) is public like the rest of the
		// AS surface: it only mints a PENDING request bound to a registered client — no principal,
		// no grant — and the human gate is the consent screen behind the session, never here. Same
		// per-IP throttle, same 64 KiB bound.
		or.With(maxBytes(64<<10)).Post(oauthsrv.DeviceAuthorizationPath, d.oauth.DeviceAuthorization)
	})

	// Vended MCP endpoints over Streamable HTTP (ADR-0017; SPEC-0014). Bearer auth, per-endpoint
	// rate limit, and the 1 MiB body cap all live inside the package's own middleware stack.
	// The handler is Run-wired (doorbell + revocation hooks) and passed in — never constructed here.
	r.Mount("/mcp", d.mcp.Routes())

	// The operator API (ADR-0023 registration-vends-everything) rides the same OAuth model as
	// everything else: its bearer is an operator OAuth grant (resource = base + "/api") resolved
	// to the signed-in human. No static token — the CLI performs the OAuth flow gh-style.
	// Governing: ADR-0023 REQ "Registration Vends the Whole Happy Path"; ADR-0019.
	api := newAPIHandler(d.st, d.cfg.BaseURL, d.log, apiRevokeHook(d), d.cfg.DeciderNames())
	api.rules.Router = apiRulesRouter(d)
	api.webhooks.AllowSuppliedSecret = func() bool { return d.cfg.WebhookAllowSuppliedSecret }
	api.endpointLeaseChanged = apiLeaseHook(d)
	api.providerReadOrigins = d.cfg.ProviderReadOrigins()
	if len(api.providerReadOrigins) > 0 {
		d.log.Warn("provider read origin allowlist is set", "origins", d.cfg.ProviderReadAllowedOrigins,
			"note", "a webhook's provider base url outside these origins is refused")
	}
	if d.writeRL != nil {
		api.writeRL = d.writeRL
	}
	// The peer-card guard (SPEC-0039 REQ "Peer Registration"): the operator's http opt-in, listen
	// addresses and the CIDR allowlist that lets a homelab register a peer on a private range.
	// Run already refuses to start on a malformed list, so a parse failure here (a bare test
	// router) keeps the guard without the allowlist rather than failing the route table.
	api.peerGuard = d.peerGuard
	if api.peerGuard == nil {
		api.peerGuard = newPeerGuard(d.cfg, d.log)
	}
	api.peerFetch = d.peerFetch
	api.peerRefresh = d.peerRefresh
	if api.peerRefresh == nil {
		api.peerRefresh = newPeerRefresher(d.st, api.peerGuard, api.peerFetcher(), d.cfg, d.log)
	}
	// The SPEC-0039 peer verbs (mcp/a2a_peers.go) ride the API's own register/list/refresh paths.
	if d.mcp != nil {
		d.mcp.SetPeerManager(api.peerManagerFor())
	}
	// The board's refresh form and its TTL check ride the API's one refresh path.
	d.webh.SetPeerRefresher(api.peerRefresh)
	// The board's register form rides the API's one registration path (web.PeerRegistrar), so
	// the two surfaces cannot disagree about what a registration is.
	d.webh.SetPeerRegistrar(func(ctx context.Context, humanID string, req web.PeerRegistrationRequest) (web.PeerRegistrationResult, error) {
		out, err := api.registerPeer(ctx, humanID, registerPeerIn{
			CardURL: req.CardURL, Name: req.Name, Queues: req.Queues,
			Auth: &registerPeerAuthIn{
				Scheme: req.AuthScheme, Header: req.AuthHeader, Secret: req.AuthSecret,
				ClientID: req.AuthClientID, TokenURL: req.AuthTokenURL,
			},
		})
		if err != nil {
			var refused *peerRefusal
			if errors.As(err, &refused) {
				return web.PeerRegistrationResult{}, &web.PeerRefusal{Msg: refused.msg}
			}
			if errors.Is(err, errPeerUnavailable) {
				// Already logged by reason; the board answers 503, like the operator API.
				return web.PeerRegistrationResult{}, web.ErrPeerUnavailable
			}
			return web.PeerRegistrationResult{}, err
		}
		return web.PeerRegistrationResult{
			EndpointID: out.Endpoint.ID, Slug: out.Endpoint.Slug, State: out.Endpoint.State,
			Transport: out.Endpoint.Transport, MCPURL: out.Endpoint.MCPURL, Token: out.Endpoint.Token,
			Queues: out.Endpoint.Queues, Verbs: out.Endpoint.Verbs, AgentName: out.Agent.Name,
			CardName: out.Card.Name, CardDesc: out.Card.Description, CardWorkURL: out.Card.URL,
			AuthScheme: out.AuthScheme, AuthSecret: out.AuthSecret,
			ClientID: out.ClientID, TokenURL: out.TokenURL,
		}, nil
	})
	r.Mount("/api/v1", api.Routes())

	// Native A2A task RPC surface (ADR-0021; SPEC-0018) mounted per vended endpoint at
	// /a2a/{endpoint}. A2A-flag-gated (ADR-0023): hidden unless SWITCHBOARD_A2A=1. It is a SECOND wire protocol over the same authorized relationship the MCP
	// surface serves: the same bearer credential, resolved the same way, gates both — an A2A caller
	// without a valid vended-endpoint credential is rejected identically to an unauthenticated MCP
	// call. Bearer auth, the 256 KiB body cap, and the security headers all live inside the package's
	// own middleware stack. Governing: SPEC-0018 REQ "SendMessage Requires a Vended Endpoint".
	if d.cfg.A2AEnabled {
		r.Mount("/a2a", d.a2a.Routes())
	}

	// The agent relay's callback route (ADR-0060; SPEC-0040 REQ-3): the `POST /relay/{token}` the
	// relay's push config points a peer at, so its task-state frames close the todo. DELIBERATELY
	// public in the session sense and not flag-gated, exactly like the relay worker above: its
	// credential is the unguessable 128-bit per-relay token in the path (ADR-0012's ingest-URL
	// pattern, as the self-managed webhook's), an unknown token is the router's own 404, and the
	// per-token throttle, the 256 KiB body bound and the strict frame decode live inside the
	// package's own middleware. Only POST exists under the mount.
	if d.st != nil {
		r.Mount(relay.CallbackMountPath, relayCallback(d.st, d.log).Routes())
	}

	// A2A friend-request intake (ADR-0010; SPEC-0010). A2A-flag-gated (ADR-0023): hidden unless
	// SWITCHBOARD_A2A=1. Inbound only, and deliberately NOT
	// session-authenticated: the request carries the requesting human's OIDC-signed provenance
	// in-band, and that token IS the credential — missing/invalid provenance → 401 with no pending
	// edge (SPEC-0010 "Missing or invalid provenance is rejected"). This is why it sits outside the
	// RequireHuman group rather than being a "public, ungoverned" route: it is authenticated, just by
	// signed provenance instead of a session cookie or bearer. Body bounded at 64 KiB (a requested
	// scope is a small list + reason, not a blob) and per-IP rate-limited to blunt flooding; the
	// per-requester standing-backlog quota is enforced in the handler. No remote discovery-doc fetch
	// happens here (provenance is verified against the already-configured issuer's JWKS), so there is
	// no per-request SSRF surface. Governing: SPEC-0010 "Security Requirements → Authentication,
	// Rate Limiting, Request Body Size Limits".
	friendRL := newRateLimiter(5, 10) // friend requests are low-frequency per source; burst 10
	if d.cfg.A2AEnabled {
		r.Group(func(fr chi.Router) {
			fr.Use(friendRL.middleware, maxBytes(64<<10))
			fr.Post("/a2a/friend-requests", d.friends.Intake)
		})
	}

	// Auth (OIDC RP against Pocket ID; ADR-0011). The login screen is the ONLY public web page
	// (SPEC-0012 "Security Requirements → Authentication"; REQ "Screen Set and Routes": public GET /login).
	// These public entry points share a per-IP throttle that blunts credential-stuffing and
	// OIDC-callback abuse — the native limiter SPEC-0008 recommends, applied in-process rather than
	// left solely to a front proxy. Dev-login is config-gated (404 unless SWITCHBOARD_DEV_LOGIN) and,
	// like every auth form POST, bounds its body at 64 KiB. It establishes the session, so no prior
	// session exists to derive a synchronizer CSRF token from; its defenses are the config gate,
	// POST-only method, body cap, and this throttle (the OIDC state cookie plays that role for the
	// OIDC login/callback exchange).
	// Governing: SPEC-0008 REQ "Development Login Guard", REQ "Request Body Size Limits",
	// "Security Requirements → Rate Limiting".
	authRL := newRateLimiter(5, 10) // auth is low-frequency per human; burst 10 covers real logins
	r.Group(func(ar chi.Router) {
		ar.Use(authRL.middleware)
		ar.Get("/login", d.webh.Login)
		ar.Get("/auth/login", d.authr.Login)
		ar.Get("/auth/callback", d.authr.Callback)
		ar.With(maxBytes(64<<10)).Post("/auth/dev-login", d.authr.DevLogin)
	})

	// GET / is the one dual-mode surface. auth.LoadHuman injects the human when a live session is
	// present but NEVER redirects, so the Root handler renders the operator Board for an
	// authenticated human and the public marketing Home page for a logged-out visitor — the
	// homepage, not a bare bounce to /login. Alongside /login this is the only web route reachable
	// without a session, and it exposes nothing sensitive: the Home page is static, and an
	// authenticated Board render still relies on the human LoadHuman just injected. Every data and
	// mutation route stays behind RequireHuman in the group below.
	// Governing: SPEC-0012 REQ "Screen Set and Routes", REQ "Authentication Boundary" (the human
	// surface is session-gated; / adds a public landing face without opening any data route).
	r.With(d.authr.LoadHuman).Get("/", d.webh.Root)

	// Human web UI (requires an authenticated human; ADR-0001/008). Form bodies capped at 1 MiB;
	// RequireCSRF guards every state-changing form with a per-session synchronizer token (SPEC-0008).
	// Logout is a session-gated POST — never a GET — so it cannot be triggered cross-site.
	// One shared token bucket meters every state-changing POST on this surface (vend, revoke,
	// persona, friend, and todo actions alike), keyed per authenticated human; GETs and the SSE
	// stream are exempt (postMiddleware). 3 req/s sustained with burst 30 clears any real
	// operator clicking through the Board while blunting scripted abuse of the mutation surface.
	// Governing: SPEC-0013 "Rate Limiting" (shared human-surface limiter on state-changing POSTs).
	humanRL := newRateLimiter(3, 30)
	r.Group(func(pr chi.Router) {
		pr.Use(maxBytes(1 << 20))
		pr.Use(d.authr.RequireHuman)
		pr.Use(humanRL.postMiddleware) // after RequireHuman: keyed by the authenticated human
		pr.Use(d.authr.RequireCSRF)
		// Todos view: the durable-queue table + detail drawer (SPEC-0013). GET /todos/{id} serves the
		// drawer fragment (HTMX) or a standalone page (deep link / no-JS fallback).
		pr.Get("/todos", d.webh.Todos)
		pr.Get("/todos/{id}", d.webh.TodoDrawer)
		// Endpoints view + the vend wizard (SPEC-0015 REQ "Endpoints View And Vend Wizard", REQ
		// "Wizard Interaction Pattern"). The retired SPEC-0012 /agents screens 303-redirect here.
		// GET /endpoints/vend starts the wizard (mints server-side step state, 303 → the first step);
		// GET/POST /endpoints/vend/{step} are the routed step pages (agent → queues → verbs →
		// lifetime → confirm) — the confirm POST is the mint. POST /endpoints/vend remains the direct
		// single-form mint path (same executeVend, same validation gates).
		pr.Get("/endpoints", d.webh.Endpoints)
		pr.Get("/endpoints/quick", d.webh.QuickVendStart)
		pr.Post("/endpoints/quick", d.webh.QuickVendSubmit)
		pr.Get("/endpoints/vend", d.webh.VendStart)
		pr.Get("/endpoints/vend/persona", d.webh.VendLegacyPersonaRedirect)
		pr.Get("/endpoints/vend/{step}", d.webh.VendStep)
		pr.Post("/endpoints/vend/{step}", d.webh.VendStepSubmit)
		pr.Post("/endpoints/vend", d.webh.Vend)
		pr.Get("/agents", d.webh.AgentsRedirect)
		pr.Get("/agents/{id}", d.webh.AgentsRedirect)
		// Live updates stream (SPEC-0012): session-authenticated SSE; per-session stream cap inside.
		pr.Get("/events", d.webh.Events)
		// Operator todo lifecycle actions (SPEC-0013 endpoints table). Each dispatches to a SPEC-0003
		// store transition; the UI implements no lifecycle rules of its own. CSRF arrives via the
		// layout's hx-headers token; the group's RequireCSRF validates it.
		pr.Post("/todos/{id}/claim", d.webh.ClaimTodo)
		pr.Post("/todos/{id}/complete", d.webh.CompleteTodo)
		pr.Post("/todos/{id}/fail", d.webh.FailTodo)
		pr.Post("/todos/{id}/retry", d.webh.RetryTodo)
		pr.Post("/todos/{id}/extend", d.webh.ExtendTodo)
		pr.Post("/todos/{id}/release", d.webh.ReleaseTodo)
		// OAuth consent (SPEC-0016 REQ "Authorization Code Flow With Consent"): GET renders the
		// "authorize access" screen, its POST records the decision (approve mints the single-use
		// PKCE-bound code; deny returns the standard error). DELIBERATELY inside the RequireHuman
		// group — consent is the flow's human gate, so an anonymous authorize request is bounced
		// through login first (scenario "Human absent") — with CSRF on the decision POST and the
		// shared human-surface limiter, like every other session mutation. Governing: ADR-0019.
		pr.Get(oauthsrv.AuthorizePath, d.webh.OAuthAuthorize)
		pr.Post(oauthsrv.AuthorizePath, d.webh.OAuthDecision)
		// Device-authorization consent (RFC 8628, issue #308): GET shows the user-code entry (or
		// the consent step for a code already named), POST records the decision. DELIBERATELY
		// inside RequireHuman like its code-flow sibling — the approving human IS the grant's
		// principal — with CSRF on the decision POST. Every code lookup runs the store's entry
		// rate limiter; the shared human-surface limiter covers this route too.
		pr.Get(oauthsrv.DeviceConsentPath, d.webh.OAuthDeviceEntry)
		pr.Post(oauthsrv.DeviceConsentPath, d.webh.OAuthDeviceDecision)
		// Revocation is irreversible, so it confirms on a full page first (SPEC-0015 REQ "Wizard
		// Interaction Pattern"): GET renders the confirm, the POST from that page executes the kill.
		pr.Get("/endpoints/{id}/revoke", d.webh.RevokeConfirm)
		pr.Post("/endpoints/{id}/revoke", d.webh.Revoke)
		// Permanently delete a revoked endpoint's card (SPEC-0007 REQ "Permanent Deletion of Revoked
		// Endpoints"). Store constrains to state='revoked' + ownership; active endpoints must be revoked
		// first. CSRF arrives via the layout hx-headers / hidden field; the group's RequireCSRF validates.
		pr.Post("/endpoints/{id}/delete", d.webh.DeleteEndpoint)
		// The card's default-claim-lease form (ADR-0043): not scope, so an in-place edit. Ownership
		// is bound in the store write; anything not the human's is a 404 and changes nothing.
		pr.Post("/endpoints/{id}/lease", d.webh.SetEndpointLease)
		// The endpoint card's notify-hook controls (SPEC-0024 REQ-10): owner-scoped in the store,
		// CSRF-checked by the group, and 404 for anything the signed-in human does not own.
		pr.Post("/endpoints/{id}/hooks/{hookID}/disable", d.webh.DisableNotifyHook)
		pr.Post("/endpoints/{id}/hooks/{hookID}/enable", d.webh.EnableNotifyHook)
		// Delete is irreversible, so the card links to a confirm page and only its form POSTs
		// (SPEC-0015 REQ "Wizard Interaction Pattern"), like revoke.
		pr.Get("/endpoints/{id}/hooks/{hookID}/delete", d.webh.DeleteNotifyHookConfirm)
		pr.Post("/endpoints/{id}/hooks/{hookID}/delete", d.webh.DeleteNotifyHook)
		// The endpoint card's presence controls (SPEC-0022 REQ-7): clock in/out, clear the override,
		// and set or clear the shift. Owner-scoped in the store write, CSRF-checked by the group,
		// and 404 for anything the signed-in human does not own. Governing: ADR-0027 (#469).
		pr.Post("/endpoints/{id}/presence", d.webh.ClockEndpoint)
		pr.Post("/endpoints/{id}/presence/clear", d.webh.ClearEndpointPresence)
		pr.Post("/endpoints/{id}/shift", d.webh.SetEndpointShift)
		// Friends view + approval flow (SPEC-0015 REQ "Friends View And Approval Flow"; SPEC-0010
		// approval-is-vend). The handlers 404 until the friending capability is enabled (capability
		// gating lives in the handler, so the routes stay classified session-gated for the route-table
		// baseline). Approve and revoke follow the full-page confirm pattern (SPEC-0015 REQ "Wizard
		// Interaction Pattern"): GET renders the confirm page — the approve page presents the scoped
		// endpoint approval mints — and the POST from that page executes. Approve mints a scoped
		// endpoint onto a target-OWNED agent; CSRF arrives via the layout hx-headers.
		pr.Get("/friends", d.webh.Friends)
		pr.Get("/friends/new", d.webh.AddFriendModal)
		pr.Get("/friends/resolve", d.webh.ResolveFriendHandle)
		pr.Post("/friends", d.webh.AddFriend)
		pr.Get("/friends/{id}/approve", d.webh.ApproveFriendPage)
		pr.Post("/friends/{id}/approve", d.webh.ApproveFriend)
		pr.Post("/friends/{id}/decline", d.webh.DeclineFriend)
		pr.Post("/friends/{id}/withdraw", d.webh.WithdrawFriend)
		pr.Get("/friends/{id}/revoke", d.webh.RevokeFriendPage)
		pr.Post("/friends/{id}/revoke", d.webh.RevokeFriend)
		pr.Post("/friends/{id}/unblock", d.webh.UnblockFriend)
		// Personas view + wizard (SPEC-0015 REQ "Personas View And Wizard", REQ "Wizard Interaction
		// Pattern"). Capability-gated inside the handler: while the personas capability is disabled
		// these 404 (hidden-not-broken); the routes stay session- and CSRF-gated like every other web
		// mutation. GET /personas/wizard starts the create wizard (mints server-side step state, 303
		// → the first step); GET /personas/{id}/edit starts the edit wizard seeded from the persona;
		// GET/POST /personas/wizard/{step} are the routed step pages (identity → scope → publish) —
		// the publish POST is the save. POST /personas/wizard/preview is the HTMX live A2A card
		// preview over the UNSAVED draft (nothing persisted). POST /personas and /personas/{id}
		// remain the direct single-form create/update paths (same store validation gates).
		pr.Get("/personas", d.webh.Personas)
		pr.Get("/personas/wizard", d.webh.PersonaWizardStart)
		pr.Get("/personas/wizard/{step}", d.webh.PersonaWizardStep)
		pr.Post("/personas/wizard/preview", d.webh.PersonaCardPreview)
		pr.Post("/personas/wizard/{step}", d.webh.PersonaWizardStepSubmit)
		pr.Get("/personas/{id}/edit", d.webh.PersonaWizardEdit)
		pr.Post("/personas", d.webh.CreatePersona)
		pr.Post("/personas/{id}", d.webh.UpdatePersona)
		pr.Post("/personas/{id}/delete", d.webh.DeletePersona)
		// A2A peers (SPEC-0039 REQ "Peer Registration"): the Peers view, the register form (the
		// POST is the shared registration path — card fetched through the SSRF guard, agent +
		// endpoint in one transaction — with its one-time reveal), and the per-peer page. Session-
		// gated like every other screen; the POST sits in its own group below (body cap, limiter,
		// CSRF).
		pr.Get("/peers", d.webh.Peers)
		pr.Get("/peers/{id}", d.webh.PeerPage)
		pr.Post("/logout", d.authr.Logout)
		// Quarantine view (SPEC-0026 REQ-9): the owner's held deliveries. The GET lives here; the
		// action POSTs are in their own group below with a tighter body cap.
		pr.Get("/quarantine", d.webh.Quarantine)
	})

	// The peer register form (SPEC-0039 REQ "Peer Registration"). Its own group so the 64 KiB cap
	// and the parse run BEFORE RequireCSRF reads the token: an oversized form is a 413, never a
	// half-parsed form (the quarantine group's pattern). Same session, limiter and CSRF gates.
	r.Group(func(prr chi.Router) {
		prr.Use(formLimit(64 << 10))
		prr.Use(d.authr.RequireHuman)
		prr.Use(humanRL.postMiddleware)
		prr.Use(d.authr.RequireCSRF)
		prr.Post("/peers", d.webh.RegisterPeer)
		// The peer page's refresh form re-fetches the card through the API's one refresh path (SPEC-0039
		// REQ "Card Cache and Refresh"): same session + CSRF group, body cap and limiter.
		prr.Post("/peers/{id}/refresh", d.webh.RefreshPeer)
	})

	// Quarantine actions (SPEC-0026 REQ-9, REQ-7): release, discard, and trust-this-actor-and-release.
	// The same session, rate-limit and CSRF gates as the operator group, but the form body is capped
	// at 16 KiB and parsed up front, BEFORE RequireCSRF reads the token: an oversized form is refused
	// with 413, never half-parsed into an empty form that would release without the fields it sent.
	// Governing: SPEC-0026 "CSRF Protection", "Request Body Size Limits", #387 security checklist.
	r.Group(func(qr chi.Router) {
		qr.Use(formLimit(16 << 10))
		qr.Use(d.authr.RequireHuman)
		qr.Use(humanRL.postMiddleware)
		qr.Use(d.authr.RequireCSRF)
		qr.Post("/quarantine/{id}/release", d.webh.ReleaseQuarantined)
		qr.Post("/quarantine/{id}/discard", d.webh.DiscardQuarantined)
		qr.Post("/quarantine/{id}/trust", d.webh.TrustQuarantinedActor)
	})

	return r
}

// staticHandler serves /static/* from the embedded static FS — no runtime CDN, so the UI works
// offline and under the strict same-origin CSP. Split from Run so tests can exercise the exact
// production mount without a database.
// Governing: ADR-0001 (single binary, embedded assets), SPEC-0012 REQ "Server-Rendered Pages from
// Embedded Templates" (scenario "Static assets served from embed, not a CDN").
func staticHandler() http.Handler {
	staticSub, _ := fs.Sub(switchboard.StaticFS, "static")
	return http.StripPrefix("/static/", http.FileServer(http.FS(staticSub)))
}

// apiRevokeHook gives the operator API the same session teardown the web UI's revoke and the expiry
// reaper use. Nil when there is no MCP handler wired (route-table tests build the router without
// one), in which case revocation still commits and only the live-stream teardown is skipped.
func apiRevokeHook(d routerDeps) func(string) {
	if d.mcp == nil {
		return nil
	}
	return d.mcp.CloseEndpointSessions
}

// apiLeaseHook gives the operator API the live-session refresh an endpoint default-lease edit rings,
// the same one the web UI's lease form and the MCP set_default_lease verb use. Nil without an MCP
// handler; the edit still commits and the lease verbs still read it live. Governing: ADR-0043.
func apiLeaseHook(d routerDeps) func(string, *int) {
	if d.mcp == nil {
		return nil
	}
	return d.mcp.RefreshEndpointLease
}

// apiRulesRouter gives the human API's rule routes the evaluator the MCP rule verbs use, so a dry run
// or a save-time check runs through the same sandbox on either surface. routerDeps.rulesRouter
// overrides it (tests); with neither, dry runs report unavailable and saves that need one are refused.
func apiRulesRouter(d routerDeps) func() routing.Router {
	switch {
	case d.rulesRouter != nil:
		rt := d.rulesRouter
		return func() routing.Router { return rt }
	case d.mcp != nil:
		return d.mcp.RulesRouter
	default:
		return nil
	}
}

// secureHeaders sets defensive response headers on every route (SPEC-0001/0005/0006/0007/0008/0012).
// The policy itself and its rationale live on web.ContentSecurityPolicy, because the OAuth consent
// screen widens one of its directives per-response (web.CSPAllowingFormActionTo) and two copies of a
// policy drift. A handler that needs a different policy simply re-Sets the header before writing.
func secureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", web.ContentSecurityPolicy)
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		next.ServeHTTP(w, r)
	})
}

// maxBytes caps a request body at n bytes via http.MaxBytesReader, so a read past the limit errors
// (the reader also writes a 413 when the handler surfaces the error) rather than buffering unbounded
// input. Governing: SPEC-0001 (webhook), SPEC-0012 (web forms) body limits (the vended MCP surface
// bounds its own bodies inside internal/mcp per SPEC-0014).
func maxBytes(n int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, n)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// formLimit caps a form POST's body at n bytes and parses it before anything downstream reads it,
// answering 413 when the body is over the cap and 400 when it is malformed. Parsing here, not in the
// handler, matters: net/http records a failed parse as an EMPTY form and does not report the error
// again, so a later FormValue (RequireCSRF's) would silently see nothing. Other methods pass
// through untouched.
func formLimit(n int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.Body == nil {
				next.ServeHTTP(w, r)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, n)
			if err := r.ParseForm(); err != nil {
				var tooLarge *http.MaxBytesError
				if errors.As(err, &tooLarge) {
					http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
					return
				}
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// pruneInterval is how often retention runs. The retention bounds are coarse — days of age and
// hundreds of thousands of rows — so enforcement lagging the bound by up to an hour is invisible,
// while hourly (vs. the reaper's 30s) keeps the four DELETE scans off the hot path. Prune is a
// cheap no-op when nothing qualifies, so the steady-state cost is one short transaction per hour.
const pruneInterval = time.Hour

// pruneStore is the single store seam the pruner needs; *store.Store satisfies it. Narrowed to an
// interface so the loop wiring is unit-testable without a database.
type pruneStore interface {
	Prune(ctx context.Context) (store.PruneResult, error)
	// ExpireQuarantine auto-discards held deliveries past 30 days, or past the retention bound when
	// that is shorter (SPEC-0026 REQ-6). It rides the hourly retention tick: expiry is measured in
	// days, and the sweep is one statement that is safe under concurrent instances.
	ExpireQuarantine(ctx context.Context) (int64, error)
}

// pruner periodically enforces the hybrid age + row-cap retention policy by invoking store.Prune,
// which deletes over-age events/terminal todos then trims past the row cap in ONE transaction
// (policy read from the settings table: retention_max_age_days / retention_max_rows). It runs once
// at startup — restart-heavy deployments still get at-least-once enforcement per process — then on
// every tick, and exits when ctx is cancelled (graceful shutdown, mirroring the reaper). Errors are
// logged and the loop keeps going: a transient DB failure must not disable retention for the life
// of the process. Governing: SPEC-0004 REQ "Hybrid Retention and Bounded Growth", ADR-0002.
func pruner(ctx context.Context, st pruneStore, log *slog.Logger, interval time.Duration) {
	prune := func() {
		// Expire held deliveries first: they are todos, and an expired one is then an ordinary
		// terminal todo that retention ages out like any other.
		if n, err := st.ExpireQuarantine(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Warn("quarantine expiry failed", "err", err)
		} else if n > 0 {
			log.Info("quarantine expired", "count", n)
		}
		res, err := st.Prune(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return // shutdown cancelled the in-flight prune; not a failure worth logging
			}
			log.Warn("retention prune failed", "err", err)
			return
		}
		if res.Total() > 0 {
			log.Info("retention pruned",
				"events_aged", res.EventsAged, "events_capped", res.EventsCapped,
				"todos_aged", res.TodosAged, "todos_capped", res.TodosCapped,
				"total", res.Total())
		}
	}
	prune()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			prune()
		}
	}
}

// reapInterval is how often the reaper ticks. Lease recovery, due retries, and endpoint expiry all
// tolerate up to one interval of lag; expired CREDENTIALS are additionally refused at auth the
// instant the expiry passes (store.EndpointByCredHash), so the tick only bounds how long a live
// session can linger and when the card flips to revoked.
const reapInterval = 30 * time.Second

// reapStore is the store seam the reaper needs; *store.Store satisfies it. Narrowed to an
// interface so the loop wiring is unit-testable without a database (mirroring pruneStore).
type reapStore interface {
	ReapExpired(ctx context.Context) (int64, error)
	RequeueDueRetries(ctx context.Context) (int64, error)
	ExpireEndpoints(ctx context.Context) ([]string, error)
	RingUnclaimed(ctx context.Context, attached []string) ([]store.Todo, error)
	// NudgeStalledQueues is the queue-stall sweep (ADR-0045): it both records the nudge and fires the
	// ready hook for the todo it names, so the loop only has to log what woke.
	NudgeStalledQueues(ctx context.Context) ([]store.Todo, error)
}

// reaper periodically requeues (or dead-letters) todos with expired leases — crash safety (ADR-0002)
// — and re-queues failed todos whose scheduled retry backoff has elapsed (SPEC-0003 REQ "Bounded
// Retries via max_attempts", scheduled backoff). The claim scan also picks up due retries directly,
// so this loop only bounds how long a due retry can sit without a claimant asking.
//
// It also enforces endpoint credential lifetimes: every tick, endpoints whose vend-time expiry has
// passed are flipped to revoked in the store and each affected endpoint's live MCP sessions are
// closed via closeSessions — the same path a web-UI revoke rings — so an agent holding a live
// session loses it and subsequent bearer or OAuth access fails identically to revocation.
// Errors are logged and the loop keeps going, mirroring the pruner: a transient DB failure must not
// disable enforcement for the life of the process. Governing: SPEC-0016 REQ "Credential Lifetime"
// (scenario "Expiry enforcement"), SPEC-0007 revocation semantics reused, ADR-0019.
func reaper(ctx context.Context, st reapStore, log *slog.Logger, closeSessions func(endpointID string), ring func(store.Todo), receivers func() []string, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := st.ReapExpired(ctx); err != nil {
				log.Warn("reaper", "err", err)
			} else if n > 0 {
				log.Info("reaped expired leases", "count", n)
			}
			if n, err := st.RequeueDueRetries(ctx); err != nil {
				log.Warn("retry scheduler", "err", err)
			} else if n > 0 {
				log.Info("re-queued scheduled retries", "count", n)
			}
			// Doorbell heartbeat: repeat the push for pending todos nobody picked up. A doorbell
			// that arrived while every worker was mid-turn, or was dropped by a transport fault,
			// was previously never repeated — so the todo sat pending forever with nothing to
			// surface it. Bounded and backed off in the store; ring publishes through the same
			// endpoint-scoped path a fresh delivery uses.
			//
			// receivers says which endpoints have a session attached to THIS instance, and the store
			// charges only those rows: a ring that lands in an empty room used to spend an attempt the
			// consumer needs when it returns. No receiver, no charge — the queue stays the ledger and
			// pull still drains the row. Governing: SPEC-0011 REQ "Doorbell Heartbeat".
			var attached []string
			if receivers != nil {
				attached = receivers()
			}
			if due, err := st.RingUnclaimed(ctx, attached); err != nil {
				log.Warn("doorbell heartbeat", "err", err)
			} else if len(due) > 0 && ring != nil {
				for _, t := range due {
					ring(t)
				}
				log.Info("re-rang unclaimed todos", "count", len(due))
			}
			// Queue-stall nudge: the heartbeat above rings an attached session, so a consumer that is
			// started by an outbound webhook and claims one todo per invocation has nothing telling it
			// its queue still has work. This asks the database instead, and re-fires the notify-hook wake
			// for a queue whose pending work is older than the stall threshold with nothing claimed since
			// the last ask. Paced, progress-reset and capped in the ledger; the store fires the wake, so
			// there is no publish to do here. Governing: ADR-0045, issue #566.
			if nudged, err := st.NudgeStalledQueues(ctx); err != nil {
				log.Warn("queue stall nudge", "err", err)
			} else if len(nudged) > 0 {
				log.Info("nudged stalled queues", "count", len(nudged))
			}
			if ids, err := st.ExpireEndpoints(ctx); err != nil {
				log.Warn("endpoint expiry", "err", err)
			} else if len(ids) > 0 {
				// Close sessions AFTER the store flip: auth already refuses the expired credential,
				// so a session re-established between flip and close is impossible.
				for _, id := range ids {
					if closeSessions != nil {
						closeSessions(id)
					}
				}
				log.Info("expired endpoints revoked", "count", len(ids))
			}
		}
	}
}

// notifyDispatchStore is the store surface the dispatcher wiring needs: the dispatcher's reads plus
// the ready and dead-letter hooks it subscribes to. *store.Store satisfies it.
type notifyDispatchStore interface {
	notifyhook.Store
	SetTodoReadyHook(store.TodoReadyHook)
	SetTodoDeadLetteredHook(store.TodoDeadLetteredHook)
}

// startNotifyDispatcher subscribes a notify-hook dispatcher to st's ready and dead-letter hooks and
// runs it on ctx, returning it; with ceiling at 0 it subscribes nothing and returns nil (the
// SPEC-0024 REQ-1 kill switch). It counts into mtr and creates the notify-hook series at zero, so
// /metrics shows them from the first scrape, and a process with no dispatcher leaves them honestly
// absent. It is split out of Run so a test drives the real wiring rather than a dispatcher it built
// itself. Governing: SPEC-0024 REQ-1, REQ-6, REQ-11; issue #588.
func startNotifyDispatcher(ctx context.Context, st notifyDispatchStore, v *push.Validator, ceiling int, mtr *metrics.Metrics, log *slog.Logger) *notifyhook.Dispatcher {
	if ceiling <= 0 {
		return nil
	}
	mtr.InitNotifyHookSeries()
	d := notifyhook.NewDispatcher(notifyhook.Options{Store: st, Validator: v, Log: log, Max: ceiling, Metrics: mtr})
	st.SetTodoReadyHook(d.Enqueue)
	st.SetTodoDeadLetteredHook(d.EnqueueDeadLetter)
	go d.Run(ctx)
	return d
}

// relayPoster builds the agent relay's message/send sender: the shared SSRF guard (HTTPS unless
// PushAllowHTTP, re-validated before every dial), the store that opens each peer's auth descriptor
// and records what an attempt produced, and switchboard's own base URL, which the per-relay
// callback URL the peer is given is built from. It is a function of its inputs so a test proves the
// wiring rather than a sender it built itself. Governing: SPEC-0040 REQ-2, REQ-3.
// newPeerGuard builds the SSRF guard every peer card fetch and every card's work url go through:
// the operator's http opt-in, listen addresses, and the card-fetch CIDR allowlist — its own
// setting, falling back to the notify-hook list so no deployment changes on upgrade
// (config.CardFetchAllowCIDRs). Run already refuses to start on a malformed list, so a parse
// failure here (a bare test router) keeps the guard without the allowlist.
func newPeerGuard(cfg config.Config, log *slog.Logger) *push.Validator {
	allow, err := push.ParseCIDRList(cfg.CardFetchAllowCIDRs())
	if err != nil {
		log.Warn("peer card SSRF allowlist not applied", "err", err)
	}
	return push.New(
		push.WithAllowHTTP(cfg.PushAllowHTTP),
		push.WithAllowCIDRs(allow...),
		push.WithOwnListenAddrs(cfg.Addr),
	)
}

// newA2ASurface builds the A2A JSON-RPC task surface (ADR-0021, SPEC-0018) and registers its method
// handlers over the foundation's stubs. The SendMessage handler rides the store's create_for
// backend with the notify-hook SSRF guard validating any push config the request carries, under the
// per-endpoint task-creation limiter sized by SWITCHBOARD_A2A_SEND_RPS / SWITCHBOARD_A2A_SEND_BURST.
// The two streaming handlers (message/stream, tasks/resubscribe) share that limiter and ride the
// committed-transition fan-out hub (streams), which Run subscribes to the store's transition hook
// beside the web layer's Board publisher. The four PushNotificationConfig CRUD
// handlers (SPEC-0019) ride the same store slice and the same guard, each under its own dedicated
// per-endpoint limiter so a flood of webhook registrations is throttled independently of task
// creation. The read-and-cancel handlers ride the store's todo primitives directly — the same
// GetTodo/ListTodosA2A/CancelTodo the MCP surface reads and cancels with — so an A2A task and an
// MCP todo are one row under one state machine. Governing: SPEC-0018 REQ "SendMessage Requires a
// Vended Endpoint", REQ "Task-Creation Volume Rate Limiting", REQ "GetTask and ListTasks", REQ
// "CancelTask Is Idempotent", REQ "Streaming via SendStreamingMessage and SubscribeToTask";
// SPEC-0019 REQ "PushNotificationConfig CRUD", REQ "Capability Gate".
func newA2ASurface(st *store.Store, log *slog.Logger, cfg config.Config, pushGuard *push.Validator, streams *a2a.StreamHub) *a2a.Handler {
	h := a2a.New(st, log)
	limiter := a2a.NewSendLimiter(cfg.A2ASendLimiterBounds())
	h.Register(a2a.MethodSendMessage, a2a.NewSendMessageHandler(st, log, pushGuard, limiter))
	h.Register(a2a.MethodMessageStream, a2a.NewSendStreamingHandler(st, log, pushGuard, limiter, streams))
	h.Register(a2a.MethodSubscribeToTask, a2a.NewSubscribeToTaskHandler(st, log, streams))
	push := a2a.NewPushCRUD(st, log, pushGuard, a2a.NewSendLimiter(cfg.A2ASendLimiterBounds()))
	h.Register(a2a.MethodTaskPushConfigSet, push.Set)
	h.Register(a2a.MethodTaskPushConfigGet, push.Get)
	h.Register(a2a.MethodTaskPushConfigList, push.List)
	h.Register(a2a.MethodTaskPushConfigDelete, push.Delete)
	h.Register(a2a.MethodGetTask, a2a.NewGetTaskHandler(st))
	h.Register(a2a.MethodListTasks, a2a.NewListTasksHandler(st))
	h.Register(a2a.MethodCancelTask, a2a.NewCancelTaskHandler(st))
	// agent/getExtendedCard is the authenticated, richer Agent Card variant (SPEC-0018 REQ
	// "GetExtendedAgentCard"): the same store slice, projected over the endpoint the bearer
	// authenticated as, with the switchboard base URL building its links.
	h.Register(a2a.MethodGetExtendedCard, a2a.NewGetExtendedCardHandler(st, cfg.BaseURL))
	return h
}

// newPeerRefresher builds the card refresher from the operator's configuration: the same guarded
// fetch registration uses, the same guard for a refreshed card's work url, and the card TTL
// (SWITCHBOARD_A2A_PEER_CARD_TTL). Governing: SPEC-0039 REQ "Card Cache and Refresh".
func newPeerRefresher(st *store.Store, guard *push.Validator, fetch *a2a.CardFetcher, cfg config.Config, log *slog.Logger) *a2a.Refresher {
	if fetch == nil {
		fetch = &a2a.CardFetcher{Validator: guard}
	}
	return &a2a.Refresher{
		Fetcher:   fetch,
		Store:     st,
		WorkGuard: guard,
		TTL:       cfg.A2APeerCardTTL,
		Log:       log,
	}
}

// refreshAfterRelayFailure is the relay worker's OnDelivery (relay.Delivery, once per finished
// relay, after its last attempt): a relay that was NOT delivered re-fetches the peer's card, on the
// theory that a stale card is a dead peer. It is one fetch per failed relay and nothing feeds back
// into relay, so a dead peer costs one card fetch per relay it loses and cannot spin. A delivered
// relay refreshes nothing. The fetch runs off the worker goroutine and off its context, so the
// worker never waits on a card server, under its own bound. Governing: SPEC-0039 REQ "Card Cache and
// Refresh".
func refreshAfterRelayFailure(cardRefresher *a2a.Refresher, log *slog.Logger) func(relay.Delivery) {
	return func(dl relay.Delivery) {
		if dl.Delivered || cardRefresher == nil {
			return
		}
		go func(endpointID string) {
			fctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := cardRefresher.Refresh(fctx, endpointID, ""); err != nil {
				log.Warn("a2a peer card refresh after delivery failure", "endpoint_id", endpointID)
			}
		}(dl.EndpointID)
	}
}

// decisionStore is the store surface the decider runner's wiring needs: the runner's claim,
// close and credential reads plus the ready hook it branches at. *store.Store satisfies it.
type decisionStore interface {
	decision.RunnerStore
	AddTodoReadyHook(store.TodoReadyHook)
}

// startDeciders builds the decider runner from the operator's SWITCHBOARD_DECIDERS list,
// subscribes it to st's ready hook beside the notify-hook dispatcher and the agent relay, and
// runs it on ctx, returning it. With no deciders configured (the default) nothing is built,
// nothing subscribes, and every {"decider": …} rule action is refused at save time — an upgrade
// changes nothing until an operator configures a judge. Each decider's provider and its actions
// resolve here (a malformed one was already refused by Validate at startup); the service
// adapters are chosen by each action's own provider and built per delivery with the decider's own
// credential — PER-DECIDER credentials, resolved the way switchboard resolves every secret, never
// literals in configuration. It is split out of Run so a test drives the real wiring rather than
// a runner it built itself.
func startDeciders(ctx context.Context, cfg config.Config, st decisionStore, log *slog.Logger) *decision.Runner {
	if len(cfg.Deciders) == 0 {
		return nil
	}
	specs := make(map[string]decision.Spec, len(cfg.Deciders))
	for _, c := range cfg.Deciders {
		spec, err := decision.BuildDecider(c, os.Getenv)
		if err != nil {
			// Validate already refused every malformed decider at startup; reaching here means
			// the environment changed under Run (an env: credential was unset). Refuse loudly,
			// run the deciders that do resolve: a half-configured judge is better than none. The
			// grants still carry the missing decider's name, so rules that target it keep routing
			// and their todos stay pending until a start that builds it.
			log.Error("decider not built; its todos stay pending", "decider", c.Name, "err", err)
			continue
		}
		specs[spec.Name] = spec
	}
	if len(specs) == 0 {
		return nil
	}
	factories := map[string]decision.AdapterFactory{}
	for _, adapter := range []string{decision.AdapterGitea, decision.AdapterGitHub} {
		kind := adapter
		factories[kind] = func(baseURL, token string) (decision.ServiceAdapter, error) {
			return decision.NewAdapter(kind, baseURL, token)
		}
	}
	r := decision.New(decision.Options{
		Store:     st,
		Deciders:  specs,
		Factories: factories,
		Log:       log,
	})
	st.AddTodoReadyHook(r.OnTodoReady)
	go r.Run(ctx)
	return r
}

func relayPoster(baseURL string, v *push.Validator, st *store.Store) *relay.Poster {
	return &relay.Poster{Validator: v, Store: st, CallbackBaseURL: baseURL}
}

// relayStore is the store surface the relay wiring needs: what the trigger reads and claims
// through, plus the ready hook it branches at.
type relayStore interface {
	relay.TriggerStore
	AddTodoReadyHook(store.TodoReadyHook)
}

// startRelayWorker builds the agent-relay trigger and its delivery worker from the operator's
// configuration, subscribes the trigger to st's ready hook beside the notify-hook dispatcher, and
// runs it on ctx, returning it. Run calls its Stop at shutdown, which waits for the trigger's
// staging, the attempt in flight and the worker's queue, so every relay-held claim is settled.
// A nil sender (no SSRF guard could be built) means nothing can be relayed, so nothing starts,
// nothing subscribes and no series are created. It is split out of Run so a test drives the real wiring rather than a trigger
// it built itself. cardRefresher is handed to the trigger so a peer's card is re-fetched when it is
// past its TTL before the relay dials it (SPEC-0039 "Stale card is re-fetched on use"); nil skips
// the check. Governing: SPEC-0040 REQ-1, REQ-4, REQ-9.
func startRelayWorker(ctx context.Context, cfg config.Config, sender relay.Sender, st relayStore, mtr *metrics.Metrics, log *slog.Logger, onDelivery func(relay.Delivery), cardRefresher *a2a.Refresher) *relay.Trigger {
	if sender == nil {
		return nil
	}
	mtr.InitRelaySeries()
	w := relay.New(relay.Options{
		Sender: sender, Log: log, Metrics: mtr, OnDelivery: onDelivery,
		QueueSize: cfg.RelayQueueSize, Workers: cfg.RelayWorkers, AttemptTimeout: cfg.RelayAttemptTimeout,
		MaxAttempts: cfg.RelayMaxAttempts,
	})
	tr := relay.NewTrigger(relay.TriggerOptions{Store: st, Worker: w, Log: log, Metrics: mtr, StageSize: cfg.RelayQueueSize, CardRefresher: cardRefresher})
	st.AddTodoReadyHook(tr.OnTodoReady)
	go tr.Run(ctx)
	return tr
}

// pushDispatchStore is the store surface the push dispatcher wiring needs: the dispatcher's
// config reads plus the committed-transition hook it subscribes to. *store.Store satisfies it.
type pushDispatchStore interface {
	a2a.PushDispatchStore
	AddTodoTransitionHook(store.TodoTransitionHook)
}

// startPushDispatcher builds the A2A push delivery dispatcher (SPEC-0019) from the operator's
// configuration and runs it on ctx, returning it. It subscribes to the store's committed-
// transition hook, which every committed transition fires (todos.go and todos_a2a.go), beside the
// consumers Run has already added, so there is no polling and no second transition-detection path.
// Enqueue never blocks, so the dispatcher cannot hold up a transition or the other consumers.
// The doorbell hook was not the place to subscribe: it fires on creations only and sits behind
// the doorbellGate's one-minute dedup, which would suppress the claimed/done re-rings a task's
// push config needs. It counts into mtr and creates the push series at zero, so /metrics shows
// them from the first scrape. It is split out of Run so a test drives the real wiring rather
// than a dispatcher it built itself. Governing: SPEC-0019 REQ "Authenticated, Retried Delivery",
// REQ "Delivery Deduplication", REQ "Concurrency Safety"; design.md "Delivery triggers off the
// same commit hook as everything else".
func startPushDispatcher(ctx context.Context, cfg config.Config, st pushDispatchStore, v *push.Validator, mtr *metrics.Metrics, log *slog.Logger) *a2a.PushDispatcher {
	mtr.InitA2APushSeries()
	d := a2a.NewPushDispatcher(a2a.PushDispatcherOptions{
		Store:          st,
		Validator:      v,
		Log:            log,
		QueueSize:      cfg.A2APushQueueSize,
		Workers:        cfg.A2APushWorkers,
		AttemptTimeout: cfg.A2APushAttemptTimeout,
		MaxAttempts:    cfg.A2APushMaxAttempts,
		RatePerMinute:  cfg.A2APushRatePerMinute,
		Metrics:        mtr,
	})
	st.AddTodoTransitionHook(d.Enqueue)
	go d.Run(ctx)
	return d
}

// notifyHookValidator builds the SSRF guard the notify-hook verbs (and later the dispatcher) share
// from the operator's configuration: the http opt-in, the CIDR allowlist, and this server's own
// listen address, so an allowlisted target can never be switchboard's own port. It is a function of
// cfg alone so a test can prove the wiring rather than a Validator it built itself.
// Governing: SPEC-0024 REQ-3 "Target Validation (SSRF Guard)".
func notifyHookValidator(cfg config.Config) (*push.Validator, []netip.Prefix, error) {
	allow, err := push.ParseCIDRList(cfg.NotifyHookAllowCIDRs)
	if err != nil {
		return nil, nil, err
	}
	return push.New(
		push.WithAllowHTTP(cfg.PushAllowHTTP),
		push.WithAllowCIDRs(allow...),
		push.WithOwnListenAddrs(cfg.Addr),
	), allow, nil
}
