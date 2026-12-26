package main

// The Operator Verbs
//
// What each subcommand does against /api/v1, and how it prints. Human output is the default;
// --json prints the API's own response for scripts and agents. The vend reveal prints the
// one-time credential the same way the web wizard does, because it is never retrievable again
// (SPEC-0007) — and it prints the same .mcp.json wiring, straight from the API's mcp_json field.
//
// @joestump-agent 09/03/2026 - Per-verb flag sets, --json, status, and an idempotent logout.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/stump-wtf/switchboard/internal/lease"
	"github.com/stump-wtf/switchboard/internal/mcp"
)

// --- login / logout / status ---

func cmdLogin(c *cli, args []string) int {
	fs := c.flagSet("login", "[URL]", "Sign in to a switchboard deployment over OAuth (opens your browser).\n"+
		"The URL may also come from $SWITCHBOARD_URL, or from the saved credentials when logging in again.")
	noBrowser := fs.Bool("no-browser", false, "print the login URL instead of opening a browser")
	device := fs.Bool("device", false, "sign in from a headless machine: show a code, approve it on any other device (RFC 8628)")
	pos, exit, ok := c.parseArgs(fs, args)
	if !ok {
		return exit
	}
	if len(pos) > 1 {
		return c.usageError(fs, fmt.Sprintf("unexpected argument %q", pos[1]))
	}
	base := ""
	if len(pos) == 1 {
		base = pos[0]
	}
	if base == "" {
		base = c.getenv("SWITCHBOARD_URL")
	}
	if base == "" {
		if saved, err := c.loadCredentials(); err == nil {
			base = saved.BaseURL
		}
	}
	if base == "" {
		return c.usageError(fs, "give the deployment URL (switchboard login https://sb.example.com) or set SWITCHBOARD_URL")
	}
	base, err := normalizeBaseURL(base)
	if err != nil {
		return c.usageError(fs, err.Error())
	}

	var creds *credentials
	if *device {
		creds, err = c.loginDevice(context.Background(), base)
	} else {
		opener := c.openBrowser
		if *noBrowser {
			opener = nil
		}
		creds, err = c.login(context.Background(), base, opener)
	}
	if err != nil {
		return c.fail(err)
	}
	if err := c.saveCredentials(creds); err != nil {
		return c.fail(err)
	}
	path, _ := c.credentialsPath()
	fmt.Fprintf(c.stdout, "Logged in to %s\nCredentials saved to %s\n", creds.BaseURL, path)
	return exitOK
}

func cmdLogout(c *cli, args []string) int {
	fs := c.flagSet("logout", "", "Forget the local credentials. The grant itself stays valid until it expires or the\n"+
		"deployment revokes it; logging out only removes the tokens from this machine.")
	if pos, exit, ok := c.parseArgs(fs, args); !ok {
		return exit
	} else if len(pos) > 0 {
		return c.usageError(fs, fmt.Sprintf("unexpected argument %q", pos[0]))
	}
	creds, err := c.loadCredentials()
	if errors.Is(err, errNotLoggedIn) {
		fmt.Fprintln(c.stdout, "Not logged in.")
		return exitOK
	}
	if err := c.removeCredentials(); err != nil {
		return c.fail(err)
	}
	if creds != nil && creds.BaseURL != "" {
		fmt.Fprintf(c.stdout, "Logged out of %s.\n", creds.BaseURL)
	} else {
		fmt.Fprintln(c.stdout, "Logged out.")
	}
	return exitOK
}

func cmdStatus(c *cli, args []string) int {
	fs := c.flagSet("status", "", "Show where you are logged in and whether the local credentials are live.")
	if pos, exit, ok := c.parseArgs(fs, args); !ok {
		return exit
	} else if len(pos) > 0 {
		return c.usageError(fs, fmt.Sprintf("unexpected argument %q", pos[0]))
	}
	path, _ := c.credentialsPath()
	creds, err := c.loadCredentials()
	if err != nil {
		fmt.Fprintf(c.stdout, "Not logged in. Run `switchboard login <URL>` to sign in.\n  credentials  %s\n", path)
		return exitFailure
	}
	fmt.Fprintf(c.stdout, "Logged in to %s\n  credentials  %s\n", creds.BaseURL, path)
	switch {
	case creds.ExpiresAt.IsZero():
		fmt.Fprintln(c.stdout, "  access token no expiry recorded")
	case creds.ExpiresAt.After(c.now()):
		fmt.Fprintf(c.stdout, "  access token expires in %s (refreshes automatically)\n", roundDuration(creds.ExpiresAt.Sub(c.now())))
	default:
		fmt.Fprintf(c.stdout, "  access token expired %s ago (refreshes automatically on the next call)\n", roundDuration(c.now().Sub(creds.ExpiresAt)))
	}
	return exitOK
}

