// Governing: ADR-0059 (external A2A agents register by agent card), SPEC-0039 REQ "Peer
// Registration", REQ "Peer Auth Descriptor".
//
// Fetching a peer's Agent Card is switchboard acting as an HTTP client to an operator-chosen URL,
// which is an SSRF primitive. The fetch therefore goes through the shared guard (internal/push)
// exactly the way notify hooks and replay go through it: the URL is validated once (scheme,
// userinfo, every resolved address), and the connection is opened ONLY to an address from that
// same resolution, so a DNS answer that changes after validation cannot reach a refused range.
// Redirects are never followed — a 3xx to an unvalidated target would re-enter past the guard —
// and the response is bounded at 1 MiB before it is parsed.
//
// The peer's auth descriptor (SPEC-0039 REQ "Peer Auth Descriptor") is applied to this fetch and
// to every later outbound call to the peer. The descriptor carries a secret, so nothing here logs,
// and no returned error text carries the card URL, a response body, or the secret: the errors a
// caller may log name only the failure's class.
//
// @joestump 12/21/2026 - Added the oidc auth descriptor (#679): a client-credentials exchange for
//   a short-lived access token, cached per client until just before it expires.

package a2a

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/push"
)

// The failure modes a caller must tell apart (SPEC-0039 REQ "Error Handling Standards"). Each is
// wrapped with context at each boundary; errors.Is picks the class out.
var (
	// ErrPeerCardUnreachable is a fetch that could not produce a card for a transport reason: the
	// host did not resolve, the connection failed or timed out, or the server answered a status
	// that is not a card (404, 5xx, a redirect, which is never followed).
	ErrPeerCardUnreachable = errors.New("a2a: peer card unreachable")
	// ErrPeerCardInvalid is a fetch whose body is not a card: not exactly one JSON value, not an
	// object, over the size bound, or missing the REQUIRED name or url.
	ErrPeerCardInvalid = errors.New("a2a: peer card invalid")
	// ErrPeerCardRefused is an SSRF-guard rejection: a malformed URL, a scheme the guard does not
	// permit, or a host that resolves to a private, loopback, link-local, metadata or own address.
	ErrPeerCardRefused = errors.New("a2a: peer card refused")
	// ErrPeerAuthRejected is the peer refusing the supplied auth descriptor (401 or 403).
	ErrPeerAuthRejected = errors.New("a2a: peer auth rejected")
)

// MaxCardURLLen is the longest card URL accepted, matching the guard's own bound (SPEC-0039 REQ
// "Peer Registration": at most 2048 bytes).
const MaxCardURLLen = 2048

// MaxCardBytes bounds the response read before parsing (SPEC-0039 "Request Body Size Limits").
const MaxCardBytes = 1 << 20

// DefaultCardFetchTimeout bounds the whole card fetch: dial, headers and body.
const DefaultCardFetchTimeout = 10 * time.Second

// The auth descriptor schemes a human may supply (SPEC-0039 REQ "Peer Auth Descriptor": a bearer
// token, an API-key header, or the card's declared scheme).
const (
	// PeerAuthNone registers a peer with no descriptor.
	PeerAuthNone = "none"
	// PeerAuthBearer sends `Authorization: Bearer <secret>`.
	PeerAuthBearer = "bearer"
	// PeerAuthAPIKey sends the secret in the named header (Header, defaulting to DefaultPeerAPIKeyHeader).
	PeerAuthAPIKey = "api_key"
	// PeerAuthOIDC authenticates with a short-lived token minted from client credentials (#679):
	// the descriptor carries the client_id and the token endpoint, and every use exchanges them
	// for a fresh access token, cached until just before it expires. kagent names no scheme on its
	// card; its setup signs in through Pocket ID and sends the token as `Authorization: Bearer` on
	// every request, so the exchange is what both the card fetch and the relay need.
	PeerAuthOIDC = "oidc"

	// DefaultPeerAPIKeyHeader is the header an api_key descriptor uses when none is named.
	DefaultPeerAPIKeyHeader = "X-API-Key"
	// DefaultOIDCScopes is the scope set an oidc descriptor's client-credentials exchange asks
	// for: the identity claims a sign-in proxy in front of a peer reads (who the client is, and
	// the group it belongs to), which is what kagent's proxy forwards upstream.
	DefaultOIDCScopes = "openid profile email groups"
)

