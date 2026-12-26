package relay

// The callback route (SPEC-0040 REQ-3): `POST /relay/{token}`, the address the message/send's push
// config points the peer at. It is switchboard's own route, token-gated per relay: the 128-bit token
// in the path is the credential (ADR-0012's ingest-URL pattern), exactly like a self-managed
// webhook's, and no session, cookie or bearer is consulted.
//
//   - Authentication: the token's SHA-256 is looked up through the store (RelayTodoByToken), so a
//     callback finds its todo on any instance and after a restart. An unknown token is 404 with the
//     router's own not-found body: it says nothing about whether anything exists, and a store
//     failure is 500 for known and unknown tokens alike.
//   - Input: one JSON value in the A2A StreamResponse shapes, decoded with unknown members refused
//     (a2a.DecodeFrame), bounded at 256 KiB by http.MaxBytesReader before a byte is parsed.
//   - Application: the store applies the frame under the relay's claim in one transaction, with
//     its audit row (store.ApplyRelayFrame, REQ-10). A frame the claim cannot satisfy is 409.
//   - Rate limit: a token bucket per token (keyed by its hash, so the bucket map never holds a
//     token), applied before the lookup so a wrong token is throttled exactly like a right one.
//   - Logging: ids and outcome only. The token, the callback URL and the body never reach a log
//     line, and nothing from the peer is rendered anywhere: the route answers JSON.
//
// Governing: ADR-0060 ("The push callback is switchboard's own route, token-gated per relay"),
// SPEC-0040 REQ-1, REQ-3, REQ-8; design.md "The push callback is switchboard's own route".

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/store"
)

// Fixed wire constants (SPEC-0040 REQ-3, its Security Checklist).
const (
	// CallbackMountPath is where the router mounts the route; the token follows it.
	CallbackMountPath = "/relay"
	// MaxCallbackBodyBytes bounds a frame: 256 KiB, the A2A surface's body limit (SPEC-0018).
	MaxCallbackBodyBytes = 256 << 10
	// MaxStatusMessageBytes is how much of a frame's status message text is kept: the attempt
	// summary's bound, since the text rides the attempt's report.
	MaxStatusMessageBytes = store.AttemptSummaryMax
	// CallbackRPS and CallbackBurst bound one token's frame rate: 10/s with a burst of 30 is far
	// above any peer's task-state rate and caps a chatty or hostile one.
	CallbackRPS   = 10.0
	CallbackBurst = 30.0
)

// CallbackStore is the slice of the store the route needs. *store.Store satisfies it.
type CallbackStore interface {
	// RelayTodoByToken resolves a token's hash to its todo; ErrNotFound for every unknown value.
	RelayTodoByToken(ctx context.Context, tokenHash string) (store.Todo, error)
	// RelayPeer resolves the peer endpoint, for the lease a progress frame extends.
	RelayPeer(ctx context.Context, endpointID string) (store.RelayPeer, error)
	// ApplyRelayFrame applies a frame under the relay's claim, with its audit row.
	ApplyRelayFrame(ctx context.Context, endpointID, id, owner string, f store.RelayFrame, ttl time.Duration) (store.RelayFrameResult, error)
}

// CallbackOptions configure the route. Store is required; the rest default and exist so tests can
// run fast.
type CallbackOptions struct {
	Store CallbackStore
	Log   *slog.Logger
	// ClaimTTL overrides the lease a progress frame extends; 0 is the endpoint's default.
	ClaimTTL time.Duration
	// RPS and Burst override the per-token limiter.
	RPS, Burst float64
	// now is the limiter's clock; a test swaps it for a frozen or stepped one.
	now func() time.Time
}

// Callback is the relay's callback route.
type Callback struct {
	opts    CallbackOptions
	log     *slog.Logger
	limiter *frameLimiter
}

// NewCallback builds the route; Routes mounts it.
func NewCallback(o CallbackOptions) *Callback {
	if o.RPS <= 0 {
		o.RPS = CallbackRPS
	}
	if o.Burst <= 0 {
		o.Burst = CallbackBurst
	}
	log := o.Log
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Callback{opts: o, log: log, limiter: newFrameLimiter(o.RPS, o.Burst, o.now)}
}

// Routes is the router to mount at CallbackMountPath. Only POST /{token} exists: every other
// method on the path is 405 and nothing under the mount is public.
func (c *Callback) Routes() http.Handler {
	r := chi.NewRouter()
	r.Use(c.headers)
	r.Post("/{token}", c.serve)
	return r
}

// headers pins the SPEC-0040 "Security Headers": a JSON API that embeds nothing.
func (c *Callback) headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

// callbackResponse is the route's answer: what the frame did, and the todo's state after it.
type callbackResponse struct {
	Outcome   string `json:"outcome"`
	TodoState string `json:"todo_state"`
}

