package store

// A2A peer registration (SPEC-0039 REQ "Peer Registration", REQ "Peer Auth Descriptor"; issue
// #643): agent + a2a endpoint + card cache + sealed descriptor land in ONE transaction, a refused
// write leaves no half, the descriptor is sealed at rest and opened only for its owner, and the
// listing and the per-peer read are owner-scoped. Skipped without SWITCHBOARD_TEST_DATABASE_URL.

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

const peerCardFixture = `{"name":"kagent-gateway","description":"Cluster operations agent","url":"https://kagent.example/a2a","x-extra":1}`

func registerParams(ownerID, name string) RegisterPeerParams {
	return RegisterPeerParams{
		OwnerHumanID: ownerID, Name: name,
		Card:     AgentCardCache{Card: json.RawMessage(peerCardFixture), SourceURL: "https://kagent.example/card", FetchedAt: cardCacheTime},
		Auth:     PeerAuthInput{Scheme: PeerAuthSchemeBearer, Secret: "peer-bearer-secret-1"},
		CredHash: "hash-" + name, CredPrefix: "sbk_peer0000", Slug: "slug-" + strings.ToLower(name),
		Queues: []string{"inbox", "deploys"}, Verbs: []string{"claim", "complete"},
	}
}

// One registration creates exactly one agent and one endpoint, together: the endpoint carries
// transport a2a and the granted scope, the agent carries the card verbatim and the descriptor
// SEALED, and the minted credential hash is what the endpoint stores.
func TestRegisterA2APeerCreatesAgentEndpointAndCacheTogether(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	h := mustHuman(t, s, ctx, "pocket|peer-owner", "Peer Owner")

	res, err := s.RegisterA2APeer(ctx, registerParams(h.ID, "kagent-gateway"))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	ep := res.Endpoint
	if ep.Transport != TransportA2A || ep.State != "active" || ep.AgentID == "" ||
		strings.Join(ep.ScopeQueues, ",") != "inbox,deploys" || ep.CredentialPrefix != "sbk_peer0000" {
		t.Fatalf("endpoint = %+v, want an active a2a endpoint with the granted scope", ep)
	}
	if agents, _ := s.ListAgents(ctx, h.ID); len(agents) != 1 || agents[0].ID != ep.AgentID || agents[0].Name != "kagent-gateway" {
		t.Fatalf("agents = %+v, want exactly the peer's backing agent", agents)
	}
	if cards, _ := s.ListEndpointCards(ctx, h.ID); len(cards) != 1 || cards[0].ID != ep.ID {
		t.Fatalf("the owner's endpoint grants do not carry the peer: %+v", cards)
	}
	if tr, _ := s.EndpointTransport(ctx, ep.ID); tr != TransportA2A {
		t.Errorf("live transport = %q", tr)
	}
	cache, err := s.GetAgentCardCache(ctx, ep.AgentID, h.ID)
	if err != nil || cache.SourceURL != "https://kagent.example/card" || !cache.FetchedAt.Equal(cardCacheTime) {
		t.Fatalf("card cache = %+v %v", cache, err)
	}
	var raw map[string]any
	if err := json.Unmarshal(cache.Card, &raw); err != nil || raw["x-extra"] != float64(1) {
		t.Errorf("cached card was not kept verbatim: %v %s", err, cache.Card)
	}
	if cache.Auth == nil || cache.Auth.Scheme != PeerAuthSchemeBearer || !strings.HasPrefix(cache.Auth.Secret, sealedSecretPrefix) {
		t.Fatalf("descriptor = %+v, want a sealed bearer descriptor", cache.Auth)
	}
	// At rest: the stored jsonb holds ciphertext, never the plaintext.
	var stored string
	if err := s.pool.QueryRow(ctx, `SELECT runtime_meta::text FROM agents WHERE id = $1`, ep.AgentID).Scan(&stored); err != nil {
		t.Fatalf("read runtime_meta: %v", err)
	}
	if strings.Contains(stored, "peer-bearer-secret-1") {
		t.Errorf("the descriptor's plaintext is in the database: %s", stored)
	}
	// And no other runtime key was disturbed.
	opened, err := s.PeerAuthForHuman(ctx, ep.ID, h.ID)
	if err != nil || opened != (PeerAuthSecret{Scheme: PeerAuthSchemeBearer, Secret: "peer-bearer-secret-1"}) {
		t.Errorf("opened descriptor = %+v %v", opened, err)
	}
}