// --- vend ---

// vendResponse is the API's vend document (docs/reference/openapi.yaml VendEndpointOut).
type vendResponse struct {
	AgentName string   `json:"agent_name"`
	Slug      string   `json:"slug"`
	MCPURL    string   `json:"mcp_url"`
	Token     string   `json:"token"`
	Queue     string   `json:"queue"`
	Verbs     []string `json:"verbs"`
	Webhook   struct {
		WebhookID string `json:"webhook_id"`
		IngestURL string `json:"ingest_url"`
		TrustMode string `json:"trust_mode"`
	} `json:"webhook"`
	MCPJSON   json.RawMessage `json:"mcp_json"`
	ExpiresAt *time.Time      `json:"expires_at"`
	// The endpoint's default claim lease (ADR-0043): its own setting, null for the server default,
	// and the lease a claim with no lease_ttl_seconds actually gets.
	DefaultLease   *int `json:"default_lease_ttl_seconds"`
	EffectiveLease int  `json:"effective_lease_ttl_seconds"`
}

// leaseTTLUsage is the --lease-ttl flag text vend and edit share.
var leaseTTLUsage = fmt.Sprintf("default claim lease: a duration (45m, 1h) or seconds (3600), %d to %d seconds; "+
	"what a claim or heartbeat without lease_ttl_seconds gets (the server default is %ds)",
	lease.MinDefaultSeconds, lease.MaxSeconds, lease.DefaultSeconds)

// parseLeaseFlag converts --lease-ttl to whole seconds client-side. The bounds are the server's to
// enforce, so an out-of-range value travels and comes back as the server's refusal.
func parseLeaseFlag(v string) (int, error) {
	n, err := lease.ParseSeconds(v)
	if err != nil {
		return 0, fmt.Errorf("--lease-ttl %q: use a duration like 45m or 1h, or whole seconds", v)
	}
	return n, nil
}

// leaseText renders a default lease for the CLI's text output.
func leaseText(def *int, effective int) string {
	if def == nil {
		return lease.Label(effective) + " (server default)"
	}
	return lease.Label(*def)
}

// verbPresetNames renders the vend presets for help text, straight from the table the server
// resolves them with, so the CLI cannot advertise a preset that does not exist.
func verbPresetNames() string {
	names := make([]string, 0, len(mcp.VendPresets))
	for _, p := range mcp.VendPresets {
		names = append(names, p.Name)
	}
	return strings.Join(names, ", ")
}

