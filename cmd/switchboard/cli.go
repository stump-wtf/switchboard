package main

// Operator CLI Dispatch
//
// One binary, two roles: `switchboard serve` (the default) runs the service; every other verb is
// the operator CLI over /api/v1. Each verb owns a flag.FlagSet, so -h works everywhere, flags may
// come before or after the positional arguments, and an unknown flag is an error rather than a
// silently ignored word. Usage mistakes exit 2 (the sysexits convention); runtime failures exit 1.
//
// Everything the verbs touch — stdout/stderr, the environment, the browser opener, the HTTP
// client, the credentials file, the clock — is an injected edge on cli, so the whole surface is
// exercised in tests without a terminal, a browser, or a real deployment.
//
// @joestump-agent 09/03/2026 - Reworked from the hand-rolled argv loop: per-verb flag sets,
// help/version, --json output, a status verb, an idempotent logout, and a per-OS browser opener.
//
// @joestump-agent 09/04/2026 - Grouped the verbs under the resource they manage: `endpoint list`,
// `endpoint vend`, `endpoint revoke`, `agent list`. A flat verb table stops scaling the moment a
// second thing can be revoked — `revoke` alone would have to mean endpoints by fiat, and the next
// resource has nowhere to go. The pre-grouping spellings (`endpoints`, `agents`, `vend`) still
// work as hidden aliases so anything already scripted keeps running.
//
// @joestump-agent 09/29/2026 - A group may nest one more group (`webhook rules get`), so a
// resource's sub-resource gets the same verb-listing usage and help as a top-level one. Added the
// `webhook` group: list, and rules get/set/test (SPEC-0035).
//
// @joestump-agent 10/01/2026 - Added `endpoint edit` for the default claim lease (ADR-0043), and
// `--lease-ttl` on `endpoint vend`.
//
// @joestump-agent 10/02/2026 - Added `webhook route list|add|remove` (SPEC-0035 REQ "Route
// Management", #555).
//
// @joestump-agent 10/15/2026 - Added the `todo` worker verbs (next|claim|heartbeat|complete|
// fail|release|list), authenticated by the endpoint credential instead of the operator login
// (#556).

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stump-wtf/switchboard/internal/buildinfo"
)

const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

// cli carries the injectable edges of the operator CLI.
type cli struct {
	stdout, stderr io.Writer
	stdin          io.Reader
	getenv         func(string) string
	openBrowser    func(url string) error
	http           *http.Client
	serve          func(c *cli, args []string) int
	now            func() time.Time
	// loginTimeout bounds the wait for the browser to come back with the authorization code.
	loginTimeout time.Duration
	// sleep waits between device-flow polls; the edge tests replace it so the poll loop runs at
	// test speed against the same state machine.
	sleep func(ctx context.Context, d time.Duration) error
	// readFile resolves a --payload @file argument; an injected edge like the rest, so tests
	// exercise the verb without touching the real filesystem.
	readFile func(name string) ([]byte, error)
	// connectWorker opens the endpoint MCP session the worker verbs drive; the edge tests point
	// at an in-process server.
	connectWorker func(ctx context.Context, w workerConn) (*sdk.ClientSession, error)

	verbUsage map[*flag.FlagSet]verbUsage // per-verb synopsis, filled by flagSet
}

func newCLI() *cli {
	c := &cli{
		stdout:       os.Stdout,
		stderr:       os.Stderr,
		stdin:        os.Stdin,
		getenv:       os.Getenv,
		openBrowser:  openBrowser,
		http:         &http.Client{Timeout: 30 * time.Second},
		serve:        runServe,
		now:          time.Now,
		loginTimeout: 5 * time.Minute,
		sleep:        sleepCtx,
		readFile:     os.ReadFile,

		verbUsage: map[*flag.FlagSet]verbUsage{},
	}
	c.connectWorker = defaultWorkerConnect(c)
	return c
}

// command is one verb of the CLI, or — when subs is non-empty — a resource that groups them.
type command struct {
	name    string
	args    string // the argument synopsis shown in usage
	summary string
	run     func(c *cli, args []string) int
	// subs are the verbs of a resource group ("endpoint list", "endpoint revoke"). A group has no
	// run of its own: naming it without a verb is a usage error listing what it does support.
	subs []command
	// hidden keeps a command working without advertising it. Used for the pre-grouping aliases,
	// which stay for compatibility but should not teach the old shape to anyone reading help.
	hidden bool
}

