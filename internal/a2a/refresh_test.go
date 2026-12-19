package a2a

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/store"
)

// memPeerStore is the refresher's store slice in memory, with the stale-discarding rule the real
// store enforces in SQL. It is what the race test hammers.
type memPeerStore struct {
	mu     sync.Mutex
	peer   map[string]store.A2APeer // by endpoint id
	auth   store.PeerAuthSecret
	failWc int // failure writes

	reenabled map[string]int // re-enable writes, by endpoint id
}

var memPeerOwner = "human-1"

func newMemPeerStore(cards ...string) *memPeerStore {
	s := &memPeerStore{peer: map[string]store.A2APeer{}, reenabled: map[string]int{}}
	for i, c := range cards {
		id := fmt.Sprintf("ep-%d", i+1)
		s.peer[id] = store.A2APeer{
			AgentID: "ag-" + id, EndpointID: id, State: "active", SourceURL: "http://peer.example/card",
			Card: json.RawMessage(c), FetchedAt: ptrTime(time.Now().Add(-48 * time.Hour)),
		}
	}
	return s
}

func ptrTime(t time.Time) *time.Time { return &t }

func (m *memPeerStore) PeerForRefresh(_ context.Context, endpointID, ownerHumanID string) (store.A2APeer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ownerHumanID != "" && ownerHumanID != memPeerOwner {
		return store.A2APeer{}, store.ErrNotFound
	}
	p, ok := m.peer[endpointID]
	if !ok {
		return store.A2APeer{}, store.ErrNotFound
	}
	return p, nil
}

func (m *memPeerStore) OpenPeerAuth(context.Context, string) (store.PeerAuthSecret, error) {
	return m.auth, nil
}

func (m *memPeerStore) StoreA2APeerCard(_ context.Context, endpointID string, cache store.AgentCardCache) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.peer[endpointID]
	if !ok {
		return store.ErrNotFound
	}
	// The store's predicate: a fetch older than the stored card is discarded.
	if p.FetchedAt != nil && p.FetchedAt.After(cache.FetchedAt) {
		return fmt.Errorf("%w", store.ErrCardCacheStale)
	}
	card := cache.Card
	p.Card, p.SourceURL, p.FetchedAt, p.Refresh = json.RawMessage(card), cache.SourceURL, &cache.FetchedAt, cache.Refresh
	m.peer[endpointID] = p
	return nil
}

func (m *memPeerStore) RecordA2APeerCardRefreshFailure(_ context.Context, endpointID string, refresh store.CardRefresh) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.peer[endpointID]
	if !ok {
		return store.ErrNotFound
	}
	if p.Refresh != nil && p.Refresh.At.After(refresh.At) {
		return store.ErrNotFound
	}
	r := refresh
	p.Refresh, m.failWc = &r, m.failWc+1
	m.peer[endpointID] = p
	return nil
}

// reenabled counts the re-enable writes, by endpoint id.
func (m *memPeerStore) ReenableA2APeerRelay(_ context.Context, endpointID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.peer[endpointID]
	if !ok {
		return store.ErrNotFound
	}
	p.Relay.DisabledReason, p.Relay.ConsecutiveFailures = "", 0
	m.peer[endpointID] = p
	m.reenabled[endpointID]++
	return nil
}

func (m *memPeerStore) get(id string) store.A2APeer {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.peer[id]
}

// cardFetcher builds the guarded fetcher over an in-memory "peer": the URL is validated through
// the real guard (http opt-in, a resolver answering a public address) and the dial is the seam.
func cardFetcher(answer func(n int) (int, string)) *CardFetcher {
	n := 0
	return &CardFetcher{
		Validator: push.New(push.WithAllowHTTP(true), push.WithResolver(resolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		}))),
		Connect: func(context.Context, string, string) (net.Conn, error) {
			n++
			status, body := answer(n)
			return pipingConn(status, body, nil)
		},
	}
}

