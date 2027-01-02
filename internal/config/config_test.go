package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestFromEnvDefaults(t *testing.T) {
	_ = os.Unsetenv("SWITCHBOARD_ADDR")
	_ = os.Unsetenv("SWITCHBOARD_DATABASE_URL")
	cfg := FromEnv()
	if cfg.Addr != "127.0.0.1:8080" {
		t.Fatalf("default Addr: got %q, want 127.0.0.1:8080", cfg.Addr)
	}
	if cfg.DatabaseURL != "" {
		t.Fatalf("default DatabaseURL: got %q, want empty", cfg.DatabaseURL)
	}
}

func TestFromEnvOverride(t *testing.T) {
	t.Setenv("SWITCHBOARD_ADDR", "0.0.0.0:9000")
	if got := FromEnv().Addr; got != "0.0.0.0:9000" {
		t.Fatalf("override Addr: got %q, want 0.0.0.0:9000", got)
	}
}

// TestDocsBaseURL pins #563: unset lands on the hosted docs site so a self-hosted landing page
// never emits relative /docs links; an override points the links at the operator's own docs
// deployment, with the trailing slash trimmed like BaseURL.
func TestDocsBaseURL(t *testing.T) {
	t.Setenv("SWITCHBOARD_DOCS_BASE_URL", "")
	if got := FromEnv().DocsBaseURL; got != DefaultDocsBaseURL {
		t.Fatalf("default DocsBaseURL: got %q, want %q", got, DefaultDocsBaseURL)
	}
	t.Setenv("SWITCHBOARD_DOCS_BASE_URL", "https://docs.example.com/docs/")
	if got := FromEnv().DocsBaseURL; got != "https://docs.example.com/docs" {
		t.Fatalf("override DocsBaseURL: got %q, want trailing slash trimmed", got)
	}
}

// TestMetricsTokenValidation pins SPEC-0023 REQ-1's startup contract for the scrape credential:
// unset is valid (the endpoint is then closed), a set token shorter than 32 bytes or carrying
// whitespace / non-ASCII fails startup, and the error never echoes the token.
func TestMetricsTokenValidation(t *testing.T) {
	const good = "0123456789abcdef0123456789abcdef" // exactly 32 bytes; a fixed test value
	for name, tc := range map[string]struct {
		token string
		ok    bool
	}{
		"unset":            {"", true},
		"exactly 32 bytes": {good, true},
		"longer":           {good + good, true},
		"31 bytes":         {good[:31], false},
		"inner space":      {good[:16] + " " + good[16:], false},
		"control char":     {good + "\x01", false},
		"non-ascii":        {good + "é", false},
	} {
		err := Config{MetricsToken: tc.token}.Validate()
		if tc.ok && err != nil {
			t.Errorf("%s: Validate() = %v, want nil", name, err)
		}
		if !tc.ok {
			if err == nil {
				t.Errorf("%s: Validate() = nil, want an error", name)
			} else if tc.token != "" && strings.Contains(err.Error(), tc.token) {
				t.Errorf("%s: validation error echoes the token", name)
			}
		}
	}
}

// TestMetricsTokenFromEnvTrimsWhitespace: a token read from a secret file often carries a trailing
// newline; it must still match the credential a scraper presents.
func TestMetricsTokenFromEnvTrimsWhitespace(t *testing.T) {
	const tok = "0123456789abcdef0123456789abcdef"
	t.Setenv("SWITCHBOARD_METRICS_TOKEN", " "+tok+"\n")
	cfg := FromEnv()
	if cfg.MetricsToken != tok {
		t.Fatalf("MetricsToken not trimmed (len %d, want %d)", len(cfg.MetricsToken), len(tok))
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}
	t.Setenv("SWITCHBOARD_METRICS_TOKEN", "")
	if FromEnv().MetricsToken != "" {
		t.Fatal("unset SWITCHBOARD_METRICS_TOKEN should leave MetricsToken empty")
	}
}