// commands is the command table in usage order. serve is listed first because it is the default;
// the resource groups follow, then the session and meta verbs that belong to no resource.
func commands() []command {
	return []command{
		{name: "serve", summary: "run the service (the default; configured from the environment)",
			run: func(c *cli, args []string) int { return c.serve(c, args) }},
		{name: "endpoint", args: "<verb>", summary: "manage vended endpoints", subs: []command{
			{name: "list", summary: "list the vended endpoints you own", run: cmdEndpoints},
			{name: "vend", args: "NAME", summary: "register an agent and vend its endpoint in one call", run: cmdVend},
			{name: "edit", args: "SLUG|ID", summary: "change an endpoint's default claim lease (--lease-ttl DUR|default)", run: cmdEndpointEdit},
			{name: "scope", args: "<verb>", summary: "widen an endpoint's scope additively, without re-vending", subs: []command{
				{name: "widen", args: "SLUG|ID", summary: "add allowed webhook queues / source types / verbs, or raise the webhook ceiling (--add-queue Q,...)", run: cmdEndpointScopeWiden},
				{name: "add-queue", args: "SLUG|ID QUEUE", summary: "let this endpoint's webhooks route to one more queue", run: cmdEndpointScopeAddQueue},
				{name: "history", args: "SLUG|ID", summary: "print the scope widenings recorded for an endpoint, newest first", run: cmdEndpointScopeHistory},
			}},
			{name: "revoke", args: "SLUG|ID", summary: "kill an endpoint: its credential stops working immediately", run: cmdEndpointRevoke},
			// Presence and shift (SPEC-0022): the human's half of clock-in and clock-out.
			{name: "clock-in", args: "SLUG|ID", summary: "clock an endpoint in; the agent's own verbs cannot end it (--until T)", run: cmdEndpointClockIn},
			{name: "clock-out", args: "SLUG|ID", summary: "clock an endpoint out: no doorbell rings it until you end that (--until T)", run: cmdEndpointClockOut},
			{name: "presence", args: "SLUG|ID", summary: "show whether an endpoint is in or out, by what, until when (--clear removes the override)", run: cmdEndpointPresence},
			{name: "shift", args: "SLUG|ID [EXPR]", summary: "set or clear an endpoint's standing weekly shift (--clear)", run: cmdEndpointShift},
		}},
		{name: "agent", args: "<verb>", summary: "manage registered agents", subs: []command{
			{name: "list", summary: "list your registered agents", run: cmdAgents},
		}},
		{name: "todo", args: "<verb>", summary: "push work, and — with an endpoint credential — drain your queues", subs: []command{
			{name: "push", args: "ENDPOINT TITLE", summary: "mint a todo on an endpoint you own and ring its doorbell", run: cmdTodoPush},
			{name: "list", summary: "list the endpoint's granted queues (endpoint credential, never the operator login)", run: cmdTodoList},
			{name: "next", summary: "claim the oldest available todo; an empty queue prints {\"empty\": true} and exits 3", run: cmdTodoNext},
			{name: "claim", args: "ID", summary: "claim one todo by id (payload hidden unless --payload)", run: cmdTodoClaim},
			{name: "get", args: "ID", summary: "read one todo without claiming it (payload hidden unless --payload)", run: cmdTodoGet},
			{name: "heartbeat", args: "ID", summary: "extend this attempt's lease before a slow or irreversible step", run: cmdTodoHeartbeat},
			{name: "complete", args: "ID", summary: "close a claimed todo as done (--result is a JSON object or @file)", run: cmdTodoComplete},
			{name: "fail", args: "ID", summary: "fail a claimed todo: retried while attempts remain", run: cmdTodoFail},
			{name: "release", args: "ID", summary: "hand a claimed todo back to the queue without a verdict", run: cmdTodoRelease},
		}},
		{name: "webhook", args: "<verb>", summary: "manage your webhooks, their routing rules and their routes", subs: []command{
			{name: "list", summary: "list the webhooks your endpoints own (never their ingest URLs)", run: cmdWebhookList},
			{name: "create", args: "ENDPOINT", summary: "create a webhook on an endpoint you own, inside the ceiling it was vended with", run: cmdWebhookCreate},
			{name: "rotate", args: "WEBHOOK_ID", summary: "retire a webhook's ingest URL and signing secret, which is the fix for a leaked one", run: cmdWebhookRotate},
			{name: "delete", args: "WEBHOOK_ID", summary: "delete a webhook: its ingest URL stops working at once", run: cmdWebhookDelete},
			{name: "rules", args: "<verb>", summary: "read, test and replace a webhook's routing rules", subs: []command{
				{name: "get", args: "WEBHOOK_ID", summary: "show a webhook's rules, default, params and grant", run: cmdWebhookRulesGet},
				{name: "test", args: "WEBHOOK_ID", summary: "dry-run rules against a stored event or a sample payload; saves nothing", run: cmdWebhookRulesTest},
				{name: "set", args: "WEBHOOK_ID", summary: "replace a webhook's rules from a file (the get --json shape)", run: cmdWebhookRulesSet},
			}},
			{name: "route", args: "<verb>", summary: "list, add and remove the endpoints a webhook delivers to", subs: []command{
				{name: "list", args: "WEBHOOK_ID", summary: "show the endpoints a webhook delivers to: its owner and its routes", run: cmdWebhookRouteList},
				{name: "add", args: "WEBHOOK_ID ENDPOINT", summary: "also deliver a webhook to an endpoint (slug or id)", run: cmdWebhookRouteAdd},
				{name: "remove", args: "WEBHOOK_ID ENDPOINT", summary: "stop delivering a webhook to an endpoint (slug or id)", run: cmdWebhookRouteRemove},
			}},
			{name: "connection", args: "<verb>", summary: "set where a webhook's provider lives for a reconcile read", subs: []command{
				{name: "set", args: "WEBHOOK_ID", summary: "point a webhook at a provider repository, and store or clear its read-only token", run: cmdWebhookConnectionSet},
			}},
		}},
		{name: "queue", args: "<verb>", summary: "pause and resume delivery on a queue without stopping intake", subs: []command{
			{name: "list", summary: "list every known queue with its counts and whether it is paused", run: cmdQueueLs},
			{name: "pause", args: "QUEUE", summary: "quiesce delivery on a queue: webhooks keep landing, nothing is delivered", run: cmdQueuePause},
			{name: "resume", args: "QUEUE", summary: "lift a pause and re-ring the queue's backlog", run: cmdQueueResume},
		}},
		{name: "login", args: "[URL]", summary: "sign in to a deployment over OAuth (opens your browser)", run: cmdLogin},
		{name: "status", summary: "show where you are logged in and whether the credentials are live", run: cmdStatus},
		{name: "logout", summary: "forget the local credentials", run: cmdLogout},
		{name: "version", summary: "print the build version", run: cmdVersion},
		{name: "help", args: "[command]", summary: "show help for a command", run: cmdHelp},

		// Pre-grouping spellings. Kept working, deliberately unlisted.
		{name: "endpoints", summary: "list the vended endpoints you own", run: cmdEndpoints, hidden: true},
		{name: "agents", summary: "list your registered agents", run: cmdAgents, hidden: true},
		{name: "vend", args: "NAME", summary: "register an agent and vend its endpoint in one call", run: cmdVend, hidden: true},
	}
}

