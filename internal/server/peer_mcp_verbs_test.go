package server

// The peer verbs over the REAL router: register_a2a_peer, list_a2a_peers, refresh_a2a_peer and
// remove_a2a_peer ride the operator API's own paths (internal/mcp.PeerManager is the router's
// apiHandler), so a card URL goes through the guarded fetch, the descriptor is sealed, a read
// surface never carries a secret, and a removed peer is gone from the listing and from the store.
// The verb-layer tests in internal/mcp use a fake manager; this is the seam between the two.
// Governing: SPEC-0039 REQ "Peer Registration", REQ "Card Cache and Refresh", REQ "Peer Health
// and Visibility", REQ "Peer Removal".

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stump-wtf/switchboard/internal/cred"
	mcpsrv "github.com/stump-wtf/switchboard/internal/mcp"
	"github.com/stump-wtf/switchboard/internal/store"
)

func TestPeerVerbsRideTheAPIPathsAndKeepTheSecretOffReads(t *testing.T) {
	// The router wires the peer verbs into the MCP handler it is given (a bare test router has none).
	var mcpLog *bytes.Buffer
	g := newPeerRig(t, func(d *routerDeps) {
		mcpLog = &bytes.Buffer{}
		d.mcp = mcpsrv.New(d.st, slog.New(slog.NewTextHandler(mcpLog, nil)))
		d.mcp.SetBaseURL("https://sb.example.com")
	}, record)
	// The rig already minted the owner's session; mintSession derives its token from the subject.
	session := "test-session-test|peer-owner"
	c := newWizClient(t, g.r, session)
	verbs := []string{"list_todos", "register_a2a_peer", "list_a2a_peers", "refresh_a2a_peer", "remove_a2a_peer"}
	token := quickVendToken(t, c, "peer-bot", []string{"inbox"}, verbs)
	ep, err := g.st.EndpointByCredHash(g.ctx, cred.Hash(token))
	if err != nil {
		t.Fatalf("look up vended endpoint: %v", err)
	}
	plain := quickVendToken(t, c, "plain-bot", []string{"inbox"}, []string{"list_todos", "claim"})
	plainEP, err := g.st.EndpointByCredHash(g.ctx, cred.Hash(plain))
	if err != nil {
		t.Fatalf("look up the ungranted endpoint: %v", err)
	}

	// The router itself serves the MCP surface, so the verbs reach the API's handler.
	ts := httptest.NewServer(g.r)
	t.Cleanup(ts.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	defer cancel()
	granted := mcpSessionOver(t, ctx, ts.URL+"/mcp/"+ep.Slug, token)
	// call answers the result's structured JSON and its text (where a refusal's code is), and
	// whether the tool answered with an error.
	call := func(cs *sdk.ClientSession, tool string, args map[string]any) (raw string, text string, isErr bool) {
		t.Helper()
		res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		b, err := json.Marshal(res.StructuredContent)
		if err != nil {
			t.Fatalf("%s: marshal result: %v", tool, err)
		}
		return string(b), toolText(res), res.IsError
	}

	// register: the credential and the descriptor's secret are revealed ONCE, here.
	raw, _, isErr := call(granted, "register_a2a_peer", map[string]any{
		"card_url": "http://" + peerHost + "/.well-known/agent-card.json",
		"auth":     map[string]any{"scheme": "bearer", "secret": "peer-secret-token-7f3a"},
	})
	var reg struct {
		EndpointID string `json:"endpoint_id"`
		Slug       string `json:"slug"`
		Token      string `json:"token"`
		AuthSecret string `json:"auth_secret"`
		Card       struct {
			URL string `json:"url"`
		} `json:"card"`
	}
	if isErr || json.Unmarshal([]byte(raw), &reg) != nil {
		t.Fatalf("register_a2a_peer: %s", raw)
	}
	if reg.EndpointID == "" || reg.Token == "" || reg.AuthSecret != "peer-secret-token-7f3a" || reg.Card.URL != "https://"+peerHost+"/a2a/jsonrpc" {
		t.Fatalf("register_a2a_peer = %s", raw)
	}

	// list and refresh: the same peer, with its health and provenance, and never a secret.
	listed, _, isErr := call(granted, "list_a2a_peers", map[string]any{})
	if isErr {
		t.Fatalf("list_a2a_peers: %s", listed)
	}
	var list struct {
		Peers []struct {
			EndpointID  string `json:"endpoint_id"`
			Enabled     bool   `json:"enabled"`
			CardURL     string `json:"card_url"`
			FetchedAt   string `json:"fetched_at"`
			AuthScheme  string `json:"auth_scheme"`
			LastRefresh any    `json:"last_refresh"`
		} `json:"peers"`
	}
	if err := json.Unmarshal([]byte(listed), &list); err != nil || len(list.Peers) != 1 {
		t.Fatalf("list_a2a_peers = %s (%v)", listed, err)
	}
	if p := list.Peers[0]; p.EndpointID != reg.EndpointID || !p.Enabled || p.CardURL == "" || p.FetchedAt == "" || p.AuthScheme != "bearer" || p.LastRefresh != nil {
		t.Fatalf("listed peer = %+v", p)
	}
	refreshed, _, isErr := call(granted, "refresh_a2a_peer", map[string]any{"ref": reg.Slug})
	var ref struct {
		EndpointID  string `json:"endpoint_id"`
		Changed     bool   `json:"changed"`
		LastRefresh struct {
			Outcome string `json:"outcome"`
		} `json:"last_refresh"`
	}
	if isErr || json.Unmarshal([]byte(refreshed), &ref) != nil {
		t.Fatalf("refresh_a2a_peer: %s", refreshed)
	}
	if ref.EndpointID != reg.EndpointID || !ref.Changed || ref.LastRefresh.Outcome != "ok" {
		t.Fatalf("refresh_a2a_peer = %s", refreshed)
	}
	for _, secret := range []string{"peer-secret-token-7f3a", reg.Token, "auth_secret", `"token"`} {
		for name, body := range map[string]string{"list": listed, "refresh": refreshed} {
			if strings.Contains(body, secret) {
				t.Errorf("%s_a2a_peers carries %q: %s", name, secret, body)
			}
		}
	}

	// remove: the peer, its stored credential and its name are gone; a rerun answers not_found.
	removed, _, isErr := call(granted, "remove_a2a_peer", map[string]any{"ref": reg.Slug})
	var rm struct {
		EndpointID string `json:"endpoint_id"`
		Slug       string `json:"slug"`
		Removed    bool   `json:"removed"`
	}
	if isErr || json.Unmarshal([]byte(removed), &rm) != nil {
		t.Fatalf("remove_a2a_peer: %s", removed)
	}
	if !rm.Removed || rm.EndpointID != reg.EndpointID || rm.Slug != reg.Slug {
		t.Fatalf("remove_a2a_peer = %s", removed)
	}
	if _, err := g.st.EndpointByCredHash(g.ctx, cred.Hash(reg.Token)); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the removed peer's credential still resolves: %v", err)
	}
	if after, _, isErr := call(granted, "list_a2a_peers", map[string]any{}); isErr || strings.Contains(after, reg.EndpointID) {
		t.Errorf("list_a2a_peers after removal = %s", after)
	}
	if _, text, isErr := call(granted, "remove_a2a_peer", map[string]any{"ref": reg.Slug}); !isErr || !strings.Contains(text, "not_found") {
		t.Errorf("removing an already-removed peer = %q (isErr=%v), want not_found", text, isErr)
	}

	// An endpoint that was not granted the family is refused before any path runs.
	ungranted := mcpSessionOver(t, ctx, ts.URL+"/mcp/"+plainEP.Slug, plain)
	for tool, args := range map[string]map[string]any{
		"refresh_a2a_peer":  {"ref": reg.Slug},
		"list_a2a_peers":    {},
		"register_a2a_peer": {"card_url": "http://" + peerHost + "/card"},
		"remove_a2a_peer":   {"ref": reg.Slug},
	} {
		if _, text, isErr := call(ungranted, tool, args); !isErr || !strings.Contains(text, "forbidden") {
			t.Errorf("an ungranted endpoint ran %s: %s", tool, text)
		}
	}

	// No log line anywhere in the router carries the secret, the credential or a card URL.
	if log := g.log.String(); strings.Contains(log, "peer-secret-token-7f3a") || strings.Contains(log, reg.Token) || strings.Contains(log, "/card") {
		t.Errorf("the log carries a secret or a card URL:\n%s", log)
	}
	if strings.Contains(mcpLog.String(), "peer-secret-token-7f3a") || strings.Contains(mcpLog.String(), reg.Token) {
		t.Errorf("the MCP handler's log carries a secret:\n%s", mcpLog.String())
	}
	if g.hits < 2 {
		t.Errorf("the card server saw %d fetches; the verbs bypassed the guarded fetch", g.hits)
	}
}

// mcpSessionOver connects to an MCP surface the given router serves, as the vended credential.
func mcpSessionOver(t *testing.T, ctx context.Context, endpoint, token string) *sdk.ClientSession {
	t.Helper()
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "peer-verbs-test", Version: "0.0.1"}, nil).
		Connect(ctx, &sdk.StreamableClientTransport{Endpoint: endpoint, HTTPClient: &http.Client{Transport: bearerRT{token}}}, nil)
	if err != nil {
		t.Fatalf("MCP handshake at %s: %v", endpoint, err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}
