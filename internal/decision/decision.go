// Package decision is the decider subsystem: decision-model judges that webhook routing rules
// can deliver to, exactly as they deliver to queues. A rule action {"decider": "argus"} routes a
// matching delivery to the named decider; the delivery is admitted, stored, deduped and retried by
// the ordinary intake machinery, and its todo waits on the decider's reserved queue
// (routing.DeciderQueue) on the webhook's owner endpoint — one todo, one judge, no fan-out.
//
// The runner (runner.go) is a special case in the A2A relay's shape: a branch at the store's
// committed ready hook (internal/relay/trigger.go's seam) that claims the todo, asks the decider's
// provider, executes the decider's configured actions through its service adapters, and closes the
// todo with a result that records what each action did — so replay and the pm-intake consumer read
// the outcome off the row, exactly as they read any worker's.
//
// Two independent seams, each selected by name so future implementations plug into the same hole:
//
//   - A decision Provider answers typed questions about a delivery's state. v1 ships systemone
//     (ProviderSystemOne); a hosted Jev or a judge pool later is one more constructor here.
//   - A ServiceAdapter executes the declarative actions a decision's config lists — label,
//     needs_human (a label), close, reopen; react (emoji) is a documented, unimplemented seam so
//     a reaction adapter later changes nothing here. v1 ships the forge adapters: Gitea (acting
//     as the `argus` bot) and GitHub (acting as `joestump-agent`). Each ACTION names the service
//     it acts on explicitly (the JSON "provider"), so one judgment can act across multiple
//     providers, and the adapter runs with the decider's own PER-DECIDER WRITE credential — an
//     environment variable read at startup, never a literal in configuration and never the
//     webhook's read-only provider token (ADR-0063 keeps that one for reads). The forge ADDRESS
//     still comes from the delivery's webhook's provider-read connection — where the item lives.
//
// Label-only in v1's default posture, plus the close/reopen a decider config may name explicitly:
// an adapter never comments or retitles, whatever a decision or a payload asks, and react is
// refused rather than half-implemented.
//
// Governing: ADR-0060 (one trigger, many wakes — this branches at the same ready hook), ADR-0052
// (the per-webhook connection whose address the adapters dial), ADR-0063 (the provider
// credential's read remit — a decider writes on its own write credential), ADR-0025
// (producer-supplied text is untrusted: the decision state classifies, it never authorizes).
package decision

import (
	"context"
	"net/http"
	"time"
)

// Provider names known to configuration. BuildDecider refuses any other name, so a typo in a
// decider's provider fails startup loudly instead of silently disabling the judge.
const (
	// ProviderSystemOne is the self-hosted systemone decision endpoint.
	ProviderSystemOne = "systemone"
)

// Adapter (service) names the decider machinery knows. A decider may name another service (a
// future "jira"): configuration accepts it when it is credentialed, and at execution it skips
// with a reason, never failing the delivery — so a new adapter is a drop-in.
const (
	// AdapterGitea acts on a Gitea install, as the `argus` bot.
	AdapterGitea = "gitea"
	// AdapterGitHub acts on GitHub, as `joestump-agent`.
	AdapterGitHub = "github"
)

// Credential references. A decider's credentials map names, per service, the WRITE credential
// that service's adapter authenticates with when it acts; the reference — never a literal — is
// resolved the way switchboard resolves every other secret. v1 understands one:
//
//   - CredentialEnvPrefix + "NAME": a process environment variable, read once at startup — the
//     same channel every other switchboard secret arrives through, never a value in
//     configuration. The argus bot's Gitea PAT with label scope and a joestump-agent fine-grained
//     GitHub token with issues write both arrive this way.
//
// The webhook provider-read token is deliberately NOT a decider credential: it is a READ
// credential (ADR-0063, #614) that exists for the reconcile pass, and a decider that writes
// (labels, issue state) runs on its own write credential — refused at configuration time if it
// tries to name the read one.
const CredentialEnvPrefix = "env:"

// DefaultDecideTimeout bounds one decision call: the runner works on a staging worker, but a
// hung endpoint must not hold the worker or its claim indefinitely.
const DefaultDecideTimeout = 10 * time.Second

