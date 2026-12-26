package a2a

// Tests for the use-time projection of a cached peer Agent Card (SPEC-0039 REQ "Card Cache and
// Refresh"). Pure unit tests: no database, no network — the projection is a read of the cached raw
// document.

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// peerCardFixture is a card with every field the projection reads PLUS members switchboard does not
// know about (at the top level, on a skill, and inside a security scheme), so the tests can prove
// the projection reads what it needs and leaves the rest of the document alone.
const peerCardFixture = `{
  "protocolVersion": "0.3.0",
  "name": "kagent-gateway",
  "description": "Cluster operations agent",
  "url": "https://kagent.example/a2a",
  "version": "2.1.0",
  "provider": {"organization": "homelab", "url": "https://kagent.example"},
  "capabilities": {
    "streaming": true,
    "pushNotifications": false,
    "stateTransitionHistory": true,
    "x-vendor-extension": {"mode": "beta"}
  },
  "defaultInputModes": ["application/json"],
  "skills": [
    {
      "id": "deploy",
      "name": "Deploy",
      "description": "Roll out a workload",
      "tags": ["ops", "deploy"],
      "inputModes": ["application/json"],
      "x-skill-source": "cluster-1"
    },
    {"id": "inspect", "name": "Inspect", "tags": ["ops"]}
  ],
  "securitySchemes": {
    "bearer": {"type": "http", "scheme": "bearer", "bearerFormat": "JWT", "x-note": "keep me"},
    "api-key": {"type": "apiKey", "in": "header", "name": "X-API-Key"}
  },
  "security": [{"bearer": []}],
  "x-card-extra": [1, 2, 3]
}`

// A stored card projects its url, name, description, skills, capabilities and security schemes —
// the fields switchboard reads at use time — and projecting it never rewrites the cached document,
// unknown extra fields included.
// Governing: SPEC-0039 REQ "Card Cache and Refresh"; issue #642 acceptance criterion 2.
func TestProjectPeerCardReadsTheFieldsSwitchboardUses(t *testing.T) {
	raw := json.RawMessage(peerCardFixture)
	before := bytes.Clone(raw)

	card, err := ProjectPeerCard(raw)
	if err != nil {
		t.Fatalf("project valid card: %v", err)
	}
	if card.Name != "kagent-gateway" {
		t.Fatalf("name = %q, want kagent-gateway", card.Name)
	}
	if card.Description != "Cluster operations agent" {
		t.Fatalf("description = %q", card.Description)
	}
	if card.URL != "https://kagent.example/a2a" {
		t.Fatalf("url = %q, want the card's work-intake url", card.URL)
	}
	if len(card.Skills) != 2 {
		t.Fatalf("skills = %d, want 2", len(card.Skills))
	}
	if card.Skills[0].ID != "deploy" || card.Skills[0].Name != "Deploy" ||
		card.Skills[0].Description != "Roll out a workload" ||
		len(card.Skills[0].Tags) != 2 || card.Skills[0].Tags[0] != "ops" {
		t.Fatalf("first skill projected wrong: %+v", card.Skills[0])
	}
	if !card.Capabilities.Streaming || card.Capabilities.PushNotifications || !card.Capabilities.StateTransitionHistory {
		t.Fatalf("capabilities projected wrong: %+v", card.Capabilities)
	}
	if len(card.SecuritySchemes) != 2 {
		t.Fatalf("securitySchemes = %d, want 2", len(card.SecuritySchemes))
	}
	var bearer map[string]any
	if err := json.Unmarshal(card.SecuritySchemes["bearer"], &bearer); err != nil {
		t.Fatalf("decode projected bearer scheme: %v", err)
	}
	if bearer["type"] != "http" || bearer["scheme"] != "bearer" {
		t.Fatalf("bearer scheme projected wrong: %v", bearer)
	}
	// The scheme is projected verbatim: a member switchboard never reads survives in the scheme's
	// raw JSON, because the scheme is the peer's own declaration.
	if bearer["x-note"] != "keep me" {
		t.Fatalf("unknown scheme member dropped from the projected scheme: %v", bearer)
	}

	// The projection is a pure read: the cached document is byte-for-byte what it was before.
	if !bytes.Equal(raw, before) {
		t.Fatalf("projection rewrote the cached card:\n got %s\nwant %s", raw, before)
	}
}

// A card with unknown extra fields is kept whole: every member switchboard has never heard of —
// top-level, on a skill, in capabilities, in a security scheme — is still present when the
// projected fields are compared against the source document. The projection only drops them from
// the view it returns, never from the document.
// Governing: SPEC-0039 REQ "Card Cache and Refresh"; issue #642 acceptance criterion 2.
func TestProjectPeerCardKeepsUnknownFieldsInTheDocument(t *testing.T) {
	raw := json.RawMessage(peerCardFixture)
	if _, err := ProjectPeerCard(raw); err != nil {
		t.Fatalf("project card with unknown fields: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode stored card: %v", err)
	}
	for _, member := range []string{"x-card-extra", "defaultInputModes", "provider", "protocolVersion"} {
		if _, ok := doc[member]; !ok {
			t.Fatalf("unknown or unprojected member %q was lost from the card", member)
		}
	}
	skills, _ := doc["skills"].([]any)
	if len(skills) != 2 {
		t.Fatalf("skills = %d, want 2", len(skills))
	}
	first, _ := skills[0].(map[string]any)
	if _, ok := first["x-skill-source"]; !ok {
		t.Fatal("unknown skill member x-skill-source was lost from the card")
	}
	caps, _ := doc["capabilities"].(map[string]any)
	if _, ok := caps["x-vendor-extension"]; !ok {
		t.Fatal("unknown capability member x-vendor-extension was lost from the card")
	}
	extra, _ := doc["x-card-extra"].([]any)
	if len(extra) != 3 {
		t.Fatalf("x-card-extra = %v, want 3 elements", doc["x-card-extra"])
	}
}

