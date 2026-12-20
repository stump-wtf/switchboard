package mcp

// The self-verb exemption at the boundary (SPEC-0022 REQ "Self Verbs Are Unscoped"): every session
// is offered the verbs whatever its grant, none is grantable, none accepts an identifier, and a
// revoked endpoint's sessions are closed so its self verbs go with them.

import (
	"encoding/json"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// REQ-4 "Endpoint vended before presence existed": no re-vend, no grant, the verbs are there.
func TestSelfVerbsAreOfferedWithoutAGrant(t *testing.T) {
	hp := newPresenceHarness(t, at(10, 0), "", "list_todos", "claim")
	tools, err := hp.cs.ListTools(hp.ctx, nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	var names []string
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
		if slices.Contains(SelfVerbs(), tool.Name) {
			if tool.InputSchema == nil || tool.OutputSchema == nil {
				t.Fatalf("self verb %s advertises no input or output schema", tool.Name)
			}
		}
	}
	sort.Strings(names)
	want := []string{"claim", "clock_in", "clock_out", "get_todo", "list_todos", "presence"}
	if !slices.Equal(names, want) {
		t.Fatalf("advertised tools = %v, want %v", names, want)
	}
	hp.wantState(hp.call("clock_out", map[string]any{}), "out", "agent", "", "", "out", "")

	// The exemption widens nothing else: a drain verb outside the grant is still forbidden, and a
	// self verb is not a door into it.
	callErr(t, hp.ctx, hp.cs, "complete", map[string]any{"id": "todo-1"}, codeForbidden)
	narrow := newPresenceHarness(t, at(10, 0), "", "list_todos")
	callErr(t, narrow.ctx, narrow.cs, "claim", map[string]any{"id": "todo-1"}, codeForbidden)
	callErr(t, narrow.ctx, narrow.cs, "claim", map[string]any{"id": "todo-1", "endpoint": narrow.epID}, codeForbidden)
}

// REQ-4 "Self verb cannot target another endpoint": an extra argument is refused, with
// invalid_argument, before anything is read or written.
func TestSelfVerbRefusesIdentifierArguments(t *testing.T) {
	for _, verb := range SelfVerbs() {
		for _, arg := range []string{"endpoint", "endpoint_id", "id", "queue", "todo_id", "webhook_id", "slug", "target"} {
			hp := newPresenceHarness(t, at(10, 0), "")
			args := map[string]any{arg: hp.other}
			if verb == "clock_in" {
				args["for"] = "1h"
			}
			msg := callErr(t, hp.ctx, hp.cs, verb, args, codeInvalidArgument)
			if !strings.Contains(msg, arg) || !strings.Contains(msg, "only on this endpoint") {
				t.Fatalf("%s with %s: error %q does not name the argument and the limit", verb, arg, msg)
			}
			if row := hp.f.row(hp.epID); row.Override != "" || hp.f.writeCount() != 0 {
				t.Fatalf("%s with %s changed the caller: %+v", verb, arg, row)
			}
			hp.otherUntouched()
		}
	}
}

// Guard test (the design's mitigation for the exempt-verb risk): mechanical, over SelfVerbs() and
// the input types registration builds the handlers from. It fails if a self verb is added without
// an input type, or declares an argument whose name or description says it could name an endpoint,
// queue, todo or webhook.
func TestSelfVerbsDeclareNoIdentifier(t *testing.T) {
	identifierName := regexp.MustCompile(`(?i)(^|_)(id|ids|uuid|slug|name|ref|target|endpoint|endpoints|queue|queues|todo|todos|webhook|webhooks|owner|assignee|lane|peer|hook)($|_)`)
	for _, verb := range SelfVerbs() {
		in, ok := selfVerbInputs[verb]
		if !ok {
			t.Fatalf("self verb %s has no declared input type in selfVerbInputs", verb)
		}
		args := selfVerbArgs(in)
		if verb != "clock_in" && len(args) != 0 {
			t.Fatalf("self verb %s declares arguments %v; only clock_in takes one, a duration", verb, args)
		}
		for _, arg := range args {
			if identifierName.MatchString(arg) {
				t.Fatalf("self verb %s declares argument %q, which could name something other than the caller", verb, arg)
			}
		}
	}
	if !slices.Equal(selfVerbArgs(selfVerbInputs["clock_in"]), []string{"for"}) {
		t.Fatalf("clock_in's arguments = %v, want exactly for", selfVerbArgs(selfVerbInputs["clock_in"]))
	}

	// The same check against what the session actually advertises, so a handler built from
	// something other than the declared type cannot slip past.
	hp := newPresenceHarness(t, at(10, 0), "")
	tools, err := hp.cs.ListTools(hp.ctx, nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	seen := 0
	for _, tool := range tools.Tools {
		if !slices.Contains(SelfVerbs(), tool.Name) {
			continue
		}
		seen++
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatalf("%s input schema: %v", tool.Name, err)
		}
		// Every property name, read off the advertised schema itself.
		var schema struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatalf("%s input schema is not JSON: %v", tool.Name, err)
		}
		var props []string
		for name := range schema.Properties {
			props = append(props, name)
			if identifierName.MatchString(name) {
				t.Fatalf("%s advertises argument %q, which could name something other than the caller", tool.Name, name)
			}
		}
		sort.Strings(props)
		if want := selfVerbArgs(selfVerbInputs[tool.Name]); !slices.Equal(props, want) {
			t.Fatalf("%s advertises arguments %v, its input type declares %v", tool.Name, props, want)
		}
	}
	if seen != len(SelfVerbs()) {
		t.Fatalf("tools/list carried %d self verbs, want %d", seen, len(SelfVerbs()))
	}
}

