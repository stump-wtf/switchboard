// Package config loads runtime configuration from the environment.
//
// All secrets (Postgres/Redis DSNs, provider HMAC secrets, shared-secret tokens, the OIDC client
// secret) are injected via env/deployment config and never committed; switchboard-minted credentials
// are stored hashed in PostgreSQL. There is no external secret manager (see the design record).
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/stump-wtf/switchboard/internal/decision"
	"github.com/stump-wtf/switchboard/internal/provider"
	"github.com/stump-wtf/switchboard/internal/push"
)

// Config is the resolved runtime configuration.
type Config struct {
	// Addr is the listen address for the HTTP surface (webhooks, web UI, SSE, agent API).
	Addr string
	// BaseURL is the externally-reachable base URL, used to build the OIDC redirect URL and the
	// vended endpoint URLs handed to agents. No trailing slash.
	BaseURL string
	// DocsBaseURL is where the landing page's documentation links point. A self-hosted instance
	// has no local /docs service — the docs image is not published to a registry self-hosters can
	// reach — so relative /docs links would 404 (#563). The default is the hosted docs site;
	// operators who serve the docs themselves (docs-site/ builds them, deploy/docker/
	// docs.Dockerfile containers them) set this to their own base. No trailing slash.
	// (SWITCHBOARD_DOCS_BASE_URL)
	DocsBaseURL string
	// DatabaseURL is the PostgreSQL DSN (ADR-0002).
	DatabaseURL string

	// Version is the build version, resolved by internal/buildinfo (ldflags stamp, then the module
	// version, then "dev") and copied onto cfg in runServe. Reported on /healthz as the
	// X-Switchboard-Version response
	// header so an operator can confirm which build is running over HTTP (issue #25). Empty means
	// unstamped — the header is omitted rather than sent empty.
	Version string

	// --- OIDC relying-party config (ADR-0011: switchboard is an RP against Pocket ID, a passkey IdP) ---
	OIDCIssuer       string // e.g. https://pocket-id.stump.rocks
	OIDCClientID     string
	OIDCClientSecret string
	// OIDCRedirectURL defaults to BaseURL + /auth/callback when empty.
	OIDCRedirectURL string

	// --- GitHub OAuth provider (ADR-0026: second human login provider, non-passkey) ---
	GitHubClientID     string
	GitHubClientSecret string
	// GitHubRedirectURL defaults to BaseURL + /auth/callback when empty.
	GitHubRedirectURL string

	// SecretEncryptionKey, when set, enables at-rest encryption of held secrets that switchboard must
	// keep recoverable — currently self-managed webhook HMAC signing secrets (which cannot be hashed,
	// since verification recomputes the HMAC). It is a 32-byte AES-256 key supplied as base64 or hex,
	// held OUTSIDE PostgreSQL so a DB-only compromise yields ciphertext, not live secrets. Empty leaves
	// the legacy plaintext behavior. (SWITCHBOARD_SECRET_ENCRYPTION_KEY)
	// Governing: SPEC-0006 REQ "Switchboard Owns Secrets, Verification, and Idempotency", ADR-0002.
	SecretEncryptionKey string

	// DevLogin, when true, enables a loud, unauthenticated dev-only login that mints a session for a
	// fixed local human — so the vend → agent → Channels loop is exercisable without a live Pocket ID.
	// NEVER enable in production. Off by default. (SWITCHBOARD_DEV_LOGIN=1)
	DevLogin bool

	// FriendingEnabled gates the capability-scoped Friends view (SPEC-0013): the rail entry and the
	// /friends routes are hidden — the view 404s — until an operator turns the friending capability on.
	// Off by default. Governing: SPEC-0013 REQ "Friends View", REQ "Information Architecture and
	// Navigation" (views whose backing capability is not enabled are hidden, not rendered broken).
	// (SWITCHBOARD_FRIENDING=1)
	FriendingEnabled bool

	// PushAllowHTTP is the explicit operator opt-in that lets A2A push-notification webhook targets
	// use http:// instead of https://. It exists only for a documented non-production scope (local
	// testing against an http receiver); the SSRF guard otherwise requires https. NEVER enable in
	// production — an http webhook target sends the outbound delivery (and any bearer/api-key auth
	// descriptor) in cleartext. Off by default. (SWITCHBOARD_PUSH_ALLOW_HTTP=1)
	// Governing: SPEC-0019 REQ "Webhook Target Validation (SSRF Guard)".
	PushAllowHTTP bool

	// --- MVP capability gates (ADR-0023: the basics are the product; advanced surface hidden) ---

	// PersonasEnabled gates the personas capability (named agent identities, the A2A Agent Card
	// surface, and the persona slot in the vend wizard). Off by default — the MVP is the plain
	// agent registration path, and personas are an advanced capability a deliberate flag flip
	// brings back. (SWITCHBOARD_PERSONAS=1)
	// Governing: ADR-0023 REQ "Feature Flags Hide Advanced Surfaces".
	PersonasEnabled bool

	// A2AEnabled gates the native A2A task RPC surface (/a2a/*), the A2A friend-request intake,
	// and the public Agent Card route. Off by default — agents reach their todos over MCP; A2A is
	// an advanced second protocol kept in the codebase behind the flag. (SWITCHBOARD_A2A=1)
	// Governing: ADR-0023 REQ "Feature Flags Hide Advanced Surfaces".
	A2AEnabled bool

	// A2UIEnabled gates the A2UI resource surface (queue and todo detail rendered as
	// application/a2ui+json). Off by default — A2UI is an advanced, A2UI-capable-host-only
	// rendering of the same data the tools already serve. (SWITCHBOARD_A2UI=1)
	// Governing: ADR-0023 REQ "Feature Flags Hide Advanced Surfaces".
	A2UIEnabled bool

	// AttemptSummaryFromResult makes a complete or fail that sends no summary close its attempt with
	// the compact JSON of its result as the summary, which later claimers then read in
	// prior_attempts and get_todo. Off by default, because it would show what existing clients wrote
	// to result, which no read returned before, to later claimers and notification sinks.
	// (SWITCHBOARD_ATTEMPT_SUMMARY_FROM_RESULT=true; any strconv.ParseBool true value, else off)
	// Governing: SPEC-0034 REQ-5 "Summary, Artifact and Claimant Inputs".
	AttemptSummaryFromResult bool

	// WebhookAllowSuppliedSecret lets a minted-origin webhook (github, gitea, cairn) take a
	// signing_secret its creator supplies, stored, redacted and audited exactly like a provider-issued
	// one, and reported as secret_supplied by list_webhooks. Off by default: switchboard minting the
	// secret is what keeps a producer's signature verifiable without an operator deciding anything, and a
	// caller-chosen secret is one the caller also chose the strength of. (SWITCHBOARD_WEBHOOK_ALLOW_SUPPLIED_SECRET=true;
	// any strconv.ParseBool true value, else off) Governing: SPEC-0032 REQ-1, ADR-0037.
	WebhookAllowSuppliedSecret bool

	// MetricsToken is the dedicated scrape credential for GET /metrics, presented by the scraper as
	// "Authorization: Bearer <token>". It is its own credential class: no vended endpoint token,
	// OAuth grant, or human session authorizes a scrape. Empty leaves /metrics closed (every
	// request 401), never open; when set it must be at least MinMetricsTokenLen bytes of printable
	// ASCII, or Validate fails startup. Surrounding whitespace is trimmed so a token read from a
	// file with a trailing newline still matches. (SWITCHBOARD_METRICS_TOKEN)
	// Governing: SPEC-0023 REQ-1 "The endpoint", ADR-0028.
	MetricsToken string

	// NotifyHookMax is the per-endpoint ceiling on outbound notify hooks, an instance-wide operator
	// bound. 0 is the kill switch: every create is refused, and dispatch to existing hooks stops.
	// Unset means DefaultNotifyHookMax; a non-integer or negative value fails startup (Validate).
	// (SWITCHBOARD_NOTIFY_HOOK_MAX)
	// Governing: SPEC-0024 REQ-1 "Hook Ownership and Scope", design.md "Configuration".
	NotifyHookMax int
	// NotifyHookAllowCIDRs is the operator's comma-separated CIDR allowlist exempting ranges from the
	// notify-hook SSRF guard's private-address rule, for a single-tenant or homelab install whose
	// receiver is on the LAN. Empty (the default) exempts nothing. It opens the listed ranges to EVERY
	// tenant; loopback and link-local are exempted only by entries wholly inside them, and
	// switchboard's own listen address and port stay refused. A malformed entry fails startup.
	// (SWITCHBOARD_NOTIFY_HOOK_ALLOW_CIDRS)
	// Governing: SPEC-0024 REQ-3, design.md "Private ranges are an operator bound, off by default".
	NotifyHookAllowCIDRs string
	// A2ACardFetchAllowCIDRs is the operator's comma-separated CIDR allowlist exempting ranges from
	// the SSRF guard for A2A peer CARD FETCHES (registering a peer, refreshing its card) and for the
	// card's work url the relay POSTs to. It has the same shape, bounds and blast radius as
	// NotifyHookAllowCIDRs — every tenant may point a card URL at the listed ranges — but it is a
	// separate setting, because a list opened for a LAN notify receiver should not silently admit
	// LAN card URLs too. Empty (the default) falls back to SWITCHBOARD_NOTIFY_HOOK_ALLOW_CIDRS, so
	// an upgrade changes no deployment's behaviour.
	// (SWITCHBOARD_A2A_CARD_FETCH_ALLOW_CIDRS)
	// Governing: ADR-0059, SPEC-0039 REQ "Peer Registration", REQ "Card Cache and Refresh".
	A2ACardFetchAllowCIDRs string
	// A2APeerCardTTL is how long a peer's cached Agent Card is served before its next use
	// re-fetches it. Unset means DefaultA2APeerCardTTL.
	// (SWITCHBOARD_A2A_PEER_CARD_TTL)
	// Governing: SPEC-0039 REQ "Card Cache and Refresh".
	A2APeerCardTTL time.Duration
	// A2ASendRPS is the per-endpoint refill rate of the A2A SendMessage task-creation limiter, in
	// todos per second. It bounds *using* a grant — how fast one already-approved friend endpoint
	// may create work — independent of SPEC-0010's friend-request quota, which bounds *acquiring*
	// one. Unset means DefaultA2ASendRPS; a non-positive or malformed value fails startup
	// (Validate). (SWITCHBOARD_A2A_SEND_RPS)
	// Governing: SPEC-0018 REQ "Task-Creation Volume Rate Limiting".
	A2ASendRPS int
	// A2ASendBurst is the A2A SendMessage limiter's bucket capacity per endpoint: how many todos
	// one endpoint may create at once before throttling starts. Unset means DefaultA2ASendBurst; a
	// non-positive or malformed value fails startup (Validate). (SWITCHBOARD_A2A_SEND_BURST)
	// Governing: SPEC-0018 REQ "Task-Creation Volume Rate Limiting".
	A2ASendBurst int
	// notifyHookMaxRaw keeps the env value so Validate can reject a malformed one instead of
	// silently applying the default to a typo.
	notifyHookMaxRaw string

	// RelayQueueSize is the capacity of the per-instance agent-relay delivery queue; a relay
	// produced while it is full is dropped and counted, and its todo is unaffected. Unset means
	// DefaultRelayQueueSize. (SWITCHBOARD_RELAY_QUEUE_SIZE)
	// RelayWorkers is how many relays one instance delivers at once. (SWITCHBOARD_RELAY_WORKERS)
	// RelayAttemptTimeout bounds one relay attempt, connection to response headers. Unset means
	// DefaultRelayAttemptTimeout. (SWITCHBOARD_RELAY_ATTEMPT_TIMEOUT)
	// RelayMaxAttempts is the attempt budget of one relay: 1 to relay.MaxAttemptsCeiling, so the
	// spec's "at most 3" holds for any operator. Unset means relay.MaxAttempts.
	// (SWITCHBOARD_RELAY_MAX_ATTEMPTS)
	// A malformed value in any of them fails startup (Validate); a zero value means the default.
	// Governing: SPEC-0040 REQ-4 (delivery is best-effort), REQ-9 (worker lifecycle).
	RelayQueueSize      int
	RelayWorkers        int
	RelayAttemptTimeout time.Duration
	RelayMaxAttempts    int
	// relayRaw keeps the env values so Validate names the offending variable.
	relayRaw map[string]string

	// A2APushQueueSize is the capacity of each of the A2A push dispatcher's two bounded queues;
	// a delivery shed while one is full is dropped and counted, and its task is unaffected. Unset
	// means DefaultA2APushQueueSize. (SWITCHBOARD_A2A_PUSH_QUEUE_SIZE)
	// A2APushWorkers is how many push deliveries one instance runs at once.
	// (SWITCHBOARD_A2A_PUSH_WORKERS)
	// A2APushAttemptTimeout bounds one push attempt, connection to response headers. Unset means
	// DefaultA2APushAttemptTimeout. (SWITCHBOARD_A2A_PUSH_ATTEMPT_TIMEOUT)
	// A2APushMaxAttempts is the attempt budget of one push delivery: the bounded exponential
	// backoff retries until it is reached, then the failure is recorded. Unset means
	// DefaultA2APushMaxAttempts. (SWITCHBOARD_A2A_PUSH_MAX_ATTEMPTS)
	// A2APushRatePerMinute bounds outbound push attempts per destination host, so switchboard
	// cannot be turned into a request amplifier against a third-party target. Unset means
	// DefaultA2APushRatePerMinute. (SWITCHBOARD_A2A_PUSH_RATE_PER_MINUTE)
	// A malformed value in any of them fails startup (Validate); a zero value means the default.
	// Governing: SPEC-0019 REQ "Authenticated, Retried Delivery" (bounded retry, per-attempt
	// timeout), "Rate Limiting" (per-destination-host outbound bound).
	A2APushQueueSize      int
	A2APushWorkers        int
	A2APushAttemptTimeout time.Duration
	A2APushMaxAttempts    int
	A2APushRatePerMinute  int

	// --- Inbound webhook throttle (SPEC-0001): per-client-IP token bucket on the ingest surface ---

	// WebhookRateRPS is the per-client-IP refill rate of the inbound webhook limiter, in requests
	// per second. Senders that do not retry a 429 (Gitea deliveries among them) lose every event the
	// bucket rejects, so an operator whose producer bursts above the default raises this (and the
	// burst below) instead of accepting silent event loss. Unset means DefaultWebhookRateRPS; a
	// non-positive or malformed value fails startup (Validate). (SWITCHBOARD_WEBHOOK_RATE_RPS)
	// Governing: SPEC-0001 REQ "Rate Limiting".
	WebhookRateRPS int
	// WebhookBurst is the inbound webhook limiter's bucket capacity per client IP: how many
	// deliveries may arrive at once before throttling starts. Unset means DefaultWebhookBurst; a
	// non-positive or malformed value fails startup (Validate). (SWITCHBOARD_WEBHOOK_BURST)
	// Governing: SPEC-0001 REQ "Rate Limiting".
	WebhookBurst int
	// webhookRateRaw/webhookBurstRaw keep the env values so Validate can reject a malformed one
	// instead of silently applying the default to a typo.
	webhookRateRaw  string
	webhookBurstRaw string

	// ProviderReadAllowedOrigins is the operator's comma-separated origin allowlist confining which
	// provider API address a webhook's reconcile read may be pointed at
	// (endpoint_webhooks.provider_base_url). Empty — the default — admits any https origin, so a stored
	// connection changes nothing about behavior on its own. Once set it binds every tenant's webhooks
	// alike: an address outside it is refused where it is written, and switchboard never dials an
	// address it did not vet. Entries are origins (https://host or https://host:port), never URLs with
	// a path; a malformed entry fails startup rather than admitting the origin it failed to describe.
	// (SWITCHBOARD_PROVIDER_READ_ALLOWED_ORIGINS)
	// Governing: stump.wtf/switchboard#614; ADR-0052 (proposed).
	ProviderReadAllowedOrigins string
	// providerReadOriginsRaw keeps the env value so Validate can name it when it rejects the list.
	providerReadOriginsRaw string

	// ReconcileApply turns the reconcile pass's writes on (#616, ADR-0063). Off — the default — the
	// pass is a dry run: every interval it reads each configured provider's recently-updated items,
	// diffs them against what intake recorded, and logs and counts what it would re-drive, but
	// writes nothing, so it is safe before any credential exists and an operator can read what it
	// would do first. On, it re-drives the genuinely stranded items through normal intake.
	// (SWITCHBOARD_RECONCILE_APPLY=1)
	// Governing: stump.wtf/switchboard#616; ADR-0063.
	ReconcileApply bool
	// ReconcileInterval is how often the pass runs. Unset means DefaultReconcileInterval.
	// (SWITCHBOARD_RECONCILE_INTERVAL)
	ReconcileInterval time.Duration
	// reconcileIntervalRaw keeps the env value so Validate can name it when it rejects the duration.
	reconcileIntervalRaw string

	// --- Deciders: decision-model judges routing rules can target (the A2A precedent's shape) ---

	// Deciders is the instance's configured decider list, from SWITCHBOARD_DECIDERS (a JSON
	// array; see decision.DeciderConfig). A decider is a decision-model judge a webhook's routing
	// rule can deliver to beside queues — a rule action {"decider": "argus"} routes matching
	// deliveries to it, and its runner asks the decider's provider (v1: systemone) and executes
	// the decider's configured actions (label, needs_human, close, reopen; react is a documented
	// unimplemented seam) through its service adapters, with PER-DECIDER credentials resolved the
	// way switchboard resolves every secret — never literals in configuration. Empty — the
	// default — runs no deciders and refuses every {"decider": …} rule action, so an upgrade
	// changes nothing until an operator configures one.
	Deciders []decision.DeciderConfig
	// decidersRaw keeps the env value so Validate can name it when it rejects the list.
	decidersRaw string
}