// ErrInvalidPeerAuth is a descriptor that cannot be stored or applied: an unknown scheme, a bearer
// or api_key descriptor with an empty secret, or a header name that is not a valid HTTP token. The
// error names the rejected condition and never the secret.
var ErrInvalidPeerAuth = errors.New("a2a: invalid peer auth descriptor")

// PeerAuth is a peer's auth descriptor: how switchboard authenticates outbound calls to the peer.
// It is the human's answer to the card's securitySchemes — the scheme switchboard applies, and the
// secret. Secret exists in memory only between the human's request and the credential envelope;
// it is never logged, never returned after the one-time reveal, and never placed in an error.
type PeerAuth struct {
	Scheme string
	Header string
	Secret string
	// ClientID and TokenURL are the oidc scheme's two ends (#679): the client id of the
	// client-credentials grant and the token endpoint the grant is exchanged at. Empty for the
	// other schemes.
	ClientID string
	TokenURL string
}

// NewPeerAuth validates a descriptor. scheme is one of PeerAuthNone (or empty), PeerAuthBearer,
// PeerAuthAPIKey or PeerAuthOIDC; header is the api_key header name (ignored otherwise); secret is
// the token, or for oidc the client secret; clientID and tokenURL are the oidc scheme's client id
// and token endpoint (ignored otherwise). A none descriptor carries no secret, and a bearer,
// api_key or oidc descriptor requires one.
func NewPeerAuth(scheme, header, secret, clientID, tokenURL string) (PeerAuth, error) {
	scheme = strings.ToLower(strings.TrimSpace(scheme))
	a := PeerAuth{
		Scheme:   scheme,
		ClientID: strings.TrimSpace(clientID),
		TokenURL: strings.TrimSpace(tokenURL),
	}
	switch scheme {
	case "", PeerAuthNone:
		if strings.TrimSpace(secret) != "" {
			return PeerAuth{}, fmt.Errorf("%w: scheme none carries no secret", ErrInvalidPeerAuth)
		}
		return a, nil
	case PeerAuthBearer:
	case PeerAuthAPIKey:
		header = strings.TrimSpace(header)
		if header == "" {
			header = DefaultPeerAPIKeyHeader
		}
		if !validHeaderName(header) {
			return PeerAuth{}, fmt.Errorf("%w: header name is not a valid http header name", ErrInvalidPeerAuth)
		}
		a.Header = header
	case PeerAuthOIDC:
		if a.ClientID == "" {
			return PeerAuth{}, fmt.Errorf("%w: an oidc descriptor requires a client id", ErrInvalidPeerAuth)
		}
		if a.TokenURL == "" {
			return PeerAuth{}, fmt.Errorf("%w: an oidc descriptor requires a token url", ErrInvalidPeerAuth)
		}
		if u, err := url.Parse(a.TokenURL); err != nil || u.Scheme == "" || u.Host == "" {
			return PeerAuth{}, fmt.Errorf("%w: the oidc token url is not an absolute URL", ErrInvalidPeerAuth)
		}
	default:
		return PeerAuth{}, fmt.Errorf("%w: scheme must be none, bearer, api_key or oidc", ErrInvalidPeerAuth)
	}
	if secret == "" || strings.ContainsAny(secret, "\r\n") {
		// A CR or LF in a header value is a request-splitting primitive, refused here rather than
		// at the wire. The message never echoes the value.
		return PeerAuth{}, fmt.Errorf("%w: %s descriptor requires a secret with no line breaks", ErrInvalidPeerAuth, scheme)
	}
	a.Secret = secret
	return a, nil
}