func cmdVend(c *cli, args []string) int {
	fs := c.flagSet("endpoint vend", "NAME", "Register an agent and vend its scoped MCP endpoint, its queue, and a token-trust\n"+
		"ingestion webhook in one call. The credential is printed ONCE — store it now.\n"+
		"The verb grant defaults narrow: the eight todo verbs and the endpoint's own lease verbs. See --verbs.")
	queue := fs.String("queue", "inbox", "the queue the endpoint drains and the webhook feeds")
	fs.StringVar(queue, "q", "inbox", "shorthand for --queue")
	verbs := fs.String("verbs", "", "the MCP verbs to grant: verb names and/or presets ("+verbPresetNames()+"), "+
		"comma-separated; unknown names are refused before anything is minted (default: the todo verbs plus the lease verbs)")
	webhookAdmin := fs.Bool("allow-webhook-admin", false, "add the webhook, routing, rule, trusted-actor and event verbs to the grant; "+
		"a worker lane needs none of them, and without this the endpoint cannot administer webhooks")
	sourceTypes := fs.String("source-types", "", "source types the endpoint may create webhooks for, comma-separated; "+
		"naming any ceiling flag below replaces the basics defaults (generic, max 1, --queue) with the scope you name")
	allowedQueues := fs.String("allowed-queues", "", "queues those webhooks may deliver to, comma-separated (default: --queue)")
	webhookMax := fs.Int("webhook-max", 0, "how many webhooks the endpoint may create itself; named as 0 it vends an MCP-only "+
		"endpoint with no webhook at all")
	ttl := fs.String("ttl", "", "credential lifetime: a duration (90m, 24h) or a whole coarse count (7d, 4w); blank means valid until revoked")
	fromFile := fs.String("from-file", "", "JSON scope file carrying name, queue, verbs, replay_targets, source_types, allowed_queues, "+
		"webhook_max, ttl and default_lease_ttl_seconds; a flag here overrides what the file says")
	secretFile := fs.String("secret-file", "", "write the bearer token to this file (mode 0600) instead of printing it")
	envFile := fs.String("env-file", "", "write SWITCHBOARD_MCP_URL and SWITCHBOARD_ENDPOINT_TOKEN to this file (mode 0600) instead of printing them")
	leaseTTL := fs.String("lease-ttl", "", leaseTTLUsage)
	asJSON := fs.Bool("json", false, "print the raw API response")
	pos, exit, ok := c.parseArgs(fs, args)
	if !ok {
		return exit
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	if len(pos) > 1 {
		return c.usageError(fs, fmt.Sprintf("unexpected argument %q", pos[1]))
	}
	// What the scope file says, where the flags that were not typed take their value from. A field
	// neither flag nor file names stays out of the request, so the server's default applies to it: one
	// default, not two that can drift.
	var scopeFile *vendScopeFile
	if p := strings.TrimSpace(*fromFile); p != "" {
		f, err := readVendScopeFile(p)
		if err != nil {
			return c.usageError(fs, err.Error())
		}
		scopeFile = f
	}
	name := ""
	if len(pos) == 1 {
		name = strings.TrimSpace(pos[0])
	}
	if name == "" && scopeFile != nil {
		name = strings.TrimSpace(scopeFile.Name)
	}
	if name == "" {
		return c.usageError(fs, "an agent name is required (switchboard endpoint vend NAME, or name in --from-file)")
	}
	drain := strings.TrimSpace(*queue)
	if !flagWasSet(set, "queue", "q") && scopeFile != nil && strings.TrimSpace(scopeFile.Queue) != "" {
		drain = strings.TrimSpace(scopeFile.Queue)
	}
	if drain == "" {
		return c.usageError(fs, "--queue must not be empty")
	}
	req := map[string]any{"name": name, "queue": drain}
	var sentSources, sentQueues []string
	var sentMax *int
	if scopeFile != nil && len(scopeFile.ReplayTargets) > 0 {
		req["replay_targets"] = scopeFile.ReplayTargets
	}
	// The verb grant: named verbs and/or the admin opt-in, resolved HERE so a mistyped verb stops the
	// command before the deployment mints an agent, an endpoint and a webhook. With neither, the field
	// is omitted and the server's narrow default applies — one default, not two (ADR-0047).
	spec := []string{}
	if set["verbs"] {
		spec = append(spec, splitCSV(*verbs)...)
	} else if scopeFile != nil {
		spec = append(spec, scopeFile.Verbs...)
	}
	if *webhookAdmin {
		spec = append(spec, "webhook-admin")
	}
	if len(spec) > 0 {
		grant, err := mcp.VendVerbGrant(spec)
		if err != nil {
			return c.usageError(fs, err.Error())
		}
		req["verbs"] = grant
	}
	if v, ok := scopeList(set, "source-types", *sourceTypes, fileSourceTypes(scopeFile)); ok {
		sentSources = v
		req["source_types"] = v
	}
	if v, ok := scopeList(set, "allowed-queues", *allowedQueues, fileAllowedQueues(scopeFile)); ok {
		sentQueues = v
		req["allowed_queues"] = v
	}
	if set["webhook-max"] {
		max := *webhookMax
		sentMax = &max
		req["webhook_max"] = max
	} else if scopeFile != nil && scopeFile.WebhookMax != nil {
		sentMax = scopeFile.WebhookMax
		req["webhook_max"] = *scopeFile.WebhookMax
	}
	// The credential lifetime is read here, in the wizard's vocabulary, so a mistyped ttl is a usage
	// error rather than a minted endpoint. Blank means valid until revoked; it is never a zero duration.
	lifetime := strings.TrimSpace(*ttl)
	if !set["ttl"] && scopeFile != nil {
		lifetime = strings.TrimSpace(scopeFile.TTL)
	}
	if lifetime != "" {
		req["ttl"] = lifetime
	}
	if err := checkVendScope(sentSources, sentQueues, sentMax, lifetime); err != nil {
		return c.usageError(fs, err.Error())
	}
	dest, err := secretDestination(*secretFile, *envFile)
	if err != nil {
		return c.usageError(fs, err.Error())
	}
	if strings.TrimSpace(*leaseTTL) != "" {
		seconds, err := parseLeaseFlag(*leaseTTL)
		if err != nil {
			return c.usageError(fs, err.Error())
		}
		req["default_lease_ttl_seconds"] = seconds
	} else if scopeFile != nil && scopeFile.DefaultLeaseTTLSeconds != nil {
		req["default_lease_ttl_seconds"] = *scopeFile.DefaultLeaseTTLSeconds
	}

	api, err := c.apiClient(context.Background())
	if err != nil {
		return c.fail(err)
	}
	body, err := api.post("/api/v1/endpoints", req)
	if err != nil {
		return c.fail(err)
	}
	if *asJSON {
		if dest.path == "" {
			return c.printJSON(body)
		}
		var probe struct {
			MCPURL string `json:"mcp_url"`
			Token  string `json:"token"`
		}
		if err := json.Unmarshal(body, &probe); err != nil {
			return c.fail(fmt.Errorf("vend: malformed response: %w", err))
		}
		if err := writeVendSecret(dest, probe.MCPURL, probe.Token); err != nil {
			return c.fail(err)
		}
		fmt.Fprintf(c.stderr, "switchboard: the endpoint credential was written to %s (mode 0600) and is not in the printed body\n", dest.path)
		return c.printJSON(redactVendBody(body))
	}
	var v vendResponse
	if err := json.Unmarshal(body, &v); err != nil {
		return c.fail(fmt.Errorf("vend: malformed response: %w", err))
	}
	if dest.path != "" {
		if err := writeVendSecret(dest, v.MCPURL, v.Token); err != nil {
			return c.fail(err)
		}
	}
	printVendReveal(c.stdout, v, dest)
	return exitOK
}

// printVendReveal renders the one-time reveal: the same fields, warning, and .mcp.json wiring the
// web wizard's reveal shows (SPEC-0007, SPEC-0015). With a destination file named the credential is in
// that file, so neither the token line nor the wiring block that embeds the same token is printed.
func printVendReveal(w io.Writer, v vendResponse, dest secretDest) {
	fmt.Fprintf(w, "Vended %s (slug %s) on queue %s.\n", v.AgentName, v.Slug, v.Queue)
	fmt.Fprintln(w, "This credential is shown ONCE and cannot be recovered — store it now.")
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "  MCP endpoint\t%s\n", v.MCPURL)
	if dest.path != "" {
		fmt.Fprintf(tw, "  Bearer token\twritten to %s (mode 0600), not printed\n", dest.path)
	} else {
		fmt.Fprintf(tw, "  Bearer token\t%s\n", v.Token)
	}
	if v.Webhook.IngestURL != "" {
		fmt.Fprintf(tw, "  Ingest URL\t%s\n", v.Webhook.IngestURL)
		fmt.Fprintf(tw, "  \t(any producer POSTs here; the unguessable URL is its credential)\n")
	} else {
		fmt.Fprintf(tw, "  Ingest URL\tnot minted — the endpoint works over MCP; create a webhook with create_webhook\n")
	}
	fmt.Fprintf(tw, "  Verbs\t%s\n", strings.Join(v.Verbs, " "))
	if v.ExpiresAt != nil {
		fmt.Fprintf(tw, "  Expires\t%s\n", v.ExpiresAt.UTC().Format(time.RFC3339))
	} else {
		fmt.Fprintf(tw, "  Expires\tnever (valid until revoked)\n")
	}
	if v.EffectiveLease > 0 {
		fmt.Fprintf(tw, "  Lease\t%s\n", leaseText(v.DefaultLease, v.EffectiveLease))
	}
	_ = tw.Flush()
	// The audit line issue #589 asked for, on the surface where the credential is printed: an
	// operator vending from a script sees that this token can rewrite routing, not just drain a
	// queue. The narrow default never trips it. Governing: ADR-0047.
	if held := mcp.WebhookAdminVerbsIn(v.Verbs); len(held) > 0 {
		fmt.Fprintf(w, "\nWarning: %d of these %d verbs administer webhooks, routing and event history — they\n"+
			"can rotate or delete a webhook, rewrite routing rules and replay events. A worker lane needs\n"+
			"none of them, and the default grant names none of them: ask for what a lane needs with --verbs.\n",
			len(held), len(v.Verbs))
	}
	if len(v.MCPJSON) > 0 && dest.path == "" {
		var pretty bytes.Buffer
		if json.Indent(&pretty, v.MCPJSON, "", "  ") == nil {
			fmt.Fprintln(w)
			fmt.Fprintln(w, "Client wiring — paste into your MCP client's .mcp.json:")
			fmt.Fprintln(w, pretty.String())
		}
	}
}

