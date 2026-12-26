package persona

// Capabilities is the A2A Agent Card `capabilities` object: the transport features a persona's card
// advertises to peers. It is the single source of truth shared by the well-known Agent Card route
// (internal/web/agentcard.go) and the A2A push-config capability gate (internal/a2a), so a published
// card and the gate that consults it can never disagree — the gate reads exactly the flag the card
// advertises, by construction. Governing: SPEC-0009 REQ "Agent Card Mapping", SPEC-0019 REQ
// "Capability Gate".
type Capabilities struct {
	// Streaming reports whether the persona's card advertises SSE task streaming.
	Streaming bool `json:"streaming"`
	// PushNotifications reports whether the persona's card advertises authenticated webhook push
	// (SPEC-0019's PushNotificationConfig mechanism). It flips to true only once the delivery
	// worker is operational for the persona — never before the delivery path exists.
	PushNotifications bool `json:"pushNotifications"`
	// StateTransitionHistory reports whether the card advertises state-transition history.
	StateTransitionHistory bool `json:"stateTransitionHistory"`
}

// DeriveCapabilities computes the capabilities a persona's Agent Card advertises from the verbs it
// vends. The derivation mirrors DeriveSkills: the card advertises exactly what the persona can do,
// so advertised capability can never exceed vended capability.
//
// Today the set is verb-independent and discovery-only — the same all-false projection the card has
// always carried, now expressed once in code instead of hardcoded at each projection site: no
// streaming (the SSE surface is a later story), no state-transition history, and no push
// notifications, because SPEC-0019's delivery worker is not operational yet. The push flag flips to
// true when the delivery story lands and its worker is wired; until then every persona advertises
// false, and the A2A push-config CRUD gate answers every call with PushNotificationNotSupported
// (SPEC-0019 REQ "Capability Gate": the flag MUST NOT be advertised before the delivery path
// exists). verbSubset is accepted so a future derivation can key capabilities off the vended verbs
// the way DeriveSkills does, without touching the call sites.
//
// Governing: ADR-0021 (the capability flags flip to true as the task RPC surface gains real
// backing), SPEC-0009 REQ "Agent Card Mapping", SPEC-0019 REQ "Capability Gate".
func DeriveCapabilities(verbSubset []string) Capabilities {
	_ = verbSubset
	return Capabilities{
		Streaming:              false,
		PushNotifications:      false,
		StateTransitionHistory: false,
	}
}
