package server

// Endpoint presence freshness on one instance (SPEC-0022 REQ-5 "Held Doorbells", ADR-0027, issue
// #465): a presence write made on ANOTHER instance — here, a second store over the same database —
// is observed by this instance's MCP handler within 5 seconds of its broadcast, and within 30
// seconds even when the notification never arrives and only the periodic re-read is left. The
// assertion is on what this instance will do: which endpoints remain receivers for the sweep.
// Skips without SWITCHBOARD_TEST_DATABASE_URL; LISTEN needs a live connection.

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/db"
	"github.com/stump-wtf/switchboard/internal/mcp"
	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
	"github.com/stump-wtf/switchboard/internal/testdb"
)

// presenceInstance is one switchboard process as far as presence is concerned: its MCP handler, the
// presence listener and the periodic re-read Run wires, and a second store standing for another
// instance writing to the same database.
type presenceInstance struct {
	h    *mcp.Handler
	st   *store.Store // this instance's store
	peer *store.Store // "another instance": same database, its own NOTIFY
	pool *pgxpool.Pool
	ep   string // the endpoint with a session here
}

// bearerTransport injects the Authorization header, as a harness configured with a bearer is.
type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func newPresenceInstance(t *testing.T, refreshInterval time.Duration) (context.Context, *presenceInstance) {
	t.Helper()
	dsn := os.Getenv("SWITCHBOARD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SWITCHBOARD_TEST_DATABASE_URL to run the presence freshness tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Second)
	t.Cleanup(cancel)
	const testDB = "switchboard_test_presence"
	if err := testdb.Create(ctx, dsn, testDB); err != nil {
		t.Fatalf("create presence test database: %v", err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse test dsn: %v", err)
	}
	u.Path = "/" + testDB
	dsn = u.String()
	pool, err := db.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if _, err := pool.Exec(ctx, `TRUNCATE humans, agents, endpoints, todos, events RESTART IDENTITY CASCADE`); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	st := store.New(pool)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := mcp.New(st, log)
	r := chi.NewRouter()
	r.Mount("/mcp", h.Routes())
	ts := httptest.NewServer(r)
	t.Cleanup(ts.Close)
	t.Cleanup(h.Close)

	// Exactly what Run wires: the notification path and the periodic fallback.
	lctx, lcancel := context.WithCancel(ctx)
	t.Cleanup(lcancel)
	go listenEndpointPresence(lctx, dsn, log, func(nctx context.Context, endpointID string) {
		h.RefreshPresence(nctx, endpointID)
	})
	go presenceRefresher(lctx, log, func(rctx context.Context) { h.RefreshPresence(rctx) }, refreshInterval)

	pi := &presenceInstance{h: h, st: st, peer: store.New(pool), pool: pool}

	// One human, one agent, one endpoint, and a live session on it on this instance.
	hu, err := st.UpsertHuman(ctx, "https://id.example.com", "presence|fresh", "Presence Fresh", "fresh@example.test")
	if err != nil {
		t.Fatalf("human: %v", err)
	}
	ag, err := st.CreateAgent(ctx, hu.ID, "presence-fresh", "")
	if err != nil {
		t.Fatalf("agent: %v", err)
	}
	token, hash, prefix, err := cred.Mint()
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	ep, err := st.CreateEndpoint(ctx, ag.ID, hash, prefix, "presence-fresh-44444444", []string{"reviews"}, []string{"list_todos"})
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	pi.ep = ep.ID
	client := sdk.NewClient(&sdk.Implementation{Name: "presence-test", Version: "0.0.1"}, nil)
	cs, err := client.Connect(ctx, &sdk.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp/presence-fresh-44444444",
		HTTPClient: &http.Client{Transport: bearerTransport{token}},
	}, nil)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return ctx, pi
}

// receiversUntil waits until want is this instance's receiver list, and reports how long that took.
func (pi *presenceInstance) receiversUntil(t *testing.T, want []string, within time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	deadline := time.After(within)
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		if got := pi.h.Receivers(); slices.Equal(got, want) {
			return time.Since(start)
		}
		select {
		case <-deadline:
			t.Fatalf("receivers = %v after %s, want %v", pi.h.Receivers(), within, want)
			return 0
		case <-tick.C:
		}
	}
}

