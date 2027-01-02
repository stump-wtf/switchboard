package decision

// The systemone decision provider: POSTs the fixed question set about a todo's state and parses
// the typed answers tolerantly (answer/value and probability/confidence are both accepted, so a
// provider revision that renames a field does not strand the pipeline).
//
// The request shape is the endpoint's own:
//
//	{"state": "<title+body>",
//	 "questions": [
//	   {"id":"kind","kind":"choice","options":["bug","feature","toil","story"]},
//	   {"id":"size","kind":"score","options":["S","M","L","XL"]},
//	   {"id":"risk","kind":"score","options":["low","med","high"]},
//	   {"id":"safe","kind":"bool","options":[]}
//	 ]}
//
// "safe" carries no options (the endpoint answers true/false); its kind is "bool" because the
// question is a yes/no the pipeline gates on, unlike the scored three.
//
// The endpoint is operator-configured environment (SWITCHBOARD_DECISION_ENDPOINT), like the
// metrics token: it is not a tenant-supplied URL, so it does not pass the notify-hook SSRF guard —
// the operator already chose what switchboard may dial.
//
// Governing: the A2A precedent's seam (one provider behind one interface); ADR-0025 (the state is
// producer-supplied text: it classifies, it never authorizes anything).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// DefaultSystemOneEndpoint is systemone's address when SWITCHBOARD_DECISION_ENDPOINT is unset.
const DefaultSystemOneEndpoint = "http://ai05.stump.rocks:8002/v1/systemone"

// systemOneQuestions is the fixed question set every Decide call carries.
// systemOneQuestions is the fixed question set every Decide call carries. The answer vocabulary
// is the org's own label taxonomy, read off the forges it labels: the kind answers ARE the
// unprefixed kind labels (bug, feature, toil, story — no kind/ prefix exists to match), risk
// spells its middle band "med" (risk/med), and "docs" is a flag rather than a kind, so it is not
// a kind answer at all. A decision that answers outside the vocabulary is a skip, never a guess.
var systemOneQuestions = []questionOut{
	{ID: QuestionKind, Kind: "choice", Options: []string{"bug", "feature", "toil", "story"}},
	{ID: QuestionSize, Kind: "score", Options: []string{"S", "M", "L", "XL"}},
	{ID: QuestionRisk, Kind: "score", Options: []string{"low", "med", "high"}},
	{ID: QuestionSafe, Kind: "bool"},
}

type questionOut struct {
	ID      string   `json:"id"`
	Kind    string   `json:"kind"`
	Options []string `json:"options,omitempty"`
}

type requestOut struct {
	State     string        `json:"state"`
	Questions []questionOut `json:"questions"`
}

// answerIn tolerates the endpoint's field aliases: the answer's value is "answer" or "value", its
// probability is "probability" or "confidence", and the value itself may arrive as a JSON string
// or bool (safe) or null.
type answerIn struct {
	ID          string      `json:"id"`
	Answer      flexibleVal `json:"answer"`
	Value       flexibleVal `json:"value"`
	Probability *float64    `json:"probability"`
	Confidence  *float64    `json:"confidence"`
}

type responseIn struct {
	Answers []answerIn `json:"answers"`
}

// flexibleVal accepts a JSON string, bool or null and normalizes to its lowercased string form
// ("" for null and for absence).
type flexibleVal struct {
	set   bool
	value string
}

func (v *flexibleVal) UnmarshalJSON(b []byte) error {
	v.set = false
	v.value = ""
	if string(b) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		v.set, v.value = true, s
		return nil
	}
	var bl bool
	if err := json.Unmarshal(b, &bl); err == nil {
		v.set = true
		v.value = fmt.Sprintf("%t", bl)
		return nil
	}
	return fmt.Errorf("decision/systemone: answer value must be a string or bool, got %s", string(b))
}

// SystemOne is the systemone decision provider.
type SystemOne struct {
	endpoint string
	client   *http.Client
}

// newSystemOne builds the provider, validating the endpoint URL (an http/https URL without
// credentials or a fragment).
func newSystemOne(endpoint string, hc *http.Client) (*SystemOne, error) {
	if strings.TrimSpace(endpoint) == "" {
		return nil, errors.New("decision/systemone: endpoint is empty")
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, fmt.Errorf("decision/systemone: endpoint %q is not an http(s) URL without credentials", endpoint)
	}
	if hc == nil {
		hc = &http.Client{Timeout: DefaultDecideTimeout}
	}
	return &SystemOne{endpoint: endpoint, client: hc}, nil
}

// Name implements Provider.
func (s *SystemOne) Name() string { return ProviderSystemOne }

// Decide implements Provider: one POST of the fixed question set, one typed parse.
func (s *SystemOne) Decide(ctx context.Context, in Input) (Result, error) {
	body, err := json.Marshal(requestOut{State: in.State, Questions: systemOneQuestions})
	if err != nil {
		return Result{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(body))
	if err != nil {
		return Result{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("decision/systemone: call: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return Result{}, fmt.Errorf("decision/systemone: endpoint answered %s", resp.Status)
	}
	var inResp responseIn
	dec := json.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	if err := dec.Decode(&inResp); err != nil {
		return Result{}, fmt.Errorf("decision/systemone: response: %w", err)
	}
	return parseAnswers(inResp.Answers)
}

// parseAnswers turns the tolerant wire form into typed answers. The answer/value and
// probability/confidence aliases are resolved here: answer wins over value, probability over
// confidence, and a question answered twice keeps its first answer.
func parseAnswers(raw []answerIn) (Result, error) {
	if len(raw) == 0 {
		return Result{}, errors.New("decision/systemone: response carries no answers")
	}
	out := Result{Answers: make([]Answer, 0, len(raw))}
	seen := map[string]bool{}
	for _, a := range raw {
		if strings.TrimSpace(a.ID) == "" || seen[a.ID] {
			continue
		}
		seen[a.ID] = true
		value := a.Answer
		if !value.set {
			value = a.Value
		}
		prob := 0.0
		switch {
		case a.Probability != nil:
			prob = *a.Probability
		case a.Confidence != nil:
			prob = *a.Confidence
		}
		out.Answers = append(out.Answers, Answer{ID: a.ID, Value: value.value, Probability: prob})
	}
	if len(out.Answers) == 0 {
		return Result{}, errors.New("decision/systemone: response answers name no question")
	}
	return out, nil
}

// errUnknownProvider is the sentinel behind a configuration name no provider matches.
type unknownProviderError struct{ name string }

func (e *unknownProviderError) Error() string {
	return fmt.Sprintf("decision: unknown provider %q (known: %s)", e.name, ProviderSystemOne)
}

func errUnknownProvider(name string) error { return &unknownProviderError{name: name} }

// UnknownProvider reports whether err is an unknown-provider configuration error.
func UnknownProvider(err error) bool {
	var e *unknownProviderError
	return errors.As(err, &e)
}