// lookup resolves a command by name, groups included.
func lookup(name string) (command, bool) {
	for _, cmd := range commands() {
		if cmd.name == name {
			return cmd, true
		}
	}
	return command{}, false
}

// runGroup dispatches "<resource> <verb>". Naming a resource with no verb, or with one it does not
// have, lists the verbs it does — the shape a person is most likely to need at that moment.
func (c *cli) runGroup(group command, args []string) int {
	if len(args) == 0 {
		fmt.Fprintf(c.stderr, "switchboard %s: no verb given\n\n", group.name)
		c.groupUsage(group, c.stderr)
		return exitUsage
	}
	switch args[0] {
	case "-h", "--help", "help":
		c.groupUsage(group, c.stdout)
		return exitOK
	}
	for _, sub := range group.subs {
		if sub.name == args[0] {
			if len(sub.subs) > 0 {
				return c.runGroup(nested(group, sub), args[1:])
			}
			return sub.run(c, args[1:])
		}
	}
	fmt.Fprintf(c.stderr, "switchboard %s: unknown verb %q\n\n", group.name, args[0])
	c.groupUsage(group, c.stderr)
	return exitUsage
}

// nested is a group's sub-group named by its full path ("webhook rules"), so its usage and errors
// print the command a person actually types.
func nested(group, sub command) command {
	sub.name = group.name + " " + sub.name
	return sub
}

