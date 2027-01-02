package decision

// A decider's declarative actions and their guards: the configuration shape (JSON, from
// SWITCHBOARD_DECIDERS), its validation and resolution into the concrete adapter actions a
// decision's answers produce. Actions are declarative on purpose — "what should happen when the
// model says X" — and the service adapter is what makes them happen, so the same decider
// configuration drives any future adapter family (a react adapter, a JIRA adapter) without the
// judge changing.
//
// Governing: ADR-0025 (a decision classifies; only its explicit, configured actions act).

import (
	"fmt"
	"math"
	"strings"
)

// Action types a decider configuration may name, in Joe's vocabulary: label, needs_human, close,
// reopen, react.
const (
	ActionTypeLabel      = "label"
	ActionTypeNeedsHuman = "needs_human"
	ActionTypeClose      = "close"
	ActionTypeReopen     = "reopen"
	ActionTypeReact      = "react"
)

// DeciderConfig is one decider's configuration, the JSON shape SWITCHBOARD_DECIDERS carries:
//
//	{"name":"argus",
//	 "provider":"systemone",             // default
//	 "endpoint":"http://…",              // default: the provider's own
//	 "threshold":0.8,                    // default 0.8, the label probability floor
//	 "max_state_len":4000,               // default 4000
//	 "actions":[                         // ordered; each runs whatever the earlier ones did
//	   {"type":"label","labels_from":"kind"},
//	   {"type":"label","labels_from":"size","min_probability":0.9},
//	   {"type":"needs_human","when":"safe=false"},
//	   {"type":"close","when":"safe=false"}
//	 ],
//	 "credentials":{"gitea":"env:ARGUS_GITEA_TOKEN","github":"env:ARGUS_GITHUB_TOKEN"}}
//
// credentials is per decider and write-side: the credential each service adapter authenticates
// with, by adapter name, as an env: reference — never a literal, and never the webhook's
// provider-read connection (refused below). Every provider an action names needs an entry, so two
// deciders can drive the same adapter with different credentials.
type DeciderConfig struct {
	Name        string                `json:"name"`
	Provider    string                `json:"provider,omitempty"`
	Endpoint    string                `json:"endpoint,omitempty"`
	Threshold   float64               `json:"threshold,omitempty"`
	MaxStateLen int                   `json:"max_state_len,omitempty"`
	Actions     []DeciderActionConfig `json:"actions"`
	Credentials map[string]string     `json:"credentials,omitempty"`
}

// DeciderActionConfig is one ordered action with its own guard. Provider is the service the
// action acts on — named explicitly, never inferred from the delivery's source. In v1 an action
// acts only on the forge its delivery came from (the forge address is the delivery's own webhook
// connection); an action naming any other service is skipped with a reason at execution, never
// failed. When is the guard string ("safe=false", "kind=bug", "kind!=story"): a predicate over
// the decision's answers. A guard is evaluated against the answer for the question it names; a
// missing answer fails the guard. MinProbability overrides the decider's threshold for a label
// action's floor, and is refused on any other action type: a guard matches the answer's value
// alone, whatever its confidence.
type DeciderActionConfig struct {
	Type string `json:"type"`
	// Service is the service this action acts on (the JSON "provider"): "gitea", "github", a
	// future "jira". Named explicitly per action, never inferred from the delivery's source.
	Service        string  `json:"provider"`
	LabelsFrom     string  `json:"labels_from,omitempty"`
	When           string  `json:"when,omitempty"`
	MinProbability float64 `json:"min_probability,omitempty"`
}

