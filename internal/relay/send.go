// The sender half of the worker (SPEC-0040 REQ-2): one attempt is one A2A JSON-RPC `message/send`
// POST to the peer's card `url`, carrying the work item and the push config that points the peer's
// task-state frames back at switchboard's callback route.
//
//   - Dial rules: the card `url` is re-validated by the SSRF guard immediately before every dial
//     and the connection is pinned to the addresses that resolution approved. No redirects are
//     followed. The response is read to 64 KiB and discarded; only a Task id is kept.
//   - Authentication: the peer's stored auth descriptor, applied through a2a.ApplyPeerAuth.
//   - Classification: a guard refusal is ErrRejectedSSRF (nothing dialled, never retried); a host
//     that does not resolve, a transport failure and a timeout are the worker's network and
//     timeout classes; a TLS failure is ErrTLS.
//
// Nothing here logs: the worker logs the attempt with ids only. A transport error's text quotes
// the request URL, so every error returned carries the class and never the cause's text.
//
// Governing: ADR-0060, SPEC-0040 REQ-2, REQ-8; SPEC-0039 REQ "Peer Auth Descriptor"; design.md
// "A slow responder is a timeout".

package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/buildinfo"
	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/push"
	"github.com/stump-wtf/switchboard/internal/store"
)

// Fixed wire constants (SPEC-0040 REQ-2).
const (
	// MaxResponseBytes is how much of a peer's response is read before it is discarded.
	MaxResponseBytes = 64 << 10
	// MaxCardURLLen is the longest card `url` the relay dials.
	MaxCardURLLen = 2048
	// CallbackRoutePath is the callback route's prefix; the per-relay token follows it. The route
	// itself is #649.
	CallbackRoutePath = "/relay/"
)

// SendStore is the slice of the store the sender needs. *store.Store satisfies it.
type SendStore interface {
	// RelayPeerAuth opens the peer's auth descriptor; a peer with none returns a zero secret.
	RelayPeerAuth(ctx context.Context, endpointID string) (store.PeerAuthSecret, error)
	// SetRelayCallback records the callback token's hash and, once known, the peer's Task id.
	SetRelayCallback(ctx context.Context, endpointID, id, tokenHash, taskID string) error
}

// Poster is the message/send Sender the worker is built with. Validator and Store are required;
// the rest exist so tests can reach a local listener after the guard approved an address. It is
// safe for concurrent use.
type Poster struct {
	// Validator is the shared SSRF guard: HTTPS unless PushAllowHTTP, the allowlist, switchboard's
	// own listen addresses.
	Validator *push.Validator
	// Store resolves the peer's auth descriptor and records what the attempt produced.
	Store SendStore
	// CallbackBaseURL is switchboard's externally-reachable base URL; the callback the peer is
	// given is CallbackBaseURL + /relay/{token}.
	CallbackBaseURL string
	// Connect opens the TCP connection to one "ip:port" the guard already approved. Nil is a
	// plain dialer.
	Connect func(ctx context.Context, network, addr string) (net.Conn, error)
	// TLSConfig, when set, is the TLS configuration for the peer dial. Nil verifies normally.
	TLSConfig *tls.Config
}

// dataPart is the work item the message carries (SPEC-0040 REQ-2): everything the doorbell's meta
// names plus the routing trace, the work order, the attempt and the payload. Field names are
// snake_case, as the doorbell's and the notify hook's are.
type dataPart struct {
	TodoID       string          `json:"todo_id"`
	Queue        string          `json:"queue"`
	Kind         string          `json:"kind,omitempty"`
	Source       string          `json:"source,omitempty"`
	Title        string          `json:"title"`
	Summary      string          `json:"summary"`
	MessageID    string          `json:"message_id"`
	RoutingTrace json.RawMessage `json:"routing_trace,omitempty"`
	WorkOrder    json.RawMessage `json:"work_order,omitempty"`
	// Attempt is the todo's attempt count as of the claim: 1 on creation, higher on a re-run.
	Attempt int `json:"attempt"`
	// RelayAttempt is which attempt of this relay carried the message, 1-based.
	RelayAttempt int             `json:"relay_attempt"`
	SentAt       string          `json:"sent_at"`
	Payload      json.RawMessage `json:"payload"`
}

