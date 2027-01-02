package decision

// The forge service adapters: the act side of the decision pipeline, label-only. Both adapters
// speak the same forge label API shape (list a repository's labels, create the missing ones, add
// them to the issue), differing only in the identity they name and the base URL they are pointed
// at — Gitea acts as the `argus` bot, GitHub as `joestump-agent`.
//
// The credential is switchboard's existing forge credential plumbing and nothing new: the caller
// (the enricher) opens the todo's own webhook provider-read connection
// (store.ProviderReadConnection — the sealed per-webhook credential the reconcile pass and the
// dependency reads already use, ADR-0052) and hands the adapter its base URL and token. The token
// is therefore an operator-provisioned, at-rest-encrypted credential, never a caller-supplied one,
// and it never appears in a log or a result.
//
// Label-only by contract: Apply performs label actions and refuses anything else. It never
// comments, closes or retitles, whatever the target or the actions carry — and the react (emoji)
// action is reported as unsupported rather than half-implemented, so the seam stays honest.
//
// Governing: ADR-0052 (the per-webhook connection this dials through), ADR-0063 (what a provider
// credential may be used for), ADR-0025 (the target's text classifies, it never authorizes).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// defaultLabelColor is the neutral gray a created label carries. Both forges require a color when
// creating a label; a decision label's identity is its name, so the color is deliberately plain.
const defaultLabelColor = "ededed"

// ErrUnsupportedAction is an action an adapter does not implement: react (the emoji seam) today.
// The adapter reports it rather than ignoring it, so a caller that ever asks for a reaction
// learns the truth instead of a silent no-op.
var ErrUnsupportedAction = errors.New("decision/forge: action not implemented by this adapter")

// forgeAdapter is the shared label-API client behind the gitea and github adapters. baseURL is
// the provider API root from the webhook's provider connection (a Gitea install's includes
// /api/v1; GitHub's is https://api.github.com); token is that connection's read credential, sent
// as the bearer the existing provider reads send.
type forgeAdapter struct {
	name     string
	identity string
	baseURL  string
	token    string
	client   *http.Client
}

// NewGitea builds the Gitea adapter: labels applied as the `argus` bot, against baseURL (the
// webhook connection's provider API root) with its token.
func NewGitea(baseURL, token string) ServiceAdapter {
	return newForgeAdapter(AdapterGitea, "argus", baseURL, token)
}

// NewGitHub builds the GitHub adapter: labels applied as `joestump-agent`, against baseURL with
// the webhook connection's token.
func NewGitHub(baseURL, token string) ServiceAdapter {
	return newForgeAdapter(AdapterGitHub, "joestump-agent", baseURL, token)
}

// NewAdapter builds the named forge adapter; an unknown name is an error, so a typo in
// SWITCHBOARD_DECISION_ADAPTERS is refused at startup (config.Validate) rather than silently
// disabling one forge.
func NewAdapter(name, baseURL, token string) (ServiceAdapter, error) {
	switch name {
	case AdapterGitea:
		return NewGitea(baseURL, token), nil
	case AdapterGitHub:
		return NewGitHub(baseURL, token), nil
	}
	return nil, fmt.Errorf("decision: unknown service adapter %q (known: %s, %s)", name, AdapterGitea, AdapterGitHub)
}

func newForgeAdapter(name, identity, baseURL, token string) *forgeAdapter {
	return &forgeAdapter{
		name: name, identity: identity,
		baseURL: strings.TrimRight(baseURL, "/"), token: token,
		client: &http.Client{Timeout: DefaultDecideTimeout},
	}
}

// Name implements ServiceAdapter.
func (a *forgeAdapter) Name() string { return a.name }

// Identity implements ServiceAdapter: the bot account the operator's credential acts as. It is
// documentation and result naming, never a credential.
func (a *forgeAdapter) Identity() string { return a.identity }

