package a2a

// The client wire shapes of the agent relay (SPEC-0040 REQ-2): the summary's neutralization and
// bound, and the advisory read of a Task id.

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
	} {
		if got := TaskIDFromSendResponse([]byte(tc.body)); got != tc.want {
			t.Errorf("%s: got %q, want %q", name, got, tc.want)
		}
	}
}