// groupLines lists a group's verbs as "<path> <verb> ARGS" synopses, descending into a sub-group so
// every runnable verb appears with its full path.
func groupLines(group command) (synopses, summaries []string) {
	for _, sub := range group.subs {
		if len(sub.subs) > 0 {
			s, m := groupLines(nested(group, sub))
			synopses, summaries = append(synopses, s...), append(summaries, m...)
			continue
		}
		synopsis := group.name + " " + sub.name
		if sub.args != "" {
			synopsis += " " + sub.args
		}
		synopses, summaries = append(synopses, synopsis), append(summaries, sub.summary)
	}
	return synopses, summaries
}

func (c *cli) groupUsage(group command, w io.Writer) {
	fmt.Fprintf(w, "usage: switchboard %s <verb> [flags]\n\n%s\n\nverbs:\n", group.name, group.summary)
	synopses, summaries := groupLines(group)
	width := 18 + len(group.name) + 1
	for _, s := range synopses {
		width = max(width, len(s))
	}
	for i, s := range synopses {
		fmt.Fprintf(w, "  switchboard %-*s %s\n", width, s, summaries[i])
	}
	fmt.Fprintf(w, "\nRun \"switchboard %s <verb> -h\" for that verb's flags.\n", group.name)
}

// run dispatches argv (without the program name) and returns the process exit code.
func (c *cli) run(args []string) int {
	if len(args) == 0 {
		return c.serve(c, nil)
	}
	name := args[0]
	switch name {
	case "-h", "--help":
		return cmdHelp(c, args[1:])
	case "-v", "--version":
		return cmdVersion(c, nil)
	}
	if strings.HasPrefix(name, "-") {
		fmt.Fprintf(c.stderr, "switchboard: unknown flag %q\n\n", name)
		c.usage(c.stderr)
		return exitUsage
	}
	if cmd, ok := lookup(name); ok {
		if len(cmd.subs) > 0 {
			return c.runGroup(cmd, args[1:])
		}
		return cmd.run(c, args[1:])
	}
	fmt.Fprintf(c.stderr, "switchboard: unknown command %q\n\n", name)
	c.usage(c.stderr)
	return exitUsage
}

// usage prints the top-level synopsis.
func (c *cli) usage(w io.Writer) {
	fmt.Fprintln(w, "switchboard — the switchboard server and its operator CLI")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "usage:")
	var synopses, summaries []string
	for _, cmd := range commands() {
		if cmd.hidden {
			continue
		}
		synopsis := cmd.name
		if cmd.args != "" {
			synopsis += " " + cmd.args
		}
		subSyn, subSum := groupLines(cmd)
		synopses = append(append(synopses, synopsis), subSyn...)
		summaries = append(append(summaries, cmd.summary), subSum...)
	}
	width := 22
	for _, s := range synopses {
		width = max(width, len(s))
	}
	for i, s := range synopses {
		fmt.Fprintf(w, "  switchboard %-*s %s\n", width, s, summaries[i])
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, `Run "switchboard <command> -h" for that command's flags.`)
}