const cardV1 = `{"name":"p","url":"https://old.example/rpc","skills":[{"id":"s1","name":"one"}],"unknown":{"kept":true}}`
const cardV2 = `{"name":"p2","url":"https://new.example/rpc","skills":[{"id":"s2","name":"two"}],"unknown":{"kept":false}}`

func newTestRefresher(st PeerCardStore, answer func(n int) (int, string)) *Refresher {
	// The work-url guard resolves through the same fake resolver, so a public host validates.
	guard := push.New(push.WithResolver(resolverFunc(func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
	})))
	return &Refresher{Fetcher: cardFetcher(answer), Store: st, WorkGuard: guard, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// A moved work url is picked up by an explicit refresh: the stored card is the new one, whole.
func TestRefresherReplacesTheCardOnRefresh(t *testing.T) {
	st := newMemPeerStore(cardV1)
	r := newTestRefresher(st, func(int) (int, string) { return http.StatusOK, cardV2 })
	res, err := r.Refresh(context.Background(), "ep-1", memPeerOwner)
	if err != nil || !res.Changed || res.Card.URL != "https://new.example/rpc" || res.Refresh.Outcome != store.CardRefreshOK {
		t.Fatalf("refresh = %+v, %v", res, err)
	}
	got := st.get("ep-1")
	var doc map[string]any
	if err := json.Unmarshal(got.Card, &doc); err != nil || doc["unknown"] == nil {
		t.Fatalf("the stored card is not the whole new document: %s (%v)", got.Card, err)
	}
	if string(got.Card) != cardV2 || got.FetchedAt == nil || got.Refresh == nil || got.Refresh.Outcome != store.CardRefreshOK {
		t.Errorf("stored = %s fetched %v refresh %+v", got.Card, got.FetchedAt, got.Refresh)
	}
}

// A refresh that fails keeps the old card and records the failure; the peer keeps serving.
func TestRefresherKeepsTheOldCardWhenTheFetchFails(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"503":           {http.StatusServiceUnavailable, "", "status 503"},
		"not a card":    {http.StatusOK, `{"name":"x"}`, "url"},
		"redirect":      {http.StatusFound, "", "redirect"},
		"auth rejected": {http.StatusUnauthorized, "", "auth descriptor"},
	} {
		st := newMemPeerStore(cardV1)
		before := *st.get("ep-1").FetchedAt
		r := newTestRefresher(st, func(int) (int, string) { return tc.status, tc.body })
		res, err := r.Refresh(context.Background(), "ep-1", memPeerOwner)
		if err != nil {
			t.Fatalf("%s: a failed refresh is an error: %v", name, err)
		}
		if res.Changed || res.Card.URL != "https://old.example/rpc" || res.Refresh.Outcome != store.CardRefreshFailed {
			t.Errorf("%s: result = %+v", name, res)
		}
		if !strings.Contains(res.Refresh.Error, tc.want) {
			t.Errorf("%s: error = %q, want it to name %q", name, res.Refresh.Error, tc.want)
		}
		got := st.get("ep-1")
		if string(got.Card) != cardV1 || got.FetchedAt == nil || !got.FetchedAt.Equal(before) {
			t.Errorf("%s: a failed refresh changed the card: %s fetched %v", name, got.Card, got.FetchedAt)
		}
		if got.Refresh == nil || got.Refresh.Outcome != store.CardRefreshFailed || got.Refresh.Error == "" {
			t.Errorf("%s: the failure was not recorded: %+v", name, got.Refresh)
		}
	}
}

// A refreshed card whose work url the guard refuses (a private address) is not cached: the old
// card stays, the same guard registration applies.
func TestRefresherRefusesACardTheGuardWouldNotDial(t *testing.T) {
	st := newMemPeerStore(cardV1)
	r := newTestRefresher(st, func(int) (int, string) {
		return http.StatusOK, `{"name":"p","url":"http://10.0.0.5/rpc"}`
	})
	res, err := r.Refresh(context.Background(), "ep-1", memPeerOwner)
	if err != nil || res.Changed || string(st.get("ep-1").Card) != cardV1 {
		t.Fatalf("a private work url was cached: %+v %v card %s", res, err, st.get("ep-1").Card)
	}
	if res.Refresh.Outcome != store.CardRefreshFailed || !strings.Contains(res.Refresh.Error, "card's url") {
		t.Errorf("refresh = %+v, want a recorded refusal of the card's url", res)
	}
}