// A failure minting the endpoint rolls the agent back with it: a registration whose scope names the
// reserved queue is refused inside the transaction and leaves no agent, endpoint or card.
func TestRegisterA2APeerIsAtomic(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	h := mustHuman(t, s, ctx, "pocket|peer-atomic", "Peer Atomic")
	p := registerParams(h.ID, "half-peer")
	p.Queues = []string{"quarantine"}
	if _, err := s.RegisterA2APeer(ctx, p); !errors.Is(err, ErrReservedQueue) {
		t.Fatalf("register with the reserved queue: err = %v, want ErrReservedQueue", err)
	}
	if agents, _ := s.ListAgents(ctx, h.ID); len(agents) != 0 {
		t.Errorf("a refused registration left %d agent(s) behind", len(agents))
	}
	if peers, _ := s.ListA2APeers(ctx, h.ID); len(peers) != 0 {
		t.Errorf("a refused registration left %d peer(s) behind", len(peers))
	}
	var n int
	_ = s.pool.QueryRow(ctx, `SELECT count(*) FROM agents WHERE owner_human_id = $1`, h.ID).Scan(&n)
	if n != 0 {
		t.Errorf("%d agent row(s) survived", n)
	}
}

// Descriptor validation happens before the transaction opens: an unknown scheme, an empty secret,
// an api_key scheme with no header, and a descriptor with no cipher to seal it each refuse and
// persist nothing. None of their messages carries the secret.
func TestRegisterA2APeerRefusesBadDescriptors(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	plain, pctx := testStore(t)
	h := mustHuman(t, s, ctx, "pocket|peer-badauth", "Peer BadAuth")
	cases := map[string]PeerAuthInput{
		"unknown scheme":    {Scheme: "basic", Secret: "s3cret-xyz"},
		"empty secret":      {Scheme: PeerAuthSchemeBearer},
		"api key no header": {Scheme: PeerAuthSchemeAPIKey, Secret: "s3cret-xyz"},
		"none with secret":  {Scheme: "none", Secret: "s3cret-xyz"},
		// The oidc scheme's two ends are required (#679).
		"oidc no client id": {Scheme: PeerAuthSchemeOIDC, Secret: "s3cret-xyz"},
		"oidc no token url": {Scheme: PeerAuthSchemeOIDC, Secret: "s3cret-xyz", ClientID: "cid-1"},
	}
	for name, auth := range cases {
		p := registerParams(h.ID, "bad-"+name)
		p.Auth = auth
		_, err := plain.RegisterA2APeer(ctx, p)
		if !errors.Is(err, ErrInvalidPeerAuthDescriptor) {
			t.Errorf("%s: err = %v, want ErrInvalidPeerAuthDescriptor", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "s3cret-xyz") {
			t.Errorf("%s: the refusal names the secret", name)
		}
	}
	// A good descriptor with no key configured: refused before any row, no plaintext fallback.
	p := registerParams(h.ID, "no-cipher")
	_, err := plain.RegisterA2APeer(pctx, p)
	if !errors.Is(err, ErrSecretCipherRequired) {
		t.Errorf("no cipher: err = %v, want ErrSecretCipherRequired", err)
	}
	if agents, _ := plain.ListAgents(pctx, h.ID); len(agents) != 0 {
		t.Errorf("a refused descriptor left %d agent(s) behind", len(agents))
	}
	// A cache without provenance is refused the same way (on a keyed store, so it is the card that
	// is refused, not the descriptor).
	p = registerParams(h.ID, "no-card-url")
	p.Card.SourceURL = ""
	if _, err := s.RegisterA2APeer(ctx, p); !errors.Is(err, ErrInvalidCardCache) {
		t.Errorf("cache without source url: err = %v, want ErrInvalidCardCache", err)
	}
	// A good oidc descriptor seals its secret and keeps both of its ends through the round trip
	// (#679): the client id and the token endpoint come back intact when it is opened.
	good := registerParams(h.ID, "oidc-good")
	good.Auth = PeerAuthInput{Scheme: PeerAuthSchemeOIDC, Secret: "oidc-secret-good", ClientID: "kagent-switchboard", TokenURL: "https://identity.stump.rocks/api/oidc/token"}
	res, err := s.RegisterA2APeer(ctx, good)
	if err != nil {
		t.Fatalf("register oidc: %v", err)
	}
	if cache, _ := s.GetAgentCardCache(ctx, res.Endpoint.AgentID, h.ID); cache.Auth == nil ||
		cache.Auth.Scheme != PeerAuthSchemeOIDC || cache.Auth.ClientID != "kagent-switchboard" ||
		cache.Auth.TokenURL != "https://identity.stump.rocks/api/oidc/token" ||
		!strings.HasPrefix(cache.Auth.Secret, sealedSecretPrefix) {
		t.Errorf("sealed oidc descriptor = %+v", cache.Auth)
	}
	opened, err := s.PeerAuthForHuman(ctx, res.Endpoint.ID, h.ID)
	if err != nil || opened != (PeerAuthSecret{Scheme: PeerAuthSchemeOIDC, Secret: "oidc-secret-good", ClientID: "kagent-switchboard", TokenURL: "https://identity.stump.rocks/api/oidc/token"}) {
		t.Errorf("opened oidc descriptor = %+v %v", opened, err)
	}
}

// No descriptor is fine: the peer registers with none, and nothing secret-shaped is stored.
func TestRegisterA2APeerWithoutDescriptor(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	h := mustHuman(t, s, ctx, "pocket|peer-noauth", "Peer NoAuth")
	p := registerParams(h.ID, "open-peer")
	p.Auth = PeerAuthInput{}
	res, err := s.RegisterA2APeer(ctx, p)
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	cache, _ := s.GetAgentCardCache(ctx, res.Endpoint.AgentID, h.ID)
	if cache.Auth != nil {
		t.Errorf("a peer with no descriptor stores one: %+v", cache.Auth)
	}
	opened, err := s.PeerAuthForHuman(ctx, res.Endpoint.ID, h.ID)
	if err != nil || opened != (PeerAuthSecret{}) {
		t.Errorf("opened = %+v %v, want the zero descriptor", opened, err)
	}
	peers, _ := s.ListA2APeers(ctx, h.ID)
	if len(peers) != 1 || peers[0].AuthScheme != "" || peers[0].Name != "open-peer" {
		t.Errorf("listing = %+v", peers)
	}
}

// The listing and the per-peer read are owner-scoped: another human's peer is absent from the list
// and ErrNotFound by id, and an mcp endpoint of the owner's is not a peer. The rows carry the
// card and the scheme, never the secret.
func TestA2APeerReadsAreOwnerScoped(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	owner := mustHuman(t, s, ctx, "pocket|peer-list-owner", "List Owner")
	other := mustHuman(t, s, ctx, "pocket|peer-list-other", "List Other")
	res, err := s.RegisterA2APeer(ctx, registerParams(owner.ID, "owned-peer"))
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	mustAgent(t, s, ctx, owner.ID, "mcp-agent")
	if _, err := s.CreateEndpoint(ctx, res.Endpoint.AgentID, "hash-x", "sbk_x", "slug-x", []string{"inbox"}, []string{"claim"}); err != nil {
		t.Fatalf("second endpoint on the peer's agent: %v", err)
	}

	peers, err := s.ListA2APeers(ctx, owner.ID)
	if err != nil || len(peers) != 1 {
		t.Fatalf("owner's peers = %+v %v, want exactly the a2a endpoint", peers, err)
	}
	p := peers[0]
	if p.EndpointID != res.Endpoint.ID || p.AuthScheme != PeerAuthSchemeBearer || p.Card == nil ||
		!p.FetchedAt.Equal(cardCacheTime) || p.SourceURL != "https://kagent.example/card" {
		t.Errorf("peer row = %+v", p)
	}
	if strings.Contains(string(p.Card), "secret") || strings.Contains(toJSON(t, p), "peer-bearer-secret-1") {
		t.Errorf("a peer row carries the descriptor secret")
	}
	if others, _ := s.ListA2APeers(ctx, other.ID); len(others) != 0 {
		t.Errorf("another human lists the peer: %+v", others)
	}
	if _, err := s.A2APeerForHuman(ctx, res.Endpoint.ID, other.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("another human reads the peer: %v", err)
	}
	if _, err := s.PeerAuthForHuman(ctx, res.Endpoint.ID, other.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("another human opens the descriptor: %v", err)
	}
	for _, id := range []string{"00000000-0000-0000-0000-000000000000"} {
		if _, err := s.A2APeerForHuman(ctx, id, owner.ID); !errors.Is(err, ErrNotFound) {
			t.Errorf("unknown peer: %v", err)
		}
	}
	cards, _ := s.ListEndpointCards(ctx, owner.ID)
	for _, c := range cards {
		if c.ID != res.Endpoint.ID {
			if _, err := s.A2APeerForHuman(ctx, c.ID, owner.ID); !errors.Is(err, ErrNotFound) {
				t.Errorf("an mcp endpoint reads as a peer: %v", err)
			}
		}
	}
}

// A card replace that names no descriptor keeps the one on the agent (a refresh never drops it),
// and one that names a descriptor replaces it.
func TestReplaceAgentCardCacheKeepsThePeerDescriptor(t *testing.T) {
	s, ctx, box := testStoreWithCipher(t)
	h := mustHuman(t, s, ctx, "pocket|peer-keepauth", "Keep Auth")
	res, _ := s.RegisterA2APeer(ctx, registerParams(h.ID, "kept-peer"))
	refreshed := AgentCardCache{Card: json.RawMessage(`{"name":"kagent-gateway","url":"https://kagent.example/a2a"}`),
		SourceURL: "https://kagent.example/card", FetchedAt: cardCacheTime.Add(time.Hour)}
	if err := s.ReplaceAgentCardCache(ctx, res.Endpoint.AgentID, h.ID, refreshed); err != nil {
		t.Fatalf("replace: %v", err)
	}
	opened, err := s.PeerAuthForHuman(ctx, res.Endpoint.ID, h.ID)
	if err != nil || opened.Secret != "peer-bearer-secret-1" {
		t.Fatalf("a replace dropped the descriptor: %+v %v", opened, err)
	}
	cache, _ := s.GetAgentCardCache(ctx, res.Endpoint.AgentID, h.ID)
	if !cache.FetchedAt.Equal(refreshed.FetchedAt) {
		t.Errorf("the card was not replaced: fetched at %v", cache.FetchedAt)
	}
	sealed, _ := box.Encrypt("rotated-secret-2")
	next := refreshed
	next.Auth = &PeerAuthDescriptor{Scheme: PeerAuthSchemeAPIKey, Header: "X-API-Key", Secret: sealed}
	if err := s.ReplaceAgentCardCache(ctx, res.Endpoint.AgentID, h.ID, next); err != nil {
		t.Fatalf("replace with descriptor: %v", err)
	}
	opened, err = s.PeerAuthForHuman(ctx, res.Endpoint.ID, h.ID)
	if err != nil || opened != (PeerAuthSecret{Scheme: PeerAuthSchemeAPIKey, Header: "X-API-Key", Secret: "rotated-secret-2"}) {
		t.Errorf("descriptor after replace = %+v %v", opened, err)
	}
	// A descriptor on a cache write must be sealed: plaintext never reaches the column.
	bad := next
	bad.Auth = &PeerAuthDescriptor{Scheme: PeerAuthSchemeBearer, Secret: "plaintext-secret-3"}
	if err := s.ReplaceAgentCardCache(ctx, res.Endpoint.AgentID, h.ID, bad); !errors.Is(err, ErrInvalidCardCache) {
		t.Errorf("a plaintext descriptor on a cache write: %v", err)
	}
}

func toJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(b)
}