// TestAttemptSummaryFromResult pins SPEC-0034 REQ-5's operator option: off when unset, on for the
// documented "true" (and any other strconv.ParseBool truth), and off for anything unparseable, so a
// typo never turns a risky option on.
func TestAttemptSummaryFromResult(t *testing.T) {
	for value, want := range map[string]bool{
		"":      false,
		"false": false,
		"0":     false,
		"yes":   false,
		"ture":  false,
		"true":  true,
		"TRUE":  true,
		"1":     true,
		" true": true,
	} {
		t.Setenv("SWITCHBOARD_ATTEMPT_SUMMARY_FROM_RESULT", value)
		if got := FromEnv().AttemptSummaryFromResult; got != want {
			t.Errorf("SWITCHBOARD_ATTEMPT_SUMMARY_FROM_RESULT=%q: AttemptSummaryFromResult = %v, want %v", value, got, want)
		}
	}
	_ = os.Unsetenv("SWITCHBOARD_ATTEMPT_SUMMARY_FROM_RESULT")
	if FromEnv().AttemptSummaryFromResult {
		t.Fatal("unset SWITCHBOARD_ATTEMPT_SUMMARY_FROM_RESULT turned the option on; it defaults to off")
	}
}

// TestWebhookAllowSuppliedSecret pins SPEC-0032 REQ-1's opt-in: unset or unparseable is off, so
// create_webhook refuses a caller-supplied secret for a source switchboard mints for unless the
// operator asked otherwise.
func TestWebhookAllowSuppliedSecret(t *testing.T) {
	for value, want := range map[string]bool{
		"":      false,
		"false": false,
		"0":     false,
		"maybe": false,
		"true":  true,
		"1":     true,
	} {
		t.Setenv("SWITCHBOARD_WEBHOOK_ALLOW_SUPPLIED_SECRET", value)
		if got := FromEnv().WebhookAllowSuppliedSecret; got != want {
			t.Errorf("SWITCHBOARD_WEBHOOK_ALLOW_SUPPLIED_SECRET=%q: %v, want %v", value, got, want)
		}
	}
	_ = os.Unsetenv("SWITCHBOARD_WEBHOOK_ALLOW_SUPPLIED_SECRET")
	if FromEnv().WebhookAllowSuppliedSecret {
		t.Fatal("unset SWITCHBOARD_WEBHOOK_ALLOW_SUPPLIED_SECRET turned the option on; it defaults to off")
	}
}

// TestNotifyHookMax pins SPEC-0024 REQ-1's operator bound: unset is 5, 0 is a valid kill switch,
// and a malformed or negative value fails startup rather than silently becoming the default.
func TestNotifyHookMax(t *testing.T) {
	for name, tc := range map[string]struct {
		env  string
		want int
		ok   bool
	}{
		"unset":    {"", DefaultNotifyHookMax, true},
		"zero":     {"0", 0, true},
		"raised":   {"12", 12, true},
		"spaces":   {" 3 ", 3, true},
		"negative": {"-1", -1, false},
		"garbage":  {"five", -1, false},
	} {
		t.Setenv("SWITCHBOARD_NOTIFY_HOOK_MAX", tc.env)
		cfg := FromEnv()
		if cfg.NotifyHookMax != tc.want {
			t.Errorf("%s: NotifyHookMax = %d, want %d", name, cfg.NotifyHookMax, tc.want)
		}
		if err := cfg.Validate(); (err == nil) != tc.ok {
			t.Errorf("%s: Validate() = %v, want ok=%v", name, err, tc.ok)
		}
	}
}