// --- endpoints / agents ---

func cmdEndpoints(c *cli, args []string) int {
	fs := c.flagSet("endpoint list", "", "List the vended endpoints you own. Credentials are never shown: a token is revealed\n"+
		"exactly once, at vend time.")
	asJSON := fs.Bool("json", false, "print the raw API response")
	verbose := fs.Bool("verbose", false, "print the verbs each endpoint holds by name, not just the count")
	fs.BoolVar(verbose, "v", false, "shorthand for --verbose")
	if pos, exit, ok := c.parseArgs(fs, args); !ok {
		return exit
	} else if len(pos) > 0 {
		return c.usageError(fs, fmt.Sprintf("unexpected argument %q", pos[0]))
	}
	api, err := c.apiClient(context.Background())
	if err != nil {
		return c.fail(err)
	}
	body, err := api.get("/api/v1/endpoints")
	if err != nil {
		return c.fail(err)
	}
	if *asJSON {
		return c.printJSON(body)
	}
	var rows []struct {
		Slug           string     `json:"slug"`
		AgentName      string     `json:"agent_name"`
		State          string     `json:"state"`
		Queues         []string   `json:"queues"`
		ExpiresAt      *time.Time `json:"expires_at"`
		Verbs          []string   `json:"verbs"`
		DefaultLease   *int       `json:"default_lease_ttl_seconds"`
		EffectiveLease int        `json:"effective_lease_ttl_seconds"`
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		return c.fail(fmt.Errorf("endpoints: malformed response: %w", err))
	}
	if len(rows) == 0 {
		fmt.Fprintln(c.stdout, "No endpoints vended yet. Run `switchboard endpoint vend NAME` to vend one.")
		return exitOK
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "SLUG\tAGENT\tSTATE\tQUEUES\tEXPIRES\tLEASE\tVERBS")
	for _, r := range rows {
		expires := "never"
		if r.ExpiresAt != nil {
			expires = r.ExpiresAt.UTC().Format(time.RFC3339)
		}
		// An older server sends no lease fields; say nothing rather than a wrong number.
		leaseCol := "-"
		if r.EffectiveLease > 0 {
			leaseCol = leaseText(r.DefaultLease, r.EffectiveLease)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.Slug, r.AgentName, r.State, strings.Join(r.Queues, ","), expires,
			leaseCol, verbsColumn(r.Verbs, *verbose))
	}
	_ = tw.Flush()
	return exitOK
}