// ValidateDeciders checks a whole decider list: unique slugged names, a known provider, a
// well-formed endpoint, a finite threshold in [0,1], ordered actions with known types, well-formed
// guards and label sources, every action's service present in the credentials map, and credential
// references that resolve — "env:NAME" where env(NAME) is set and non-empty; the webhook's
// read-only provider token ("webhook") is refused. A service with no v1 adapter is accepted here
// when it is credentialed: it skips with a reason at execution. env is the process environment
// (os.Getenv in production); configuration passes it so the values themselves never live in
// configuration.
func ValidateDeciders(cfgs []DeciderConfig, env func(string) string) error {
	seen := map[string]bool{}
	for _, c := range cfgs {
		name := strings.TrimSpace(c.Name)
		if name == "" || len(name) > 64 || strings.ContainsAny(name, " \t\r\n/") {
			return fmt.Errorf("decider %q: name must be a short slug (letters, digits, -, _)", c.Name)
		}
		if seen[name] {
			return fmt.Errorf("decider %q: duplicate name", name)
		}
		seen[name] = true
		provider := c.Provider
		if provider == "" {
			provider = ProviderSystemOne
		}
		if !KnownProvider(provider) {
			return fmt.Errorf("decider %q: unknown provider %q (v1: %s)", name, c.Provider, ProviderSystemOne)
		}
		endpoint := c.Endpoint
		if endpoint == "" {
			// The default endpoint belongs to the provider it names, so an omitted endpoint means
			// the provider's own (systemone's today).
			endpoint = DefaultSystemOneEndpoint
		}
		if _, err := NewProvider(provider, endpoint, nil); err != nil {
			return fmt.Errorf("decider %q: %w", name, err)
		}
		if c.Threshold < 0 || c.Threshold > 1 || math.IsNaN(c.Threshold) || math.IsInf(c.Threshold, 0) {
			return fmt.Errorf("decider %q: threshold %v must be a (finite) probability in [0, 1]", name, c.Threshold)
		}
		if c.MaxStateLen < 0 {
			return fmt.Errorf("decider %q: max_state_len must be positive", name)
		}
		if len(c.Actions) == 0 {
			return fmt.Errorf("decider %q: a decider needs at least one action", name)
		}
		for i, a := range c.Actions {
			if err := validateAction(a); err != nil {
				return fmt.Errorf("decider %q action %d: %w", name, i, err)
			}
			// Fail closed: an action runs on the credential its service is named with, so a
			// service with no credentials entry refuses the whole configuration at startup
			// rather than running a judge that cannot act.
			if _, ok := c.Credentials[a.Service]; !ok {
				return fmt.Errorf("decider %q action %d: service %q has no entry in this decider's credentials map",
					name, i, a.Service)
			}
		}
		for service, ref := range c.Credentials {
			if err := validateCredentialRef(ref, env); err != nil {
				return fmt.Errorf("decider %q: credentials[%s]: %w", name, service, err)
			}
		}
	}
	return nil
}

func validateAction(a DeciderActionConfig) error {
	switch a.Type {
	case ActionTypeLabel:
		if strings.TrimSpace(a.LabelsFrom) == "" {
			return fmt.Errorf("a label action needs labels_from (the question whose answer becomes the label)")
		}
	case ActionTypeNeedsHuman, ActionTypeClose, ActionTypeReopen, ActionTypeReact:
		// No extra params; react is allowed in configuration and reported as not implemented at
		// execution, so the seam is anticipatable without pretending to work.
	default:
		return fmt.Errorf("unknown action type %q (known: %s, %s, %s, %s, %s)", a.Type,
			ActionTypeLabel, ActionTypeNeedsHuman, ActionTypeClose, ActionTypeReopen, ActionTypeReact)
	}
	if _, err := ParseGuard(a.When); err != nil {
		return err
	}
	if math.IsNaN(a.MinProbability) || a.MinProbability < 0 || a.MinProbability > 1 {
		return fmt.Errorf("min_probability %v must be a (finite) probability in [0, 1]", a.MinProbability)
	}
	if a.Type != ActionTypeLabel && a.MinProbability > 0 {
		// A floor is a label action's knob: needs_human, close and reopen act on their guard
		// alone, so a floor set here would validate and then do nothing — refused rather than
		// silently ignored. (0 is the zero value: unset.)
		return fmt.Errorf("min_probability is a label action's floor; a %s action acts on its guard alone", a.Type)
	}
	return nil
}