// TestA2ACardFetchAllowCIDRs: the card-fetch allowlist is its own setting, empty by default, and
// falls back to the notify-hook list so an upgrade changes no deployment (SPEC-0039 REQ "Peer
// Registration"). A malformed entry or TTL fails startup naming it.
func TestA2ACardFetchAllowCIDRs(t *testing.T) {
	t.Setenv("SWITCHBOARD_A2A_CARD_FETCH_ALLOW_CIDRS", "")
	t.Setenv("SWITCHBOARD_NOTIFY_HOOK_ALLOW_CIDRS", "")
	cfg := FromEnv()
	if cfg.CardFetchAllowCIDRs() != "" || cfg.A2APeerCardTTL != DefaultA2APeerCardTTL || cfg.Validate() != nil {
		t.Fatalf("defaults: list %q ttl %s err %v", cfg.CardFetchAllowCIDRs(), cfg.A2APeerCardTTL, cfg.Validate())
	}
	// Fallback: a deployment that set only the notify-hook list keeps admitting those ranges.
	t.Setenv("SWITCHBOARD_NOTIFY_HOOK_ALLOW_CIDRS", "10.0.0.0/8")
	if cfg := FromEnv(); cfg.CardFetchAllowCIDRs() != "10.0.0.0/8" || cfg.Validate() != nil {
		t.Fatalf("fallback: %q %v", cfg.CardFetchAllowCIDRs(), cfg.Validate())
	}
	// The card-fetch list wins when set, and leaves the notify-hook list alone.
	t.Setenv("SWITCHBOARD_A2A_CARD_FETCH_ALLOW_CIDRS", " 192.168.1.0/24 ")
	if cfg := FromEnv(); cfg.CardFetchAllowCIDRs() != "192.168.1.0/24" || cfg.NotifyHookAllowCIDRs != "10.0.0.0/8" || cfg.Validate() != nil {
		t.Fatalf("own list: %q %v", cfg.CardFetchAllowCIDRs(), cfg.Validate())
	}
	t.Setenv("SWITCHBOARD_A2A_CARD_FETCH_ALLOW_CIDRS", "10.0.0.0/8, lan")
	if err := FromEnv().Validate(); err == nil || !strings.Contains(err.Error(), "SWITCHBOARD_A2A_CARD_FETCH_ALLOW_CIDRS") {
		t.Fatalf("malformed list: %v", err)
	}
	t.Setenv("SWITCHBOARD_A2A_CARD_FETCH_ALLOW_CIDRS", "")
	t.Setenv("SWITCHBOARD_A2A_PEER_CARD_TTL", "6h")
	if cfg := FromEnv(); cfg.A2APeerCardTTL != 6*time.Hour || cfg.Validate() != nil {
		t.Fatalf("ttl: %s %v", cfg.A2APeerCardTTL, cfg.Validate())
	}
	t.Setenv("SWITCHBOARD_A2A_PEER_CARD_TTL", "soon")
	if err := FromEnv().Validate(); err == nil || !strings.Contains(err.Error(), "SWITCHBOARD_A2A_PEER_CARD_TTL") {
		t.Fatalf("bad ttl: %v", err)
	}
}

// TestNotifyHookAllowCIDRs: SPEC-0024 REQ-3's allowlist is empty by default, accepts a CIDR list,
// and a malformed entry fails startup naming it.
func TestNotifyHookAllowCIDRs(t *testing.T) {
	t.Setenv("SWITCHBOARD_NOTIFY_HOOK_ALLOW_CIDRS", "")
	if cfg := FromEnv(); cfg.NotifyHookAllowCIDRs != "" || cfg.Validate() != nil {
		t.Fatalf("default allowlist = %q, %v", cfg.NotifyHookAllowCIDRs, cfg.Validate())
	}
	t.Setenv("SWITCHBOARD_NOTIFY_HOOK_ALLOW_CIDRS", " 127.0.0.1/32, 192.168.1.0/24 ")
	if err := FromEnv().Validate(); err != nil {
		t.Fatalf("valid allowlist: %v", err)
	}
	t.Setenv("SWITCHBOARD_NOTIFY_HOOK_ALLOW_CIDRS", "10.0.0.0/8, lan")
	if err := FromEnv().Validate(); err == nil || !strings.Contains(err.Error(), "lan") {
		t.Fatalf("malformed allowlist: %v", err)
	}
}