// verbsColumn renders the VERBS audit column of `endpoint list`: the verb count, with the
// webhook-admin verbs called out so an operator scanning lanes sees which credentials can rewrite
// routing, and the verb names themselves under -v. An older server sends no verbs field: say nothing
// rather than a wrong number, the way the LEASE column does. Governing: ADR-0047.
func verbsColumn(verbs []string, verbose bool) string {
	if verbs == nil {
		return "-"
	}
	if verbose {
		return strings.Join(verbs, " ")
	}
	if held := mcp.WebhookAdminVerbsIn(verbs); len(held) > 0 {
		return fmt.Sprintf("%d (%d webhook-admin)", len(verbs), len(held))
	}
	return fmt.Sprintf("%d", len(verbs))
}

func cmdAgents(c *cli, args []string) int {
	fs := c.flagSet("agent list", "", "List your registered agents.")
	asJSON := fs.Bool("json", false, "print the raw API response")
	if pos, exit, ok := c.parseArgs(fs, args); !ok {
		return exit
	} else if len(pos) > 0 {
		return c.usageError(fs, fmt.Sprintf("unexpected argument %q", pos[0]))
	}
	api, err := c.apiClient(context.Background())
	if err != nil {
		return c.fail(err)
	}
	body, err := api.get("/api/v1/agents")
	if err != nil {
		return c.fail(err)
	}
	if *asJSON {
		return c.printJSON(body)
	}
	var rows []struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(body, &rows); err != nil {
		return c.fail(fmt.Errorf("agents: malformed response: %w", err))
	}
	if len(rows) == 0 {
		fmt.Fprintln(c.stdout, "No agents registered yet. Run `switchboard vend NAME` to register one.")
		return exitOK
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tDESCRIPTION")
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", r.ID, r.Name, r.Description)
	}
	_ = tw.Flush()
	return exitOK
}

