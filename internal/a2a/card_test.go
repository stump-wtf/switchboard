package a2a

// The peer card fetcher and the auth descriptor (SPEC-0039 REQ "Peer Registration", REQ "Peer Auth
// Descriptor"; issue #643): the descriptor's validation and the one place its secret reaches the
// wire, and the guard's refusals on a card URL — before any connection is opened.

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/stump-wtf/switchboard/internal/push"
)

func TestNewPeerAuthValidates(t *testing.T) {
	for name, tc := range map[string]struct {
		scheme, header, secret string
	}{
		"unknown scheme":    {"basic", "", "secret-value-9"},
		"bearer no secret":  {PeerAuthBearer, "", ""},
		"api key no secret": {PeerAuthAPIKey, "X-API-Key", ""},
		"crlf in secret":    {PeerAuthBearer, "", "secret-value-9\r\nHost: x"},
		"bad header name":   {PeerAuthAPIKey, "X: Y", "secret-value-9"},
		"none with secret":  {"none", "", "secret-value-9"},
	} {
		if _, err := NewPeerAuth(tc.scheme, tc.header, tc.secret); !errors.Is(err, ErrInvalidPeerAuth) {
			t.Errorf("%s: err = %v, want ErrInvalidPeerAuth", name, err)
		} else if strings.Contains(err.Error(), "secret-value-9") {
			t.Errorf("%s: the refusal names the secret", name)
		}
	}
	none, err := NewPeerAuth(" ", "", "")
	if err != nil || !none.IsNone() || none.SchemeName() != PeerAuthNone {
		t.Errorf("empty descriptor = %+v %v, want none", none, err)
	}
	key, err := NewPeerAuth(" API_KEY ", "", "k-1")
	if err != nil || key.Header != DefaultPeerAPIKeyHeader {
		t.Errorf("api_key defaults its header: %+v %v", key, err)
	}
	bearer, _ := NewPeerAuth("bearer", "", "tok-1")
	h := http.Header{}
	if err := ApplyPeerAuth(h, none); err != nil || len(h) != 0 {
		t.Errorf("a none descriptor sets a header: %v %v", h, err)
	}
	if err := ApplyPeerAuth(h, bearer); err != nil || h.Get("Authorization") != "Bearer tok-1" {
		t.Errorf("bearer header = %q %v", h.Get("Authorization"), err)
	}
	h = http.Header{}
	if err := ApplyPeerAuth(h, key); err != nil || h.Get("X-API-Key") != "k-1" || h.Get("Authorization") != "" {
		t.Errorf("api_key header = %v %v", h, err)
	}
	if err := ApplyPeerAuth(h, PeerAuth{Scheme: "oauth"}); !errors.Is(err, ErrInvalidPeerAuth) {
		t.Errorf("an unknown scheme at apply time: %v", err)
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