// TestWebhookRateLimitSettings pins #586: unset keeps the values the limiter was hardcoded to
// (10 rps, burst 20), a positive override is applied, and a zero/negative/malformed value fails
// startup naming the variable rather than silently defaulting a typo — a bucket that 429s
// everything (rate or burst 0) would silently drop every inbound delivery.
func TestWebhookRateLimitSettings(t *testing.T) {
	t.Setenv("SWITCHBOARD_WEBHOOK_RATE_RPS", "")
	t.Setenv("SWITCHBOARD_WEBHOOK_BURST", "")
	cfg := FromEnv()
	if cfg.WebhookRateRPS != DefaultWebhookRateRPS || cfg.WebhookBurst != DefaultWebhookBurst {
		t.Fatalf("defaults: got %d/%d, want %d/%d", cfg.WebhookRateRPS, cfg.WebhookBurst, DefaultWebhookRateRPS, DefaultWebhookBurst)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("defaults must validate: %v", err)
	}
	rps, burst := cfg.WebhookLimiterBounds()
	if rps != DefaultWebhookRateRPS || burst != DefaultWebhookBurst {
		t.Fatalf("WebhookLimiterBounds on a literal Config: got %v/%v, want %d/%d", rps, burst, DefaultWebhookRateRPS, DefaultWebhookBurst)
	}

	t.Setenv("SWITCHBOARD_WEBHOOK_RATE_RPS", " 50 ")
	t.Setenv("SWITCHBOARD_WEBHOOK_BURST", "100")
	cfg = FromEnv()
	if cfg.WebhookRateRPS != 50 || cfg.WebhookBurst != 100 {
		t.Fatalf("override: got %d/%d, want 50/100", cfg.WebhookRateRPS, cfg.WebhookBurst)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("override must validate: %v", err)
	}
	if rps, burst := cfg.WebhookLimiterBounds(); rps != 50 || burst != 100 {
		t.Fatalf("WebhookLimiterBounds: got %v/%v, want 50/100", rps, burst)
	}

	for _, key := range []string{"SWITCHBOARD_WEBHOOK_RATE_RPS", "SWITCHBOARD_WEBHOOK_BURST"} {
		other := "SWITCHBOARD_WEBHOOK_BURST"
		if key == "SWITCHBOARD_WEBHOOK_BURST" {
			other = "SWITCHBOARD_WEBHOOK_RATE_RPS"
		}
		for _, bad := range []string{"0", "-1", "ten", "1.5"} {
			t.Setenv(key, bad)
			t.Setenv(other, "")
			err := FromEnv().Validate()
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("%s=%q: Validate() = %v, want an error naming %s", key, bad, err, key)
			}
		}
	}
}

// TestA2ASendRateLimitSettings pins SPEC-0018's per-endpoint SendMessage limiter settings: unset
// keeps the documented defaults (1 todo/s, burst 20), a positive override is applied, and a
// zero/negative/malformed value fails startup naming the variable rather than silently defaulting a
// typo — a zero bucket would throttle every task creation.
func TestA2ASendRateLimitSettings(t *testing.T) {
	t.Setenv("SWITCHBOARD_A2A_SEND_RPS", "")
	t.Setenv("SWITCHBOARD_A2A_SEND_BURST", "")
	cfg := FromEnv()
	if cfg.A2ASendRPS != DefaultA2ASendRPS || cfg.A2ASendBurst != DefaultA2ASendBurst {
		t.Fatalf("defaults: got %d/%d, want %d/%d", cfg.A2ASendRPS, cfg.A2ASendBurst, DefaultA2ASendRPS, DefaultA2ASendBurst)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("defaults must validate: %v", err)
	}
	if rps, burst := cfg.A2ASendLimiterBounds(); rps != DefaultA2ASendRPS || burst != DefaultA2ASendBurst {
		t.Fatalf("A2ASendLimiterBounds: got %v/%v, want %d/%d", rps, burst, DefaultA2ASendRPS, DefaultA2ASendBurst)
	}

	t.Setenv("SWITCHBOARD_A2A_SEND_RPS", " 5 ")
	t.Setenv("SWITCHBOARD_A2A_SEND_BURST", "50")
	cfg = FromEnv()
	if cfg.A2ASendRPS != 5 || cfg.A2ASendBurst != 50 {
		t.Fatalf("override: got %d/%d, want 5/50", cfg.A2ASendRPS, cfg.A2ASendBurst)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("override must validate: %v", err)
	}
	if rps, burst := cfg.A2ASendLimiterBounds(); rps != 5 || burst != 50 {
		t.Fatalf("A2ASendLimiterBounds: got %v/%v, want 5/50", rps, burst)
	}

	for _, key := range []string{"SWITCHBOARD_A2A_SEND_RPS", "SWITCHBOARD_A2A_SEND_BURST"} {
		other := "SWITCHBOARD_A2A_SEND_BURST"
		if key == "SWITCHBOARD_A2A_SEND_BURST" {
			other = "SWITCHBOARD_A2A_SEND_RPS"
		}
		for _, bad := range []string{"0", "-1", "ten", "1.5"} {
			t.Setenv(key, bad)
			t.Setenv(other, "")
			err := FromEnv().Validate()
			if err == nil || !strings.Contains(err.Error(), key) {
				t.Errorf("%s=%q: Validate() = %v, want an error naming %s", key, bad, err, key)
			}
		}
	}
}

