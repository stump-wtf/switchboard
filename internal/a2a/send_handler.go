// Governing: ADR-0021 (A2A task-delegation transport), SPEC-0018 REQ "SendMessage Requires a
// Vended Endpoint", REQ "A Task Is a Todo, Not a Parallel Object", REQ "Task-Creation Volume Rate
// Limiting", REQ "Error Handling Standards".
//
// The server half of `message/send`: one A2A message in, one Task out. The handler is a thin
// translator — it resolves the target queue and enforces the endpoint's queue scope at the
// boundary, then rides store.CreateForFriend, the exact backend MCP's create_for verb uses, so an
// A2A-created todo and an MCP-created todo are the same row under the same lease/retry/dedup/
// dead-letter semantics. A per-endpoint token bucket bounds task-creation volume independently of
// SPEC-0010's friend-request quota (which bounds acquiring a grant, not using one).
package a2a

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/store"
)

// SendStore is the slice of the store the SendMessage handler needs; *store.Store satisfies it.
// CreateForFriend is the create_for verb backend (internal/store/friends.go): it resolves the
// friendship behind the presented endpoint, enforces the negotiated verb/queue grant, and mints
// the todo — so SendMessage and MCP's create_for converge on one creation path. CreatePushConfig
// persists the SPEC-0019 push-notification config a request's configuration member carries; the
// endpointID rides along so the store's audit row names the acting vended endpoint, and the delivery
// worker that consumes those rows is a follow-up story.
type SendStore interface {
	CreateForFriend(ctx context.Context, p store.CreateForFriendParams) (store.Todo, bool, error)
	CreatePushConfig(ctx context.Context, endpointID, taskID, url, token string, auth []byte) (store.PushConfig, error)
}

// SendLimiter is the per-vended-endpoint token bucket bounding SendMessage volume (SPEC-0018 REQ
// "Task-Creation Volume Rate Limiting"). The bucket is keyed by endpoint id: the two quotas bound
// different things — SPEC-0010's friend-request quota bounds how fast a grant is acquired, this one
// bounds how fast an already-approved endpoint creates work — so a legitimately busy, approved
// relationship is never choked by the acquisition throttle, and a flooding one is caught by a
// dedicated knob. Safe for concurrent use.
type SendLimiter struct {
	mu      sync.Mutex
	buckets map[string]*sendBucket
	rate    float64 // tokens refilled per second
	burst   float64 // bucket capacity
	last    time.Time
	now     func() time.Time
}

type sendBucket struct {
	tokens float64
	seen   time.Time
}

// NewSendLimiter builds a limiter allowing `burst` todos immediately and refilling at `rps` per
// second. Values below 1 resolve to 1 so a hand-built Config cannot produce a zero-capacity bucket
// that throttles everything.
func NewSendLimiter(rps, burst float64) *SendLimiter {
	if rps < 1 {
		rps = 1
	}
	if burst < 1 {
		burst = 1
	}
	return &SendLimiter{buckets: map[string]*sendBucket{}, rate: rps, burst: burst, now: time.Now}
}

// SetClock swaps the limiter's clock (production stays on time.Now). A test installing a frozen or
// stepped clock decides a burst by bucket arithmetic alone, deterministically.
func (l *SendLimiter) SetClock(now func() time.Time) {
	l.mu.Lock()
	l.now = now
	l.mu.Unlock()
}

// allow reports whether endpoint key may create a task now, consuming one token when it does.
func (l *SendLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	// Prune buckets idle for more than a minute, at most once per minute, so the map cannot grow
	// unboundedly with endpoint ids (the same bounded-growth posture as the other limiters).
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
		b = &sendBucket{tokens: l.burst}
		l.buckets[key] = b
	}
	if !b.seen.IsZero() {
		b.tokens += now.Sub(b.seen).Seconds() * l.rate
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
	}
	b.seen = now
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}