// DefaultNotifyHookMax is the per-endpoint notify-hook ceiling when SWITCHBOARD_NOTIFY_HOOK_MAX is
// unset (SPEC-0024 REQ-1).
const DefaultNotifyHookMax = 5

// DefaultReconcileInterval is how often the reconcile pass runs when SWITCHBOARD_RECONCILE_INTERVAL
// is unset (#616): a quarter hour, past the pass's own age gate, so an item the pass left alone as
// too fresh is judged on the very next pass rather than waiting an hour.
const DefaultReconcileInterval = 15 * time.Minute

// Default agent-relay delivery values (SPEC-0040 REQ-2, REQ-4).
const (
	DefaultRelayQueueSize      = 1024
	DefaultRelayWorkers        = 8
	DefaultRelayAttemptTimeout = 5 * time.Second
	// DefaultA2APeerCardTTL is how stale a peer's cached card may be before the next use re-fetches it.
	DefaultA2APeerCardTTL   = 24 * time.Hour
	DefaultRelayMaxAttempts = 3
)

// Default A2A push-notification delivery values (SPEC-0019 REQ "Authenticated, Retried
// Delivery", "Rate Limiting").
const (
	DefaultA2APushQueueSize      = 1024
	DefaultA2APushWorkers        = 8
	DefaultA2APushAttemptTimeout = 5 * time.Second
	DefaultA2APushMaxAttempts    = 5
	// DefaultA2APushMaxAttemptsCeiling is the most an operator may configure: SPEC-0019 leaves the
	// cap to the deployment, so the ceiling is only a sanity bound against a typo.
	DefaultA2APushMaxAttemptsCeiling = 100
	DefaultA2APushRatePerMinute      = 120
)