// TestProviderReadAllowedOrigins pins #614's operator bound: unset means no restriction (so a stored
// provider address changes no behavior on its own), a valid list parses into origins, and a malformed
// entry fails startup naming the variable — a typo in a security-relevant allowlist must not silently
// admit the origin it failed to describe.
func TestProviderReadAllowedOrigins(t *testing.T) {
	t.Setenv("SWITCHBOARD_PROVIDER_READ_ALLOWED_ORIGINS", "")
	cfg := FromEnv()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("unset allowlist: %v", err)
	}
	if got := cfg.ProviderReadOrigins(); got != nil {
		t.Fatalf("unset allowlist resolves to %v, want no restriction", got)
	}

	t.Setenv("SWITCHBOARD_PROVIDER_READ_ALLOWED_ORIGINS", " https://gitea.stump.rocks,https://api.github.com ")
	cfg = FromEnv()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid allowlist: %v", err)
	}
	want := []string{"https://gitea.stump.rocks", "https://api.github.com"}
	got := cfg.ProviderReadOrigins()
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("ProviderReadOrigins = %v, want %v", got, want)
	}
	if cfg.ProviderReadAllowedOrigins != "https://gitea.stump.rocks,https://api.github.com" {
		t.Fatalf("ProviderReadAllowedOrigins = %q, want the trimmed env value", cfg.ProviderReadAllowedOrigins)
	}

	for _, bad := range []string{"https://gitea.stump.rocks/api/v1", "gitea.stump.rocks", "http://a.example", "https://user:pw@a.example"} {
		t.Setenv("SWITCHBOARD_PROVIDER_READ_ALLOWED_ORIGINS", bad)
		err := FromEnv().Validate()
		if err == nil || !strings.Contains(err.Error(), "SWITCHBOARD_PROVIDER_READ_ALLOWED_ORIGINS") {
			t.Errorf("SWITCHBOARD_PROVIDER_READ_ALLOWED_ORIGINS=%q: Validate() = %v, want an error naming it", bad, err)
		}
	}
}

// TestRelayConfig pins SPEC-0040 REQ-4's operator settings: unset is each default, a valid value is
// honoured, and a malformed, non-positive or over-budget value fails startup rather than silently
// applying the default to a typo. The attempt budget cannot be raised past the spec's three.
func TestRelayConfig(t *testing.T) {
	for _, k := range []string{"SWITCHBOARD_RELAY_QUEUE_SIZE", "SWITCHBOARD_RELAY_WORKERS", "SWITCHBOARD_RELAY_ATTEMPT_TIMEOUT", "SWITCHBOARD_RELAY_MAX_ATTEMPTS"} {
		t.Setenv(k, "")
	}
	def := FromEnv()
	if def.RelayQueueSize != DefaultRelayQueueSize || def.RelayWorkers != DefaultRelayWorkers ||
		def.RelayAttemptTimeout != DefaultRelayAttemptTimeout || def.RelayMaxAttempts != DefaultRelayMaxAttempts {
		t.Fatalf("defaults = %d %d %s %d", def.RelayQueueSize, def.RelayWorkers, def.RelayAttemptTimeout, def.RelayMaxAttempts)
	}
	for _, tc := range map[string]struct{ env, val string }{
		"queue size": {"SWITCHBOARD_RELAY_QUEUE_SIZE", "2048"},
		"workers":    {"SWITCHBOARD_RELAY_WORKERS", "3"},
		"timeout":    {"SWITCHBOARD_RELAY_ATTEMPT_TIMEOUT", "10s"},
		"attempts":   {"SWITCHBOARD_RELAY_MAX_ATTEMPTS", "1"},
	} {
		t.Setenv(tc.env, tc.val)
		cfg := FromEnv()
		if err := cfg.Validate(); err != nil {
			t.Errorf("%s=%s: Validate() = %v", tc.env, tc.val, err)
		}
	}
	for _, tc := range map[string]struct{ env, val string }{
		"zero queue":    {"SWITCHBOARD_RELAY_QUEUE_SIZE", "0"},
		"negative":      {"SWITCHBOARD_RELAY_WORKERS", "-2"},
		"garbage":       {"SWITCHBOARD_RELAY_QUEUE_SIZE", "many"},
		"zero timeout":  {"SWITCHBOARD_RELAY_ATTEMPT_TIMEOUT", "0s"},
		"bad duration":  {"SWITCHBOARD_RELAY_ATTEMPT_TIMEOUT", "5"},
		"over budget":   {"SWITCHBOARD_RELAY_MAX_ATTEMPTS", "4"},
		"zero attempts": {"SWITCHBOARD_RELAY_MAX_ATTEMPTS", "0"},
	} {
		t.Setenv(tc.env, tc.val)
		err := FromEnv().Validate()
		if err == nil || !strings.Contains(err.Error(), tc.env) {
			t.Errorf("%s=%s: Validate() = %v, want an error naming %s", tc.env, tc.val, err, tc.env)
		}
		t.Setenv(tc.env, "")
	}
}