// IsNone reports whether the descriptor authenticates nothing.
func (a PeerAuth) IsNone() bool { return a.Scheme == "" || a.Scheme == PeerAuthNone }

// SchemeName is the descriptor's scheme as the peer surfaces show it: never the secret.
func (a PeerAuth) SchemeName() string {
	if a.IsNone() {
		return PeerAuthNone
	}
	return a.Scheme
}

// ApplyPeerAuth sets the descriptor's header(s) on an outbound request to the peer: the one
// place the secret reaches the wire, shared by card fetches and the relay. A none descriptor sets
// nothing. An oidc descriptor exchanges its client credentials for a fresh access token first —
// the exchange is a POST to the descriptor's token endpoint, cached per client until just before
// the token expires, so a busy relay mints one token an hour rather than one per attempt.
func ApplyPeerAuth(ctx context.Context, h http.Header, a PeerAuth) error {
	if a.IsNone() {
		return nil
	}
	switch a.Scheme {
	case PeerAuthBearer:
		h.Set("Authorization", "Bearer "+a.Secret)
	case PeerAuthAPIKey:
		h.Set(a.Header, a.Secret)
	case PeerAuthOIDC:
		tok, err := oidcAccessToken(ctx, a.TokenURL, a.ClientID, a.Secret)
		if err != nil {
			return err
		}
		h.Set("Authorization", "Bearer "+tok)
	default:
		return fmt.Errorf("%w: unknown scheme %q", ErrInvalidPeerAuth, a.Scheme)
	}
	return nil
}

// oidcToken is one cached client-credentials access token and the instant it expires.
type oidcToken struct {
	accessToken string
	expiresAt   time.Time
}

// oidcTokenSkew is how far before expiry a cached token is still used: a token that expired
// mid-request would fail the use, so the cache mints the next one a minute early.
const oidcTokenSkew = time.Minute

// oidcTokens caches client-credentials tokens across uses: card fetches, card refreshes and relay
// attempts all dial with the same descriptor, and the exchange is a round trip to the identity
// provider every time. Keyed by the token endpoint, the client id and a hash of the secret, so the
// secret itself never keys a map. Process-local by design: a restart mints one more token, and
// nothing is shared across instances.
var oidcTokens sync.Map // string key → *oidcToken

// oidcAccessToken exchanges an oidc descriptor's client credentials for an access token, serving
// the cached one while it lives. The exchange is the standard client-credentials grant: a
// form-encoded POST of grant_type, client_id, client_secret and the scope set, answered with the
// token and its lifetime.
func oidcAccessToken(ctx context.Context, tokenURL, clientID, clientSecret string) (string, error) {
	key := tokenURL + "\x00" + clientID + "\x00" + cred.Hash(clientSecret)
	if v, ok := oidcTokens.Load(key); ok {
		if t, ok := v.(*oidcToken); ok && time.Now().Before(t.expiresAt.Add(-oidcTokenSkew)) {
			return t.accessToken, nil
		}
	}
	form := url.Values{}
	form.Set("grant_type", "client_credentials")
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("scope", DefaultOIDCScopes)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		// The error's text can quote the token URL; the class only is kept.
		return "", fmt.Errorf("%w: build the token request", ErrInvalidPeerAuth)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: DefaultCardFetchTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: the token endpoint could not be reached", ErrPeerCardUnreachable)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: the token endpoint answered status %d", ErrPeerAuthRejected, resp.StatusCode)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("%w: the token endpoint answered without an access token", ErrPeerAuthRejected)
	}
	lifetime := time.Duration(tok.ExpiresIn) * time.Second
	if lifetime <= 0 {
		// A provider that names no lifetime gets a short one: the cache refreshes on the next use
		// rather than serving a token that may have died with the response.
		lifetime = 5 * time.Minute
	}
	oidcTokens.Store(key, &oidcToken{accessToken: tok.AccessToken, expiresAt: time.Now().UTC().Add(lifetime)})
	return tok.AccessToken, nil
}