// Apply implements ServiceAdapter. Label-only: every action must be a label, and the only writes
// are the label creates for names the repository does not have yet and the one call that adds the
// label set to the issue. Idempotent by the forges' own semantics (adding a label an issue
// already carries is a no-op), so the pipeline's at-least-once retries cost nothing but calls.
func (a *forgeAdapter) Apply(ctx context.Context, t Target, actions []Action) error {
	labels := make([]string, 0, len(actions))
	for _, act := range actions {
		if act.Kind != ActionLabel {
			return fmt.Errorf("decision/forge: %s: %w: %q %s", a.name, ErrUnsupportedAction, act.Kind, act.Value)
		}
		if name := strings.TrimSpace(act.Value); name != "" {
			labels = append(labels, name)
		}
	}
	if len(labels) == 0 {
		return nil
	}
	owner, repo, err := splitRepo(t.Repo)
	if err != nil {
		return fmt.Errorf("decision/forge: %s: %w", a.name, err)
	}
	existing, err := a.listLabels(ctx, owner, repo)
	if err != nil {
		return err
	}
	have := make(map[string]bool, len(existing))
	for _, l := range existing {
		have[strings.ToLower(l)] = true
	}
	for _, l := range labels {
		if !have[strings.ToLower(l)] {
			if err := a.createLabel(ctx, owner, repo, l); err != nil {
				return err
			}
		}
	}
	if err := a.addIssueLabels(ctx, owner, repo, t.Number, labels); err != nil {
		return err
	}
	return nil
}

func splitRepo(repo string) (owner, name string, err error) {
	owner, name, ok := strings.Cut(strings.TrimSpace(repo), "/")
	if !ok || owner == "" || name == "" {
		return "", "", fmt.Errorf("target repo %q is not owner/name", repo)
	}
	return owner, name, nil
}

// doJSON performs one forge call: method, path under the adapter's API root, and a JSON body
// (nil for none). It returns the response body and status; the caller decides which statuses are
// errors, because one adapter's already-exists conflict (a label created by a fan-out sibling's
// adapter) is another call's failure. The token is sent exactly as the existing provider reads
// send it.
func (a *forgeAdapter) doJSON(ctx context.Context, method, path string, body any) ([]byte, int, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.baseURL+path, reader)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("decision/forge: %s: call: %w", a.name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("decision/forge: %s: read: %w", a.name, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return data, resp.StatusCode, fmt.Errorf("decision/forge: %s: %s %s answered %s", a.name, method, path, resp.Status)
	}
	return data, resp.StatusCode, nil
}

// listLabels reads one repository's first label page. The decision label set is a handful of
// names, so one page (the forges default to tens of labels) is the honest bound; a repository
// with a label catalog past the first page simply gets its missing labels created, which the
// forges treat as an idempotent name claim.
func (a *forgeAdapter) listLabels(ctx context.Context, owner, repo string) ([]string, error) {
	data, _, err := a.doJSON(ctx, http.MethodGet, "/repos/"+owner+"/"+repo+"/labels?limit=100&per_page=100", nil)
	if err != nil {
		return nil, err
	}
	var rows []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return nil, fmt.Errorf("decision/forge: %s: labels: %w", a.name, err)
	}
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		names = append(names, r.Name)
	}
	return names, nil
}

// createLabel creates one label the repository does not have. A 422 (already exists, a race
// with a fan-out sibling's adapter, or the forge's unprocessable-name spelling of it) is a
// success: the label ends up existing, which is all this call owes.
func (a *forgeAdapter) createLabel(ctx context.Context, owner, repo, name string) error {
	_, status, err := a.doJSON(ctx, http.MethodPost, "/repos/"+owner+"/"+repo+"/labels",
		map[string]string{"name": name, "color": defaultLabelColor})
	if err != nil && status == http.StatusUnprocessableEntity {
		return nil
	}
	return err
}

// addIssueLabels adds the label set to the issue (or pull request — both forges treat a pull
// request as an issue for label purposes).
func (a *forgeAdapter) addIssueLabels(ctx context.Context, owner, repo string, number int64, labels []string) error {
	_, _, err := a.doJSON(ctx, http.MethodPost, "/repos/"+owner+"/"+repo+"/issues/"+strconv.FormatInt(number, 10)+"/labels",
		map[string]any{"labels": labels})
	return err
}
