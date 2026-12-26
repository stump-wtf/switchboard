// Governing: ADR-0059 (external A2A agents register by agent card), SPEC-0039 REQ "Card Cache and
// Refresh"
//
// A peer's A2A Agent Card is cached verbatim in `agents.runtime_meta` (the store owns the cache
// envelope: the card, its source URL and its fetch time) and projected HERE, at use time. Nothing
// about the card is normalized into columns: the card shape drifts between A2A versions, so storing
// it whole means an upstream schema change is a re-fetch rather than a migration, and a projection
// fix never loses data that was fetched.
//
// The projection is a pure read of the cached document: it never rewrites the peer's published
// card, and unknown members — on the card, a skill, or a security scheme — stay untouched in the
// cached raw bytes. Only the fields switchboard actually reads are surfaced: name, description,
// skills, capabilities, the work-intake URL, the wire version the peer speaks, and the declared
// security schemes.
//
// @joestump 12/21/2026 - Projects the wire version, work URL and tenant from a 1.0-era card's
//
//	supportedInterfaces (#679), whose first entry is preferred when the card names no top-level url.
package a2a

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
)

// ErrInvalidCard is returned when a cached document cannot be projected because it is not a card
// in the A2A Agent Card shape: the document must be a JSON object carrying the two REQUIRED
// members, a non-empty `name` and `url` (SPEC-0039 REQ "Peer Registration"). It is a sentinel so a
// caller can tell a malformed cached card apart from a store or transport failure.
var ErrInvalidCard = errors.New("a2a: invalid agent card")

// PeerSkill is one entry of a card's `skills` array, projected for use: the stable id, the human
// name, the description, and the tags. Any other member the peer published on a skill stays in the
// cached raw document; it is simply not read here.
type PeerSkill struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Tags        []string `json:"tags,omitempty"`
}

// PeerCapabilities is the card's `capabilities` object, projected for use: the A2A capability
// flags switchboard reads when deciding how a relay may talk to the peer (SPEC-0040). Absent
// members project as false rather than as an error — a minimal card is still a valid card.
type PeerCapabilities struct {
	Streaming              bool `json:"streaming"`
	PushNotifications      bool `json:"pushNotifications"`
	StateTransitionHistory bool `json:"stateTransitionHistory"`
}

// PeerCard is the use-time projection of a cached Agent Card: the fields switchboard reads when it
// lists a peer, routes to it, or dials it. URL is the card's work intake — for a peer that IS the
// work intake (ADR-0059, "Card URL is the work endpoint"), distinct from the source URL the card
// document was fetched from, which the cache records alongside the card.
//
// URL and ProtocolVersion come from whichever place the card's own era puts them (#679): a
// v0.3-era card carries a top-level `url` and `protocolVersion`; a 1.0-era card carries both per
// interface in `supportedInterfaces`, whose first entry is the preferred one. Tenant is the first
// interface's routing tenant, empty when the card names none.
type PeerCard struct {
	Name            string
	Description     string
	URL             string
	ProtocolVersion string
	Tenant          string
	Skills          []PeerSkill
	Capabilities    PeerCapabilities
	SecuritySchemes map[string]json.RawMessage
}

// PeerInterface is one entry of a 1.0-era card's `supportedInterfaces`: a URL, the protocol
// binding it serves (`JSONRPC`, `GRPC`, `HTTP+JSON`), an optional routing tenant, and the A2A
// version that interface exposes. kagent's cards carry the work URL and the wire version HERE,
// with no top-level `url` at all (#679).
type PeerInterface struct {
	URL             string `json:"url"`
	ProtocolBinding string `json:"protocolBinding"`
	Tenant          string `json:"tenant"`
	ProtocolVersion string `json:"protocolVersion"`
}

// cardDocument is the decode target for ProjectPeerCard: the subset of the A2A Agent Card the
// projection reads. Unknown members are ignored on decode and remain in the cached raw document,
// which this projection never rewrites. SecuritySchemes values are kept as raw JSON because the
// scheme shapes (http bearer, apiKey header, openIdConnect, mutualTLS, ...) are the peer's own and
// are applied verbatim by the auth descriptor story, not normalized here.
type cardDocument struct {
	Name                string                     `json:"name"`
	Description         string                     `json:"description"`
	URL                 string                     `json:"url"`
	ProtocolVersion     string                     `json:"protocolVersion"`
	SupportedInterfaces []PeerInterface            `json:"supportedInterfaces"`
	Skills              []PeerSkill                `json:"skills"`
	Capabilities        PeerCapabilities           `json:"capabilities"`
	SecuritySchemes     map[string]json.RawMessage `json:"securitySchemes"`
}

// ProjectPeerCard projects a cached A2A Agent Card document into the fields switchboard uses at
// use time. It is a pure, non-mutating read of raw: the peer's published document is never
// rewritten, and unknown members are dropped only from the projection, never from the cache.
//
// A document that is not a JSON object, or that is missing either REQUIRED member (`name` or
// `url`), is ErrInvalidCard naming the rejected condition. Everything else — description, skills,
// capabilities, securitySchemes — is optional and projects to its zero value when absent, so a
// card both minimal and maximal projects without error. Governing: SPEC-0039 REQ "Card Cache and
// Refresh", REQ "Peer Registration".
func ProjectPeerCard(raw json.RawMessage) (PeerCard, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return PeerCard{}, fmt.Errorf("%w: empty document", ErrInvalidCard)
	}
	if trimmed[0] != '{' {
		return PeerCard{}, fmt.Errorf("%w: document is not a JSON object", ErrInvalidCard)
	}
	var doc cardDocument
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return PeerCard{}, fmt.Errorf("%w: %v", ErrInvalidCard, err)
	}
	if doc.Name == "" {
		return PeerCard{}, fmt.Errorf("%w: missing required name", ErrInvalidCard)
	}
	// The work URL and the wire version, from whichever place the card's era puts them: top-level
	// members on a v0.3-era card, the first (preferred) supported interface on a 1.0-era one. One
	// rule here and the same one in the relay's store read (store.RelayPeer), so the projection and
	// the dial never disagree about which URL a peer is spoken to at.
	workURL, version, tenant := doc.URL, doc.ProtocolVersion, ""
	if len(doc.SupportedInterfaces) > 0 {
		if workURL == "" {
			workURL = doc.SupportedInterfaces[0].URL
		}
		if version == "" {
			version = doc.SupportedInterfaces[0].ProtocolVersion
		}
		tenant = doc.SupportedInterfaces[0].Tenant
	}
	if workURL == "" {
		return PeerCard{}, fmt.Errorf("%w: missing required url", ErrInvalidCard)
	}
	return PeerCard{
		Name:            doc.Name,
		Description:     doc.Description,
		URL:             workURL,
		ProtocolVersion: version,
		Tenant:          tenant,
		Skills:          doc.Skills,
		Capabilities:    doc.Capabilities,
		SecuritySchemes: doc.SecuritySchemes,
	}, nil
}