// backlogItemPart is one todo a backlog names (SPEC-0040 REQ-6): its identifiers and title, its
// attempt, and its own callback — the push config that todo's frames go to, so a frame for one
// todo of a backlog resolves to that todo alone.
type backlogItemPart struct {
	TodoID        string `json:"todo_id"`
	Queue         string `json:"queue"`
	Title         string `json:"title"`
	Attempt       int    `json:"attempt"`
	CallbackURL   string `json:"callback_url"`
	CallbackToken string `json:"callback_token"`
}

// backlogDataPart is a backlog relay's data part: count first, then the queues and the todos. No
// payload, work order or routing trace rides it.
type backlogDataPart struct {
	Pending      int               `json:"pending"`
	Queues       []string          `json:"queues"`
	Reason       string            `json:"reason"`
	ChangedAt    string            `json:"changed_at"`
	MessageID    string            `json:"message_id"`
	RelayAttempt int               `json:"relay_attempt"`
	SentAt       string            `json:"sent_at"`
	Todos        []backlogItemPart `json:"todos"`
}

// buildBacklogRequest is the one `message/send` a clock-in backlog relay puts on the wire
// (SPEC-0040 REQ-6): a count-first text part, a data part naming every todo it covers, the stable
// message id, and per-item callbacks.
//
// The top-level PushNotificationConfig is carried only when the backlog is a single todo. One
// config cannot be right for several: a peer that honors only it would post every item's frames
// against the first todo, and a `completed` frame for the last would close the first. So a
// multi-todo backlog names each todo's callback on that item and carries none at the top level,
// on purpose.
func buildBacklogRequest(r Relay, s *Poster, attempt int, now time.Time) (*a2a.SendRequest, error) {
	b, ok := r.Work.(Backlog)
	if !ok || len(b.Items) == 0 {
		return nil, fmt.Errorf("%w: backlog relay carries no todos", ErrPermanent)
	}
	data := backlogDataPart{
		Queues: b.Queues(), Reason: b.Reason, ChangedAt: b.ChangedAt.UTC().Format(time.RFC3339),
		MessageID: r.MessageID, RelayAttempt: attempt, SentAt: now.UTC().Format(time.RFC3339),
	}
	for _, it := range b.Items {
		if it.Token == "" {
			return nil, fmt.Errorf("%w: backlog item has no callback", ErrPermanent)
		}
		data.Todos = append(data.Todos, backlogItemPart{
			TodoID: it.TodoID, Queue: it.Queue, Title: a2a.SummaryText(it.Title), Attempt: it.Attempt,
			CallbackURL: s.CallbackURL(it.Token), CallbackToken: it.Token,
		})
	}
	data.Pending = len(data.Todos)
	encoded, err := json.Marshal(data)
	if err != nil {
		return nil, fmt.Errorf("%w: encode backlog", ErrPermanent)
	}
	req := &a2a.SendRequest{
		JSONRPC: "2.0", ID: r.MessageID, Method: a2a.MethodSendMessage,
		Params: a2a.SendParams{
			Message: a2a.Message{
				Role: a2a.RoleUser, MessageID: r.MessageID,
				Parts: []a2a.Part{
					{Kind: "text", Text: b.Text()},
					{Kind: "data", Data: encoded},
				},
			},
		},
	}
	if len(b.Items) == 1 {
		req.Params.Configuration = &a2a.SendConfiguration{PushNotificationConfig: &a2a.PushNotificationConfig{
			ID: r.MessageID, URL: data.Todos[0].CallbackURL, Token: b.Items[0].Token,
		}}
	}
	return req, nil
}