// headerNameRunes are the characters a header name may carry (RFC 9110 token): letters, digits
// and the hyphen. A name outside this set could split a header line or smuggle a second one.
const headerNameRunes = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-"

func validHeaderName(s string) bool {
	return s != "" && strings.IndexFunc(s, func(r rune) bool { return !strings.ContainsRune(headerNameRunes, r) }) < 0
}

// cardFetchError is every error Fetch returns: a class sentinel and a caller-safe reason. Its
// Error() text is what a handler logs, so the reason is fixed prose that never carries the card
// URL, the host it resolved to, a response body, or the secret. The guard's own detail (which can
// name a resolved address) is deliberately dropped rather than wrapped into the text.
type cardFetchError struct {
	class  error
	reason string
}

func (e *cardFetchError) Error() string { return e.class.Error() + ": " + e.reason }

// Unwrap is the class sentinel, so errors.Is(err, ErrPeerCardRefused) and friends work.
func (e *cardFetchError) Unwrap() error { return e.class }

// Is additionally matches the guard's sentinels for a refusal, so a caller that already speaks
// push.ErrValidation / push.ErrResolve reads a refused card the same way.
func (e *cardFetchError) Is(target error) bool {
	return target == push.ErrValidation && errors.Is(e.class, ErrPeerCardRefused)
}

// PublicReason is the caller-safe reason: the refusal's class for an SSRF rejection, or the
// condition that made a card invalid or unreachable. It is safe to return to the human.
func PublicReason(err error) string {
	var e *cardFetchError
	if errors.As(err, &e) {
		return e.reason
	}
	return "the card could not be fetched"
}

// FetchedCard is a card the guard approved and the parser accepted.
type FetchedCard struct {
	// Raw is the peer's published document, verbatim, for the cache.
	Raw json.RawMessage
	// Card is the projection switchboard reads.
	Card PeerCard
	// SourceURL is where the document was fetched from (the stored, normalized URL: no userinfo,
	// which the guard refuses, and no fragment).
	SourceURL string
	// FetchedAt is when the body was read.
	FetchedAt time.Time
}

// CardFetcher fetches Agent Cards through the SSRF guard. Construct it once with the operator's
// validator (HTTPS-only unless PushAllowHTTP, the CIDR allowlist, the listen addresses) and reuse
// it; it is safe for concurrent use. Nil fields take the defaults.
type CardFetcher struct {
	// Validator is the shared SSRF guard. Nil is the guard's defaults (https only).
	Validator *push.Validator
	// Connect opens the TCP connection to one "ip:port" the guard already approved. Production is
	// a dialer with the fetch timeout; tests replace ONLY this step to reach a local listener after
	// the guard has approved a public address.
	Connect func(ctx context.Context, network, addr string) (net.Conn, error)
	// Timeout bounds the whole fetch. Zero is DefaultCardFetchTimeout.
	Timeout time.Duration
}