// serve handles one frame.
func (c *Callback) serve(w http.ResponseWriter, r *http.Request) {
	// The throttle is keyed by the token's hash and runs before the lookup, so it treats a wrong
	// token exactly like a right one and its bucket map never holds a credential.
	hash := cred.Hash(chi.URLParam(r, "token"))
	if !c.limiter.allow(hash) {
		w.Header().Set("Retry-After", c.limiter.retryAfter())
		c.write(w, http.StatusTooManyRequests, callbackResponse{Outcome: "rate_limited"})
		return
	}
	todo, err := c.opts.Store.RelayTodoByToken(r.Context(), hash)
	if errors.Is(err, store.ErrNotFound) {
		// The router's own not-found answer, body and status, so this is indistinguishable from
		// a path that was never a route. Nothing about the token is logged.
		http.NotFound(w, r)
		return
	}
	if err != nil {
		c.log.Error("agent relay callback: resolve token", "err", err)
		c.write(w, http.StatusInternalServerError, callbackResponse{Outcome: "error"})
		return
	}
	// Bounded before a byte is parsed: a declared-oversize body is refused up front and a chunked
	// one through http.MaxBytesReader.
	if r.ContentLength > MaxCallbackBodyBytes {
		c.write(w, http.StatusRequestEntityTooLarge, callbackResponse{Outcome: "too_large"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxCallbackBodyBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			c.log.Warn("agent relay callback frame refused", "endpoint", todo.EndpointID, "todo", todo.ID, "reason", "too_large")
			c.write(w, http.StatusRequestEntityTooLarge, callbackResponse{Outcome: "too_large"})
			return
		}
		c.write(w, http.StatusBadRequest, callbackResponse{Outcome: "unreadable"})
		return
	}
	frame, err := a2a.DecodeFrame(body)
	if err != nil {
		c.log.Warn("agent relay callback frame refused", "endpoint", todo.EndpointID, "todo", todo.ID, "reason", "invalid")
		c.write(w, http.StatusBadRequest, callbackResponse{Outcome: "invalid_frame"})
		return
	}
	res, err := c.opts.Store.ApplyRelayFrame(r.Context(), todo.EndpointID, todo.ID, RelayClaimant,
		storeFrame(frame), claimTTLFor(r.Context(), c.opts.Store, todo.EndpointID, c.opts.ClaimTTL))
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		c.log.Error("agent relay callback: apply frame", "endpoint", todo.EndpointID, "todo", todo.ID, "err", err)
		c.write(w, http.StatusInternalServerError, callbackResponse{Outcome: "error"})
		return
	}
	status := http.StatusOK
	if res.Outcome == store.RelayFrameNotHeld {
		// REQ-1: a frame that cannot satisfy the claim is answered 409, recorded, and leaves the
		// todo alone; the lease reaper recovers it.
		status = http.StatusConflict
	}
	c.log.Info("agent relay callback frame", "endpoint", todo.EndpointID, "todo", todo.ID, "kind", frame.Kind,
		"state", string(frame.State), "outcome", string(res.Outcome))
	c.write(w, status, callbackResponse{Outcome: string(res.Outcome), TodoState: res.Todo.State})
}

func (c *Callback) write(w http.ResponseWriter, status int, v callbackResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		c.log.Error("agent relay callback: encode response", "err", err)
	}
}

// storeFrame folds a decoded frame into what the store records. The status message's text is the
// frame's text parts joined, clipped at MaxStatusMessageBytes on a rune boundary; artifacts are
// the frame's, as JSON.
func storeFrame(f a2a.Frame) store.RelayFrame {
	msg := ""
	if f.Message != nil {
		for _, p := range f.Message.Parts {
			if p.Kind == "text" && p.Text != "" {
				if msg != "" {
					msg += "\n"
				}
				msg += p.Text
			}
		}
	}
	clipped, _ := store.ClipSummary(msg)
	return store.RelayFrame{Kind: f.Kind, State: string(f.State), TaskID: f.TaskID, Message: clipped, Artifacts: f.ArtifactsJSON()}
}

// frameLimiter is a per-key token bucket (the server's rateLimiter shape, kept here so the relay
// package owns its own throttle). Keys arrive already hashed.
type frameLimiter struct {
	mu      sync.Mutex
	buckets map[string]*frameBucket
	rate    float64
	burst   float64
	last    time.Time
	now     func() time.Time
}

type frameBucket struct {
	tokens float64
	seen   time.Time
}

func newFrameLimiter(rps, burst float64, now func() time.Time) *frameLimiter {
	if now == nil {
		now = time.Now
	}
	return &frameLimiter{buckets: map[string]*frameBucket{}, rate: rps, burst: burst, now: now}
}

// allow reports whether key may proceed, consuming a token when it does. Buckets idle for a minute
// are evicted at most once a minute, so one bucket per token cannot grow the map without bound.
func (l *frameLimiter) allow(key string) bool {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	if now.Sub(l.last) >= time.Minute {
		l.last = now
		for k, b := range l.buckets {
			if now.Sub(b.seen) > time.Minute {
				delete(l.buckets, k)
			}
		}
	}
	b := l.buckets[key]
	if b == nil {
		b = &frameBucket{tokens: l.burst}
		l.buckets[key] = b
	}
	if !b.seen.IsZero() {
		b.tokens = min(b.tokens+now.Sub(b.seen).Seconds()*l.rate, l.burst)
	}
	b.seen = now
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}

// retryAfter is whole seconds until a token exists again.
func (l *frameLimiter) retryAfter() string { return strconv.Itoa(int(1/l.rate) + 1) }
