package decision

// The forge service adapters: the act side of the decider pipeline. Both adapters speak the same
// forge API shape (list a repository's labels, create the missing ones, add them to the issue;
// set an issue's state), differing only in the identity they name and the base URL they are
// pointed at — Gitea acts as the `argus` bot, GitHub as `joestump-agent`. The credential each
// adapter runs with is PER-DECIDER: the decider's configuration names, per adapter, the
// credential reference it authenticates through, resolved the way switchboard resolves every
// secret — never a literal in configuration.
//
// The credential references the runner resolves:
//   - "webhook" (the default): the todo's own webhook's provider-read connection
//     (store.ProviderReadConnection — the sealed per-webhook credential the reconcile pass and
//     the dependency reads already use, ADR-0052). The forge ADDRESS always comes from this
//     connection, whichever reference names the token, because it is where the item lives.
//   - "env:NAME": a process environment variable, read once at startup — the channel every other
//     switchboard secret arrives through.
//
// Label-only plus the explicit state actions a decider names: Apply performs label, close and
// reopen, refuses anything else, and never comments or retitles, whatever the target or the
// actions carry — and the react (emoji) action is reported as unsupported rather than
// half-implemented, so the seam stays honest.
//
// The credential a "webhook" reference resolves is the provider-read connection's token, whose
// documented remit (ADR-0063, #614) was the reconcile pass's reads. A decider that uses it for
// its label and state writes needs the token provisioned with write scope for those — the
// operator's choice, made where the credential is set — or a decider of its own with an env:
// credential, which is exactly the per-decider override's point. The self-hosting guide says so.
//
// Governing: ADR-0052 (the per-webhook connection a webhook reference opens), ADR-0063 (the
// provider credential's remit, widened by an operator who gives the decider's token write scope),
// ADR-0025 (the target's text classifies, it never authorizes).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/stump-wtf/switchboard/internal/provider"
)

// ErrUnsupportedAction is an action an adapter does not implement: react (the emoji seam) today.
// The adapter reports it rather than ignoring it, so a caller that ever asks for a reaction
// learns the truth instead of a silent no-op.
var ErrUnsupportedAction = errors.New("decision/forge: action not implemented by this adapter")

// ErrLabelsAbsent names labels the repository does not carry. The taxonomy is curated on the
// forge — the adapter NEVER creates a missing label (a created label would be a gray duplicate
// of a label the org curates by hand) — so a decision's answer for a label that does not exist
// is a skip with the name, carried by this error and rendered by the runner's outcome.
var ErrLabelsAbsent = errors.New("decision/forge: labels absent from the repository")

// absentLabelsError carries the absent names behind ErrLabelsAbsent.
type absentLabelsError struct {
	names []string
}

func (e *absentLabelsError) Error() string {
	return fmt.Sprintf("%s: %s", ErrLabelsAbsent.Error(), strings.Join(e.names, ", "))
}

func (e *absentLabelsError) Unwrap() error { return ErrLabelsAbsent }

// absentLabels renders an ErrLabelsAbsent error's names, or reports that it is not one.
func absentLabels(err error) (string, bool) {
	var e *absentLabelsError
	if errors.As(err, &e) {
		return fmt.Sprintf("label(s) absent: %s", strings.Join(e.names, ", ")), true
	}
	return "", false
}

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
// webhook connection's provider API root) with the decider's write credential.
func NewGitea(baseURL, token string) ServiceAdapter {
	return newForgeAdapter(AdapterGitea, "argus", baseURL, token)
}

// NewGitHub builds the GitHub adapter: labels applied as `joestump-agent`, against baseURL with
// the decider's write credential.
func NewGitHub(baseURL, token string) ServiceAdapter {
	return newForgeAdapter(AdapterGitHub, "joestump-agent", baseURL, token)
}

// NewAdapter builds the named forge adapter for one action. The forge address is canonicalized
// by the same rule that vets a webhook's provider connection (provider.NormalizeBaseURL) before
// anything dials it — no credentials, query or fragment, an http(s) scheme — and an unknown
// service name is an error, so a typo refuses at the point of use rather than dialing garbage.
func NewAdapter(name, baseURL, token string) (ServiceAdapter, error) {
	switch name {
	case AdapterGitea, AdapterGitHub:
	default:
		return nil, fmt.Errorf("decision: unknown service adapter %q (known: %s, %s)", name, AdapterGitea, AdapterGitHub)
	}
	canon, err := validateBaseURL(baseURL)
	if err != nil {
		return nil, fmt.Errorf("decision: service %q: %w", name, err)
	}
	if name == AdapterGitea {
		return NewGitea(canon, token), nil
	}
	return NewGitHub(canon, token), nil
}

func newForgeAdapter(name, identity, baseURL, token string) *forgeAdapter {
	return &forgeAdapter{
		name: name, identity: identity,
		baseURL: strings.TrimRight(baseURL, "/"), token: token,
		client: &http.Client{Timeout: DefaultDecideTimeout},
	}
}

// validateBaseURL canonicalizes a forge address the way the store canonicalizes a webhook's
// provider connection (provider.NormalizeBaseURL): no credentials, no query, no fragment, an
// http(s) scheme — so an address the adapter would dial is vetted by the same rule that vets the
// address it came from, whatever handed it in.
func validateBaseURL(baseURL string) (string, error) {
	canon, err := provider.NormalizeBaseURL(baseURL)
	if err != nil {
		return "", fmt.Errorf("decision/forge: %w", err)
	}
	return canon, nil
}