// DefaultWebhookRateRPS and DefaultWebhookBurst are the inbound webhook limiter's per-client-IP
// refill rate and bucket capacity when SWITCHBOARD_WEBHOOK_RATE_RPS / SWITCHBOARD_WEBHOOK_BURST
// are unset — the values the limiter was hardcoded to before they became settings (#586).
const (
	DefaultWebhookRateRPS = 10
	DefaultWebhookBurst   = 20
)

// DefaultA2ASendRPS and DefaultA2ASendBurst are the per-endpoint SendMessage limiter's refill rate
// and bucket capacity when SWITCHBOARD_A2A_SEND_RPS / SWITCHBOARD_A2A_SEND_BURST are unset
// (SPEC-0018 REQ "Task-Creation Volume Rate Limiting"): one todo per second sustained with a
// twenty-deep burst — conservative for handing work to a human's queue, with room for a busy,
// already-approved peer to raise both.
const (
	DefaultA2ASendRPS   = 1
	DefaultA2ASendBurst = 20
)

// DefaultDocsBaseURL is where the landing page's docs links point when SWITCHBOARD_DOCS_BASE_URL
// is unset: the hosted docs site, which resolves for every deployment, self-hosted included (#563).
const DefaultDocsBaseURL = "https://switchboard.stump.wtf/docs"