// NewSendMessageHandler builds the `message/send` method handler. It decodes the request, resolves
// the target queue (the message's contextId, or the endpoint's sole scoped queue when it has
// exactly one), meters the call against the per-endpoint token bucket, and creates the todo through
// store.CreateForFriend — the same backend MCP's create_for uses — then answers with the todo
// projected as an A2A Task (SPEC-0018: id is the todo's id, status `submitted`).
//
// The message's own messageId doubles as the idempotency key: the agent relay keeps one message id
// stable across a relay's attempts, so a retried handoff dedups against the first attempt without
// the caller carrying a separate key, and an absent messageId opts out of dedup entirely, matching
// create_for's empty-key behavior. CreateForFriend namespaces the key by friendship, so two friends
// granted the same queue never collide in the dedup namespace.
//
// A `configuration.pushNotificationConfig` the request carries is SSRF-validated through the shared
// guard BEFORE the todo is created — a bad URL fails the call fast and is never persisted — then
// stored for the task via CreatePushConfig. `configuration.historyLength` bounds the projected
// Task's history with GetTask's semantics (unset = no limit, 0 = none, N = the N most recent).
// `returnImmediately` needs no behavior here: task creation is synchronous and the Task is already
// returned without waiting for completion. `acceptedOutputModes` is not projected: the todo payload
// is opaque JSON, so every mode is equally acceptable.
func NewSendMessageHandler(st SendStore, log *slog.Logger, guard *push.Validator, limiter *SendLimiter) methodHandler {
	return func(w http.ResponseWriter, r *http.Request, ep store.AuthEndpoint, req rpcRequest) (any, error) {
		ctx := r.Context()
		p, err := decodeSendParams(req.Params)
		if err != nil {
			return nil, err
		}
		if p.Configuration != nil && p.Configuration.HistoryLength != nil && *p.Configuration.HistoryLength < 0 {
			return nil, &RPCError{Code: CodeInvalidParams, Message: "configuration.historyLength must not be negative"}
		}

		// Queue resolution at the boundary, mirroring the MCP surface's list_todos: an explicit
		// queue must sit inside the endpoint's scope; an implicit one is only unambiguous when the
		// endpoint is scoped to exactly one queue.
		queue := strings.TrimSpace(p.Message.ContextID)
		if queue != "" && !hasScopeList(ep.ScopeQueues, queue) {
			return nil, &RPCError{Code: CodeInvalidRequest, Message: "forbidden: queue " + queue + " is not in this endpoint's scope"}
		}
		if queue == "" {
			switch len(ep.ScopeQueues) {
			case 1:
				queue = ep.ScopeQueues[0]
			case 0:
				return nil, &RPCError{Code: CodeInvalidParams, Message: "this endpoint is scoped to no queues; the message must name its target queue via contextId"}
			default:
				return nil, &RPCError{Code: CodeInvalidParams, Message: "this endpoint is scoped to multiple queues; the message must name its target queue via contextId"}
			}
		}

		// The per-endpoint token bucket. Rejections carry the rate-limit sentinel, which maps to
		// the stable -32000 code and an HTTP 429; the Warn line below names the endpoint and queue
		// so the limit is diagnosable apart from the surface's other 429s.
		if limiter != nil && !limiter.allow(ep.ID) {
			log.Warn("a2a sendmessage throttled", "slug", ep.Slug, "queue", queue)
			return nil, fmt.Errorf("message/send: endpoint %s: %w", ep.Slug, ErrRateLimited)
		}

		title, payload, err := projectMessageParts(p.Message)
		if err != nil {
			return nil, err
		}

		// The push config rides the request's configuration member. Validate the URL through the
		// shared SSRF guard before the todo exists, so a bad URL fails the call fast (SPEC-0019's
		// fail-fast-at-registration rule) and an unparseable one is never persisted.
		var pushCfg *PushNotificationConfig
		if p.Configuration != nil {
			pushCfg = p.Configuration.PushNotificationConfig
		}
		if pushCfg != nil {
			if strings.TrimSpace(pushCfg.URL) == "" {
				return nil, &RPCError{Code: CodeInvalidParams, Message: "the push notification config requires a url"}
			}
			if guard != nil {
				if err := guard.Validate(ctx, pushCfg.URL); err != nil {
					return nil, &RPCError{Code: CodeInvalidParams, Message: "push notification config url rejected: " + push.PublicReason(err)}
				}
			}
		}

		// The work is just a todo: CreateForFriend resolves the friendship behind this endpoint,
		// enforces the negotiated verb/queue grant, and mints the row attributed to the requesting
		// persona — the identical path MCP's create_for rides.
		todo, _, err := st.CreateForFriend(ctx, store.CreateForFriendParams{
			EndpointID:     ep.ID,
			Queue:          queue,
			Intent:         "create_for",
			Title:          title,
			Payload:        payload,
			IdempotencyKey: p.Message.MessageID,
		})
		if err != nil {
			return nil, mapSendStoreErr(err)
		}

		if pushCfg != nil {
			if _, err := st.CreatePushConfig(ctx, ep.ID, todo.ID, pushCfg.URL, pushCfg.Token, pushCfg.Authentication); err != nil {
				return nil, fmt.Errorf("message/send: store push config: %w", err)
			}
		}

		task := TaskFromTodo(todo)
		if p.Configuration != nil && p.Configuration.HistoryLength != nil {
			if n := *p.Configuration.HistoryLength; n == 0 {
				task.History = nil
			} else if n < len(task.History) {
				task.History = task.History[len(task.History)-n:]
			}
		}
		return task, nil
	}
}