// Name implements ServiceAdapter.
func (a *forgeAdapter) Name() string { return a.name }

// Identity implements ServiceAdapter: the bot account the operator's credential acts as. It is
// documentation and result naming, never a credential.
func (a *forgeAdapter) Identity() string { return a.identity }

// Apply implements ServiceAdapter. It performs labels and the two state actions a decider
// config names explicitly (close, reopen); react is refused with ErrUnsupportedAction, so the
// seam stays honest. It never comments or retitles, and it never CREATES a label: the taxonomy
// is curated on the forge, so a label the repository does not carry is returned as
// ErrLabelsAbsent (after the labels that do exist are applied), and the runner records it as a
// skip with the name — no gray duplicates are ever minted. Idempotent by the forges' own
// semantics (adding a label an issue already carries is a no-op; closing a closed item is a
// no-op), so the pipeline's at-least-once retries cost nothing but calls.
func (a *forgeAdapter) Apply(ctx context.Context, t Target, actions []Action) error {
	labels := make([]string, 0, len(actions))
	state := ""
	for _, act := range actions {
		switch act.Kind {
		case ActionLabel:
			if name := strings.TrimSpace(act.Value); name != "" {
				labels = append(labels, name)
			}
		case ActionClose:
			state = "closed"
		case ActionReopen:
			state = "open"
		default:
			return fmt.Errorf("decision/forge: %s: %w: %q %s", a.name, ErrUnsupportedAction, act.Kind, act.Value)
		}
	}
	owner, repo, err := splitRepo(t.Repo)
	if err != nil {
		return fmt.Errorf("decision/forge: %s: %w", a.name, err)
	}
	if state != "" {
		// Both forges set an issue's state with one PATCH; a pull request is an issue for this
		// too. The runner hands each configured action its own Apply call, so a state action
		// never rides with a label batch.
		if _, _, err := a.doJSON(ctx, http.MethodPatch, issuePath(owner, repo, t.Number),
			map[string]string{"state": state}); err != nil {
			return err
		}
	}
	if len(labels) == 0 {
		return nil
	}
	existing, err := a.listLabels(ctx, owner, repo)
	if err != nil {
		return err
	}
	have := make(map[string]bool, len(existing))
	for _, l := range existing {
		have[strings.ToLower(l)] = true
	}
	applied := make([]string, 0, len(labels))
	var absent []string
	for _, l := range labels {
		if have[strings.ToLower(l)] {
			applied = append(applied, l)
		} else {
			absent = append(absent, l)
		}
	}
	var retErr error
	if len(applied) > 0 {
		if err := a.addIssueLabels(ctx, owner, repo, t.Number, applied); err != nil {
			retErr = err
		}
	}
	if len(absent) > 0 {
		// The names that exist were still applied; the absent ones ride back for the outcome.
		if retErr != nil {
			return errors.Join(retErr, &absentLabelsError{names: absent})
		}
		return &absentLabelsError{names: absent}
	}
	return retErr
}

// splitRepo splits a "owner/name" target repository.
func splitRepo(repo string) (owner, name string, err error) {
	owner, name, ok := strings.Cut(strings.TrimSpace(repo), "/")
	if !ok || owner == "" || name == "" {
		return "", "", fmt.Errorf("target repo %q is not owner/name", repo)
	}
	return owner, name, nil
}

// issuePath builds the escaped issue-scoped API path for one repository's item.
func issuePath(owner, repo string, number int64) string {
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/issues/" + strconv.FormatInt(number, 10)
}

// repoPath builds the escaped repository-scoped API path.
func repoPath(owner, repo, leaf string) string {
	return "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/" + leaf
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

// listLabels reads the labels a repository's issues can carry: one repository page, plus — on
// Gitea, where an owner may be an organization whose labels apply repo-wide — the owner's org
// labels. The decision label set is a handful of names, so one page of each (the forges default
// to tens of labels) is the honest bound; an org whose catalog runs past the first page simply
// gets its missing labels created, which the forges treat as an idempotent name claim. The org
// read fails quietly (a user owner has no /orgs/…/labels, or the credential cannot read it):
// the repo list alone is a correct, just narrower, answer.
func (a *forgeAdapter) listLabels(ctx context.Context, owner, repo string) ([]string, error) {
	if data, _, err := a.doJSON(ctx, http.MethodGet, "/orgs/"+url.PathEscape(owner)+"/labels?limit=100&per_page=100", nil); err == nil {
		var rows []struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(data, &rows) == nil {
			names, err := a.listRepoLabels(ctx, owner, repo)
			if err != nil {
				return nil, err
			}
			return append(names, orgLabelNames(rows)...), nil
		}
	}
	return a.listRepoLabels(ctx, owner, repo)
}

func orgLabelNames(rows []struct {
	Name string `json:"name"`
}) []string {
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		names = append(names, r.Name)
	}
	return names
}

// listRepoLabels reads one repository's first label page.
func (a *forgeAdapter) listRepoLabels(ctx context.Context, owner, repo string) ([]string, error) {
	data, _, err := a.doJSON(ctx, http.MethodGet, repoPath(owner, repo, "labels")+"?limit=100&per_page=100", nil)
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

// addIssueLabels adds the label set to the issue (or pull request — both forges treat a pull
// request as an issue for label purposes).
func (a *forgeAdapter) addIssueLabels(ctx context.Context, owner, repo string, number int64, labels []string) error {
	_, _, err := a.doJSON(ctx, http.MethodPost, issuePath(owner, repo, number)+"/labels",
		map[string]any{"labels": labels})
	return err
}