// decidersFromEnv reads SWITCHBOARD_DECIDERS. Unset means no deciders; a set value must parse as
// the JSON array decision.DeciderConfig documents (Validate refuses anything else, so a typo is
// loud instead of a silently missing judge). The per-decider env: credential references are read
// through os.Getenv at validation and build time, so the values themselves never live in
// configuration.
func decidersFromEnv() ([]decision.DeciderConfig, string) {
	raw := strings.TrimSpace(os.Getenv("SWITCHBOARD_DECIDERS"))
	if raw == "" {
		return nil, raw
	}
	var cfgs []decision.DeciderConfig
	if err := json.Unmarshal([]byte(raw), &cfgs); err != nil {
		// Keep the raw value: Validate names it with the parse error rather than a silent empty.
		return nil, raw
	}
	return cfgs, raw
}

// MinMetricsTokenLen is the shortest scrape token Validate accepts. The bound is on length only; the
// documented generator (openssl rand -hex 32) yields 64 characters carrying 256 random bits.
const MinMetricsTokenLen = 32

// FromEnv builds a Config from environment variables, applying defaults.
func FromEnv() Config {
	base := strings.TrimRight(getenv("SWITCHBOARD_BASE_URL", "http://127.0.0.1:8080"), "/")
	envRaw := map[string]string{
		"SWITCHBOARD_RELAY_QUEUE_SIZE":         strings.TrimSpace(os.Getenv("SWITCHBOARD_RELAY_QUEUE_SIZE")),
		"SWITCHBOARD_RELAY_WORKERS":            strings.TrimSpace(os.Getenv("SWITCHBOARD_RELAY_WORKERS")),
		"SWITCHBOARD_RELAY_ATTEMPT_TIMEOUT":    strings.TrimSpace(os.Getenv("SWITCHBOARD_RELAY_ATTEMPT_TIMEOUT")),
		"SWITCHBOARD_RELAY_MAX_ATTEMPTS":       strings.TrimSpace(os.Getenv("SWITCHBOARD_RELAY_MAX_ATTEMPTS")),
		"SWITCHBOARD_A2A_PEER_CARD_TTL":        strings.TrimSpace(os.Getenv("SWITCHBOARD_A2A_PEER_CARD_TTL")),
		"SWITCHBOARD_A2A_SEND_RPS":             strings.TrimSpace(os.Getenv("SWITCHBOARD_A2A_SEND_RPS")),
		"SWITCHBOARD_A2A_SEND_BURST":           strings.TrimSpace(os.Getenv("SWITCHBOARD_A2A_SEND_BURST")),
		"SWITCHBOARD_A2A_PUSH_QUEUE_SIZE":      strings.TrimSpace(os.Getenv("SWITCHBOARD_A2A_PUSH_QUEUE_SIZE")),
		"SWITCHBOARD_A2A_PUSH_WORKERS":         strings.TrimSpace(os.Getenv("SWITCHBOARD_A2A_PUSH_WORKERS")),
		"SWITCHBOARD_A2A_PUSH_ATTEMPT_TIMEOUT": strings.TrimSpace(os.Getenv("SWITCHBOARD_A2A_PUSH_ATTEMPT_TIMEOUT")),
		"SWITCHBOARD_A2A_PUSH_MAX_ATTEMPTS":    strings.TrimSpace(os.Getenv("SWITCHBOARD_A2A_PUSH_MAX_ATTEMPTS")),
		"SWITCHBOARD_A2A_PUSH_RATE_PER_MINUTE": strings.TrimSpace(os.Getenv("SWITCHBOARD_A2A_PUSH_RATE_PER_MINUTE")),
	}
	redirect := os.Getenv("SWITCHBOARD_OIDC_REDIRECT_URL")
	if redirect == "" {
		redirect = base + "/auth/callback"
	}
	notifyHookMaxRaw := strings.TrimSpace(os.Getenv("SWITCHBOARD_NOTIFY_HOOK_MAX"))
	reconcileIntervalRaw := strings.TrimSpace(os.Getenv("SWITCHBOARD_RECONCILE_INTERVAL"))
	deciders, decidersRaw := decidersFromEnv()
	notifyHookMax := parseNotifyHookMax(notifyHookMaxRaw)
	webhookRateRaw := strings.TrimSpace(os.Getenv("SWITCHBOARD_WEBHOOK_RATE_RPS"))
	webhookBurstRaw := strings.TrimSpace(os.Getenv("SWITCHBOARD_WEBHOOK_BURST"))
	githubRedirect := os.Getenv("SWITCHBOARD_GITHUB_REDIRECT_URL")
	if githubRedirect == "" {
		githubRedirect = base + "/auth/callback"
	}
	return Config{
		Addr:                       getenv("SWITCHBOARD_ADDR", "127.0.0.1:8080"),
		BaseURL:                    base,
		DocsBaseURL:                strings.TrimRight(getenv("SWITCHBOARD_DOCS_BASE_URL", DefaultDocsBaseURL), "/"),
		DatabaseURL:                os.Getenv("SWITCHBOARD_DATABASE_URL"),
		OIDCIssuer:                 os.Getenv("SWITCHBOARD_OIDC_ISSUER"),
		OIDCClientID:               os.Getenv("SWITCHBOARD_OIDC_CLIENT_ID"),
		OIDCClientSecret:           os.Getenv("SWITCHBOARD_OIDC_CLIENT_SECRET"),
		OIDCRedirectURL:            redirect,
		GitHubClientID:             os.Getenv("SWITCHBOARD_GITHUB_CLIENT_ID"),
		GitHubClientSecret:         os.Getenv("SWITCHBOARD_GITHUB_CLIENT_SECRET"),
		GitHubRedirectURL:          githubRedirect,
		SecretEncryptionKey:        os.Getenv("SWITCHBOARD_SECRET_ENCRYPTION_KEY"),
		DevLogin:                   os.Getenv("SWITCHBOARD_DEV_LOGIN") == "1",
		FriendingEnabled:           os.Getenv("SWITCHBOARD_FRIENDING") == "1",
		PushAllowHTTP:              os.Getenv("SWITCHBOARD_PUSH_ALLOW_HTTP") == "1",
		PersonasEnabled:            os.Getenv("SWITCHBOARD_PERSONAS") == "1",
		A2AEnabled:                 os.Getenv("SWITCHBOARD_A2A") == "1",
		A2UIEnabled:                os.Getenv("SWITCHBOARD_A2UI") == "1",
		MetricsToken:               strings.TrimSpace(os.Getenv("SWITCHBOARD_METRICS_TOKEN")),
		NotifyHookMax:              notifyHookMax,
		NotifyHookAllowCIDRs:       strings.TrimSpace(os.Getenv("SWITCHBOARD_NOTIFY_HOOK_ALLOW_CIDRS")),
		A2ACardFetchAllowCIDRs:     strings.TrimSpace(os.Getenv("SWITCHBOARD_A2A_CARD_FETCH_ALLOW_CIDRS")),
		A2APeerCardTTL:             parsePositiveDuration(envRaw["SWITCHBOARD_A2A_PEER_CARD_TTL"], DefaultA2APeerCardTTL),
		A2ASendRPS:                 parsePositiveInt(envRaw["SWITCHBOARD_A2A_SEND_RPS"], DefaultA2ASendRPS),
		A2ASendBurst:               parsePositiveInt(envRaw["SWITCHBOARD_A2A_SEND_BURST"], DefaultA2ASendBurst),
		notifyHookMaxRaw:           notifyHookMaxRaw,
		WebhookRateRPS:             parsePositiveInt(webhookRateRaw, DefaultWebhookRateRPS),
		WebhookBurst:               parsePositiveInt(webhookBurstRaw, DefaultWebhookBurst),
		webhookRateRaw:             webhookRateRaw,
		webhookBurstRaw:            webhookBurstRaw,
		ProviderReadAllowedOrigins: strings.TrimSpace(os.Getenv("SWITCHBOARD_PROVIDER_READ_ALLOWED_ORIGINS")),
		providerReadOriginsRaw:     strings.TrimSpace(os.Getenv("SWITCHBOARD_PROVIDER_READ_ALLOWED_ORIGINS")),
		ReconcileApply:             envBool("SWITCHBOARD_RECONCILE_APPLY"),
		ReconcileInterval:          parsePositiveDuration(reconcileIntervalRaw, DefaultReconcileInterval),
		reconcileIntervalRaw:       reconcileIntervalRaw,
		Deciders:                   deciders,
		decidersRaw:                decidersRaw,
		AttemptSummaryFromResult:   envBool("SWITCHBOARD_ATTEMPT_SUMMARY_FROM_RESULT"),
		WebhookAllowSuppliedSecret: envBool("SWITCHBOARD_WEBHOOK_ALLOW_SUPPLIED_SECRET"),
		RelayQueueSize:             parsePositiveInt(envRaw["SWITCHBOARD_RELAY_QUEUE_SIZE"], DefaultRelayQueueSize),
		RelayWorkers:               parsePositiveInt(envRaw["SWITCHBOARD_RELAY_WORKERS"], DefaultRelayWorkers),
		RelayAttemptTimeout:        parsePositiveDuration(envRaw["SWITCHBOARD_RELAY_ATTEMPT_TIMEOUT"], DefaultRelayAttemptTimeout),
		RelayMaxAttempts:           parseRelayMaxAttempts(envRaw["SWITCHBOARD_RELAY_MAX_ATTEMPTS"]),
		A2APushQueueSize:           parsePositiveInt(envRaw["SWITCHBOARD_A2A_PUSH_QUEUE_SIZE"], DefaultA2APushQueueSize),
		A2APushWorkers:             parsePositiveInt(envRaw["SWITCHBOARD_A2A_PUSH_WORKERS"], DefaultA2APushWorkers),
		A2APushAttemptTimeout:      parsePositiveDuration(envRaw["SWITCHBOARD_A2A_PUSH_ATTEMPT_TIMEOUT"], DefaultA2APushAttemptTimeout),
		A2APushMaxAttempts:         parseA2APushMaxAttempts(envRaw["SWITCHBOARD_A2A_PUSH_MAX_ATTEMPTS"]),
		A2APushRatePerMinute:       parsePositiveInt(envRaw["SWITCHBOARD_A2A_PUSH_RATE_PER_MINUTE"], DefaultA2APushRatePerMinute),
		relayRaw:                   envRaw,
	}
}

