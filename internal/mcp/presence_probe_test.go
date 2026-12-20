package mcp

// Reviewer probes (PR #663): the shapes an attacker would send instead of a plain identifier —
// non-object arguments, a nested object or number where clock_in's `for` belongs, a second key
// riding on a valid one, another verb's name — and what a self verb does to an override the
// operator set.

import (
	"encoding/json"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestSelfVerbRefusesOddArgumentShapes(t *testing.T) {
	raw := func(body string) json.RawMessage { return json.RawMessage(body) }
	cases := []struct {
		verb, body string
	}{
		{"clock_out", `[]`},
		{"clock_out", `"out"`},
		{"clock_out", `{"for": "1h"}`},
		{"clock_out", `{"arguments": {"endpoint": "x"}}`},
		{"clock_out", `{"endpoint": null}`},
		{"presence", `{"0": "x"}`},
		{"clock_in", `{"for": {"endpoint": "x", "until": "2099-01-01T00:00:00Z"}}`},
		{"clock_in", `{"for": ["8h"]}`},
		{"clock_in", `{"for": 3600000000000}`},
		{"clock_in", `{"for": true}`},
		{"clock_in", `{"for": "1h", "until": "2099-01-01T00:00:00Z"}`},
		{"clock_in", `{"for": "1h", "endpoint": "someone-else"}`},
		{"clock_in", `{"for": "8h", "for": "8h", "queue": "reviews"}`},
		{"clock_in", `{"for": "8h\"}"}`},
	}
	for _, c := range cases {
		hp := newPresenceHarness(t, at(10, 0), "")
		res, err := hp.cs.CallTool(hp.ctx, &sdk.CallToolParams{Name: c.verb, Arguments: raw(c.body)})
		if err == nil && !res.IsError {
			t.Fatalf("%s %s succeeded, want a refusal", c.verb, c.body)
		}
		if row := hp.f.row(hp.epID); row.Override != "" || hp.f.writeCount() != 0 {
			t.Fatalf("%s %s changed the caller: %+v, %d writes", c.verb, c.body, row, hp.f.writeCount())
		}
		hp.otherUntouched()
	}

	// A null or absent argument list is the normal call.
	hp := newPresenceHarness(t, at(10, 0), "")
	for _, body := range []string{`null`, `{}`} {
		if res, err := hp.cs.CallTool(hp.ctx, &sdk.CallToolParams{Name: "presence", Arguments: raw(body)}); err != nil || res.IsError {
			t.Fatalf("presence %s: %v, %v", body, err, res)
		}
	}
	// Another verb's name is not a self verb.
	if _, err := hp.cs.CallTool(hp.ctx, &sdk.CallToolParams{Name: "CLOCK_OUT", Arguments: map[string]any{}}); err == nil {
		t.Fatalf("CLOCK_OUT resolved to a tool; it is not a self verb")
	}
}

// What the verbs do to an override the operator set. REQ "Presence Verbs" says clock_in "clears
// any `out` override" when nothing would put the endpoint out, and with no shift nothing does, so
// an operator's clock-out — even a time-boxed one — is cleared and the endpoint is in by default,
// with no end. That is the spec's answer, recorded here so a change to it is a deliberate one.
func TestSelfVerbsAgainstAnOperatorOverride(t *testing.T) {
	far := at(23, 0)
	hp := newPresenceHarness(t, at(10, 0), "")
	hp.f.seed(hp.epID, "", "out", &far, "operator:human-1")

	// The cap holds before anything is read: 9h is refused and the operator's row is untouched.
	callErr(t, hp.ctx, hp.cs, "clock_in", map[string]any{"for": "9h"}, codeInvalidArgument)
	if row := hp.f.row(hp.epID); row.Override != "out" || hp.f.writeCount() != 0 {
		t.Fatalf("a refused clock_in changed the operator's override: %+v", row)
	}

	// With no shift a clock_in clears rather than sets: no override, in by default.
	got := hp.call("clock_in", map[string]any{"for": "8h"})
	if got["presence"] != "in" || got["source"] != "default" || got["until"] != nil || got["override"] != nil {
		t.Fatalf("clock_in over an operator clock-out = %v, want the override cleared", got)
	}
	if row := hp.f.row(hp.epID); row.Override != "" || hp.f.writeCount() != 1 {
		t.Fatalf("clock_in left %+v after %d writes", row, hp.f.writeCount())
	}

	hp = newPresenceHarness(t, at(10, 0), "")
	hp.f.seed(hp.epID, "", "in", nil, "operator:human-1")
	hp.call("clock_out", map[string]any{})
	if row := hp.f.row(hp.epID); row.Override != "out" || row.OverrideBy != "agent" || row.OverrideUntil != nil {
		t.Fatalf("clock_out over an operator clock-in = %+v", row)
	}
}