func validateCredentialRef(ref string, env func(string) string) error {
	switch {
	case ref == "" || ref == "webhook":
		// The webhook provider-read token is a READ credential (ADR-0063, #614): it exists for
		// the reconcile pass. A decider writes with its own credential, and refusing the read
		// token here is what keeps that boundary honest.
		return fmt.Errorf("%q is the webhook's read-only provider credential; a decider needs a write credential (v1: %sNAME)",
			ref, CredentialEnvPrefix)
	case strings.HasPrefix(ref, CredentialEnvPrefix):
		name := strings.TrimPrefix(ref, CredentialEnvPrefix)
		if name == "" {
			return fmt.Errorf("%q names no variable", ref)
		}
		if v := env(name); strings.TrimSpace(v) == "" {
			// Refuse at startup rather than running a judge whose every action fails on a missing
			// credential — the same fail-loud posture as every other switchboard secret.
			return fmt.Errorf("environment variable %s is unset or empty", name)
		}
		return nil
	}
	return fmt.Errorf("credential reference %q is not one switchboard understands (v1: %sNAME, a process environment variable)",
		ref, CredentialEnvPrefix)
}

// Guard is a parsed "when" predicate: the answer to Question must equal (or, negated, not equal)
// Value. The empty guard always passes.
type Guard struct {
	Question string
	Value    string
	Negate   bool
}

// ParseGuard parses "question=value" / "question!=value". Empty parses to the always-true guard.
func ParseGuard(s string) (Guard, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Guard{}, nil
	}
	if q, v, ok := strings.Cut(s, "!="); ok {
		return guardOf(q, v, true)
	}
	if q, v, ok := strings.Cut(s, "="); ok {
		return guardOf(q, v, false)
	}
	return Guard{}, fmt.Errorf("guard %q must be question=value or question!=value (e.g. safe=false)", s)
}

func guardOf(q, v string, negate bool) (Guard, error) {
	q, v = strings.TrimSpace(q), strings.TrimSpace(v)
	if q == "" || v == "" {
		return Guard{}, fmt.Errorf("guard names no question or no value")
	}
	return Guard{Question: q, Value: v, Negate: negate}, nil
}

// answerVocab is the answer vocabulary the org's label taxonomy implies, for the questions this
// package asks every provider. A question absent here accepts any non-empty answer, so a future
// question's vocabulary is added beside these rather than relaxed here.
var answerVocab = map[string]map[string]bool{
	QuestionKind: {"bug": true, "feature": true, "toil": true, "story": true},
	QuestionSize: {"S": true, "M": true, "L": true, "XL": true},
	QuestionRisk: {"low": true, "med": true, "high": true},
}

// labelFor renders one answer as the label the org's taxonomy uses: the kind answers ARE the
// unprefixed kind labels (bug, feature, toil, story — no kind/ prefix exists anywhere to match),
// while size and risk carry their prefix (size/S, risk/med). Anything else labels as
// "<question>/<answer>", so a future question's labels are consistent by default.
func labelFor(question, value string) string {
	if question == QuestionKind {
		return value
	}
	return question + "/" + value
}

// Passes evaluates the guard against a decision's answers. A guard naming a question the
// provider did not answer fails closed: "unknown" is not a value a predicate may match on.
func (g Guard) Passes(res Result) bool {
	if g.Question == "" {
		return true
	}
	a := res.Answer(g.Question)
	if a == nil {
		return false
	}
	return (a.Value == g.Value) != g.Negate
}

// Spec is a decider resolved for the runner: the provider built, the guards parsed, the actions
// ordered, and the credentials resolved per adapter (each env: token read once here).
type Spec struct {
	Name        string
	Provider    Provider
	Threshold   float64
	MaxStateLen int
	Actions     []SpecAction
	// Credentials maps adapter name to the credential its factory should be handed: the env:
	// reference and the token it resolved to at startup.
	Credentials map[string]Credential
}

// SpecAction is one configured action, resolved.
type SpecAction struct {
	Config DeciderActionConfig
	Guard  Guard
}

// Credential is a resolved credential reference: the env: reference and the token it was fixed
// to at startup.
type Credential struct {
	Ref   string
	Token string
}