// --- shared output helpers ---

// printJSON pretty-prints an API response body verbatim (field order preserved).
func (c *cli) printJSON(body []byte) int {
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, body, "", "  "); err != nil {
		// Not JSON after all: print what the server sent rather than nothing.
		fmt.Fprintln(c.stdout, strings.TrimSpace(string(body)))
		return exitOK
	}
	fmt.Fprintln(c.stdout, pretty.String())
	return exitOK
}

// normalizeBaseURL accepts what an operator types (a trailing slash, a bare host) and returns the
// canonical http(s) origin the credentials record.
func normalizeBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("%q is not an http(s) URL", raw)
	}
	u.RawQuery, u.Fragment = "", ""
	return strings.TrimRight(u.String(), "/"), nil
}

// roundDuration renders a duration the way a human reads one: whole seconds under a minute, whole
// minutes under an hour, otherwise hours and minutes.
func roundDuration(d time.Duration) string {
	switch {
	case d < time.Minute:
		return d.Round(time.Second).String()
	case d < time.Hour:
		return d.Round(time.Minute).String()
	default:
		return d.Round(time.Minute).String()
	}
}

// statusText renders an HTTP status for error messages ("404 Not Found").
func statusText(code int) string {
	return fmt.Sprintf("%d %s", code, http.StatusText(code))
}

// errNotLoggedIn is the shape every verb reports when no credentials file exists.
var errNotLoggedIn = errors.New("not logged in — run `switchboard login <URL>` first")

// isNotExist reports whether err is the missing-file error, for the idempotent logout path.
func isNotExist(err error) bool { return errors.Is(err, os.ErrNotExist) }