// Optional members project to zero values rather than failing: a minimal card carrying only the
// two REQUIRED members is still a card, and its absent skills/capabilities/securitySchemes are not
// an error.
func TestProjectPeerCardMinimalCard(t *testing.T) {
	card, err := ProjectPeerCard(json.RawMessage(`{"name":"minimal","url":"https://peer.example/a2a"}`))
	if err != nil {
		t.Fatalf("project minimal card: %v", err)
	}
	if card.Name != "minimal" || card.URL != "https://peer.example/a2a" {
		t.Fatalf("projected wrong: %+v", card)
	}
	if card.Description != "" || len(card.Skills) != 0 || len(card.SecuritySchemes) != 0 {
		t.Fatalf("absent optional members should project empty: %+v", card)
	}
	if card.Capabilities != (PeerCapabilities{}) {
		t.Fatalf("absent capabilities should project false: %+v", card.Capabilities)
	}
}

// v10PeerCard is a 1.0-era card: no top-level `url` and no top-level `protocolVersion`, with the
// work URL and the wire version carried per interface in `supportedInterfaces`, whose first entry
// is the preferred one (#679). The GRPC entry names a tenant that the projection does NOT read —
// the tenant is the FIRST interface's.
const v10PeerCard = `{
  "name": "review_qwen",
  "description": "Joe's review agent",
  "version": "v1",
  "supportedInterfaces": [
    {"url": "https://kagent.example/a2a", "protocolBinding": "JSONRPC", "protocolVersion": "1.0"},
    {"url": "https://kagent.example", "protocolBinding": "GRPC", "tenant": "kagent/review-qwen", "protocolVersion": "1.0"}
  ],
  "capabilities": {"streaming": true, "pushNotifications": true},
  "skills": []
}`

// A 1.0-era card with no top-level url projects its work URL, wire version and tenant from the
// first (preferred) supported interface. The GRPC entry's tenant is not read.
func TestProjectPeerCardReadsTheV10Interfaces(t *testing.T) {
	card, err := ProjectPeerCard(json.RawMessage(v10PeerCard))
	if err != nil {
		t.Fatalf("project v1.0 card: %v", err)
	}
	if card.URL != "https://kagent.example/a2a" {
		t.Errorf("url = %q, want the first interface's", card.URL)
	}
	if card.ProtocolVersion != "1.0" {
		t.Errorf("protocolVersion = %q, want the first interface's 1.0", card.ProtocolVersion)
	}
	if card.Tenant != "" {
		t.Errorf("tenant = %q, want empty: the first interface names none", card.Tenant)
	}
	if !card.Capabilities.Streaming || !card.Capabilities.PushNotifications {
		t.Errorf("capabilities = %+v", card.Capabilities)
	}
	if IsV10(card.ProtocolVersion) != true {
		t.Error("a projected 1.0 card should switch the sender dialect")
	}
}

// A card that carries both a top-level url and supportedInterfaces keeps the top-level url, but
// still reads the wire version and the tenant from the first interface when the top level omits
// them.
func TestProjectPeerCardTopLevelUrlWithInterfaces(t *testing.T) {
	raw := `{"name":"x","url":"https://peer.example/a2a","supportedInterfaces":[
		{"url":"https://peer.example/ignored","protocolBinding":"GRPC","tenant":"acme/team","protocolVersion":"1.0"}]}`
	card, err := ProjectPeerCard(json.RawMessage(raw))
	if err != nil {
		t.Fatalf("project: %v", err)
	}
	if card.URL != "https://peer.example/a2a" {
		t.Errorf("url = %q, want the top-level url kept", card.URL)
	}
	if card.ProtocolVersion != "1.0" {
		t.Errorf("protocolVersion = %q, want the first interface's 1.0", card.ProtocolVersion)
	}
	if card.Tenant != "acme/team" {
		t.Errorf("tenant = %q, want the first interface's", card.Tenant)
	}
}

// A document that is not a card is ErrInvalidCard naming the rejected condition, so a caller can
// tell a malformed cached card from a store or transport failure.
func TestProjectPeerCardRefusesMalformedDocuments(t *testing.T) {
	cases := []struct {
		label string
		raw   string
		want  string
	}{
		{"empty", ``, "empty document"},
		{"not json", `not json at all`, "not a JSON object"},
		{"json array", `[{"name":"x","url":"https://peer.example"}]`, "not a JSON object"},
		{"json string", `"a card"`, "not a JSON object"},
		{"json null", `null`, "not a JSON object"},
		{"truncated json", `{"name":"x"`, "invalid agent card"},
		{"missing name", `{"url":"https://peer.example/a2a"}`, "missing required name"},
		{"empty name", `{"name":"","url":"https://peer.example/a2a"}`, "missing required name"},
		{"missing url", `{"name":"x"}`, "missing required url"},
		{"empty url", `{"name":"x","url":""}`, "missing required url"},
		{"name not a string", `{"name":42,"url":"https://peer.example/a2a"}`, "invalid agent card"},
	}
	for _, tc := range cases {
		t.Run(tc.label, func(t *testing.T) {
			_, err := ProjectPeerCard(json.RawMessage(tc.raw))
			if err == nil {
				t.Fatalf("accepted %s, want ErrInvalidCard", tc.label)
			}
			if !errors.Is(err, ErrInvalidCard) {
				t.Fatalf("error %v does not wrap ErrInvalidCard", err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not name the rejected condition %q", err, tc.want)
			}
		})
	}
}
