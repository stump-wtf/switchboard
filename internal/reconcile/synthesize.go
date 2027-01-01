package reconcile

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/stump-wtf/switchboard/internal/ingest"
	"github.com/stump-wtf/switchboard/internal/provider"
	"github.com/stump-wtf/switchboard/internal/store"
)

// synthesize builds the delivery a stranded item stands in for: the forge's event shape around the
// row the provider listed, the headers the forge sends with that event, and a delivery id from the
// item and its update time. The id is what makes the pass idempotent: intake's event dedup keys on
// it, so a second pass over the same update collapses onto the first, and an item updated again is
// a new delivery about a new update.
//
// The action is the item's state — opened for an open item, closed for a closed one — because that
// is all a listing says. An update whose delivery was lost (a label, an edit, a comment) is
// re-driven as the transition the item is in, and the webhook's rules decide what that is worth;
// a rule keyed on the action it expected will not match, which is the honest answer: the pass knows
// the item changed, not how.
//
// Governing: ADR-0052 Decision 2 (a synthesis is a delivery, not a shortcut), ADR-0063.
func synthesize(wh store.Webhook, repo provider.Repo, item provider.WorkItem) (ingest.Synthesis, error) {
	if len(item.Raw) == 0 {
		return ingest.Synthesis{}, fmt.Errorf("reconcile: %s #%d came from the listing without its row", item.Kind, item.Number)
	}
	action := "opened"
	if item.State == "closed" {
		action = "closed"
	}
	body := struct {
		Action      string          `json:"action"`
		Issue       json.RawMessage `json:"issue,omitempty"`
		PullRequest json.RawMessage `json:"pull_request,omitempty"`
		Repository  repository      `json:"repository"`
		Sender      login           `json:"sender"`
	}{
		Action:     action,
		Repository: repository{FullName: repo.String(), Name: repo.Name, Owner: login{Login: repo.Owner}},
		Sender:     login{Login: item.Author},
	}
	switch item.Kind {
	case provider.KindIssue:
		body.Issue = item.Raw
	case provider.KindPullRequest:
		body.PullRequest = item.Raw
	default:
		return ingest.Synthesis{}, fmt.Errorf("reconcile: item #%d is a %q, not an issue or a pull request", item.Number, item.Kind)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return ingest.Synthesis{}, fmt.Errorf("reconcile: encode %s #%d: %w", item.Kind, item.Number, err)
	}

	deliveryID := fmt.Sprintf("reconcile:%s:%d:%d", item.Kind, item.Number, item.UpdatedAt.Unix())
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	event := eventName(item.Kind)
	switch wh.SourceType {
	case "github":
		h.Set("X-GitHub-Event", event)
		h.Set("X-GitHub-Delivery", deliveryID)
	case "gitea":
		h.Set("X-Gitea-Event", event)
		h.Set("X-Gitea-Event-Type", string(item.Kind)+"_"+action)
		h.Set("X-Gitea-Delivery", deliveryID)
	default:
		return ingest.Synthesis{}, fmt.Errorf("reconcile: no event shape for source %q", wh.SourceType)
	}
	return ingest.Synthesis{Webhook: wh, DeliveryID: deliveryID, Body: raw, Headers: h, Event: event}, nil
}

// eventName is the forge's event name for a kind. Both forges call their issue event "issues", and
// both name pull requests "pull_request"; Gitea's finer X-Gitea-Event-Type (issue_opened,
// pull_request_closed, …) is the kind and the action.
func eventName(kind provider.Kind) string {
	if kind == provider.KindIssue {
		return "issues"
	}
	return string(kind)
}

type repository struct {
	FullName string `json:"full_name"`
	Name     string `json:"name"`
	Owner    login  `json:"owner"`
}

type login struct {
	Login string `json:"login"`
}

// NewReader is the provider read client production uses: a GitHub or Gitea client whose
// http.Client carries the stored token in a transport that sets a Bearer header per request, under
// the read timeout. The token never appears in a URL, an error, or a log line: the provider
// package's errors describe the operation and the status, not the request.
func NewReader(sourceType, baseURL, token string, timeout time.Duration) (provider.Reader, error) {
	hc := &http.Client{Transport: &bearerTransport{token: token, next: http.DefaultTransport}, Timeout: timeout}
	switch sourceType {
	case "github":
		return provider.NewGitHub(baseURL, provider.WithHTTPClient(hc))
	case "gitea":
		return provider.NewGitea(baseURL, provider.WithHTTPClient(hc))
	}
	return nil, fmt.Errorf("reconcile: no provider read client for source %q", sourceType)
}

// bearerTransport adds the stored read token to every request (the same shape internal/deps uses).
type bearerTransport struct {
	token string
	next  http.RoundTripper
}

func (t *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.token != "" {
		req = req.Clone(req.Context())
		req.Header.Set("Authorization", "Bearer "+t.token)
	}
	return t.next.RoundTrip(req)
}