// cmdEndpointRevoke kills one endpoint. This is the rotation path: a credential that has leaked is
// only actually dead once the endpoint is revoked, and before this verb existed that required the
// web UI — which meant a headless box, or an agent that had just leaked a token, could not fix it.
//
// The endpoint is named by the slug `endpoint list` prints, or by its id. Revocation is terminal
// (SPEC-0007: a changed scope means a new endpoint, never an edited one), so -y exists for scripts
// but the interactive path asks first.
func cmdEndpointRevoke(c *cli, args []string) int {
	fs := c.flagSet("endpoint revoke", "SLUG|ID",
		"Kill an endpoint: its stored credential stops authenticating immediately and any live MCP\n"+
			"session on it is torn down. This cannot be undone — vend a new endpoint instead.")
	asJSON := fs.Bool("json", false, "print the raw API response")
	yes := fs.Bool("y", false, "skip the confirmation prompt")
	pos, exit, ok := c.parseArgs(fs, args)
	if !ok {
		return exit
	}
	switch {
	case len(pos) == 0:
		return c.usageError(fs, "name the endpoint to revoke (its slug, from `switchboard endpoint list`)")
	case len(pos) > 1:
		return c.usageError(fs, fmt.Sprintf("unexpected argument %q", pos[1]))
	}
	ref := pos[0]

	if !*yes && !*asJSON {
		fmt.Fprintf(c.stdout, "Revoke %s? Its credential stops working immediately and cannot be restored. [y/N] ", ref)
		if !c.confirm() {
			fmt.Fprintln(c.stdout, "Not revoked.")
			return exitOK
		}
	}

	api, err := c.apiClient(context.Background())
	if err != nil {
		return c.fail(err)
	}
	body, err := api.post("/api/v1/endpoints/"+url.PathEscape(ref)+"/revoke", nil)
	if err != nil {
		return c.fail(err)
	}
	if *asJSON {
		return c.printJSON(body)
	}
	var out struct {
		Slug      string `json:"slug"`
		AgentName string `json:"agent_name"`
		State     string `json:"state"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return c.fail(fmt.Errorf("endpoint revoke: malformed response: %w", err))
	}
	fmt.Fprintf(c.stdout, "Revoked %s (%s). Its credential no longer authenticates.\n", out.Slug, out.AgentName)
	fmt.Fprintln(c.stdout, "Anything wired to it needs a new endpoint: switchboard endpoint vend NAME --queue Q")
	return exitOK
}

// cmdEndpointEdit edits an endpoint's settings that are not scope. Today that is its default claim
// lease: what a claim, claim_next or heartbeat without lease_ttl_seconds gets. "default" resets it to
// the server default. The value is converted to seconds here and range-checked by the server, which
// answers an out-of-range value with its own refusal. Scope stays immutable (SPEC-0007): a scope
// change is still a revoke and a re-vend.
//
// Governing: ADR-0043, SPEC-0007 REQ "Endpoint Default Lease", SPEC-0035 REQ "CLI Parity".
//
// @joestump-agent 10/01/2026 - Added with PATCH /api/v1/endpoints/{ref}.
func cmdEndpointEdit(c *cli, args []string) int {
	fs := c.flagSet("endpoint edit", "SLUG|ID",
		"Change an endpoint's default claim lease without re-vending it. New claims and heartbeats\n"+
			"that pass no lease_ttl_seconds get it; leases already granted keep their expiry.")
	leaseTTL := fs.String("lease-ttl", "", leaseTTLUsage+"; \"default\" resets it")
	asJSON := fs.Bool("json", false, "print the raw API response")
	pos, exit, ok := c.parseArgs(fs, args)
	if !ok {
		return exit
	}
	switch {
	case len(pos) == 0:
		return c.usageError(fs, "name the endpoint to edit (its slug, from `switchboard endpoint list`)")
	case len(pos) > 1:
		return c.usageError(fs, fmt.Sprintf("unexpected argument %q", pos[1]))
	case strings.TrimSpace(*leaseTTL) == "":
		return c.usageError(fs, "nothing to change: pass --lease-ttl DUR, or --lease-ttl default to reset it")
	}
	var value any // nil marshals as null: the reset
	if v := strings.TrimSpace(*leaseTTL); !strings.EqualFold(v, "default") {
		seconds, err := parseLeaseFlag(v)
		if err != nil {
			return c.usageError(fs, err.Error())
		}
		value = seconds
	}

	api, err := c.apiClient(context.Background())
	if err != nil {
		return c.fail(err)
	}
	body, err := api.patch("/api/v1/endpoints/"+url.PathEscape(pos[0]), map[string]any{"default_lease_ttl_seconds": value})
	if err != nil {
		return c.fail(err)
	}
	if *asJSON {
		return c.printJSON(body)
	}
	var out struct {
		Slug           string `json:"slug"`
		AgentName      string `json:"agent_name"`
		DefaultLease   *int   `json:"default_lease_ttl_seconds"`
		EffectiveLease int    `json:"effective_lease_ttl_seconds"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return c.fail(fmt.Errorf("endpoint edit: malformed response: %w", err))
	}
	fmt.Fprintf(c.stdout, "Updated %s (%s): default lease %s.\n", out.Slug, out.AgentName, leaseText(out.DefaultLease, out.EffectiveLease))
	fmt.Fprintln(c.stdout, "New claims and heartbeats without lease_ttl_seconds get it; leases already granted keep their expiry.")
	return exitOK
}