// Fetch validates cardURL with the guard, GETs it with the descriptor applied, and parses the
// body as exactly one JSON value shaped as an A2A Agent Card. Every error wraps one of the four
// class sentinels (ErrPeerCardRefused, ErrPeerCardUnreachable, ErrPeerCardInvalid,
// ErrPeerAuthRejected) and none of them carries the URL or the secret in its text.
func (f *CardFetcher) Fetch(ctx context.Context, cardURL string, auth PeerAuth) (FetchedCard, error) {
	v := f.Validator
	if v == nil {
		v = push.New()
	}
	cardURL = strings.TrimSpace(cardURL)
	if cardURL == "" {
		return FetchedCard{}, &cardFetchError{ErrPeerCardRefused, "card url is required"}
	}
	if len(cardURL) > MaxCardURLLen {
		return FetchedCard{}, &cardFetchError{ErrPeerCardRefused, fmt.Sprintf("card url is over %d bytes", MaxCardURLLen)}
	}
	u, err := url.Parse(cardURL)
	if err != nil || u.Host == "" {
		// Parsed here first so a parse failure is reported generically: url.Parse's own error
		// quotes the whole URL.
		return FetchedCard{}, &cardFetchError{ErrPeerCardRefused, "card url is not an absolute https URL"}
	}
	if u.User != nil {
		return FetchedCard{}, &cardFetchError{ErrPeerCardRefused, "card url must not carry userinfo (user:pass@)"}
	}
	target, err := v.Resolve(ctx, cardURL)
	if err != nil {
		if errors.Is(err, push.ErrResolve) {
			// A resolver outage is not an address-policy rejection (SPEC-0024 REQ-8).
			return FetchedCard{}, &cardFetchError{ErrPeerCardUnreachable, "card host could not be resolved"}
		}
		// push.PublicReason names the refusal's class (scheme, or "resolves to a private
		// address"), never the address itself.
		return FetchedCard{}, &cardFetchError{ErrPeerCardRefused, "card url " + push.PublicReason(err)}
	}

	timeout := f.Timeout
	if timeout <= 0 {
		timeout = DefaultCardFetchTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.URL.String(), nil)
	if err != nil {
		return FetchedCard{}, &cardFetchError{ErrPeerCardRefused, "card url could not be turned into a request"}
	}
	req.Header.Set("Accept", "application/json")
	if err := ApplyPeerAuth(ctx, req.Header, auth); err != nil {
		return FetchedCard{}, err
	}

	// One client per fetch: no proxy (it would dial on our behalf, past the guard), no redirects,
	// and a dialer that connects only to the addresses this resolution approved.
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			Proxy:                 nil,
			DisableKeepAlives:     true,
			TLSHandshakeTimeout:   timeout,
			ResponseHeaderTimeout: timeout,
			DialContext:           f.pinnedDial(target),
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		// The error's text names the host and the dial address, so only the class is kept.
		if ctx.Err() != nil {
			return FetchedCard{}, &cardFetchError{ErrPeerCardUnreachable, "card fetch was cancelled or timed out"}
		}
		return FetchedCard{}, &cardFetchError{ErrPeerCardUnreachable, "card host could not be reached"}
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return FetchedCard{}, &cardFetchError{ErrPeerAuthRejected, fmt.Sprintf("peer rejected the auth descriptor (status %d)", resp.StatusCode)}
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		// Never followed: the target was never validated (SPEC-0039 "Redirect Validation").
		return FetchedCard{}, &cardFetchError{ErrPeerCardUnreachable, fmt.Sprintf("card url answered a redirect (status %d), which is not followed", resp.StatusCode)}
	case resp.StatusCode != http.StatusOK:
		return FetchedCard{}, &cardFetchError{ErrPeerCardUnreachable, fmt.Sprintf("card url answered status %d", resp.StatusCode)}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxCardBytes+1))
	if err != nil {
		return FetchedCard{}, &cardFetchError{ErrPeerCardUnreachable, "card body could not be read"}
	}
	if len(body) > MaxCardBytes {
		return FetchedCard{}, &cardFetchError{ErrPeerCardInvalid, "card is over 1 MiB"}
	}
	card, err := ProjectPeerCard(json.RawMessage(body))
	if err != nil {
		// ProjectPeerCard's text names the rejected condition (not JSON, missing name, ...).
		return FetchedCard{}, &cardFetchError{ErrPeerCardInvalid, strings.TrimPrefix(err.Error(), ErrInvalidCard.Error()+": ")}
	}

	src := *target.URL
	src.Fragment = ""
	return FetchedCard{Raw: json.RawMessage(body), Card: card, SourceURL: src.String(), FetchedAt: time.Now().UTC()}, nil
}

// pinnedDial connects to one of the addresses the resolution approved, trying each in turn. The
// hostname is never resolved again: the TLS handshake still verifies the URL's host.
func (f *CardFetcher) pinnedDial(target push.Target) func(context.Context, string, string) (net.Conn, error) {
	ips := target.IPs
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		connect := f.Connect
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
		if lastErr == nil {
			lastErr = errors.New("no validated address")
		}
		return nil, lastErr
	}
}
