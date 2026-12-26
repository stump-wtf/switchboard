package presence

import "time"

// NextChange returns when the endpoint's effective presence next actually differs from what it is
// at now, or nil when the stored state never changes it.
//
// Effective's Until is the end of whichever rule is deciding — an override's boundary — even when
// the rule that takes over at that instant answers the same way: an out override ending at a
// shift's 13:00 end is still out until the shift's next 09:00 start. That is the right anchor for
// "is this override live", and the wrong thing to tell an agent asking how long it stays out. So
// NextChange walks past every instant at which the answer stays the same.
//
// Governing: SPEC-0022 REQ "Presence Verbs" (`until` is "when effective presence next changes").
func NextChange(in Inputs, now time.Time) *time.Time {
	current, _, until := Effective(in, now)
	for until != nil {
		// What decides once no override does: the shift, or the default.
		after := in
		after.Override, after.OverrideUntil, after.OverrideSetAt, after.OverrideBy = "", nil, time.Time{}, ""
		next, _, nextUntil := Effective(after, *until)
		if next != current || nextUntil == nil {
			if next == current {
				return nil
			}
			return until
		}
		until = nextUntil
	}
	return nil
}
