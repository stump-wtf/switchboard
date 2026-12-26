package a2a

// The peer card fetcher and the auth descriptor (SPEC-0039 REQ "Peer Registration", REQ "Peer Auth
// Descriptor"; issue #643): the descriptor's validation and the one place its secret reaches the
// wire, and the guard's refusals on a card URL — before any connection is opened.

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/push"
)

func TestNewPeerAuthValidates(t *testing.T) {
	for name, tc := range map[string]struct {
		scheme, header, secret string
		clientID, tokenURL     string
	}{
		"unknown scheme":    {"basic", "", "secret-value-9", "", ""},
		"bearer no secret":  {PeerAuthBearer, "", "", "", ""},
		"api key no secret": {PeerAuthAPIKey, "X-API-Key", "", "", ""},
		"crlf in secret":    {PeerAuthBearer, "", "secret-value-9\r\nHost: x", "", ""},
		"bad header name":   {PeerAuthAPIKey, "X: Y", "secret-value-9", "", ""},
		"none with secret":  {"none", "", "secret-value-9", "", ""},
		// The oidc scheme's two ends are required (#679).
		"oidc no client id":  {PeerAuthOIDC, "", "secret-value-9", "", "https://id.example/api/oidc/token"},
		"oidc no token url":  {PeerAuthOIDC, "", "secret-value-9", "client-1", ""},
		"oidc bad token url": {PeerAuthOIDC, "", "secret-value-9", "client-1", "not a url"},
	} {
		if _, err := NewPeerAuth(tc.scheme, tc.header, tc.secret, tc.clientID, tc.tokenURL); !errors.Is(err, ErrInvalidPeerAuth) {
			t.Errorf("%s: err = %v, want ErrInvalidPeerAuth", name, err)
		} else if strings.Contains(err.Error(), "secret-value-9") {
			t.Errorf("%s: the refusal names the secret", name)
		}
	}
	none, err := NewPeerAuth(" ", "", "", "", "")
	if err != nil || !none.IsNone() || none.SchemeName() != PeerAuthNone {
		t.Errorf("empty descriptor = %+v %v, want none", none, err)
	}
	key, err := NewPeerAuth(" API_KEY ", "", "k-1", "", "")
	if err != nil || key.Header != DefaultPeerAPIKeyHeader {
		t.Errorf("api_key defaults its header: %+v %v", key, err)
	}
	bearer, _ := NewPeerAuth("bearer", "", "tok-1", "", "")
	h := http.Header{}
	ctx := context.Background()
	if err := ApplyPeerAuth(ctx, h, none); err != nil || len(h) != 0 {
		t.Errorf("a none descriptor sets a header: %v %v", h, err)
	}
	if err := ApplyPeerAuth(ctx, h, bearer); err != nil || h.Get("Authorization") != "Bearer tok-1" {
		t.Errorf("bearer header = %q %v", h.Get("Authorization"), err)
	}
	h = http.Header{}
	if err := ApplyPeerAuth(ctx, h, key); err != nil || h.Get("X-API-Key") != "k-1" || h.Get("Authorization") != "" {
		t.Errorf("api_key header = %v %v", h, err)
	}
	if err := ApplyPeerAuth(ctx, h, PeerAuth{Scheme: "oauth"}); !errors.Is(err, ErrInvalidPeerAuth) {
		t.Errorf("an unknown scheme at apply time: %v", err)
	}
}