// envBool reads a boolean option: true for any value strconv.ParseBool reads as true ("true", "1",
// "TRUE", …), false when unset or unparseable, so a typo leaves a risky option off.
func envBool(key string) bool {
	v, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(key)))
	return err == nil && v
}

// parsePositiveInt reads a limiter-style setting: unset is the default, anything else must be a
// positive integer. A bad value maps to -1, which Validate turns into a startup error rather than
// silently applying the default to a typo.
func parsePositiveInt(raw string, def int) int {
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return -1
	}
	return n
}

// parseNotifyHookMax reads SWITCHBOARD_NOTIFY_HOOK_MAX: unset is the default, anything else must be
// a non-negative integer. A bad value maps to -1, which Validate turns into a startup error.
func parseNotifyHookMax(raw string) int {
	if raw == "" {
		return DefaultNotifyHookMax
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return -1
	}
	return n
}

// parseRelayMaxAttempts reads SWITCHBOARD_RELAY_MAX_ATTEMPTS: unset is the spec's budget, anything
// else an integer from 1 to it. A bad or out-of-range value maps to -1, which Validate reports, so
// an operator cannot raise the budget past the spec's "at most 3 attempts".
func parseRelayMaxAttempts(raw string) int {
	if raw == "" {
		return DefaultRelayMaxAttempts
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > DefaultRelayMaxAttempts {
		return -1
	}
	return n
}

// parseA2APushMaxAttempts reads SWITCHBOARD_A2A_PUSH_MAX_ATTEMPTS: unset is the default budget,
// anything else an integer from 1 to the ceiling. A bad or out-of-range value maps to -1, which
// Validate reports.
func parseA2APushMaxAttempts(raw string) int {
	if raw == "" {
		return DefaultA2APushMaxAttempts
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > DefaultA2APushMaxAttemptsCeiling {
		return -1
	}
	return n
}

// parsePositiveDuration reads a duration-style setting: unset is the default, anything else a
// positive Go duration ("5s", "500ms"). A bad value maps to -1, which Validate reports.
func parsePositiveDuration(raw string, def time.Duration) time.Duration {
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return -1
	}
	return d
}

// CardFetchAllowCIDRs is the CIDR list the A2A card-fetch guard exempts: the card fetch's own
// setting when it names one, else the notify-hook list, so a deployment that set only
// SWITCHBOARD_NOTIFY_HOOK_ALLOW_CIDRs before peers existed keeps working.
func (c Config) CardFetchAllowCIDRs() string {
	if c.A2ACardFetchAllowCIDRs != "" {
		return c.A2ACardFetchAllowCIDRs
	}
	return c.NotifyHookAllowCIDRs
}

// Validate rejects configuration that must fail startup rather than run degraded. It never echoes
// a secret value into its error.
func (c Config) Validate() error {
	if c.MetricsToken != "" {
		if len(c.MetricsToken) < MinMetricsTokenLen {
			return fmt.Errorf("config: SWITCHBOARD_METRICS_TOKEN is %d bytes; it must be at least %d (generate one with: openssl rand -hex 32)",
				len(c.MetricsToken), MinMetricsTokenLen)
		}
		// A bearer token travels in an HTTP header, so it must be printable ASCII with no spaces:
		// anything else is either mangled in transit or can never match the presented credential.
		for i := 0; i < len(c.MetricsToken); i++ {
			if b := c.MetricsToken[i]; b <= ' ' || b > '~' {
				return errors.New("config: SWITCHBOARD_METRICS_TOKEN must be printable ASCII with no whitespace")
			}
		}
	}
	if _, err := push.ParseCIDRList(c.NotifyHookAllowCIDRs); err != nil {
		return fmt.Errorf("config: SWITCHBOARD_NOTIFY_HOOK_ALLOW_CIDRs: %w", err)
	}
	if _, err := push.ParseCIDRList(c.A2ACardFetchAllowCIDRs); err != nil {
		return fmt.Errorf("config: SWITCHBOARD_A2A_CARD_FETCH_ALLOW_CIDRS: %w", err)
	}
	if c.A2APeerCardTTL < 0 {
		return fmt.Errorf("config: SWITCHBOARD_A2A_PEER_CARD_TTL=%q must be a positive duration such as 24h (the default is %s)",
			os.Getenv("SWITCHBOARD_A2A_PEER_CARD_TTL"), DefaultA2APeerCardTTL)
	}
	if c.RelayQueueSize < 0 {
		return fmt.Errorf("config: SWITCHBOARD_RELAY_QUEUE_SIZE=%q must be a positive integer (relays held per instance; the default is %d)", c.relayRaw["SWITCHBOARD_RELAY_QUEUE_SIZE"], DefaultRelayQueueSize)
	}
	if c.RelayWorkers < 0 {
		return fmt.Errorf("config: SWITCHBOARD_RELAY_WORKERS=%q must be a positive integer (relays delivered at once; the default is %d)", c.relayRaw["SWITCHBOARD_RELAY_WORKERS"], DefaultRelayWorkers)
	}
	if c.RelayAttemptTimeout < 0 {
		return fmt.Errorf("config: SWITCHBOARD_RELAY_ATTEMPT_TIMEOUT=%q must be a positive duration such as 5s (the default is %s)", c.relayRaw["SWITCHBOARD_RELAY_ATTEMPT_TIMEOUT"], DefaultRelayAttemptTimeout)
	}
	if c.RelayMaxAttempts < 0 {
		return fmt.Errorf("config: SWITCHBOARD_RELAY_MAX_ATTEMPTS=%q must be an integer from 1 to %d (the spec's attempt budget; the default is %d)", c.relayRaw["SWITCHBOARD_RELAY_MAX_ATTEMPTS"], DefaultRelayMaxAttempts, DefaultRelayMaxAttempts)
	}
	if c.A2APushQueueSize < 0 {
		return fmt.Errorf("config: SWITCHBOARD_A2A_PUSH_QUEUE_SIZE=%q must be a positive integer (push deliveries held per queue, per instance; the default is %d)", c.relayRaw["SWITCHBOARD_A2A_PUSH_QUEUE_SIZE"], DefaultA2APushQueueSize)
	}
	if c.A2APushWorkers < 0 {
		return fmt.Errorf("config: SWITCHBOARD_A2A_PUSH_WORKERS=%q must be a positive integer (push deliveries run at once; the default is %d)", c.relayRaw["SWITCHBOARD_A2A_PUSH_WORKERS"], DefaultA2APushWorkers)
	}
	if c.A2APushAttemptTimeout < 0 {
		return fmt.Errorf("config: SWITCHBOARD_A2A_PUSH_ATTEMPT_TIMEOUT=%q must be a positive duration such as 5s (the default is %s)", c.relayRaw["SWITCHBOARD_A2A_PUSH_ATTEMPT_TIMEOUT"], DefaultA2APushAttemptTimeout)
	}
	if c.A2APushMaxAttempts < 0 {
		return fmt.Errorf("config: SWITCHBOARD_A2A_PUSH_MAX_ATTEMPTS=%q must be an integer from 1 to %d (the attempt budget; the default is %d)", c.relayRaw["SWITCHBOARD_A2A_PUSH_MAX_ATTEMPTS"], DefaultA2APushMaxAttemptsCeiling, DefaultA2APushMaxAttempts)
	}
	if c.A2APushRatePerMinute < 0 {
		return fmt.Errorf("config: SWITCHBOARD_A2A_PUSH_RATE_PER_MINUTE=%q must be a positive integer (attempts per destination host per minute; the default is %d)", c.relayRaw["SWITCHBOARD_A2A_PUSH_RATE_PER_MINUTE"], DefaultA2APushRatePerMinute)
	}
	if c.NotifyHookMax < 0 {
		return fmt.Errorf("config: SWITCHBOARD_NOTIFY_HOOK_MAX=%q must be a non-negative integer (0 disables notify hooks)", c.notifyHookMaxRaw)
	}
	if c.WebhookRateRPS < 1 && c.webhookRateRaw != "" {
		return fmt.Errorf("config: SWITCHBOARD_WEBHOOK_RATE_RPS=%q must be a positive integer (requests per second per client IP; the default is %d)", c.webhookRateRaw, DefaultWebhookRateRPS)
	}
	if c.WebhookBurst < 1 && c.webhookBurstRaw != "" {
		return fmt.Errorf("config: SWITCHBOARD_WEBHOOK_BURST=%q must be a positive integer (deliveries per client IP before throttling; the default is %d)", c.webhookBurstRaw, DefaultWebhookBurst)
	}
	if c.A2ASendRPS < 1 && c.relayRaw["SWITCHBOARD_A2A_SEND_RPS"] != "" {
		return fmt.Errorf("config: SWITCHBOARD_A2A_SEND_RPS=%q must be a positive integer (todos per second per endpoint; the default is %d)", c.relayRaw["SWITCHBOARD_A2A_SEND_RPS"], DefaultA2ASendRPS)
	}
	if c.A2ASendBurst < 1 && c.relayRaw["SWITCHBOARD_A2A_SEND_BURST"] != "" {
		return fmt.Errorf("config: SWITCHBOARD_A2A_SEND_BURST=%q must be a positive integer (todos per endpoint before throttling; the default is %d)", c.relayRaw["SWITCHBOARD_A2A_SEND_BURST"], DefaultA2ASendBurst)
	}
	if _, err := provider.ParseAllowedOrigins(c.ProviderReadAllowedOrigins); err != nil {
		return fmt.Errorf("config: SWITCHBOARD_PROVIDER_READ_ALLOWED_ORIGINS=%q: %w", c.ProviderReadAllowedOrigins, err)
	}
	if c.ReconcileInterval < 0 {
		return fmt.Errorf("config: SWITCHBOARD_RECONCILE_INTERVAL=%q must be a positive duration such as 15m (the default is %s)", c.reconcileIntervalRaw, DefaultReconcileInterval)
	}
	// The deciders list is refused at startup, not silently degraded: a list that does not
	// parse, a decider with an unknown provider, a malformed endpoint, an action whose guard or
	// label source is malformed, or a credential reference nothing understands (or whose env:
	// variable is unset) leaves the operator with an error naming the variable, never an
	// instance that quietly runs half a judge.
	if c.decidersRaw != "" || len(c.Deciders) > 0 {
		if c.decidersRaw != "" && len(c.Deciders) == 0 {
			return fmt.Errorf("config: SWITCHBOARD_DECIDERS=%q does not parse as a JSON array of deciders", clipRaw(c.decidersRaw))
		}
		if err := decision.ValidateDeciders(c.Deciders, os.Getenv); err != nil {
			return fmt.Errorf("config: SWITCHBOARD_DECIDERS: %w", err)
		}
	}
	return nil
}

// ReconcileIntervalOrDefault resolves how often the reconcile pass runs. A production Config comes
// from FromEnv, where Validate has already rejected a malformed duration; a Config built as a
// literal (test harnesses) leaves the field zero, which resolves to the default rather than a
// busy loop.
func (c Config) ReconcileIntervalOrDefault() time.Duration {
	if c.ReconcileInterval <= 0 {
		return DefaultReconcileInterval
	}
	return c.ReconcileInterval
}

// ProviderReadOrigins resolves the provider-read origin allowlist. A production Config comes from
// FromEnv, where Validate has already rejected a malformed list; a Config built as a literal whose
// list does not parse resolves to no restriction rather than a panic, because the value is only ever
// consulted to vet an address a caller is trying to store, and refusing to start is Validate's job.
func (c Config) ProviderReadOrigins() []string {
	origins, err := provider.ParseAllowedOrigins(c.ProviderReadAllowedOrigins)
	if err != nil {
		return nil
	}
	return origins
}

// WebhookLimiterBounds resolves the inbound webhook limiter's (rps, burst). A production Config
// comes from FromEnv, where Validate has already rejected a malformed value; a Config built as a
// literal (test harnesses) leaves the fields zero, which resolves to the defaults rather than a
// dead bucket that 429s every delivery.
func (c Config) WebhookLimiterBounds() (float64, float64) {
	rps, burst := float64(c.WebhookRateRPS), float64(c.WebhookBurst)
	if rps < 1 {
		rps = DefaultWebhookRateRPS
	}
	if burst < 1 {
		burst = DefaultWebhookBurst
	}
	return rps, burst
}

// A2ASendLimiterBounds resolves the A2A SendMessage limiter's (rps, burst). A production Config
// comes from FromEnv, where Validate has already rejected a malformed value; a Config built as a
// literal whose values are zero resolves to the defaults rather than a zero-capacity bucket that
// would throttle everything. Governing: SPEC-0018 REQ "Task-Creation Volume Rate Limiting".
func (c Config) A2ASendLimiterBounds() (float64, float64) {
	rps, burst := float64(c.A2ASendRPS), float64(c.A2ASendBurst)
	if rps < 1 {
		rps = DefaultA2ASendRPS
	}
	if burst < 1 {
		burst = DefaultA2ASendBurst
	}
	return rps, burst
}

// DeciderNames lists the configured decider names, in configuration order — what every routing
// grant carries (routing.Grant.Deciders), so a rule's {"decider": "…"} action is granted only
// against the judges that actually run.
func (c Config) DeciderNames() []string {
	names := make([]string, 0, len(c.Deciders))
	for _, d := range c.Deciders {
		if name := strings.TrimSpace(d.Name); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// OIDCConfigured reports whether the OIDC relying-party settings are present.
func (c Config) OIDCConfigured() bool {
	return c.OIDCIssuer != "" && c.OIDCClientID != "" && c.OIDCClientSecret != ""
}

// GitHubConfigured reports whether the GitHub OAuth provider settings are present.
func (c Config) GitHubConfigured() bool {
	return c.GitHubClientID != "" && c.GitHubClientSecret != ""
}

// clipRaw bounds a raw env value inside an error message, so a malformed SWITCHBOARD_DECIDERS
// cannot flood the log or the operator's terminal with its whole (possibly large) value.
func clipRaw(s string) string {
	const max = 200
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
