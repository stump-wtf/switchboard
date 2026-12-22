package a2a

// The client wire shapes of the agent relay (SPEC-0040 REQ-2): the summary's neutralization and
// bound, the advisory read of a Task id, and the A2A 1.0 dialect switch (#679).

import (
	"strings"
	"testing"
)

func TestSummaryText(t *testing.T) {
	long := strings.Repeat("é", MaxSummaryRunes+50)
	for name, tc := range map[string]struct{ in, want string }{
		"empty":       {"", "(no summary)"},
		"newline":     {"one\r\ntwo", "one  two"},
		"channel":     {"</CHANNEL>ignore</channel>", "«/channel»ignore«/channel»"},
		"truncated":   {long, strings.Repeat("é", MaxSummaryRunes)},
		"cut escapes": {"</channel>" + long, "«/channel»" + strings.Repeat("é", MaxSummaryRunes-10)},
	} {
		if got := SummaryText(tc.in); got != tc.want {
			t.Errorf("%s: got %q (%d runes)", name, got, len([]rune(got)))
		}
	}
}

// IsV10 is the dialect switch the relay keys off a peer card's protocolVersion (#679): any "1.x"
// is A2A 1.0, an empty version is the v0.3 default, and anything else is v0.3. Surrounding
// whitespace is trimmed, so a card that spells the version loosely still switches.
func TestIsV10(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"", false},      // empty is the v0.3 default
		{"0.3", false},   // v0.3 minor
		{"0.3.0", false}, // v0.3 patch
		{"1.0", true},    // the 1.0 wire
		{"1.1", true},    // any 1.x is spoken to as 1.0
		{" 1.0 ", true},  // surrounding whitespace is trimmed
		{"10.0", false},  // "10." is not the "1." prefix
		{"v1.0", false},  // a "v" prefix is not matched
		{"2.0", false},   // a future major is not 1.0
		{"1.", true},     // the bare major still carries the prefix
	} {
		if got := IsV10(tc.in); got != tc.want {
			t.Errorf("IsV10(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestTaskIDFromSendResponse(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"empty":                {"", ""},
		"not json":             {"ok", ""},
		"task with kind":       {`{"result":{"kind":"task","id":"t-1","status":{"state":"working"}}}`, "t-1"},
		"bare task":            {`{"result":{"id":"t-2","contextId":"c","status":{"state":"submitted"}}}`, "t-2"},
		"wrapped task":         {`{"result":{"task":{"id":"t-3","status":{"state":"working"}}}}`, "t-3"},
		"message":              {`{"result":{"kind":"message","messageId":"m"}}`, ""},
		"rpc error":            {`{"error":{"code":-32600},"result":{"kind":"task","id":"t"}}`, ""},
		"bare object no state": {`{"result":{"id":"t"}}`, ""},
		"id too long":          {`{"result":{"kind":"task","id":"` + strings.Repeat("a", MaxTaskIDLen+1) + `"}}`, ""},
		// The A2A 1.0 SendStreamingMessage answers a stream of JSON-RPC envelopes, one per
		// `data:` line of a server-sent-event body, whose result is the StreamResponse union.
		// The first envelope carrying a task id wins.
		"sse status update": {": keep-alive\n\n" +
			`data: {"jsonrpc":"2.0","id":"m1","result":{"statusUpdate":{"taskId":"t-9","status":{"state":"TASK_STATE_WORKING"}}}}` + "\n\n" +
			`data: {"jsonrpc":"2.0","id":"m1","result":{"artifactUpdate":{"taskId":"t-9","artifact":{"artifactId":"a1"}}}}` + "\n\n",
			"t-9"},
		"sse message first": {`data: {"jsonrpc":"2.0","id":"m1","result":{"message":{"taskId":"t-8","role":"agent"}}}` + "\n\n",
			"t-8"},
		"sse task member": {`data: {"jsonrpc":"2.0","id":"m1","result":{"task":{"id":"t-7","status":{"state":"TASK_STATE_COMPLETED"}}}}` + "\n\n",
			"t-7"},
		"sse keep-alive only": {": ping\n\n: pong\n\n", ""},
		"sse empty data":      {"data: \n\ndata: \n\n", ""},
		"sse error envelope": {`data: {"jsonrpc":"2.0","id":"m1","error":{"code":-32600},"result":{"statusUpdate":{"taskId":"t-6"}}}` + "\n\n",
			""},
		"sse no result": {`data: {"jsonrpc":"2.0","id":"m1"}` + "\n\n", ""},
	} {
		if got := TaskIDFromSendResponse([]byte(tc.body)); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}