// Question ids the systemone request carries. The three scored questions are gated on a
// probability floor (the decider's threshold, or the action's own); safe is a boolean guards
// match on ("safe=false" drives needs_human and close actions).
const (
	QuestionKind = "kind"
	QuestionSize = "size"
	QuestionRisk = "risk"
	QuestionSafe = "safe"
)

// Input is what a Provider is asked: the state to classify (the delivery's item title and body,
// truncated to the decider's bound by the caller before it gets here).
type Input struct {
	State string
}

// Answer is one typed answer with its probability. Value is the answer's value as a string
// ("bug", "M", "low", "true"/"false"); Probability is the endpoint's stated confidence for it.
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

// Provider is the decision-endpoint seam: name-selected in a decider's configuration, one
// implementation in v1 (systemone). Decide must be safe to call concurrently.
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
// to start rather than running a judge that cannot call out.
func NewProvider(name, endpoint string, hc *http.Client) (Provider, error) {
	if !KnownProvider(name) {
		return nil, errUnknownProvider(name)
	}
	return newSystemOne(endpoint, hc)
}

// ActionKind is what a service action asks the adapter to do. Label and the two state actions are
// v1's implemented kinds; React is the documented seam for a later emoji-reaction adapter — it is
// defined here so adding it later changes the adapters, not the pipeline.
type ActionKind string

const (
	// ActionLabel applies a label by name (bug, feature, toil, story, size/…, risk/…,
	// stage/needs-human).
	ActionLabel ActionKind = "label"
	// ActionClose closes the item. A decider config names it explicitly ({"type":"close",
	// "when":"safe=false"}); it is never implicit.
	ActionClose ActionKind = "close"
	// ActionReopen reopens the item.
	ActionReopen ActionKind = "reopen"
	// ActionReact reacts with the named emoji. NOT IMPLEMENTED by any v1 adapter: an adapter
	// receiving it reports it as unsupported, so the seam exists without pretending to work.
	ActionReact ActionKind = "react"
)

// Action is one service action a decider's configured action resolves to, handed to the adapter.
type Action struct {
	Kind  ActionKind
	Value string // the label name; "" for the state actions; the emoji for a future react
}

// Target is the normalized delivery target a service adapter acts on: which forge, which
// repository and item, and how the delivery was minted (event and action). It is parsed by
// switchboard from the todo's own payload — never from anything a rule or a caller supplied.
type Target struct {
	// Forge is the source name the adapter is selected by: "gitea" or "github".
	Forge string
	// Repo is "owner/name" on that forge.
	Repo string
	// Number is the issue (or pull request) number.
	Number int64
	// Event is the forge event ("issues" or "pull_request") and Action its action ("opened",
	// "edited", …) — carried for the result naming and auditing.
	Event  string
	Action string
}

// ServiceAdapter is the act side of the pipeline: it takes a normalized target and the actions a
// decider's configuration resolved to, and performs them on the service. v1 implements label,
// close and reopen; the react seam is documented on ActionKind. A JIRA adapter later is one
// constructor here plus a credentials entry.
type ServiceAdapter interface {
	// Name is the adapter's configuration/source name ("gitea", "github").
	Name() string
	// Identity is the account the adapter's credential acts as — argus on Gitea,
	// joestump-agent on GitHub — for result naming only; it is never a credential.
	Identity() string
	// Apply performs the actions on the target, in order. It must never comment or retitle,
	// whatever the actions or the target carry. An error means the actions were not applied; the
	// caller decides what the todo records.
	Apply(ctx context.Context, t Target, actions []Action) error
}

// KnownAdapter reports whether name is an adapter NewAdapter can build. Configuration does not
// refuse the others (see the Adapter names above): the runner's factories are keyed by these, so
// an action on any other service skips with a reason.
func KnownAdapter(name string) bool {
	return name == AdapterGitea || name == AdapterGitHub
}

// AdapterFactory builds a delivery's service adapter from the delivery's forge address and the
// credential the decider named for that adapter — always the decider's own, since configuration
// refuses a service with no credentials entry. The real factories are keyed by adapter name
// (NewAdapter is the dispatcher); tests substitute stubs here so the provider seam and the
// adapter seam are exercised independently.
type AdapterFactory func(baseURL, token string) (ServiceAdapter, error)
