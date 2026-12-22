// Governing: ADR-0059 (external A2A agents register by agent card), SPEC-0039 REQ "Card Cache and
// Refresh", REQ "Concurrency Safety"
//
// One refresher, three triggers: the human's explicit refresh, a card staler than the TTL at next
// use, and a delivery failure against the peer. Every trigger runs the SAME path: the stored card
// URL goes through the guarded fetch again (with the peer's stored descriptor), the new card's work
// url is checked against the same guard, and the result is written through the store's
// stale-discarding write. A failed refresh writes only the outcome: the old card, its source URL
// and its fetch time stay, so the peer keeps serving.
//
// Concurrency: refreshes of one peer are coalesced in-process (one fetch at a time per endpoint)
// and made safe across processes by the store, which discards a fetch older than the card it holds.
// The last successful fetch wins and no reader sees a torn card.
//
// @joestump 12/21/2026 - NewPeerAuth takes the oidc descriptor's client id and token url (#679).
package a2a

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/store"
)

// DefaultCardTTL is how long a cached card is served before the next use re-fetches it.
const DefaultCardTTL = 24 * time.Hour

// ErrPeerNotRefreshable is a refresh asked of something that is not the caller's a2a peer: unknown
// id, another human's, or not an a2a endpoint. The same answer in every case.
var ErrPeerNotRefreshable = errors.New("a2a: no such peer to refresh")

// PeerCardStore is the store slice the refresher uses. ownerHumanID scopes every read and write
// when non-empty; empty means the caller already holds the endpoint by id (the relay after a
// delivery failure). *store.Store satisfies it.
type PeerCardStore interface {
	// PeerForRefresh returns the peer and its owner.
	PeerForRefresh(ctx context.Context, endpointID, ownerHumanID string) (store.A2APeer, error)
	// OpenPeerAuth opens the descriptor for the fetch; a peer with none returns a zero secret.
	OpenPeerAuth(ctx context.Context, endpointID string) (store.PeerAuthSecret, error)
	// StoreA2APeerCard replaces the card, discarding a fetch older than the stored one.
	StoreA2APeerCard(ctx context.Context, endpointID string, cache store.AgentCardCache) error
	// RecordA2APeerCardRefreshFailure records a failed refresh, leaving the card in place.
	RecordA2APeerCardRefreshFailure(ctx context.Context, endpointID string, refresh store.CardRefresh) error
	// ReenableA2APeerRelay lifts the relay's disable of a peer (SPEC-0040 REQ-5).
	ReenableA2APeerRelay(ctx context.Context, endpointID string) error
}

// RefreshResult is how one refresh went. On failure Changed is false and Error is the caller-safe
// reason (never a URL, an address, a body or a secret); the peer keeps its old card.
type RefreshResult struct {
	EndpointID string
	// Changed: the card was replaced by a newer fetch.
	Changed bool
	// Card is the projection of the card now stored: the new one, or the old one after a failure.
	Card PeerCard
	// Refresh is the outcome, as the listings show it.
	Refresh store.CardRefresh
	// Reenabled: this refresh was a human's (refresh_a2a_peer, the API's POST) and it lifted the
	// relay's disable of the peer (SPEC-0040 REQ-5). A refresh that runs on its own — the TTL at
	// use, or a delivery failure — never re-enables: only a successful manual action does.
	Reenabled bool
}

// Refresher re-fetches peers' cards. Construct it once and share it; it is safe for concurrent use.
type Refresher struct {
	// Fetcher is the guarded fetch. Nil is refused: there is no unguarded refresh.
	Fetcher *CardFetcher
	// Store is the peer card cache.
	Store PeerCardStore
	// WorkGuard validates a refreshed card's work `url`, the same guard registration applies. Nil
	// skips that check only when the fetcher has no validator either; wire one.
	WorkGuard *push.Validator
	// TTL is how stale a card may be before its next use refreshes it. Zero is DefaultCardTTL.
	TTL time.Duration
	// Log receives ids and outcomes only — never a card URL or a reason's underlying detail.
	Log *slog.Logger
	// Now is the clock; nil is time.Now.
	Now func() time.Time

	mu       sync.Mutex
	inflight map[string]*inflightRefresh
}

type inflightRefresh struct {
	done chan struct{}
	res  RefreshResult
	err  error
}

func (r *Refresher) ttl() time.Duration {
	if r.TTL > 0 {
		return r.TTL
	}
	return DefaultCardTTL
}

