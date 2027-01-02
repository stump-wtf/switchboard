package decision

// Target parsing: the forge item a decider's actions act on, read from the todo's own payload.
// Only a payload whose source is gitea or github and that carries an issue or pull request names
// a target; the action is carried, not gated — which deliveries reach a decider is the routing
// rule's decision. A todo that names no target still runs its decision and completes with the
// reason on its row (runner.go) rather than being passed over.
//
// The facts are parsed here in Go from the todo's own payload (the delivery body switchboard
// persisted, per SPEC-0001), never from a rule expression: the same producer-supplied-text
// boundary the work order's subject parsing keeps (ADR-0025). A payload the parser cannot read
// names no target.
//
// Governing: ADR-0025 (verified provenance, untrusted text), SPEC-0001 (the body switchboard
// persisted is what a todo carries).

import (
	"encoding/json"
	"strings"

	"github.com/stump-wtf/switchboard/internal/store"
)

// forgeIssue is the payload slice the filter reads: the fields both Gitea and GitHub put on an
// issues/pull_request delivery. Everything else in the body is ignored.
type forgeIssue struct {
	Action      string     `json:"action"`
	Repository  forgeRepo  `json:"repository"`
	Issue       *forgeItem `json:"issue"`
	PullRequest *forgeItem `json:"pull_request"`
}

type forgeRepo struct {
	FullName string `json:"full_name"`
}

type forgeItem struct {
	Number json.Number `json:"number"`
	Title  string      `json:"title"`
	Body   string      `json:"body"`
}

// State builds the decision state from a target's item: title, a blank line, then the body —
// truncated to at most max bytes, backing off to the last rune boundary so a bounded state is
// always a whole-string prefix and never a split rune. max <= 0 means no truncation.
func State(title, body string, max int) string {
	state := strings.TrimSpace(title)
	if body = strings.TrimSpace(body); body != "" {
		state = state + "\n\n" + body
	}
	if max <= 0 || len(state) <= max {
		return state
	}
	cut := max
	// Back off to a rune boundary so a truncated state is never half a rune.
	for cut > 0 && state[cut]&0xC0 == 0x80 {
		cut--
	}
	return state[:cut]
}

// ForgeSource reports whether a todo's source is a forge the adapters act on.
func ForgeSource(source string) bool {
	return source == AdapterGitea || source == AdapterGitHub
}

// TargetFromTodo parses a todo into the target the pipeline acts on, or nil when the payload names
// no forge item: not a forge source, or no issue or pull request with a repository and number.
func TargetFromTodo(t store.Todo) *Target {
	if !ForgeSource(t.Source) {
		return nil
	}
	var p forgeIssue
	if err := json.Unmarshal(t.Payload, &p); err != nil {
		return nil
	}
	item, event := p.Issue, "issues"
	if item == nil {
		item, event = p.PullRequest, "pull_request"
	}
	if item == nil {
		return nil
	}
	number, err := item.Number.Int64()
	if err != nil || number <= 0 {
		return nil
	}
	repo := strings.TrimSpace(p.Repository.FullName)
	if repo == "" {
		return nil
	}
	return &Target{
		Forge:  t.Source,
		Repo:   repo,
		Number: number,
		Event:  event,
		Action: strings.ToLower(strings.TrimSpace(p.Action)),
	}
}

// itemText returns the target's title and body from the todo payload, for the decision state. It
// re-parses the payload the target came from, so callers that already hold the payload need no
// second copy of it on Target.
func itemText(t store.Todo) (title, body string) {
	var p forgeIssue
	if err := json.Unmarshal(t.Payload, &p); err != nil {
		return "", ""
	}
	item := p.Issue
	if item == nil {
		item = p.PullRequest
	}
	if item == nil {
		return "", ""
	}
	return item.Title, item.Body
}