// TestOIDCAccessToken covers the oidc scheme's exchange (#679): a client-credentials POST to the
// descriptor's token endpoint, and the process-local cache that serves the token until just
// before it expires — a second use must not mint a second token.
func TestOIDCAccessToken(t *testing.T) {
	mints := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("token endpoint got %s, want POST", r.Method)
		}
		if ct := r.Header.Get("Content-Type"); ct != "application/x-www-form-urlencoded" {
			t.Errorf("token endpoint content-type = %q", ct)
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		if got := r.FormValue("grant_type"); got != "client_credentials" {
			t.Errorf("grant_type = %q", got)
		}
		if got := r.FormValue("client_id"); got != "client-1" && got != "client-2" {
			t.Errorf("client_id = %q", got)
		}
		if got := r.FormValue("client_secret"); got != "sec-1" {
			t.Errorf("client_secret = %q", got)
		}
		if got := r.FormValue("scope"); !strings.Contains(got, "openid") || !strings.Contains(got, "groups") {
			t.Errorf("scope = %q, want the identity claim set", got)
		}
		mints++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok-` + strconv.Itoa(mints) + `","token_type":"Bearer","expires_in":3600}`))
	}))
	defer srv.Close()

	// The cache keys on the descriptor's ends, so each test's client gets its own entry.
	a := PeerAuth{Scheme: PeerAuthOIDC, ClientID: "client-1", TokenURL: srv.URL, Secret: "sec-1"}
	h := http.Header{}
	if err := ApplyPeerAuth(context.Background(), h, a); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := h.Get("Authorization"); got != "Bearer tok-1" {
		t.Errorf("first use: Authorization = %q, want the freshly minted token", got)
	}
	// A second use with the same descriptor is served from the cache: no second mint.
	h = http.Header{}
	if err := ApplyPeerAuth(context.Background(), h, a); err != nil {
		t.Fatalf("apply again: %v", err)
	}
	if got := h.Get("Authorization"); got != "Bearer tok-1" {
		t.Errorf("second use: Authorization = %q, want the cached token", got)
	}
	if mints != 1 {
		t.Errorf("the exchange ran %d time(s), want 1: the cache must serve the token until near expiry", mints)
	}

	// A different client id is a different cache entry, and mints again.
	a.ClientID = "client-2"
	h = http.Header{}
	if err := ApplyPeerAuth(context.Background(), h, a); err != nil {
		t.Fatalf("apply with another client: %v", err)
	}
	if mints != 2 {
		t.Errorf("mints = %d after a different client id, want 2", mints)
	}
}

// dialed counts connections the fetcher opened.
type dialCounter struct{ n int }

func TestCardFetcherRefusesBeforeDialing(t *testing.T) {
	res := resolverFunc(func(_ context.Context, host string) ([]net.IPAddr, error) {
		switch host {
		case "private.example":
			return []net.IPAddr{{IP: net.ParseIP("10.0.0.5")}}, nil
		case "public.example":
			return []net.IPAddr{{IP: net.ParseIP("93.184.216.34")}}, nil
		}
		return nil, errors.New("no such host")
	})
	dc := &dialCounter{}
	f := &CardFetcher{
		Validator: push.New(push.WithResolver(res)),
		Connect: func(context.Context, string, string) (net.Conn, error) {
			dc.n++
			return nil, errors.New("must not be reached")
		},
	}
	for name, tc := range map[string]struct {
		url  string
		want error
	}{
		"https only":       {"http://public.example/card", ErrPeerCardRefused},
		"private address":  {"https://private.example/card", ErrPeerCardRefused},
		"userinfo":         {"https://u:p@public.example/card", ErrPeerCardRefused},
		"malformed":        {"/relative", ErrPeerCardRefused},
		"not a url":        {"not a url", ErrPeerCardRefused},
		"empty":            {"  ", ErrPeerCardRefused},
		"too long":         {"https://public.example/" + strings.Repeat("a", MaxCardURLLen), ErrPeerCardRefused},
		"does not resolve": {"https://nx.example/card", ErrPeerCardUnreachable},
	} {
		_, err := f.Fetch(context.Background(), tc.url, PeerAuth{})
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
		// The refusal's text is fixed prose: neither the URL nor the resolved address.
		if strings.Contains(err.Error(), "example") || strings.Contains(err.Error(), "10.0.0.5") {
			t.Errorf("%s: the refusal's text carries the URL or an address: %v", name, err)
		}
		if errors.Is(err, push.ErrValidation) != errors.Is(tc.want, ErrPeerCardRefused) {
			t.Errorf("%s: push.ErrValidation match = %v", name, errors.Is(err, push.ErrValidation))
		}
	}
	if dc.n != 0 {
		t.Errorf("a refused card URL opened %d connection(s)", dc.n)
	}
}