// TestA2APushConfig pins SPEC-0019's operator settings: unset is each default, a valid value is
// honoured, and a malformed, non-positive or over-ceiling value fails startup rather than silently
// applying the default to a typo. Governing: SPEC-0019 REQ "Authenticated, Retried Delivery".
func TestA2APushConfig(t *testing.T) {
	for _, k := range []string{
		"SWITCHBOARD_A2A_PUSH_QUEUE_SIZE", "SWITCHBOARD_A2A_PUSH_WORKERS",
		"SWITCHBOARD_A2A_PUSH_ATTEMPT_TIMEOUT", "SWITCHBOARD_A2A_PUSH_MAX_ATTEMPTS",
		"SWITCHBOARD_A2A_PUSH_RATE_PER_MINUTE",
	} {
		t.Setenv(k, "")
	}
	def := FromEnv()
	if def.A2APushQueueSize != DefaultA2APushQueueSize || def.A2APushWorkers != DefaultA2APushWorkers ||
		def.A2APushAttemptTimeout != DefaultA2APushAttemptTimeout ||
		def.A2APushMaxAttempts != DefaultA2APushMaxAttempts ||
		def.A2APushRatePerMinute != DefaultA2APushRatePerMinute {
		t.Fatalf("defaults = %d %d %s %d %d", def.A2APushQueueSize, def.A2APushWorkers,
			def.A2APushAttemptTimeout, def.A2APushMaxAttempts, def.A2APushRatePerMinute)
	}
	for _, tc := range map[string]struct{ env, val string }{
		"queue size": {"SWITCHBOARD_A2A_PUSH_QUEUE_SIZE", "2048"},
		"workers":    {"SWITCHBOARD_A2A_PUSH_WORKERS", "3"},
		"timeout":    {"SWITCHBOARD_A2A_PUSH_ATTEMPT_TIMEOUT", "10s"},
		"attempts":   {"SWITCHBOARD_A2A_PUSH_MAX_ATTEMPTS", "8"},
		"rate":       {"SWITCHBOARD_A2A_PUSH_RATE_PER_MINUTE", "60"},
	} {
		t.Setenv(tc.env, tc.val)
		cfg := FromEnv()
		if err := cfg.Validate(); err != nil {
			t.Errorf("%s=%s: Validate() = %v", tc.env, tc.val, err)
		}
	}
	// The honoured values are the configured ones, not the defaults.
	t.Setenv("SWITCHBOARD_A2A_PUSH_MAX_ATTEMPTS", "8")
	if cfg := FromEnv(); cfg.A2APushMaxAttempts != 8 {
		t.Fatalf("A2APushMaxAttempts = %d, want 8", cfg.A2APushMaxAttempts)
	}
	t.Setenv("SWITCHBOARD_A2A_PUSH_MAX_ATTEMPTS", "")
	for _, tc := range map[string]struct{ env, val string }{
		"zero queue":    {"SWITCHBOARD_A2A_PUSH_QUEUE_SIZE", "0"},
		"negative":      {"SWITCHBOARD_A2A_PUSH_WORKERS", "-2"},
		"garbage":       {"SWITCHBOARD_A2A_PUSH_QUEUE_SIZE", "many"},
		"zero timeout":  {"SWITCHBOARD_A2A_PUSH_ATTEMPT_TIMEOUT", "0s"},
		"bad duration":  {"SWITCHBOARD_A2A_PUSH_ATTEMPT_TIMEOUT", "5"},
		"over ceiling":  {"SWITCHBOARD_A2A_PUSH_MAX_ATTEMPTS", "101"},
		"zero attempts": {"SWITCHBOARD_A2A_PUSH_MAX_ATTEMPTS", "0"},
		"garbage rate":  {"SWITCHBOARD_A2A_PUSH_RATE_PER_MINUTE", "fast"},
	} {
		t.Setenv(tc.env, tc.val)
		err := FromEnv().Validate()
		if err == nil || !strings.Contains(err.Error(), tc.env) {
			t.Errorf("%s=%s: Validate() = %v, want an error naming %s", tc.env, tc.val, err, tc.env)
		}
		t.Setenv(tc.env, "")
	}
}