func (r *Refresher) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Refresh re-fetches one peer's card now and waits for the outcome. Refreshes of the same peer
// started concurrently in this process share one fetch. A failed fetch is NOT an error: it comes
// back as Refresh.Outcome = failed, the old card is kept, and the peer keeps serving. An error is
// only a peer that cannot be refreshed at all (ErrPeerNotRefreshable) or a store failure.
func (r *Refresher) Refresh(ctx context.Context, endpointID, ownerHumanID string) (RefreshResult, error) {
	return r.shared(ctx, endpointID, ownerHumanID, true)
}

// shared is Refresh and EnsureFresh under one in-flight fetch per peer. manual says whether a
// successful fetch may re-enable a peer the relay disabled; only Refresh's passes true.
func (r *Refresher) shared(ctx context.Context, endpointID, ownerHumanID string, manual bool) (RefreshResult, error) {
	if r.Store == nil || r.Fetcher == nil {
		return RefreshResult{}, errors.New("a2a: card refresher is not configured")
	}
	r.mu.Lock()
	if r.inflight == nil {
		r.inflight = map[string]*inflightRefresh{}
	}
	if call, ok := r.inflight[endpointID]; ok {
		r.mu.Unlock()
		select {
		case <-call.done:
			res, err := call.res, call.err
			// A human's refresh that joined one already in flight was fetched without the
			// re-enable (the starter was not a manual refresh): a successful card is still the
			// manual action's outcome, so lift the disable here rather than report it unfetched.
			if manual && ownerHumanID != "" && err == nil && res.Changed && !res.Reenabled {
				if rerr := r.reenable(ctx, endpointID); rerr == nil {
					res.Reenabled = true
				}
			}
			return res, err
		case <-ctx.Done():
			return RefreshResult{}, ctx.Err()
		}
	}
	call := &inflightRefresh{done: make(chan struct{})}
	r.inflight[endpointID] = call
	r.mu.Unlock()

	call.res, call.err = r.refresh(ctx, endpointID, ownerHumanID, manual)
	close(call.done)
	r.mu.Lock()
	delete(r.inflight, endpointID)
	r.mu.Unlock()
	return call.res, call.err
}

// EnsureFresh refreshes the peer's card when it is staler than the TTL, at this use. It never
// fails the use: a peer that cannot be read or refreshed is simply not refreshed.
func (r *Refresher) EnsureFresh(ctx context.Context, endpointID, ownerHumanID string) (RefreshResult, bool) {
	if r == nil || r.Store == nil || r.Fetcher == nil {
		return RefreshResult{}, false
	}
	peer, err := r.Store.PeerForRefresh(ctx, endpointID, ownerHumanID)
	if err != nil || peer.FetchedAt == nil {
		return RefreshResult{}, false
	}
	if r.now().Sub(*peer.FetchedAt) < r.ttl() {
		return RefreshResult{}, false
	}
	// The TTL refresh at use is never the manual action that re-enables a disabled peer (SPEC-0040
	// REQ-5), whoever's page or listing triggered it: ownerHumanID only scopes the reads here.
	res, err := r.shared(ctx, endpointID, ownerHumanID, false)
	return res, err == nil
}

