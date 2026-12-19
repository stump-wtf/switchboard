package presence

import (
	// Embed the IANA zone database so ParseShift's zone validation does not
	// depend on the host's zone files: a minimal container without
	// /usr/share/zoneinfo validates a shift exactly as a laptop does.
	//
	// Governing: SPEC-0022 REQ "Shift Schedule" (the zone database is embedded).
	_ "time/tzdata"
)