// SPEC-0039 REQ "Concurrency Safety", at the store: the write a refresh uses is keyed by the
// endpoint, keeps the descriptor, discards a fetch older than the stored card (ErrCardCacheStale,
// nothing written), and is scoped to a2a endpoints. A failed refresh writes only its outcome.
func TestStoreA2APeerCardDiscardsAnOlderFetchAndKeepsTheDescriptor(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	h := mustHuman(t, s, ctx, "pocket|peer-stale", "Stale Fetch")
	res, _ := s.RegisterA2APeer(ctx, registerParams(h.ID, "stale-peer"))
	ep := res.Endpoint.ID
	newer := AgentCardCache{Card: json.RawMessage(`{"name":"n","url":"https://kagent.example/new"}`),
		SourceURL: "https://kagent.example/card", FetchedAt: cardCacheTime.Add(2 * time.Hour),
		Refresh: &CardRefresh{At: cardCacheTime.Add(2 * time.Hour), Outcome: CardRefreshOK}}
	if err := s.StoreA2APeerCard(ctx, ep, newer); err != nil {
		t.Fatalf("newer write: %v", err)
	}
	older := AgentCardCache{Card: json.RawMessage(`{"name":"o","url":"https://kagent.example/old"}`),
		SourceURL: "https://kagent.example/card", FetchedAt: cardCacheTime.Add(time.Hour)}
	if err := s.StoreA2APeerCard(ctx, ep, older); !errors.Is(err, ErrCardCacheStale) {
		t.Fatalf("older write: err = %v, want ErrCardCacheStale", err)
	}
	p, err := s.A2APeerForHuman(ctx, ep, h.ID)
	var doc struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	}
	if err != nil || json.Unmarshal(p.Card, &doc) != nil || doc.Name != "n" || doc.URL != "https://kagent.example/new" {
		t.Fatalf("the older fetch overwrote the newer card: %s (%v)", p.Card, err)
	}
	opened, err := s.OpenPeerAuth(ctx, ep)
	if err != nil || opened.Secret != "peer-bearer-secret-1" || opened.Scheme != PeerAuthSchemeBearer {
		t.Errorf("the refresh write dropped the descriptor: %+v %v", opened, err)
	}
	if p.Refresh == nil || p.Refresh.Outcome != CardRefreshOK {
		t.Errorf("last refresh = %+v", p.Refresh)
	}
	// Unknown endpoints and another human's writes touch nothing.
	if err := s.StoreA2APeerCard(ctx, "00000000-0000-0000-0000-000000000000", older); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown endpoint: err = %v, want ErrNotFound", err)
	}
	if err := s.ReplaceAgentCardCache(ctx, res.Endpoint.AgentID, "11111111-1111-1111-1111-111111111111", older); !errors.Is(err, ErrNotFound) {
		t.Errorf("another human's write: err = %v, want ErrNotFound", err)
	}
	// A failed refresh records its outcome and leaves the card exactly as it was.
	before := p.Card
	fail := CardRefresh{At: cardCacheTime.Add(3 * time.Hour), Outcome: CardRefreshFailed, Error: "card url answered status 503"}
	if err := s.RecordA2APeerCardRefreshFailure(ctx, ep, fail); err != nil {
		t.Fatalf("record failure: %v", err)
	}
	p, _ = s.A2APeerForHuman(ctx, ep, h.ID)
	if string(p.Card) != string(before) || !p.FetchedAt.Equal(newer.FetchedAt) {
		t.Errorf("a failed refresh changed the card: %s fetched %v", p.Card, p.FetchedAt)
	}
	if p.Refresh == nil || p.Refresh.Outcome != CardRefreshFailed || p.Refresh.Error != fail.Error {
		t.Errorf("last refresh = %+v", p.Refresh)
	}
	// An outcome older than the stored one does not overwrite it.
	olderFail := CardRefresh{At: cardCacheTime.Add(time.Hour), Outcome: CardRefreshFailed, Error: "stale"}
	if err := s.RecordA2APeerCardRefreshFailure(ctx, ep, olderFail); err != nil {
		t.Errorf("a stale failure write: %v", err)
	}
	if p, _ = s.A2APeerForHuman(ctx, ep, h.ID); p.Refresh.Error != fail.Error {
		t.Errorf("a stale failure overwrote the newer outcome: %+v", p.Refresh)
	}
}