// decodeSendParams decodes the JSON-RPC params member. Absent params are legal — a bare
// message/send with an empty object — and decode to the zero SendParams.
func decodeSendParams(params json.RawMessage) (SendParams, error) {
	var p SendParams
	if len(bytes.TrimSpace(params)) == 0 {
		return p, nil
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return p, &RPCError{Code: CodeInvalidParams, Message: "invalid params: " + err.Error()}
	}
	return p, nil
}

// projectMessageParts extracts the todo's title and payload from an A2A message. Text parts become
// the title, joined with single spaces so a multi-part message stays one legible line; the first
// data part becomes the payload verbatim (the todo payload is opaque JSON, so it is stored exactly
// as sent and projected back by TaskFromTodo). Any other part kind is refused rather than silently
// dropped: the Part wire shape carries text and data only.
func projectMessageParts(m Message) (title string, payload []byte, err error) {
	var texts []string
	for _, part := range m.Parts {
		switch part.Kind {
		case "text":
			if t := strings.TrimSpace(part.Text); t != "" {
				texts = append(texts, t)
			}
		case "data":
			if payload == nil && len(part.Data) > 0 {
				if !json.Valid(part.Data) {
					return "", nil, &RPCError{Code: CodeInvalidParams, Message: "the data part is not valid JSON"}
				}
				payload = part.Data
			}
		default:
			return "", nil, &RPCError{
				Code:    CodeInvalidParams,
				Message: "unsupported part kind: message/send accepts text and data parts",
			}
		}
	}
	return strings.Join(texts, " "), payload, nil
}

// mapSendStoreErr maps CreateForFriend's store outcomes onto the A2A error shape: the two friendship
// conditions are forbidden (a valid credential whose grant does not cover the call), anything else is
// an internal failure wrapped with the call's context so the dispatch boundary can log the chain.
func mapSendStoreErr(err error) error {
	switch {
	case errors.Is(err, store.ErrFriendshipInactive):
		return &RPCError{Code: CodeInvalidRequest, Message: "forbidden: no active friendship backs this endpoint"}
	case errors.Is(err, store.ErrIntentNotNegotiated):
		return &RPCError{Code: CodeInvalidRequest, Message: "forbidden: the verb or queue is outside this endpoint's negotiated grant"}
	default:
		return fmt.Errorf("message/send: create todo: %w", err)
	}
}

// hasScopeList reports whether v is in set (small linear scan, the same posture as the MCP
// surface's scope helper).
func hasScopeList(set []string, v string) bool {
	for _, s := range set {
		if s == v {
			return true
		}
	}
	return false
}