// BuildDecider resolves one configuration into a Spec. env reads the process environment for
// env: credential references (os.Getenv in production, a stub in tests).
func BuildDecider(c DeciderConfig, env func(string) string) (Spec, error) {
	if err := ValidateDeciders([]DeciderConfig{c}, env); err != nil {
		return Spec{}, err
	}
	name := strings.TrimSpace(c.Name)
	provider := c.Provider
	if provider == "" {
		provider = ProviderSystemOne
	}
	endpoint := c.Endpoint
	if endpoint == "" {
		endpoint = DefaultSystemOneEndpoint
	}
	p, err := NewProvider(provider, endpoint, nil)
	if err != nil {
		return Spec{}, err
	}
	threshold := c.Threshold
	if threshold <= 0 {
		threshold = DefaultThreshold
	}
	maxState := c.MaxStateLen
	if maxState <= 0 {
		maxState = DefaultMaxStateLen
	}
	spec := Spec{Name: name, Provider: p, Threshold: threshold, MaxStateLen: maxState,
		Credentials: map[string]Credential{}}
	for adapter, ref := range c.Credentials {
		cred := Credential{Ref: ref}
		if strings.HasPrefix(ref, CredentialEnvPrefix) {
			cred.Token = env(strings.TrimPrefix(ref, CredentialEnvPrefix))
		}
		spec.Credentials[adapter] = cred
	}
	for _, a := range c.Actions {
		g, err := ParseGuard(a.When)
		if err != nil {
			return Spec{}, err
		}
		spec.Actions = append(spec.Actions, SpecAction{Config: a, Guard: g})
	}
	return spec, nil
}

// actionOutcomes is what one configured action produced on one decision, recorded on the todo's
// result so replay shows what each action did.
type actionOutcome struct {
	Type string `json:"type"`
	// Service is the service this action named (the JSON "provider") — which forge or service the
	// outcome is about.
	Service string `json:"provider,omitempty"`
	Outcome string `json:"outcome"` // "applied", "skipped: …", or "error: …"
}

// resolve turns one configured action into the concrete adapter actions a decision warrants, and
// the outcome to record when nothing is warranted. The three label-producing shapes:
//
//   - label: the answer to labels_from, at this action's floor (its min_probability, else the
//     decider's threshold), becomes a label by name (labelFor: the unprefixed kind, else
//     "<labels_from>/<answer>").
//   - needs_human: the stage/needs-human label, no answer needed.
//   - close/reopen/react: passed through to the adapter (react reported unsupported).
//
// A guard that fails skips the action — recorded, not an error — and every action is resolved
// independently of the others, so one failing never skips the rest.
func (s Spec) resolve(a SpecAction, res Result) (acts []Action, outcome actionOutcome) {
	out := actionOutcome{Type: a.Config.Type}
	if !a.Guard.Passes(res) {
		out.Outcome = "skipped: guard " + a.Config.When + " did not pass"
		return nil, out
	}
	switch a.Config.Type {
	case ActionTypeLabel:
		src := strings.TrimSpace(a.Config.LabelsFrom)
		ans := res.Answer(src)
		if ans == nil || ans.Value == "" {
			out.Outcome = "skipped: no answer for " + src
			return nil, out
		}
		if vocab, known := answerVocab[src]; known && !vocab[ans.Value] {
			// An answer outside the question's vocabulary is a skip, never a guess: emitting it
			// would mint a label the taxonomy does not carry.
			out.Outcome = "skipped: unknown " + src + " value " + ans.Value
			return nil, out
		}
		floor := a.Config.MinProbability
		if floor <= 0 {
			floor = s.Threshold
		}
		if ans.Probability < floor {
			out.Outcome = fmt.Sprintf("skipped: probability %.2f below floor %.2f", ans.Probability, floor)
			return nil, out
		}
		out.Outcome = "applied"
		return []Action{{Kind: ActionLabel, Value: labelFor(src, ans.Value)}}, out
	case ActionTypeNeedsHuman:
		out.Outcome = "applied"
		return []Action{{Kind: ActionLabel, Value: "stage/needs-human"}}, out
	case ActionTypeClose:
		out.Outcome = "applied"
		return []Action{{Kind: ActionClose}}, out
	case ActionTypeReopen:
		out.Outcome = "applied"
		return []Action{{Kind: ActionReopen}}, out
	case ActionTypeReact:
		// The documented, unimplemented seam: honest at execution time, exactly as it is in the
		// adapters. A react adapter later turns this into an Action without touching the judge.
		out.Outcome = "error: react actions are not implemented by any v1 service adapter"
		return nil, out
	}
	out.Outcome = "error: unknown action type " + a.Config.Type
	return nil, out
}