func cmdHelp(c *cli, args []string) int {
	if len(args) == 0 {
		c.usage(c.stdout)
		return exitOK
	}
	cmd, ok := lookup(args[0])
	if !ok {
		fmt.Fprintf(c.stderr, "switchboard: unknown command %q\n\n", args[0])
		c.usage(c.stderr)
		return exitUsage
	}
	if len(cmd.subs) == 0 {
		return cmd.run(c, []string{"-h"})
	}
	for _, word := range args[1:] {
		next, ok := findSub(cmd, word)
		if !ok {
			fmt.Fprintf(c.stderr, "switchboard %s: unknown verb %q\n\n", cmd.name, word)
			c.groupUsage(cmd, c.stderr)
			return exitUsage
		}
		if len(next.subs) == 0 {
			return next.run(c, []string{"-h"})
		}
		cmd = nested(cmd, next)
	}
	c.groupUsage(cmd, c.stdout)
	return exitOK
}

// findSub resolves one verb of a group.
func findSub(group command, name string) (command, bool) {
	for _, sub := range group.subs {
		if sub.name == name {
			return sub, true
		}
	}
	return command{}, false
}

func cmdVersion(c *cli, _ []string) int {
	fmt.Fprintf(c.stdout, "switchboard %s\n", buildinfo.Get().Version)
	return exitOK
}

// --- per-verb flag handling ---

// flagSet builds a verb's flag set. Usage output is silenced on the set itself and printed by
// parseArgs, so help lands on stdout and mistakes land on stderr.
func (c *cli) flagSet(name, args, summary string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(c.stderr)
	fs.Usage = func() {}
	c.verbUsage[fs] = verbUsage{args: args, summary: summary}
	return fs
}

type verbUsage struct{ args, summary string }

// parseArgs parses args against fs with flags allowed on either side of the positional
// arguments (`vend NAME --queue Q` and `vend --queue Q NAME` are the same command); a bare "--"
// ends flag parsing. It returns the positional arguments and, when parsing did not succeed, the
// exit code to return: 0 after printing help for -h, 2 after a usage error.
func (c *cli) parseArgs(fs *flag.FlagSet, args []string) (positional []string, exit int, ok bool) {
	var tail []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, tail = args[:i], args[i+1:]
	}
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				c.printVerbUsage(fs, c.stdout)
				return nil, exitOK, false
			}
			// flag already wrote the specific complaint to stderr.
			fmt.Fprintln(c.stderr)
			c.printVerbUsage(fs, c.stderr)
			return nil, exitUsage, false
		}
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		positional = append(positional, args[0])
		args = args[1:]
	}
	return append(positional, tail...), exitOK, true
}

// usageError reports a usage mistake the flag package cannot see (a missing or extra positional).
func (c *cli) usageError(fs *flag.FlagSet, msg string) int {
	fmt.Fprintf(c.stderr, "switchboard %s: %s\n\n", fs.Name(), msg)
	c.printVerbUsage(fs, c.stderr)
	return exitUsage
}

func (c *cli) printVerbUsage(fs *flag.FlagSet, w io.Writer) {
	u := c.verbUsage[fs]
	synopsis := "switchboard " + fs.Name()
	hasFlags := false
	fs.VisitAll(func(*flag.Flag) { hasFlags = true })
	if hasFlags {
		synopsis += " [flags]"
	}
	if u.args != "" {
		synopsis += " " + u.args
	}
	fmt.Fprintf(w, "usage: %s\n\n%s\n", synopsis, u.summary)
	if hasFlags {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "flags:")
		out := fs.Output()
		fs.SetOutput(w)
		fs.PrintDefaults()
		fs.SetOutput(out)
	}
}

// confirm reads one line and reports whether it is an explicit yes. Anything else — "n", empty,
// EOF from a non-interactive stdin — is no, so a destructive verb piped input it did not expect
// declines rather than proceeding. Scripts pass -y instead.
func (c *cli) confirm() bool {
	if c.stdin == nil {
		return false
	}
	line, err := bufio.NewReader(c.stdin).ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}

// fail reports a runtime failure in the conventional "program: error" shape.
func (c *cli) fail(err error) int {
	fmt.Fprintln(c.stderr, "switchboard:", err)
	return exitFailure
}

// --- the browser ---

// openBrowser opens url in the operator's browser: $BROWSER when set (the gh/xdg convention),
// else the platform opener. Failure is not fatal — login prints the URL either way.
func openBrowser(url string) error {
	if b := os.Getenv("BROWSER"); b != "" {
		return exec.Command(b, url).Start()
	}
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", url).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	default:
		return exec.Command("xdg-open", url).Start()
	}
}