// REQ-5 freshness, the notification path: the other instance clocks the endpoint out, the store
// broadcasts endpoint_presence, and this instance holds it within 5 seconds of the broadcast.
func TestPresenceChangeOnAnotherInstanceIsObservedWithinFiveSeconds(t *testing.T) {
	ctx, pi := newPresenceInstance(t, time.Hour) // no periodic re-read to do the notification's job
	pi.receiversUntil(t, []string{pi.ep}, 5*time.Second)

	if _, err := pi.peer.SetEndpointOverride(ctx, pi.ep, store.Override{Presence: presence.Out, By: store.PresenceByAgent}); err != nil {
		t.Fatalf("clock out on the other instance: %v", err)
	}
	if took := pi.receiversUntil(t, nil, 5*time.Second); took > 5*time.Second {
		t.Fatalf("held %s after the broadcast, want within 5s", took)
	}

	if _, err := pi.peer.ClearEndpointOverride(ctx, pi.ep); err != nil {
		t.Fatalf("clock in on the other instance: %v", err)
	}
	pi.receiversUntil(t, []string{pi.ep}, 5*time.Second)
}

// REQ-5 freshness, the fallback path: the same write reaches the database with NO notification —
// raw SQL, as a write whose NOTIFY was lost arrives — so only the periodic re-read can see it. It
// must, inside the 30-second bound; the production interval is used, so the bound is the one Run
// ships, not a test's.
func TestPresenceChangeWithADroppedNotificationIsObservedWithinThirtySeconds(t *testing.T) {
	if presenceRefreshInterval > 30*time.Second {
		t.Fatalf("the periodic re-read runs every %s, which cannot meet the 30-second bound", presenceRefreshInterval)
	}
	ctx, pi := newPresenceInstance(t, presenceRefreshInterval)
	pi.receiversUntil(t, []string{pi.ep}, 5*time.Second)

	// A write nobody is told about: no store method, so no pg_notify.
	if _, err := pi.pool.Exec(ctx, `UPDATE endpoints SET presence_override = 'out', override_by = 'agent', override_set_at = now()
		WHERE id = $1`, pi.ep); err != nil {
		t.Fatalf("silent write: %v", err)
	}
	start := time.Now()
	took := pi.receiversUntil(t, nil, 30*time.Second)
	t.Logf("held %s after a notification-less write (re-read every %s)", took, presenceRefreshInterval)
	if time.Since(start) > 30*time.Second {
		t.Fatalf("held %s after the write, want within 30s", time.Since(start))
	}
}

// TestPresenceRefresherTicksUntilCancelled: the loop calls refresh on its interval and stops with
// the context — nothing more.
func TestPresenceRefresherTicksUntilCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := make(chan context.Context, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		presenceRefresher(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), func(c context.Context) {
			select {
			case calls <- c:
			default:
			}
		}, 5*time.Millisecond)
	}()
	select {
	case c := <-calls:
		if _, ok := c.Deadline(); !ok {
			t.Fatal("a refresh ran without a deadline")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the refresher never ticked")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the refresher did not exit on cancel")
	}
}

// TestListenEndpointPresenceCarriesTheEndpointID: the presence listener is the todo_ready loop on
// another channel — the payload (an endpoint id) arrives intact and the loop exits on cancel.
func TestListenEndpointPresenceCarriesTheEndpointID(t *testing.T) {
	dsn := os.Getenv("SWITCHBOARD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SWITCHBOARD_TEST_DATABASE_URL to run LISTEN tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const endpointID = "6f0b6e5c-6f4a-4f0e-9b0e-2c1d3e4f5a6c"
	got := make(chan string, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		listenEndpointPresence(ctx, dsn, slog.New(slog.NewTextHandler(io.Discard, nil)),
			func(_ context.Context, id string) {
				select {
				case got <- id:
				default:
				}
			})
	}()
	// The payload the store actually sends (store's notifyPresence): the bare endpoint id.
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	deadline := time.After(8 * time.Second)
	for {
		if _, err := conn.Exec(ctx, `SELECT pg_notify('endpoint_presence', $1)`, endpointID); err != nil {
			t.Fatalf("pg_notify: %v", err)
		}
		select {
		case id := <-got:
			if id != endpointID {
				t.Fatalf("notification payload = %q, want %q", id, endpointID)
			}
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("listener did not exit after context cancel")
			}
			return
		case <-deadline:
			t.Fatal("notification never reached the presence listener")
		case <-time.After(100 * time.Millisecond):
		}
	}
}
