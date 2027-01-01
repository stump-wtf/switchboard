package notifyhook

// The notify-hook dispatcher on an A2A peer endpoint (issue #645, SPEC-0039 REQ "Peer Is an
// Endpoint"): a peer IS an endpoints row, so notify hooks hang off it and fire for its todos
// through the same dispatcher, the same fire-time scope match and the same signed delivery as an
// mcp endpoint's. Skipped without SWITCHBOARD_TEST_DATABASE_URL.
//
// Governing: SPEC-0024 REQ-1 (tenancy), REQ-4, REQ-6; SPEC-0039 REQ "Peer Is an Endpoint";
// ADR-0059 (a peer is an agent plus an endpoint).

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/stump-wtf/switchboard/internal/cred"
	"github.com/stump-wtf/switchboard/internal/db"
	"github.com/stump-wtf/switchboard/internal/store"
	"github.com/stump-wtf/switchboard/internal/testdb"
)

func peerHookPool(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	dsn := os.Getenv("SWITCHBOARD_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SWITCHBOARD_TEST_DATABASE_URL to run the peer notify-hook end-to-end test")
	}
	ctx := context.Background()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	const testDB = "switchboard_test_notifyhook"
	if u.Path != "/"+testDB {
		// Governing: issue #543 — create is serialized across concurrently running packages.
		if err := testdb.Create(ctx, dsn, testDB); err != nil {
			t.Fatalf("create notify-hook test database: %v", err)
		}
		u.Path = "/" + testDB
	}
	pool, err := db.Connect(ctx, u.String())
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
	return pool, ctx
}

// TestNotifyHookDispatchOnPeerEndpoint proves the acceptance criterion "notify hooks work on a peer
// unchanged, because it is an endpoints row": a registered peer gets a notify hook, a verified
// delivery mints a todo pinned to the peer's endpoint, and the dispatcher fires the hook for it
// with a signed POST the reference verifier accepts — the same path an mcp endpoint takes.
func TestNotifyHookDispatchOnPeerEndpoint(t *testing.T) {
	pool, ctx := peerHookPool(t)
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(100 + i)
	}
	box, err := cred.NewSecretBox(key)
	if err != nil {
		t.Fatal(err)
	}
	st := store.New(pool, store.WithSecretCipher(box))

	h, err := st.UpsertHuman(ctx, "https://id.example.com", "peer-hook|owner", "Peer Hook Owner", "owner@example.test")
	if err != nil {
		t.Fatalf("human: %v", err)
	}
	peerRes, err := st.RegisterA2APeer(ctx, store.RegisterPeerParams{
		OwnerHumanID: h.ID, Name: "peer-hook-target",
		Card: store.AgentCardCache{
			Card:      json.RawMessage(`{"name":"peer-hook-target","url":"https://peer-hook.example/a2a"}`),
			SourceURL: "https://peer-hook.example/.well-known/agent-card.json",
			FetchedAt: time.Now(),
		},
		CredHash: "peer-hook-hash", CredPrefix: "sbk_peerhook", Slug: "peer-hook-12345678",
		Queues: []string{"inbox", "deploys"}, Verbs: []string{"list_todos", "claim", "complete"},
	})
	if err != nil {
		t.Fatalf("register peer: %v", err)
	}
	epP := peerRes.Endpoint
	if epP.Transport != store.TransportA2A {
		t.Fatalf("peer transport = %q, want a2a", epP.Transport)
	}

	rcv := newReceiver(t)
	secret, err := MintSecret()
	if err != nil {
		t.Fatal(err)
	}
	hook, err := st.CreateNotifyHook(ctx, epP.ID, rcv.hookURL("/sb"), nil, false, secret, 5)
	if err != nil {
		t.Fatalf("create hook: %v", err)
	}

	hh := newHarness(t, nil, rcv, func(o *Options) { o.Store = st })
	st.SetTodoReadyHook(hh.d.Enqueue)
	defer st.SetTodoReadyHook(nil)

	// A verified delivery mints a todo on the peer's endpoint; the ready hook hands it to the
	// dispatcher, which resolves the peer's dispatch facts and fires its hooks.
	_, td, created, err := st.CreateEventTodo(ctx,
		store.EventInput{Source: "gitea", Family: "webhook", EventType: "issues", ExternalID: "peer-hook-1",
			TrustMode: "signed", Verified: true, Payload: []byte(`{"secret":"payload-value"}`)},
		store.CreateTodoParams{EndpointID: epP.ID, Queue: "inbox", Source: "gitea", Kind: "issue", Title: "issue peer-hook-1",
			Payload: []byte(`{"secret":"payload-value"}`), IdempotencyKey: "peer-hook-1"})
	if err != nil || !created {
		t.Fatalf("create todo: created=%v err=%v", created, err)
	}
	if td.EndpointID != epP.ID {
		t.Fatalf("todo endpoint = %q, want the peer's %q", td.EndpointID, epP.ID)
	}

	dl := hh.wait(t)
	if !dl.Delivered || dl.HookID != hook.ID || dl.EndpointID != epP.ID {
		t.Fatalf("delivery = %+v", dl)
	}
	reqs := rcv.got()
	if len(reqs) != 1 {
		t.Fatalf("receiver saw %d requests, want 1", len(reqs))
	}
	r := reqs[0]
	if !referenceVerify(secret, r.header.Get("webhook-id"), r.header.Get("webhook-timestamp"), r.body, r.header.Get("webhook-signature")) {
		t.Fatal("reference verifier rejected a notification signed under the stored (sealed) secret")
	}
	var body map[string]any
	if err := json.Unmarshal(r.body, &body); err != nil {
		t.Fatal(err)
	}
	if body["todo_id"] != td.ID || body["reason"] != "created" || body["endpoint"] != epP.Slug ||
		strings.Contains(string(r.body), "payload-value") {
		t.Fatalf("body = %s", r.body)
	}

	// A second queue the peer's scope grants fires the same hook: hooks match at fire time on the
	// endpoint's scope, and the peer's scope is its endpoint scope.
	_, td2, created2, err := st.CreateEventTodo(ctx,
		store.EventInput{Source: "gitea", Family: "webhook", EventType: "issues", ExternalID: "peer-hook-2",
			TrustMode: "signed", Verified: true, Payload: []byte(`{}`)},
		store.CreateTodoParams{EndpointID: epP.ID, Queue: "deploys", Source: "gitea", Kind: "issue", Title: "issue peer-hook-2",
			Payload: []byte(`{}`), IdempotencyKey: "peer-hook-2"})
	if err != nil || !created2 {
		t.Fatalf("create second todo: created=%v err=%v", created2, err)
	}
	dl = hh.wait(t)
	if !dl.Delivered || dl.HookID != hook.ID {
		t.Fatalf("second delivery = %+v", dl)
	}
	if td2.Queue != "deploys" {
		t.Fatalf("second todo queue = %q, want deploys", td2.Queue)
	}
}
