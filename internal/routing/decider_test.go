package routing

// The decider action: a rule can deliver a matching event to a NAMED DECIDER beside a queue, the
// decider subsystem's routing target (internal/decision). This pins the action's validation and
// its decision — one todo, minted on the decider's reserved queue, granted only against the names
// the instance actually configured — mirroring how the queue action behaves for queues.
//
// Governing: ADR-0024 (routing), ADR-0060's one-seam precedent (deciders are routable targets).

import (
	"testing"
)

func deciderGrant() Grant {
	return Grant{TargetQueue: "forge", Queues: []string{"forge"}, Endpoints: []string{owner},
		Deciders: []string{"argus"}}
}

func TestValidateDeciderAction(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
		code string
	}{
		{"decider granted", Config{Rules: []Rule{rule("d", `true`, Action{Decider: "argus"})}}, ""},
		{"decider not configured", Config{Rules: []Rule{rule("d", `true`, Action{Decider: "beta"})}}, CodeNotGranted},
		{"no deciders on instance", Config{Rules: []Rule{rule("d", `true`, Action{Decider: "argus"})}}, CodeNotGranted},
		{"decider and queue", Config{Rules: []Rule{rule("d", `true`, Action{Decider: "argus", Queue: "forge"})}}, CodeInvalidRule},
		{"decider and drop", Config{Rules: []Rule{rule("d", `true`, Action{Decider: "argus", Drop: true})}}, CodeInvalidRule},
		{"endpoints on decider", Config{Rules: []Rule{rule("d", `true`, Action{Decider: "argus", Endpoints: []string{owner}})}}, CodeInvalidRule},
		{"once on decider", Config{Rules: []Rule{rule("d", `true`, Action{Decider: "argus", Once: true})}}, CodeInvalidRule},
		{"reserved decider queue as a queue", Config{Rules: []Rule{rule("d", `true`, Action{Queue: DeciderQueue("argus")})}}, CodeInvalidRule},
		{"default decider not granted", Config{Default: &Action{Decider: "beta"}}, CodeNotGranted},
	} {
		g := deciderGrant()
		if tc.name == "no deciders on instance" {
			g.Deciders = nil
		}
		err := Validate(tc.cfg, g)
		if tc.code == "" {
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			continue
		}
		ve, ok := err.(*ValidationError)
		if !ok {
			t.Fatalf("%s: got %v, want a validation error %s", tc.name, err, tc.code)
		}
		if ve.Code != tc.code {
			t.Fatalf("%s: code %s (%s), want %s", tc.name, ve.Code, ve.Msg, tc.code)
		}
	}
}

// TestApplyDecider pins the decision a decider action resolves to: the decider's reserved queue,
// the decider named on the decision, every target (the receiver narrows a decider route to the
// owner endpoint itself), and no-grant falling back — an unconfigured decider never mints work.
func TestApplyDecider(t *testing.T) {
	d, ok := apply(Action{Decider: "argus"}, deciderGrant())
	if !ok {
		t.Fatal("granted decider action did not apply")
	}
	if d.Queue != DeciderQueue("argus") || d.Decider != "argus" {
		t.Fatalf("decision: queue %q decider %q", d.Queue, d.Decider)
	}
	// No endpoints on the decision: the receiver places a decider route on the webhook's owner
	// endpoint itself (admit.go), so a fan-out never runs the same decision N times.
	if len(d.Endpoints) != 0 {
		t.Fatalf("endpoints: %v", d.Endpoints)
	}
	if d.Drop || d.Quarantine {
		t.Fatalf("decider route is not a terminal: %+v", d)
	}

	// A decider the instance no longer configures is not granted, so the rule falls to the
	// default rather than minting work no runner consumes.
	if _, ok := apply(Action{Decider: "gone"}, deciderGrant()); ok {
		t.Fatal("unconfigured decider applied")
	}
}

// TestDecideRoutesToDecider pins the whole path: a matching rule with a decider action decides a
// decider route, and its trace carries the action (so the event and the todo both explain why).
func TestDecideRoutesToDecider(t *testing.T) {
	cfg := Config{Rules: []Rule{{ID: "r1", Expr: `.kind == "issues"`, Action: Action{Decider: "argus"}}}}
	idx := 0
	m := MatchResult{RuleIndex: &idx}
	d := Decide(cfg, deciderGrant(), m)
	if d.Decider != "argus" || d.Queue != DeciderQueue("argus") {
		t.Fatalf("decision: %+v", d)
	}
	if d.Trace.Action.Decider != "argus" || d.Trace.Stage != StageRule {
		t.Fatalf("trace: %+v", d.Trace)
	}
	if d.Disposition() != DispositionRouted {
		t.Fatalf("disposition: %s", d.Disposition())
	}
}