// SPEC-0039 acceptance: 20 refreshes of one peer race at the store and the stored card is one
// whole card — the fetch with the newest time — never a mix of two.
func TestStoreA2APeerCardTwentyConcurrentRefreshes(t *testing.T) {
	s, ctx, _ := testStoreWithCipher(t)
	h := mustHuman(t, s, ctx, "pocket|peer-race", "Race Refresh")
	res, _ := s.RegisterA2APeer(ctx, registerParams(h.ID, "raced-peer"))
	ep := res.Endpoint.ID
	base := cardCacheTime.Add(time.Hour)
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := range 20 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			card := fmt.Sprintf(`{"name":"raced-%d","url":"https://kagent.example/rpc-%d"}`, i, i)
			// Fetch times are distinct; the order they land in is whatever the pool does.
			errs <- s.StoreA2APeerCard(ctx, ep, AgentCardCache{Card: json.RawMessage(card),
				SourceURL: "https://kagent.example/card", FetchedAt: base.Add(time.Duration(i) * time.Second),
				Refresh: &CardRefresh{At: base, Outcome: CardRefreshOK}})
		}(i)
	}
	wg.Wait()
	close(errs)
	landed := 0
	for err := range errs {
		if err != nil && !errors.Is(err, ErrCardCacheStale) {
			t.Errorf("write: %v", err)
		}
		if err == nil {
			landed++
		}
	}
	p, err := s.A2APeerForHuman(ctx, ep, h.ID)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	// Last successful fetch wins: the newest write always lands, and a write that arrives after a
	// newer one is discarded. Whole card: name and url are the same fetch's.
	var doc struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	}
	if err := json.Unmarshal(p.Card, &doc); err != nil || doc.Name != "raced-19" || doc.URL != "https://kagent.example/rpc-19" {
		t.Errorf("landed %d writes; stored card = %s (%v)", landed, p.Card, err)
	}
	if !p.FetchedAt.Equal(base.Add(19 * time.Second)) {
		t.Errorf("stored fetch time = %v, want the newest", p.FetchedAt)
	}
}