// buildSendRequest is the one `message/send` a relay puts on the wire: the summary text part, the
// work item data part, the stable message id, and the push config pointing at the callback.
func buildSendRequest(r Relay, callbackURL string, attempt int, now time.Time) (*a2a.SendRequest, error) {
	wi, ok := r.Work.(WorkItem)
	if !ok {
		return nil, fmt.Errorf("%w: relay carries no work item", ErrPermanent)
	}
	payload := json.RawMessage(wi.Payload)
	if len(bytes.TrimSpace(payload)) == 0 || !json.Valid(payload) {
		payload = json.RawMessage("null")
	}
	data := dataPart{
		TodoID: wi.TodoID, Queue: wi.Queue, Kind: wi.Kind, Source: wi.Source, Title: wi.Title,
		Summary: a2a.SummaryText(wi.Title), MessageID: r.MessageID,
		RoutingTrace: rawOrNull(wi.RoutingTrace), WorkOrder: rawOrNull(wi.WorkOrder),
		Attempt: wi.Attempt, RelayAttempt: attempt, SentAt: now.UTC().Format(time.RFC3339),
		Payload: payload,
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return nil, fmt.Errorf("%w: encode work item", ErrPermanent)
	}
	return &a2a.SendRequest{
		JSONRPC: "2.0", ID: r.MessageID, Method: a2a.MethodSendMessage,
		Params: a2a.SendParams{
			Message: a2a.Message{
				Role: a2a.RoleUser, MessageID: r.MessageID, ContextID: wi.Queue,
				Parts: []a2a.Part{
					{Kind: "text", Text: data.Summary},
					{Kind: "data", Data: encoded},
				},
			},
			Configuration: &a2a.SendConfiguration{PushNotificationConfig: &a2a.PushNotificationConfig{
				ID: r.MessageID, URL: callbackURL, Token: r.Token,
			}},
		},
	}, nil
}

// rawOrNull returns raw when it is a JSON value, else nil so the member is omitted.
func rawOrNull(raw []byte) json.RawMessage {
	if len(bytes.TrimSpace(raw)) == 0 || !json.Valid(raw) {
		return nil
	}
	return raw
}

// CallbackURL is the callback route for one relay (SPEC-0040 REQ-3): the base URL, /relay/, and
// the per-relay token. It is the URL the peer is given and is never logged. #649 serves it.
func (s *Poster) CallbackURL(token string) string {
	return strings.TrimRight(s.CallbackBaseURL, "/") + CallbackRoutePath + token
}

// newRelayToken mints a per-relay callback token: 128 bits from crypto/rand, base64url, so the
// callback path is unguessable and unique per relay (SPEC-0040 REQ-3).
func newRelayToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// Send performs one attempt. The body is built once per attempt only because the attempt number
// and timestamp ride in it; the message id and the token are the relay's, so every attempt of one
// relay is deduplicable by the peer.
func (s *Poster) Send(ctx context.Context, r Relay, attempt int) (status int, err error) {
	if s.Validator == nil || s.Store == nil {
		return 0, ErrRetryable
	}
	if _, isBacklog := r.Work.(Backlog); !isBacklog && (r.Token == "" || s.CallbackBaseURL == "") {
		// Without a callback the peer could never close the loop, so nothing is sent.
		return 0, fmt.Errorf("%w: relay has no callback", ErrPermanent)
	}
	var reqBody *a2a.SendRequest
	if _, isBacklog := r.Work.(Backlog); isBacklog {
		reqBody, err = buildBacklogRequest(r, s, attempt, time.Now())
	} else {
		reqBody, err = buildSendRequest(r, s.CallbackURL(r.Token), attempt, time.Now())
	}
	if err != nil {
		return 0, err
	}
	return s.post(ctx, r, reqBody)
}

