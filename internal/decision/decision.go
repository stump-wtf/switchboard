// Package decision is the decision-model enrichment for forge-intake todos: when a todo is minted
// from a gitea/github issue or pull-request delivery, switchboard itself asks a configured decision
// endpoint to classify it and applies the resulting labels on the forge through a service adapter.
//
// It is a special case in the A2A precedent's shape: like the agent relay (internal/relay), it is
// a branch at the store's committed ready hook (store.TodoReadyHook) that claims the todo under a
// fixed claimant identity, does switchboard-side work, and closes the todo with a result that says
// what happened — so a pm-intake consumer reads the same row it always read.
//
// The package exposes two independent seams, each selected by name in configuration so future
// implementations plug into the same hole without touching the pipeline:
//
//   - A decision Provider answers typed questions about a todo's state. v1 ships systemone
//     (ProviderSystemOne); a hosted Jev or a judge pool later is one more constructor here.
//   - A ServiceAdapter performs the service actions a decision calls for — today label-only
//     (kind/, size/, risk/, stage/needs-human); the react (emoji) action is a documented,
//     unimplemented seam so a reaction adapter later changes nothing here. v1 ships the forge
//     adapters: Gitea (acting as the `argus` bot) and GitHub (acting as `joestump-agent`), both
//     authenticating through the webhook's existing provider-read connection
//     (store.ProviderReadConnection — the same sealed credential the reconcile pass and the
//     dependency reads use; no new token mechanism).
//
// The two seams are independent: any provider can drive any adapter, and the adapter for a todo is
// selected by the todo's source. Label-only by contract: an adapter never comments, closes or
// retitles, whatever a decision or a payload asks.
//
// Governing: ADR-0060 (one trigger, many wakes — this branches at the same ready hook), ADR-0052
// (the per-webhook provider connection this reads credentials through), ADR-0025 (producer-supplied
// text is untrusted: the decision state is a todo's title and body, and a decision never widens
// what switchboard does beyond labels).
package decision

import (
	"context"
	"net/http"
	"time"
)

// Provider names known to configuration. NewProvider refuses any other name at startup, so a
// typo in SWITCHBOARD_DECISION_PROVIDER fails loudly instead of silently disabling enrichment.
const (
	// ProviderSystemOne is the self-hosted systemone decision endpoint.
	ProviderSystemOne = "systemone"
)

// Adapter (service) names known to configuration. NewAdapter refuses any other name.
const (
	// AdapterGitea labels on a Gitea install, acting as the `argus` bot.
	AdapterGitea = "gitea"
	// AdapterGitHub labels on GitHub, acting as `joestump-agent`.
	AdapterGitHub = "github"
)

// CredentialWebhook is the credential reference both forge adapters resolve: the todo's own
// webhook's provider-read connection (store.ProviderReadConnection). It is the only reference v1
// understands — switchboard's existing forge credential plumbing — so a new adapter or forge later
// adds its reference beside it rather than inventing a token of its own.
const CredentialWebhook = "webhook"

// DefaultDecideTimeout bounds one decision call: the enrichment runs on a staging worker, but a
// hung endpoint must not hold the worker or its claim indefinitely.
const DefaultDecideTimeout = 10 * time.Second

// Question ids the systemone request carries. The three scored questions are gated on the
// configured probability threshold; safe is a boolean the pipeline gates differently (a false is
// actionable at any confidence: a human looks at the item).
const (
	QuestionKind = "kind"
	QuestionSize = "size"
	QuestionRisk = "risk"
	QuestionSafe = "safe"
)

// Input is what a Provider is asked: the state to classify (the todo's title and body, truncated
// to the configured bound by the caller before it gets here).
type Input struct {
	State string
}

// Answer is one typed answer with its probability. Value is the answer's value as a string
// ("bug", "M", "low", "true"/"false"); Probability is the endpoint's stated confidence for it.
// Safe carries the safe question's answer as its string form.
type Answer struct {
	ID          string
	Value       string
	Probability float64
}

// Result is a provider's whole answer.
type Result struct {
	Answers []Answer
}

