package presence

import (
	"testing"
	"time"
)

// TestIsInAgreesWithEffectiveAcrossTheOverrideBoundary: a shift boundary ends an override, so
// after that boundary Effective answers from the shift. IsIn must flip with it, or an endpoint
// clocked in for the morning is held as in all afternoon (SPEC-0022 REQ-5 "Held Doorbells").
func TestIsInAgreesWithEffectiveAcrossTheOverrideBoundary(t *testing.T) {
	weekday := "TZ=America/Los_Angeles Mon-Fri 09:00-13:00"
	cases := []struct {
		name string
		in   Inputs
		at   time.Time
	}{
		{"an in override set in the shift, after the shift ends", Inputs{Shift: shiftPtr(t, weekday), Override: In, OverrideSetAt: mon10}, mon13.Add(time.Hour)},
		{"an out override set in the shift, after the shift ends", Inputs{Shift: shiftPtr(t, weekday), Override: Out, OverrideSetAt: mon10}, mon13.Add(time.Hour)},
		{"an out override set outside the shift, after the shift starts", Inputs{Shift: shiftPtr(t, weekday), Override: Out, OverrideSetAt: mon20}, tue9.Add(time.Hour)},
		{"an in override set outside the shift, after the shift starts", Inputs{Shift: shiftPtr(t, weekday), Override: In, OverrideSetAt: mon20}, tue9.Add(time.Hour)},
	}
	for _, tc := range cases {
		p, _, _ := Effective(tc.in, tc.at)
		if got := IsIn(tc.in, tc.at); got != (p == In) {
			t.Errorf("%s at %s: IsIn = %v, Effective says %q", tc.name, tc.at, got, p)
		}
	}
}