type resolverFunc func(context.Context, string) ([]net.IPAddr, error)

func (r resolverFunc) LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error) {
	return r(ctx, host)
}

// pipingConn answers one HTTP response over an in-memory pipe, standing in for the peer.
func pipingConn(status int, body string, headers map[string]string) (net.Conn, error) {
	c, srv := net.Pipe()
	go func() {
		defer func() { _ = srv.Close() }()
		buf := make([]byte, 4096)
		_ = srv.SetReadDeadline(time.Now().Add(5 * time.Second))
		// The request line and headers end at a blank line.
		var req []byte
		for !strings.Contains(string(req), "\r\n\r\n") {
			n, err := srv.Read(buf)
			if err != nil {
				return
			}
			req = append(req, buf[:n]...)
		}
		h := http.Header{}
		for k, v := range headers {
			h.Set(k, v)
		}
		resp := &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body))}
		_ = resp.Write(srv)
	}()
	return c, nil
}

// The dial is pinned to the resolution that passed the guard (SPEC-0039 "Redirect Validation";
// push.Target "the dial is pinned"): a host that answered PUBLIC at validation and would answer
// PRIVATE by dial time is never looked up again (http is the test's opt-in; TLS adds only a
// handshake over the same pinned connection), so the one connection goes to the public address.
// A redirect is answered and never followed, and file:// is refused by the scheme rule.
func TestCardFetcherDialsOnlyTheValidatedAddress(t *testing.T) {
	const public = "93.184.216.34"
	lookups := 0
	res := resolverFunc(func(_ context.Context, host string) ([]net.IPAddr, error) {
		lookups++
		ip := public
		if lookups > 1 {
			ip = "10.0.0.9" // the rebind: a fetcher that resolved again would reach it
		}
		return []net.IPAddr{{IP: net.ParseIP(ip)}}, nil
	})
	var dialed []string
	f := &CardFetcher{
		Validator: push.New(push.WithAllowHTTP(true), push.WithResolver(res)),
		Connect: func(_ context.Context, _, addr string) (net.Conn, error) {
			dialed = append(dialed, addr)
			return pipingConn(http.StatusOK, `{"name":"p","url":"https://p.example/rpc"}`, nil)
		},
	}
	got, err := f.Fetch(context.Background(), "http://rebind.example/card", PeerAuth{})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if got.Card.Name != "p" || got.SourceURL != "http://rebind.example/card" {
		t.Errorf("card = %+v source %q", got.Card, got.SourceURL)
	}
	if len(dialed) != 1 || dialed[0] != net.JoinHostPort(public, "80") {
		t.Errorf("dialed %v, want exactly the validated %s:80", dialed, public)
	}
	if lookups != 1 {
		t.Errorf("the host was resolved %d time(s); the dial must not look it up again", lookups)
	}

	// A redirect to a target the guard never validated is answered, never followed: one dial.
	dialed, lookups = nil, 0
	f.Connect = func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		return pipingConn(http.StatusFound, "", map[string]string{"Location": "http://169.254.169.254/latest/meta-data"})
	}
	_, err = f.Fetch(context.Background(), "http://rebind.example/card", PeerAuth{})
	if !errors.Is(err, ErrPeerCardUnreachable) || !strings.Contains(err.Error(), "redirect") {
		t.Errorf("redirect: err = %v, want ErrPeerCardUnreachable naming the redirect", err)
	}
	if len(dialed) != 1 {
		t.Errorf("a redirecting card opened %d connection(s): %v", len(dialed), dialed)
	}

	// file:// is refused by the scheme rule, before any dial.
	if _, err := f.Fetch(context.Background(), "file:///etc/passwd", PeerAuth{}); !errors.Is(err, ErrPeerCardRefused) {
		t.Errorf("file://: err = %v, want ErrPeerCardRefused", err)
	}
	if len(dialed) != 1 {
		t.Errorf("a file:// card URL was dialed: %v", dialed)
	}
}
