package server

// The agent relay's callback route as Run wires it (SPEC-0040 REQ-3): `POST /relay/{token}`, the
// address the message/send's push config points the peer at. Its credential is the per-relay token
// in the path (ADR-0012's ingest-URL pattern, as the self-managed webhook's), so it sits outside
// every session and bearer group; the route resolves the token through the store, bounds the body,
// throttles per token and refuses unknown members (internal/relay/callback.go).
//
// Governing: ADR-0060 ("The push callback is switchboard's own route, token-gated per relay").

import (
	"log/slog"

	"github.com/stump-wtf/switchboard/internal/relay"
	"github.com/stump-wtf/switchboard/internal/store"
)

// relayCallback builds the callback route over the store. It is a function of its inputs so a test
// proves the wiring rather than a route it built itself: the same store the relay trigger claims
// through resolves the token, so a callback finds the claim on any instance.
func relayCallback(st *store.Store, log *slog.Logger) *relay.Callback {
	return relay.NewCallback(relay.CallbackOptions{Store: st, Log: log})
}
