package decision

// Validation of the decider list itself: the startup refusals behind SWITCHBOARD_DECIDERS, plus
// the non-JSON-representable ones (NaN and Inf thresholds), pinned against Go-built configs.

import (
	"math"
	"strings"
	"testing"
)

func envWith(vars map[string]string) func(string) string {
	return func(k string) string { return vars[k] }
}

// TestValidateDecidersThresholdFinite pins that a probability floor must be a finite number:
// JSON cannot carry NaN or Inf, but a Go-built config can, and a NaN floor compares false against
// everything — exactly the silent failure validation exists to prevent.
func TestValidateDecidersThresholdFinite(t *testing.T) {
	base := func(threshold float64) DeciderConfig {
		return DeciderConfig{Name: "a", Threshold: threshold,
			Actions:     []DeciderActionConfig{{Type: ActionTypeNeedsHuman, Service: AdapterGitea}},
			Credentials: map[string]string{AdapterGitea: "env:T"}}
	}
	env := envWith(map[string]string{"T": "x"})
	for name, v := range map[string]float64{"NaN": math.NaN(), "+Inf": math.Inf(1), "-Inf": math.Inf(-1)} {
		if err := ValidateDeciders([]DeciderConfig{base(v)}, env); err == nil || !strings.Contains(err.Error(), "finite") {
			t.Fatalf("%s threshold: got %v, want a refusal naming finiteness", name, err)
		}
	}
	if err := ValidateDeciders([]DeciderConfig{base(0.8)}, env); err != nil {
		t.Fatalf("finite threshold refused: %v", err)
	}
}

// TestValidateDecidersActionCredentials pins fail-closed credentials: every action's service must
// be credentialed, the read-only webhook reference is refused, and an unknown or unset env:
// reference is refused — each naming the decider and the service.
func TestValidateDecidersActionCredentials(t *testing.T) {
	env := envWith(map[string]string{"T": "x"})
	base := func(creds map[string]string) DeciderConfig {
		return DeciderConfig{Name: "a",
			Actions:     []DeciderActionConfig{{Type: ActionTypeNeedsHuman, Service: AdapterGitea}},
			Credentials: creds}
	}
	if err := ValidateDeciders([]DeciderConfig{base(map[string]string{"github": "env:T"})}, env); err == nil ||
		!strings.Contains(err.Error(), "no entry in this decider's credentials map") {
		t.Fatalf("missing service credential: %v", err)
	}
	if err := ValidateDeciders([]DeciderConfig{base(map[string]string{AdapterGitea: "webhook"})}, env); err == nil ||
		!strings.Contains(err.Error(), "read-only provider credential") {
		t.Fatalf("read credential accepted: %v", err)
	}
	if err := ValidateDeciders([]DeciderConfig{base(map[string]string{AdapterGitea: "env:UNSET"})}, env); err == nil ||
		!strings.Contains(err.Error(), "unset or empty") {
		t.Fatalf("unset env accepted: %v", err)
	}
	// A service with no v1 adapter (a future jira) is fine at config time as long as its
	// credential is present: it skips with a reason at execution, never fails the delivery.
	jira := DeciderConfig{Name: "a",
		Actions:     []DeciderActionConfig{{Type: ActionTypeNeedsHuman, Service: "jira"}},
		Credentials: map[string]string{"jira": "env:T"}}
	if err := ValidateDeciders([]DeciderConfig{jira}, env); err != nil {
		t.Fatalf("future service refused: %v", err)
	}
}

// TestValidateDecidersMinProbabilityScope pins where a floor may be set: on a label action (its
// own floor), never on needs_human, close or reopen — those act on their guard alone, so a floor
// there would validate and then do nothing. A NaN floor is refused for the reason a NaN threshold
// is: it compares false against everything, so it would let every answer through.
func TestValidateDecidersMinProbabilityScope(t *testing.T) {
	env := envWith(map[string]string{"T": "x"})
	decider := func(actions ...DeciderActionConfig) []DeciderConfig {
		return []DeciderConfig{{Name: "a", Actions: actions,
			Credentials: map[string]string{AdapterGitea: "env:T"}}}
	}
	for _, typ := range []string{ActionTypeNeedsHuman, ActionTypeClose, ActionTypeReopen} {
		if err := ValidateDeciders(decider(DeciderActionConfig{Type: typ, Service: AdapterGitea, When: "safe=false"}), env); err != nil {
			t.Fatalf("%s with no floor refused: %v", typ, err)
		}
		err := ValidateDeciders(decider(DeciderActionConfig{Type: typ, Service: AdapterGitea, When: "safe=false", MinProbability: 0.9}), env)
		if err == nil || !strings.Contains(err.Error(), "acts on its guard alone") {
			t.Fatalf("%s with a floor: got %v, want a refusal naming the guard", typ, err)
		}
	}
	label := DeciderActionConfig{Type: ActionTypeLabel, Service: AdapterGitea, LabelsFrom: QuestionKind, MinProbability: 0.9}
	if err := ValidateDeciders(decider(label), env); err != nil {
		t.Fatalf("label floor refused: %v", err)
	}
	label.MinProbability = math.NaN()
	if err := ValidateDeciders(decider(label), env); err == nil || !strings.Contains(err.Error(), "finite") {
		t.Fatalf("NaN floor: got %v, want a refusal naming finiteness", err)
	}
}