// Answer returns the answer for one question id, or nil when the endpoint did not answer it.
func (r Result) Answer(id string) *Answer {
	for i := range r.Answers {
		if r.Answers[i].ID == id {
			return &r.Answers[i]
		}
	}
	return nil
}

// Provider is the decision-endpoint seam: name-selected in configuration, one implementation in
// v1 (systemone). Decide must be safe to call concurrently.
type Provider interface {
	// Name is the provider's configuration name.
	Name() string
	// Decide asks the questions this package asks every provider (kind, size, risk, safe) about
	// in.State and returns the typed answers. An error is a call failure the caller retries per
	// its own convention; an unanswered question is a nil answer, not an error.
	Decide(ctx context.Context, in Input) (Result, error)
}

// KnownProvider reports whether name is a provider NewProvider can build. Configuration calls it
// at startup so an unknown name is refused before the server runs.
func KnownProvider(name string) bool {
	return name == ProviderSystemOne
}

// NewProvider builds the named provider. endpoint is the provider's HTTP endpoint (systemone's
// request URL); hc is the client to call it with (nil means the default transport; tests pass a
// stub server's client). An unknown name or a malformed endpoint is an error — the caller refuses
// to start rather than running with enrichment silently off.
func NewProvider(name, endpoint string, hc *http.Client) (Provider, error) {
	if !KnownProvider(name) {
		return nil, errUnknownProvider(name)
	}
	return newSystemOne(endpoint, hc)
}

// ActionKind is what a service action asks the adapter to do. Label is v1's only implemented
// kind; React is the documented seam for a later emoji-reaction adapter — it is defined here so
// adding it later changes the adapters, not the pipeline.
type ActionKind string

const (
	// ActionLabel applies a label by name (kind/…, size/…, risk/…, stage/needs-human).
	ActionLabel ActionKind = "label"
	// ActionReact reacts with the named emoji. NOT IMPLEMENTED by any v1 adapter: an adapter
	// receiving it reports it as unsupported, so the seam exists without pretending to work.
	ActionReact ActionKind = "react"
)

// Action is one service action a decision asks for.
type Action struct {
	Kind  ActionKind
	Value string // the label name, or the emoji for a future react action
}

// Target is the normalized todo target a service adapter acts on: which forge, which repository
// and item, and how the todo was minted (event and action). It is parsed by switchboard from the
// todo's own payload — never from anything a rule or a caller supplied.
type Target struct {
	// Forge is the source name the adapter is selected by: "gitea" or "github".
	Forge string
	// Repo is "owner/name" on that forge.
	Repo string
	// Number is the issue (or pull request) number.
	Number int64
	// Event is the forge event ("issues" or "pull_request") and Action its action ("opened",
	// "edited", …) — carried for the adapter's result naming and auditing.
	Event  string
	Action string
}

// ServiceAdapter is the act side of the pipeline: it takes a normalized target and the actions a
// decision produced, and performs them on the service. v1 implements Apply with label-only
// behavior; the react seam is documented on ActionKind. A JIRA adapter later is one constructor
// here plus a config entry.
type ServiceAdapter interface {
	// Name is the adapter's configuration/source name ("gitea", "github").
	Name() string
	// Identity is the account the adapter's credential acts as — argus on Gitea,
	// joestump-agent on GitHub — for result naming only; it is never a credential.
	Identity() string
	// Apply performs the actions on the target. Label-only: it must never comment, close or
	// retitle, whatever the actions or the target carry. An error means the actions were not
	// applied; the caller decides what the todo records.
	Apply(ctx context.Context, t Target, actions []Action) error
}

// KnownAdapter reports whether name is an adapter NewAdapter can build. Configuration calls it at
// startup so an unknown name is refused before the server runs.
func KnownAdapter(name string) bool {
	return name == AdapterGitea || name == AdapterGitHub
}

// AdapterFactory builds a todo's service adapter from its forge connection: the provider API root
// and the credential the webhook's provider-read connection holds. The real factories are keyed by
// adapter name in the caller's configuration (NewAdapter is the dispatcher); tests substitute
// stubs here so the provider seam and the adapter seam are exercised independently.
type AdapterFactory func(baseURL, token string) (ServiceAdapter, error)