// A refresh of a peer that is not the caller's is ErrPeerNotRefreshable, and nothing is fetched.
func TestRefresherIsOwnerScoped(t *testing.T) {
	st := newMemPeerStore(cardV1)
	fetches := 0
	r := newTestRefresher(st, func(int) (int, string) { fetches++; return http.StatusOK, cardV2 })
	if _, err := r.Refresh(context.Background(), "ep-1", "someone-else"); !errors.Is(err, ErrPeerNotRefreshable) {
		t.Errorf("err = %v, want ErrPeerNotRefreshable", err)
	}
	if _, err := r.Refresh(context.Background(), "ep-9", memPeerOwner); !errors.Is(err, ErrPeerNotRefreshable) {
		t.Errorf("unknown peer: err = %v, want ErrPeerNotRefreshable", err)
	}
	if fetches != 0 {
		t.Errorf("a foreign or unknown peer's card was fetched %d time(s)", fetches)
	}
	// The relay's path holds only the endpoint: no owner, same fetch.
	if res, err := r.Refresh(context.Background(), "ep-1", ""); err != nil || !res.Changed {
		t.Errorf("unscoped refresh = %+v, %v", res, err)
	}
}

// The TTL trigger: a card older than the TTL is re-fetched at next use, a fresh one is not, and
// the default TTL is 24h.
func TestRefresherTTLAtNextUse(t *testing.T) {
	st := newMemPeerStore(cardV1)
	r := newTestRefresher(st, func(int) (int, string) { return http.StatusOK, cardV2 })
	r.TTL = time.Hour
	if res, ok := r.EnsureFresh(context.Background(), "ep-1", memPeerOwner); !ok || !res.Changed || string(st.get("ep-1").Card) != cardV2 {
		t.Fatalf("a 48h-old card under a 1h TTL was not refreshed: %+v %v", res, st.get("ep-1").Card)
	}
	fetches := 0
	r.Fetcher = cardFetcher(func(int) (int, string) { fetches++; return http.StatusOK, cardV1 })
	if _, ok := r.EnsureFresh(context.Background(), "ep-1", memPeerOwner); ok || fetches != 0 {
		t.Errorf("a card fetched moments ago was refreshed again (%d fetches)", fetches)
	}
	if DefaultCardTTL != 24*time.Hour {
		t.Errorf("default TTL = %s, want 24h", DefaultCardTTL)
	}
}

// SPEC-0039 REQ "Concurrency Safety": 20 refreshes of one peer race. The stored card is one whole
// card — the one with the newest fetch time — never a mix, and the last successful fetch wins.
func TestRefresherTwentyConcurrentRefreshesKeepOneWholeCard(t *testing.T) {
	st := newMemPeerStore(cardV1)
	var n atomic.Int64
	r := newTestRefresher(st, func(int) (int, string) {
		k := n.Add(1)
		return http.StatusOK, fmt.Sprintf(`{"name":"p%d","url":"https://p%d.example/rpc"}`, k, k)
	})
	const racers = 20
	var wg sync.WaitGroup
	errs := make(chan error, racers)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.Refresh(context.Background(), "ep-1", memPeerOwner); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("refresh: %v", err)
	}
	got := st.get("ep-1")
	var doc struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	}
	if err := json.Unmarshal(got.Card, &doc); err != nil {
		t.Fatalf("the stored card is torn: %s (%v)", got.Card, err)
	}
	// Name and url come from the same document: a mix would pair "p3" with p7.example.
	if doc.Name == "" || doc.URL != "https://"+doc.Name+".example/rpc" {
		t.Errorf("the stored card mixes two fetches: name %q url %q", doc.Name, doc.URL)
	}
	if got.Refresh == nil || got.Refresh.Outcome != store.CardRefreshOK {
		t.Errorf("last refresh = %+v", got.Refresh)
	}
}

