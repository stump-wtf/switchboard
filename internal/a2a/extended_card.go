// Governing: ADR-0021 (A2A task-delegation transport), SPEC-0018 REQ "GetExtendedAgentCard",
// REQ "Agent Card Advertises Streaming"; SPEC-0009 REQ "Agent Card Mapping" (the public card this
// variant enriches).
//
// The authenticated half of Agent Card discovery. The public well-known card
// (internal/web/agentcard.go) is what an unauthenticated peer reads before any friendship exists;
// agent/getExtendedCard is what a credential holder reads once it holds the grant, and it carries
// everything the public card does plus the endpoint-specific facts a holder needs to actually work
// the surface: where to talk (the A2A JSON-RPC URL), what the grant carries (queues and verbs),
// the webhook ceiling, and the default lease. An unauthenticated caller never reaches this handler
// — the surface's bearer auth rejects it with 401 before dispatch — so the extended fields are
// credential-gated by construction, exactly as SPEC-0018 requires.
package a2a

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/stump-wtf/switchboard/internal/persona"
	"github.com/stump-wtf/switchboard/internal/store"
)

// MethodGetExtendedCard is the authenticated, richer Agent Card variant.
const MethodGetExtendedCard = "agent/getExtendedCard"

// The card stamps mirror the well-known card's (internal/web/agentcard.go): the same protocol
// version and publisher version, so a peer holding both cards reads one identity.
const (
	extendedCardProtocolVersion = "0.3.0"
	extendedCardVersion         = "1.0.0"
)

// ExtendedCardStore is the slice of the store the extended-card handler needs beyond the endpoint
// resolution the auth middleware already does: the persona the endpoint is scoped to. *store.Store
// satisfies it.
type ExtendedCardStore interface {
	GetPersona(ctx context.Context, id, ownerHumanID string) (store.Persona, error)
}

// extendedCard is the wire shape: the public card's projection first (the same field names, so a
// peer can render one template over both), then the endpoint-specific richness a credential holder
// needs. No secret or credential is projected — the bearer the caller already holds is not echoed.
type extendedCard struct {
	ProtocolVersion   string           `json:"protocolVersion"`
	Name              string           `json:"name"`
	Description       string           `json:"description"`
	URL               string           `json:"url"`
	Provider          cardProvider     `json:"provider"`
	Version           string           `json:"version"`
	Capabilities      cardCapabilities `json:"capabilities"`
	DefaultInputModes []string         `json:"defaultInputModes"`
	DefaultOutputMode []string         `json:"defaultOutputModes"`
	Skills            []cardSkill      `json:"skills"`
	// Endpoint is the A2A JSON-RPC surface this credential talks to — the URL a holder POSTs
	// message/send, tasks/get, the streaming methods and the push-config CRUD to.
	Endpoint cardEndpoint `json:"endpoint"`
	// Queues and Verbs are the grant the credential carries: the queues a todo may be created
	// in, and the verbs the endpoint vends.
	Queues []string `json:"queues"`
	Verbs  []string `json:"verbs"`
	// The webhook ceiling and the default lease, as vended: the bounds the endpoint's webhook
	// self-management operates within and the lease a claim gets when no lease is named.
	WebhookMax             int      `json:"webhookMax"`
	WebhookSourceTypes     []string `json:"webhookSourceTypes"`
	WebhookQueues          []string `json:"webhookQueues"`
	DefaultLeaseTTLSeconds *int     `json:"defaultLeaseTTLSeconds,omitempty"`
}

type cardProvider struct {
	Organization string `json:"organization"`
	URL          string `json:"url"`
}

// cardCapabilities is the A2A capabilities object as the extended card projects it. Streaming is
// real and advertised: the surface serves the SSE streaming methods, so any endpoint holder can
// call them (SPEC-0018 REQ "Agent Card Advertises Streaming"). Push notifications stay governed by
// SPEC-0019 — the flag flips only once the push delivery worker is operational. State-transition
// history is not yet advertised.
type cardCapabilities struct {
	Streaming              bool `json:"streaming"`
	PushNotifications      bool `json:"pushNotifications"`
	StateTransitionHistory bool `json:"stateTransitionHistory"`
}

type cardSkill struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Tags        []string `json:"tags"`
}

type cardEndpoint struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	URL  string `json:"url"`
}