// TestReconcileConfig pins #616's operator settings: the pass is a dry run unless the operator turns
// its writes on (unset or unparseable leaves them off, like every risky opt-in), and the interval is
// a positive duration or the default — a typo fails startup rather than silently applying the default.
func TestReconcileConfig(t *testing.T) {
	t.Setenv("SWITCHBOARD_RECONCILE_INTERVAL", "")
	for value, want := range map[string]bool{
		"":      false,
		"false": false,
		"0":     false,
		"maybe": false,
		"true":  true,
		"1":     true,
	} {
		t.Setenv("SWITCHBOARD_RECONCILE_APPLY", value)
		if got := FromEnv().ReconcileApply; got != want {
			t.Errorf("SWITCHBOARD_RECONCILE_APPLY=%q: %v, want %v", value, got, want)
		}
	}
	t.Setenv("SWITCHBOARD_RECONCILE_APPLY", "")
	def := FromEnv()
	if def.ReconcileApply {
		t.Fatal("unset SWITCHBOARD_RECONCILE_APPLY turned writes on; the pass defaults to a dry run")
	}
	if err := def.Validate(); err != nil {
		t.Fatalf("defaults: %v", err)
	}
	if def.ReconcileInterval != DefaultReconcileInterval || def.ReconcileIntervalOrDefault() != DefaultReconcileInterval {
		t.Fatalf("ReconcileInterval = %s, want the default %s", def.ReconcileInterval, DefaultReconcileInterval)
	}

	t.Setenv("SWITCHBOARD_RECONCILE_INTERVAL", " 2h ")
	cfg := FromEnv()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid interval: %v", err)
	}
	if cfg.ReconcileInterval != 2*time.Hour || cfg.ReconcileIntervalOrDefault() != 2*time.Hour {
		t.Fatalf("ReconcileInterval = %s, want 2h", cfg.ReconcileInterval)
	}
	for _, bad := range []string{"0", "-5m", "soon", "1"} {
		t.Setenv("SWITCHBOARD_RECONCILE_INTERVAL", bad)
		err := FromEnv().Validate()
		if err == nil || !strings.Contains(err.Error(), "SWITCHBOARD_RECONCILE_INTERVAL") {
			t.Errorf("SWITCHBOARD_RECONCILE_INTERVAL=%q: Validate() = %v, want an error naming it", bad, err)
		}
	}
	// A Config built as a literal leaves the interval zero; it resolves to the default, not a busy loop.
	if got := (Config{}).ReconcileIntervalOrDefault(); got != DefaultReconcileInterval {
		t.Fatalf("zero interval resolves to %s, want the default", got)
	}
}

// TestDecisionDefaults pins the decision block's off-by-default shape: nothing enabled, the
// v1 provider, the provider's own default endpoint, the 0.8 threshold and the 4000-character
// state bound, and the v1 adapter pair with the webhook credential reference.
func TestDecisionDefaults(t *testing.T) {
	for _, k := range []string{
		"SWITCHBOARD_DECISION_ENABLED", "SWITCHBOARD_DECISION_PROVIDER", "SWITCHBOARD_DECISION_ENDPOINT",
		"SWITCHBOARD_DECISION_THRESHOLD", "SWITCHBOARD_DECISION_MAX_STATE", "SWITCHBOARD_DECISION_ADAPTERS",
	} {
		_ = os.Unsetenv(k)
	}
	cfg := FromEnv()
	if cfg.Decision.Enabled {
		t.Fatal("decision enrichment on by default")
	}
	if cfg.Decision.Provider != "systemone" {
		t.Fatalf("default provider: got %q", cfg.Decision.Provider)
	}
	if cfg.Decision.Endpoint != "http://ai05.stump.rocks:8002/v1/systemone" {
		t.Fatalf("default endpoint: got %q", cfg.Decision.Endpoint)
	}
	if cfg.DecisionThresholdOrDefault() != 0.8 {
		t.Fatalf("default threshold: got %v", cfg.DecisionThresholdOrDefault())
	}
	if cfg.DecisionMaxStateOrDefault() != 4000 {
		t.Fatalf("default max state: got %v", cfg.DecisionMaxStateOrDefault())
	}
	if len(cfg.Decision.Adapters) != 2 ||
		cfg.Decision.Adapters[0] != (DecisionAdapter{Name: "gitea", Credential: "webhook"}) ||
		cfg.Decision.Adapters[1] != (DecisionAdapter{Name: "github", Credential: "webhook"}) {
		t.Fatalf("default adapters: got %+v", cfg.Decision.Adapters)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config invalid: %v", err)
	}
}

