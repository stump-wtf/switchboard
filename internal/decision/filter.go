package decision

// Trigger filtering: which todos the enrichment pipeline takes over. Only a todo whose source is
// gitea or github AND whose delivery was an issue or pull-request opened/edited event is
// eligible; everything else passes through untouched — no claim, no call, no completion.
//
// The eligibility facts are parsed here in Go from the todo's own payload (the delivery body
// switchboard persisted, per SPEC-0001), never from a rule expression: the same
// producer-supplied-text boundary the work order's subject parsing keeps (ADR-0025). A payload
// the parser cannot read simply is not eligible — the todo keeps its ordinary life.
//
// Governing: ADR-0025 (verified provenance, untrusted text), SPEC-0001 (the body switchboard
// persisted is what a todo carries).

import (
	"encoding/json"
	"strings"

	"github.com/stump-wtf/switchboard/internal/store"
)

// Enrichable actions: the forge events a decision run is worth. A relabeled or closed issue needs
// no fresh classification; a comment is not the item itself; an opened or edited item is the
// moment the state a decision sees exists.
var enrichableActions = map[string]bool{"opened": true, "edited": true}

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
// truncated to max runes at the first place a rune boundary allows, so a bounded state is always
// a whole-string prefix and never a split rune. max <= 0 means no truncation.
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

// TargetFromTodo parses a todo into the target the pipeline acts on, or nil when the todo is not
// eligible: not a forge source, a payload that names no item, or an action the enrichment does
// not cover. A nil target means the todo passes through untouched.
func TargetFromTodo(t store.Todo) *Target {
	if !ForgeSource(t.Source) {
		return nil
	}
	var p forgeIssue
	if err := json.Unmarshal(t.Payload, &p); err != nil {
		return nil
	}
	if !enrichableActions[strings.ToLower(strings.TrimSpace(p.Action))] {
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