// manual is the re-enable switch: true only for Refresh, the request behind refresh_a2a_peer.
func (r *Refresher) refresh(ctx context.Context, endpointID, ownerHumanID string, manual bool) (RefreshResult, error) {
	peer, err := r.Store.PeerForRefresh(ctx, endpointID, ownerHumanID)
	if errors.Is(err, store.ErrNotFound) {
		return RefreshResult{}, ErrPeerNotRefreshable
	}
	if err != nil {
		return RefreshResult{}, fmt.Errorf("a2a: refresh peer card: %w", err)
	}
	// A cached card that no longer projects yields the zero projection: the listing omits it.
	old, _ := ProjectPeerCard(peer.Card)
	auth, err := r.Store.OpenPeerAuth(ctx, peer.EndpointID)
	if err != nil {
		// A peer with no descriptor returns a zero secret; only a missing cipher or a gone peer err.
		return RefreshResult{}, fmt.Errorf("a2a: refresh peer card: open peer auth: %w", err)
	}
	descriptor, err := NewPeerAuth(auth.Scheme, auth.Header, auth.Secret, auth.ClientID, auth.TokenURL)
	if err != nil {
		return RefreshResult{}, fmt.Errorf("a2a: refresh peer card: %w", err)
	}

	fetched, err := r.Fetcher.Fetch(ctx, peer.SourceURL, descriptor)
	if err == nil {
		// The refreshed card's work url is a relay target: refuse one the guard would never dial,
		// exactly as registration does, and keep the old card rather than caching a bad target.
		if r.WorkGuard != nil {
			if gerr := r.WorkGuard.Validate(ctx, fetched.Card.URL); gerr != nil {
				err = &cardFetchError{ErrPeerCardRefused, "the card's url " + peerTargetReason(gerr)}
			}
		}
	}
	now := r.now().UTC()
	if err != nil {
		refresh := store.CardRefresh{At: now, Outcome: store.CardRefreshFailed, Error: PublicReason(err)}
		if rerr := r.Store.RecordA2APeerCardRefreshFailure(ctx, peer.EndpointID, refresh); rerr != nil && !errors.Is(rerr, store.ErrNotFound) {
			return RefreshResult{}, fmt.Errorf("a2a: refresh peer card: record failure: %w", rerr)
		}
		r.log().Warn("a2a peer card refresh failed", "endpoint_id", peer.EndpointID, "class", cardFailureClass(err))
		return RefreshResult{EndpointID: peer.EndpointID, Card: old, Refresh: refresh}, nil
	}

	cache := store.AgentCardCache{
		Card: fetched.Raw, SourceURL: fetched.SourceURL, FetchedAt: fetched.FetchedAt,
		Refresh: &store.CardRefresh{At: now, Outcome: store.CardRefreshOK},
	}
	if werr := r.Store.StoreA2APeerCard(ctx, peer.EndpointID, cache); werr != nil {
		if errors.Is(werr, store.ErrCardCacheStale) {
			// A fetch that started later already landed: the stored card is newer, so it wins.
			if cur, cerr := r.Store.PeerForRefresh(ctx, peer.EndpointID, ownerHumanID); cerr == nil {
				if c, perr := ProjectPeerCard(cur.Card); perr == nil {
					old = c
				}
				if cur.Refresh != nil {
					return RefreshResult{EndpointID: peer.EndpointID, Card: old, Refresh: *cur.Refresh}, nil
				}
			}
			return RefreshResult{EndpointID: peer.EndpointID, Card: old}, nil
		}
		return RefreshResult{}, fmt.Errorf("a2a: refresh peer card: %w", werr)
	}
	r.log().Info("a2a peer card refreshed", "endpoint_id", peer.EndpointID)
	res := RefreshResult{EndpointID: peer.EndpointID, Changed: true, Card: fetched.Card, Refresh: *cache.Refresh}
	// A peer the relay disabled is re-enabled by a SUCCESSFUL manual refresh and nothing else
	// (SPEC-0040 REQ-5): manual and ownerHumanID are set only when a human asked. The write comes after the
	// card's, so a peer is never re-enabled onto a card the refresh failed to replace.
	if manual && ownerHumanID != "" {
		if err := r.reenable(ctx, peer.EndpointID); err != nil {
			return RefreshResult{}, fmt.Errorf("a2a: refresh peer card: re-enable relay: %w", err)
		}
		res.Reenabled = true
	}
	return res, nil
}

// reenable lifts the relay's disable of a peer after its card was successfully replaced.
func (r *Refresher) reenable(ctx context.Context, endpointID string) error {
	if err := r.Store.ReenableA2APeerRelay(ctx, endpointID); err != nil {
		return err
	}
	r.log().Info("a2a peer relay re-enabled by refresh", "endpoint_id", endpointID)
	return nil
}

func (r *Refresher) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

// cardFailureClass is the fetch failure's class, for a log line: never the error's own text.
func cardFailureClass(err error) string {
	switch {
	case errors.Is(err, ErrPeerCardRefused):
		return "refused"
	case errors.Is(err, ErrPeerCardInvalid):
		return "invalid"
	case errors.Is(err, ErrPeerAuthRejected):
		return "auth_rejected"
	case errors.Is(err, ErrPeerCardUnreachable):
		return "unreachable"
	}
	return "unreachable"
}

// peerTargetReason is the caller-safe reason a target the guard refused (never an address or URL).
func peerTargetReason(err error) string {
	if errors.Is(err, push.ErrResolve) {
		return "host could not be resolved"
	}
	return push.PublicReason(err)
}