// post validates, dials and reads one attempt.
func (s *Poster) post(ctx context.Context, r Relay, body *a2a.SendRequest) (int, error) {
	if len(r.URL) > MaxCardURLLen {
		return 0, fmt.Errorf("%w: card url is over the length limit", ErrRejectedSSRF)
	}
	if u, perr := url.Parse(r.URL); perr != nil || u.Host == "" || u.User != nil {
		// Parsed here first so a parse failure is never reported with the URL in its text.
		return 0, fmt.Errorf("%w: card url is not an absolute URL without userinfo", ErrRejectedSSRF)
	}
	target, err := s.Validator.Resolve(ctx, r.URL)
	if err != nil {
		if errors.Is(err, push.ErrResolve) {
			// A host that does not resolve at attempt time is a network error (REQ-4).
			return 0, fmt.Errorf("%w: resolving the peer host", ErrRetryable)
		}
		return 0, fmt.Errorf("%w", ErrRejectedSSRF)
	}
	// After the guard approved the address and before the dial: a peer that calls back while it is
	// still answering must resolve. The dial below is pinned to target's addresses, so nothing can
	// slip between the check and the connection.
	if err := s.recordCallbackToken(ctx, r); err != nil {
		return 0, err
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return 0, fmt.Errorf("%w: encode request", ErrPermanent)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.URL.String(), bytes.NewReader(encoded))
	if err != nil {
		return 0, fmt.Errorf("%w: build request", ErrPermanent)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "switchboard/"+buildinfo.Get().Version)
	auth, err := s.Store.RelayPeerAuth(ctx, r.EndpointID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return 0, fmt.Errorf("%w: peer is gone", ErrPermanent)
		}
		return 0, fmt.Errorf("%w: read peer auth", ErrRetryable)
	}
	descriptor, derr := a2a.NewPeerAuth(auth.Scheme, auth.Header, auth.Secret)
	if derr != nil {
		return 0, fmt.Errorf("%w: peer auth descriptor", ErrPermanent)
	}
	if err := a2a.ApplyPeerAuth(req.Header, descriptor); err != nil {
		return 0, fmt.Errorf("%w: peer auth descriptor", ErrPermanent)
	}

	// One client per attempt: no proxy, no redirects, and a dialer pinned to the approved addresses.
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			Proxy:             nil,
			DisableKeepAlives: true,
			TLSClientConfig:   s.TLSConfig,
			DialContext:       s.pinnedDial(target),
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return 0, err
		}
		return 0, classifyTransport(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	read, _ := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes))
	status := resp.StatusCode
	if status >= 200 && status < 300 {
		if _, isBacklog := r.Work.(Backlog); !isBacklog {
			// A backlog's response Task id belongs to the batch, not to any one todo, so it is
			// recorded on none; each todo's own id is what its item named.
			if taskID := a2a.TaskIDFromSendResponse(read); taskID != "" {
				if err := s.Store.SetRelayCallback(ctx, r.EndpointID, r.TodoID, "", taskID); err != nil {
					// Advisory (design.md): the delivery stands; the callback is the source of truth.
					return status, nil
				}
			}
		}
		return status, nil
	}
	return status, nil
}

// recordCallbackToken writes the relay's callback token's hash on its todo before the dial, so a
// callback that lands while the peer is still answering resolves. A backlog's callback is per
// todo (SPEC-0040 REQ-6): each item's token is written on its own todo, and the relay's own token
// — which no item carries — on none, so a frame for one of them resolves to that todo alone.
func (s *Poster) recordCallbackToken(ctx context.Context, r Relay) error {
	if b, ok := r.Work.(Backlog); ok {
		for _, it := range b.Items {
			if err := s.Store.SetRelayCallback(ctx, r.EndpointID, it.TodoID, cred.Hash(it.Token), ""); err != nil {
				return fmt.Errorf("%w: record backlog callback token", ErrRetryable)
			}
		}
		return nil
	}
	if r.Token == "" {
		return nil
	}
	if err := s.Store.SetRelayCallback(ctx, r.EndpointID, r.TodoID, cred.Hash(r.Token), ""); err != nil {
		return fmt.Errorf("%w: record callback token", ErrRetryable)
	}
	return nil
}

// classifyTransport maps a transport error to the worker's sentinels. The message is the class
// only: net/http errors quote the request URL.
func classifyTransport(ctx context.Context, err error) error {
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded ||
		(errors.As(err, &netErr) && netErr.Timeout()):
		return fmt.Errorf("%w", ErrTimeout)
	case isTLSError(err):
		return fmt.Errorf("%w", ErrTLS)
	default:
		return fmt.Errorf("%w: network", ErrRetryable)
	}
}

// isTLSError reports a failed handshake or certificate check.
func isTLSError(err error) bool {
	var (
		verr  *tls.CertificateVerificationError
		rherr tls.RecordHeaderError
		alert tls.AlertError
		uaerr x509.UnknownAuthorityError
		hnerr x509.HostnameError
		cierr x509.CertificateInvalidError
	)
	return errors.As(err, &verr) || errors.As(err, &rherr) || errors.As(err, &alert) ||
		errors.As(err, &uaerr) || errors.As(err, &hnerr) || errors.As(err, &cierr)
}

// pinnedDial connects to one of the addresses the resolution approved, trying each in turn. The
// hostname is never resolved again; the TLS handshake still verifies the URL's host.
func (s *Poster) pinnedDial(target push.Target) func(context.Context, string, string) (net.Conn, error) {
	ips := target.IPs
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		connect := s.Connect
		if connect == nil {
			var d net.Dialer
			connect = d.DialContext
		}
		var lastErr error
		for _, ip := range ips {
			conn, err := connect(ctx, network, net.JoinHostPort(ip.String(), target.Port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}