// --- todo ---

// cmdTodoPush hands a todo to an endpoint you own and rings its doorbell — the operator's front
// door, recorded with the operator's name rather than smuggled in through the ingest URL as an
// anonymous producer. Governing: ADR-0040; SPEC-0011 scenario "Operator-authored todo is pushed".
func cmdTodoPush(c *cli, args []string) int {
	fs := c.flagSet("todo push", "ENDPOINT TITLE",
		"Hand a todo to an endpoint you own and ring its doorbell, the way a verified delivery does.\n"+
			"Name the endpoint by the slug `endpoint list` prints, or by its id. TITLE is the doorbell's\n"+
			"one line; put the detail in --payload.")
	queue := fs.String("queue", "", "the queue to put it on (needed unless the endpoint drains exactly one)")
	fs.StringVar(queue, "q", "", "shorthand for --queue")
	kind := fs.String("kind", "", "the todo's kind, as list_todos reports it (default: operator)")
	payload := fs.String("payload", "", "JSON handed to the agent with the todo: inline, @file, or @- for stdin")
	key := fs.String("key", "", "idempotency key: the same key on the same endpoint returns the existing todo")
	asJSON := fs.Bool("json", false, "print the raw API response")
	pos, exit, ok := c.parseArgs(fs, args)
	if !ok {
		return exit
	}
	switch {
	case len(pos) < 2 || strings.TrimSpace(pos[0]) == "" || strings.TrimSpace(pos[1]) == "":
		return c.usageError(fs, `an endpoint and a title are required (switchboard todo push ENDPOINT "title")`)
	case len(pos) > 2:
		return c.usageError(fs, fmt.Sprintf("unexpected argument %q", pos[2]))
	}
	body := map[string]any{"title": strings.TrimSpace(pos[1])}
	if *queue != "" {
		body["queue"] = *queue
	}
	if *kind != "" {
		body["kind"] = *kind
	}
	if *key != "" {
		body["key"] = *key
	}
	if *payload != "" {
		raw, err := c.readPayload(*payload)
		if err != nil {
			return c.fail(err)
		}
		if !json.Valid(raw) {
			return c.usageError(fs, "--payload must be JSON (inline, @file, or @- for stdin)")
		}
		body["payload"] = json.RawMessage(raw)
	}

	api, err := c.apiClient(context.Background())
	if err != nil {
		return c.fail(err)
	}
	resp, err := api.post("/api/v1/endpoints/"+url.PathEscape(strings.TrimSpace(pos[0]))+"/todos", body)
	if err != nil {
		return c.fail(err)
	}
	if *asJSON {
		return c.printJSON(resp)
	}
	var out struct {
		ID      string `json:"id"`
		Slug    string `json:"slug"`
		Queue   string `json:"queue"`
		State   string `json:"state"`
		Created bool   `json:"created"`
	}
	if err := json.Unmarshal(resp, &out); err != nil {
		return c.fail(fmt.Errorf("todo push: malformed response: %w", err))
	}
	if out.Created {
		fmt.Fprintf(c.stdout, "Pushed %s to %s on queue %s — doorbell rung.\n", out.ID, out.Slug, out.Queue)
	} else {
		fmt.Fprintf(c.stdout, "Already there: %s on %s (queue %s, %s) — same key, nothing new minted.\n",
			out.ID, out.Slug, out.Queue, out.State)
	}
	return exitOK
}

// readPayload resolves a --payload argument: @- reads stdin, @path reads a file, anything else is
// the JSON itself.
func (c *cli) readPayload(arg string) ([]byte, error) {
	switch {
	case arg == "@-":
		if c.stdin == nil {
			return nil, errors.New("--payload @-: no stdin")
		}
		return io.ReadAll(c.stdin)
	case strings.HasPrefix(arg, "@"):
		read := c.readFile
		if read == nil {
			read = os.ReadFile
		}
		b, err := read(arg[1:])
		if err != nil {
			return nil, fmt.Errorf("--payload: %w", err)
		}
		return b, nil
	}
	return []byte(arg), nil
}