// TestDecisionParsing pins the env surface: the flag, the provider and endpoint overrides, the
// threshold and state bound, and the adapter list's name and name=credential entries.
func TestDecisionParsing(t *testing.T) {
	t.Setenv("SWITCHBOARD_DECISION_ENABLED", "1")
	t.Setenv("SWITCHBOARD_DECISION_PROVIDER", "systemone")
	t.Setenv("SWITCHBOARD_DECISION_ENDPOINT", "http://decisions.example/v1/systemone")
	t.Setenv("SWITCHBOARD_DECISION_THRESHOLD", "0.9")
	t.Setenv("SWITCHBOARD_DECISION_MAX_STATE", "512")
	t.Setenv("SWITCHBOARD_DECISION_ADAPTERS", " gitea , github=webhook , ")
	cfg := FromEnv()
	if !cfg.Decision.Enabled {
		t.Fatal("enabled flag not read")
	}
	if cfg.Decision.Endpoint != "http://decisions.example/v1/systemone" {
		t.Fatalf("endpoint: got %q", cfg.Decision.Endpoint)
	}
	if cfg.DecisionThresholdOrDefault() != 0.9 || cfg.DecisionMaxStateOrDefault() != 512 {
		t.Fatalf("threshold/max state: got %v/%v", cfg.Decision.Threshold, cfg.Decision.MaxStateLen)
	}
	if len(cfg.Decision.Adapters) != 2 ||
		cfg.Decision.Adapters[0] != (DecisionAdapter{Name: "gitea", Credential: "webhook"}) ||
		cfg.Decision.Adapters[1] != (DecisionAdapter{Name: "github", Credential: "webhook"}) {
		t.Fatalf("adapters: got %+v", cfg.Decision.Adapters)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid block rejected: %v", err)
	}
}

// TestDecisionValidationRefusal pins the startup contract: an unknown provider, an unknown
// adapter, a credential reference nothing understands, or a threshold outside (0,1] fails
// startup when the block is on — and the block off means none of it is checked.
func TestDecisionValidationRefusal(t *testing.T) {
	enabled := func(mutate func(*DecisionConfig)) error {
		c := Config{Decision: DecisionConfig{Enabled: true, Provider: "systemone",
			Endpoint: "http://decisions.example", Adapters: []DecisionAdapter{{Name: "gitea", Credential: "webhook"}}}}
		mutate(&c.Decision)
		return c.Validate()
	}
	if err := enabled(func(d *DecisionConfig) { d.Provider = "hosted-jev" }); err == nil || !strings.Contains(err.Error(), "SWITCHBOARD_DECISION_PROVIDER") {
		t.Fatalf("unknown provider: got %v", err)
	}
	if err := enabled(func(d *DecisionConfig) { d.Endpoint = "not a url" }); err == nil || !strings.Contains(err.Error(), "SWITCHBOARD_DECISION_ENDPOINT") {
		t.Fatalf("malformed endpoint: got %v", err)
	}
	if err := enabled(func(d *DecisionConfig) { d.Threshold = 1.2 }); err == nil || !strings.Contains(err.Error(), "SWITCHBOARD_DECISION_THRESHOLD") {
		t.Fatalf("threshold over 1: got %v", err)
	}
	if err := enabled(func(d *DecisionConfig) { d.Adapters = []DecisionAdapter{{Name: "jira", Credential: "webhook"}} }); err == nil || !strings.Contains(err.Error(), "SWITCHBOARD_DECISION_ADAPTERS") {
		t.Fatalf("unknown adapter: got %v", err)
	}
	if err := enabled(func(d *DecisionConfig) { d.Adapters = []DecisionAdapter{{Name: "gitea", Credential: "env:SECRET"}} }); err == nil || !strings.Contains(err.Error(), "credential") {
		t.Fatalf("unknown credential reference: got %v", err)
	}
	// Off means unchecked: a malformed block with the flag unset never blocks startup.
	off := Config{Decision: DecisionConfig{Provider: "nonsense", Endpoint: "not a url"}}
	if err := off.Validate(); err != nil {
		t.Fatalf("disabled block rejected: %v", err)
	}
}