// NewGetExtendedCardHandler builds the agent/getExtendedCard handler. It resolves the persona the
// endpoint is scoped to and projects the enriched card; baseURL is the switchboard base URL the
// card's URLs are built from.
//
// Persona resolution mirrors the push-config gate's decision: a persona-scoped endpoint (PersonaID
// set) resolves its persona through the owning human with the owner-scoped GetPersona; an
// agent-level endpoint (PersonaID empty) has no persona card to read, so the projection falls back
// to the endpoint's own vended verbs — the closest thing to a card it has. A persona row that no
// longer resolves (deleted after the endpoint was vended) falls back the same way rather than
// failing the call: the endpoint still authenticates, and its scope is still enforced.
func NewGetExtendedCardHandler(st ExtendedCardStore, baseURL string) methodHandler {
	return func(_ http.ResponseWriter, r *http.Request, ep store.AuthEndpoint, req rpcRequest) (any, error) {
		// Params carry nothing required today; when present they must still be a JSON object, the
		// shape every other method on this surface decodes them under.
		if len(req.Params) > 0 {
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(req.Params, &obj); err != nil {
				return nil, &RPCError{Code: CodeInvalidParams, Message: "params must be a JSON object"}
			}
		}

		var pers *store.Persona
		if ep.PersonaID != "" {
			p, err := st.GetPersona(r.Context(), ep.PersonaID, ep.OwnerHumanID)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, fmt.Errorf("%s: resolve persona: %w", MethodGetExtendedCard, err)
			}
			if err == nil {
				pers = &p
			}
		}

		base := strings.TrimSuffix(baseURL, "/")
		verbs := ep.ScopeVerbs
		name := ep.AgentName
		description := ""
		url := base + "/a2a/" + ep.Slug + "/"
		if pers != nil {
			name = pers.Name
			description = pers.Description
			if description == "" {
				description = summarizeCardPrompt(pers.SystemPrompt)
			}
			url = base + "/a/" + pers.ID + "/"
			verbs = pers.VerbSubset
		}

		skills := persona.DeriveSkills(verbs)
		out := make([]cardSkill, 0, len(skills))
		for _, s := range skills {
			out = append(out, cardSkill{ID: s.ID, Name: s.Name, Description: s.Description, Tags: s.Tags})
		}

		return extendedCard{
			ProtocolVersion: extendedCardProtocolVersion,
			Name:            name,
			Description:     description,
			URL:             url,
			Provider:        cardProvider{Organization: ep.AgentName, URL: base},
			Version:         extendedCardVersion,
			Capabilities: cardCapabilities{
				Streaming:              true,
				PushNotifications:      false,
				StateTransitionHistory: false,
			},
			DefaultInputModes: []string{"application/json"},
			DefaultOutputMode: []string{"application/json"},
			Skills:            out,
			Endpoint: cardEndpoint{
				ID:   ep.ID,
				Slug: ep.Slug,
				URL:  base + "/a2a/" + ep.Slug + "/",
			},
			Queues:                 ep.ScopeQueues,
			Verbs:                  ep.ScopeVerbs,
			WebhookMax:             ep.WebhookMax,
			WebhookSourceTypes:     ep.WebhookSourceTypes,
			WebhookQueues:          ep.WebhookQueues,
			DefaultLeaseTTLSeconds: ep.DefaultLeaseTTLSeconds,
		}, nil
	}
}

// summarizeCardPrompt derives the card's bounded single-line description from a persona's
// human-authored system prompt when no explicit description is set — the same projection the
// well-known card applies (internal/web/agentcard.go summarizeSystemPrompt): the first non-empty
// line, bounded so the card never dumps an arbitrarily long prompt.
func summarizeCardPrompt(prompt string) string {
	const maxLen = 200
	line := prompt
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	line = strings.TrimSpace(line)
	if len(line) > maxLen {
		cut := maxLen
		for cut > 0 && !isCardUTF8Start(line[cut]) {
			cut--
		}
		line = strings.TrimSpace(line[:cut]) + "…"
	}
	return line
}

// isCardUTF8Start reports whether b is a UTF-8 sequence start byte (not a continuation byte
// 10xxxxxx).
func isCardUTF8Start(b byte) bool { return b&0xC0 != 0x80 }