// The self verbs are not grantable: no vend surface enumerates them and no verb spec resolves to
// them, so nothing writes one into a stored scope.verbs.
func TestSelfVerbsAreNotGrantable(t *testing.T) {
	surfaces := map[string][]string{
		"DrainVerbs": DrainVerbs(), "WebhookVerbs": WebhookVerbs(), "LeaseVerbs": LeaseVerbs(),
		"EventVerbs": EventVerbs(), "WebhookAdminVerbs": WebhookAdminVerbs(), "NotifyHookVerbs": NotifyHookVerbs(),
		"A2APeerVerbs": A2APeerVerbs(), "QueueReadVerbs": QueueReadVerbs(), "QueueControlVerbs": QueueControlVerbs(),
		"AllVerbs": AllVerbs(), "VerbOrder": VerbOrder(), "DefaultVendVerbs": DefaultVendVerbs(),
	}
	for _, p := range VendPresets {
		surfaces["preset "+p.Name] = p.Verbs
	}
	for surface, verbs := range surfaces {
		for _, v := range SelfVerbs() {
			if slices.Contains(verbs, v) {
				t.Fatalf("%s offers the self verb %s", surface, v)
			}
		}
	}
	for _, spec := range [][]string{{"clock_out"}, {"CLOCK_IN"}, {"presence", "list_todos"}, {"all", "presence"}} {
		if grant, err := ResolveVerbSpec(spec); err == nil {
			t.Fatalf("verb spec %v resolved to %v; a self verb is not grantable", spec, grant)
		}
	}
	// And a grant that somehow carries one still yields exactly the grantable rest.
	grant, err := VendVerbGrant([]string{"list_todos", "claim"})
	if err != nil || slices.Contains(grant, "presence") {
		t.Fatalf("default grant = %v, %v", grant, err)
	}
}

// REQ-4: "A revoked endpoint's sessions are closed (SPEC-0007), so self verbs share revocation
// with everything else" — asserted, not assumed.
func TestRevokedEndpointLosesItsSelfVerbs(t *testing.T) {
	hp := newPresenceHarness(t, at(10, 0), "")
	hp.call("presence", map[string]any{})
	hp.h.CloseEndpointSessions(hp.epID)

	for _, verb := range SelfVerbs() {
		if _, err := hp.cs.CallTool(hp.ctx, &sdk.CallToolParams{Name: verb, Arguments: map[string]any{}}); err == nil {
			t.Fatalf("%s succeeded on a closed (revoked) session", verb)
		}
	}
	if n := hp.f.writeCount(); n != 0 {
		t.Fatalf("a self verb wrote after revocation: %d writes", n)
	}
}