// The store, not the in-process coalescing, is what makes it safe: when two fetches are in flight
// across processes and the OLDER one lands last, it is discarded and the newer card stays.
func TestStoreDiscardsAFetchOlderThanTheStoredCard(t *testing.T) {
	st := newMemPeerStore(cardV1)
	now := time.Now()
	if err := st.StoreA2APeerCard(context.Background(), "ep-1", store.AgentCardCache{
		Card: json.RawMessage(cardV2), SourceURL: "http://peer.example/card", FetchedAt: now,
	}); err != nil {
		t.Fatalf("newer write: %v", err)
	}
	err := st.StoreA2APeerCard(context.Background(), "ep-1", store.AgentCardCache{
		Card: json.RawMessage(cardV1), SourceURL: "http://peer.example/card", FetchedAt: now.Add(-time.Minute),
	})
	if !errors.Is(err, store.ErrCardCacheStale) {
		t.Fatalf("older write: err = %v, want ErrCardCacheStale", err)
	}
	if string(st.get("ep-1").Card) != cardV2 {
		t.Errorf("the older fetch overwrote the newer card: %s", st.get("ep-1").Card)
	}
}

// Only a human's successful refresh re-enables a peer the relay disabled (SPEC-0040 REQ-5): the
// refreshes that run on their own — the TTL at use, or after a delivery failure — replace the card
// and leave the disable alone, and a failed manual refresh leaves it alone too.
func TestOnlyAManualSuccessfulRefreshReenablesThePeer(t *testing.T) {
	disable := func(st *memPeerStore) {
		p := st.get("ep-1")
		p.Relay.DisabledReason = store.PeerDisabledConsecutiveFailures
		p.Relay.ConsecutiveFailures = 10
		st.mu.Lock()
		st.peer["ep-1"] = p
		st.mu.Unlock()
	}
	for _, tc := range []struct {
		name       string
		owner      string
		stale      bool // card past the TTL, so EnsureFresh refreshes
		fetchFails bool
		reenabled  bool
	}{
		{name: "manual, good card", owner: memPeerOwner, reenabled: true},
		{name: "manual, failed fetch", owner: memPeerOwner, fetchFails: true},
		{name: "after a delivery failure", owner: ""},
		{name: "past the TTL at use", stale: true},
		// the board and the API's GET pass the owner to scope their reads; that is not a request
		{name: "past the TTL at use on the owner's board", owner: memPeerOwner, stale: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newMemPeerStore(cardV1)
			disable(st)
			answer := func(int) (int, string) { return http.StatusOK, cardV2 }
			if tc.fetchFails {
				answer = func(int) (int, string) { return http.StatusNotFound, "gone" }
			}
			r := newTestRefresher(st, answer)
			r.Now = func() time.Time { return time.Now() }
			var res RefreshResult
			var err error
			if tc.stale {
				res, _ = r.EnsureFresh(context.Background(), "ep-1", tc.owner)
			} else {
				res, err = r.Refresh(context.Background(), "ep-1", tc.owner)
			}
			if err != nil || res.Reenabled != tc.reenabled {
				t.Fatalf("refresh = %+v, %v; want re-enabled %v", res, err, tc.reenabled)
			}
			if got := st.reenabled["ep-1"] > 0; got != tc.reenabled {
				t.Fatalf("re-enable written = %v, want %v", got, tc.reenabled)
			}
			want := store.PeerDisabledConsecutiveFailures
			if tc.reenabled {
				want = ""
			}
			if got := st.get("ep-1").Relay.DisabledReason; got != want {
				t.Fatalf("disabled_reason = %q, want %q", got, want)
			}
		})
	}
}
