package decision

// Target parsing: only a gitea/github todo whose payload carries an issue or pull request names a
// target (whatever the action), and the state bound truncates a title+body prefix to whole bytes
// at a rune boundary.

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stump-wtf/switchboard/internal/store"
)

// issueTodo builds a forge delivery body: action, repository, and one item (issue or pull
// request), the fields the filter reads.
func issueTodo(source, action, item string) store.Todo {
	body := fmt.Sprintf(`{"action":%q,"repository":{"full_name":"acme/widgets"},%s}`, action, item)
	return store.Todo{ID: "t1", EndpointID: "e1", Source: source, Kind: "webhook", Payload: []byte(body),
		IdempotencyKey: "11111111-1111-1111-1111-111111111111:d41d8cd9"}
}

const (
	issue42   = `"issue":{"number":42,"title":"Fix the flake","body":"It flakes on CI"}`
	pull8     = `"pull_request":{"number":8,"title":"Add thing","body":"Does the thing"}`
	issueOnly = `"issue":{"number":42,"title":"x"}`
	issue1    = `"issue":{"number":1,"title":"x"}`
)

func TestTargetFromTodoFiltering(t *testing.T) {
	for name, tc := range map[string]struct {
		todo store.Todo
		want *Target
	}{
		"gitea issue opened": {
			issueTodo("gitea", "opened", issue42),
			&Target{Forge: "gitea", Repo: "acme/widgets", Number: 42, Event: "issues", Action: "opened"},
		},
		"github issue edited": {
			issueTodo("github", "edited", `"issue":{"number":7,"title":"Reword","body":""}`),
			&Target{Forge: "github", Repo: "acme/widgets", Number: 7, Event: "issues", Action: "edited"},
		},
		"github pull request opened": {
			issueTodo("github", "opened", pull8),
			&Target{Forge: "github", Repo: "acme/widgets", Number: 8, Event: "pull_request", Action: "opened"},
		},
		"gitea pull request edited": {
			issueTodo("gitea", "edited", pull8),
			&Target{Forge: "gitea", Repo: "acme/widgets", Number: 8, Event: "pull_request", Action: "edited"},
		},
		// The action is carried, not gated: WHICH deliveries reach a decider is the routing rule's
		// decision, so a closed or relabeled item routed by a rule is a target like any other.
		"closed issue":    {issueTodo("gitea", "closed", issueOnly), &Target{Forge: "gitea", Repo: "acme/widgets", Number: 42, Event: "issues", Action: "closed"}},
		"reopened issue":  {issueTodo("gitea", "reopened", issueOnly), &Target{Forge: "gitea", Repo: "acme/widgets", Number: 42, Event: "issues", Action: "reopened"}},
		"labeled issue":   {issueTodo("gitea", "labeled", issueOnly), &Target{Forge: "gitea", Repo: "acme/widgets", Number: 42, Event: "issues", Action: "labeled"}},
		"commented issue": {issueTodo("github", "created", `"comment":{"body":"hi"}`), nil},
		"no item":         {issueTodo("github", "opened", `"release":{"tag":"v1"}`), nil},
		"no action":       {issueTodo("github", "", issue1), &Target{Forge: "github", Repo: "acme/widgets", Number: 1, Event: "issues", Action: ""}},
		"no number":       {issueTodo("github", "opened", `"issue":{"title":"x"}`), nil},
		"no repo": {
			store.Todo{Source: "gitea", Payload: []byte(`{"action":"opened",` + issue1 + `}`)}, nil,
		},
		"not a forge source":  {issueTodo("cairn", "opened", issue1), nil},
		"unparseable payload": {store.Todo{Source: "github", Payload: []byte(`not json`)}, nil},
	} {
		got := TargetFromTodo(tc.todo)
		if tc.want == nil {
			if got != nil {
				t.Fatalf("%s: got %+v, want nil (passes through untouched)", name, *got)
			}
			continue
		}
		if got == nil {
			t.Fatalf("%s: got nil, want %+v", name, *tc.want)
		}
		if *got != *tc.want {
			t.Fatalf("%s: got %+v, want %+v", name, *got, *tc.want)
		}
	}
}

// TestState pins the decision state: title, blank line, body - trimmed - and the bound cutting a
// byte-limited prefix back to a rune boundary so a truncated state is never half a rune.
func TestState(t *testing.T) {
	if got := State("Title", "Body", 0); got != "Title\n\nBody" {
		t.Fatalf("state: got %q", got)
	}
	if got := State("  Title  ", "  Body  ", 0); got != "Title\n\nBody" {
		t.Fatalf("trimmed state: got %q", got)
	}
	if got := State("Title", "", 0); got != "Title" {
		t.Fatalf("title only: got %q", got)
	}
	long := strings.Repeat("é", 300)                            // 2 bytes each: 600 bytes
	got := State("T", long, 100)                                // bound cuts mid-rune at byte 100
	if want := "T\n\n" + strings.Repeat("é", 48); got != want { // 1+2+96 = 99 bytes, whole runes
		t.Fatalf("truncated state: got %d bytes, want %d", len(got), len(want))
	}
}

// TestForgeSource pins the adapter-selection keys: the two forges the adapters act on.
func TestForgeSource(t *testing.T) {
	for source, want := range map[string]bool{"gitea": true, "github": true, "cairn": false, "": false, "stripe": false} {
		if got := ForgeSource(source); got != want {
			t.Fatalf("ForgeSource(%q) = %v, want %v", source, got, want)
		}
	}
}

// TestWebhookID pins how the credential's webhook is recovered from the todo: the idempotency
// key's colon-free UUID head, the same reasoning TodoReadyPayload documents for queue names.
func TestWebhookID(t *testing.T) {
	todo := issueTodo("gitea", "opened", issue1)
	if got := webhookID(todo); got != "11111111-1111-1111-1111-111111111111" {
		t.Fatalf("webhookID: got %q", got)
	}
	if got := webhookID(store.Todo{IdempotencyKey: "no-colon"}); got != "" {
		t.Fatalf("webhookID(no key shape): got %q, want empty", got)
	}
}
