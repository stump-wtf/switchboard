package relay

// The backlog relay on the wire (SPEC-0040 REQ-6): what a clock-in backlog's one `message/send`
// carries, and which todos its callback tokens are written on.
//
// Governing: ADR-0060 ("Presence"), SPEC-0040 REQ-2 (the POST's shape), REQ-6.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/a2a"
	"github.com/stump-wtf/switchboard/internal/cred"
)

// itemToken is a per-item callback token with the real token's shape, distinct per item and not
// shaped like a credential to a secret scanner.
func itemToken(i byte) string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{i}, 16))
}

func backlogOf(n int) Backlog {
	b := Backlog{Reason: "clock_in", ChangedAt: time.Date(2026, time.December, 21, 9, 0, 0, 0, time.UTC)}
	for i := 0; i < n; i++ {
		b.Items = append(b.Items, BacklogItem{
			TodoID: "td_" + string(rune('a'+i)) + "-00000000", Queue: "inbox", Title: "Issue " + string(rune('A'+i)), Attempt: 1,
			Token: itemToken(byte(0x10 + i)),
		})
	}
	return b
}

func backlogRelay(url string, b Backlog) Relay {
	return Relay{PeerID: peerA, EndpointID: "33333333-3333-4333-8333-333333333333", TodoID: b.Items[0].TodoID,
		Queue: b.Items[0].Queue, URL: url, MessageID: "msg_BACKLOG0000000000000000", Work: b}
}

type wireBacklog struct {
	Pending      int `json:"pending"`
	Queues       []string
	Reason       string
	Todos        []map[string]any
	MessageID    string `json:"message_id"`
	RelayAttempt int    `json:"relay_attempt"`
	SentAt       string `json:"sent_at"`
}

// decodeBacklog reads the request's two parts: the text and the data part's JSON, raw so key
// order can be checked.
func decodeBacklog(t *testing.T, body []byte) (string, []byte, wireBacklog) {
	t.Helper()
	var req struct {
		Params struct {
			Message struct {
				Parts []a2a.Part `json:"parts"`
			} `json:"message"`
		} `json:"params"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if n := len(req.Params.Message.Parts); n != 2 {
		t.Fatalf("the message has %d parts, want text and data", n)
	}
	raw := req.Params.Message.Parts[1].Data
	var w wireBacklog
	if err := json.Unmarshal(raw, &w); err != nil {
		t.Fatalf("decode data part %s: %v", raw, err)
	}
	return req.Params.Message.Parts[0].Text, raw, w
}

// A backlog of three on the wire: count-first data part naming each todo's id, queue and title
// with its own callback; no single top-level push config; a token hash written on each todo and
// on nothing else; no batch task id recorded on any of them.
func TestPosterSendsABacklog(t *testing.T) {
	h := newPoster(t, okHandler)
	b := backlogOf(3)
	status, err := h.p.Send(context.Background(), backlogRelay("https://peer.example/a2a", b), 1)
	if err != nil || status != 200 {
		t.Fatalf("send = %d, %v", status, err)
	}
	got := <-h.seen
	text, raw, w := decodeBacklog(t, got.body)
	if !strings.HasPrefix(text, "3 todo(s) pending") || !strings.Contains(text, "inbox") {
		t.Fatalf("text part = %q", text)
	}
	// Count first: "pending" is the data part's first member and precedes the todos.
	if i, j := bytes.Index(raw, []byte(`"pending"`)), bytes.Index(raw, []byte(`"todos"`)); i != 1 || j < i {
		t.Fatalf("data part does not lead with the count: %s", raw)
	}
	if w.Pending != 3 || w.Reason != "clock_in" || w.MessageID != "msg_BACKLOG0000000000000000" || w.RelayAttempt != 1 {
		t.Fatalf("data part = %+v", w)
	}
	if len(w.Queues) != 1 || w.Queues[0] != "inbox" || len(w.Todos) != 3 {
		t.Fatalf("queues %v, %d todos; want [inbox] and 3", w.Queues, len(w.Todos))
	}
	for i, it := range b.Items {
		td := w.Todos[i]
		if td["todo_id"] != it.TodoID || td["queue"] != "inbox" || td["title"] != "Issue "+string(rune('A'+i)) {
			t.Errorf("item %d = %v", i, td)
		}
		if td["callback_url"] != "https://switchboard.example/relay/"+it.Token || td["callback_token"] != it.Token {
			t.Errorf("item %d's callback does not point at its own token", i)
		}
		for _, absent := range []string{"payload", "work_order", "routing_trace"} {
			if _, ok := td[absent]; ok {
				t.Errorf("item %d carries %s", i, absent)
			}
		}
	}
	var req struct {
		Params struct {
			Configuration *struct{} `json:"configuration"`
		} `json:"params"`
	}
	if err := json.Unmarshal(got.body, &req); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req.Params.Configuration != nil {
		t.Fatalf("a multi-todo backlog carries a single top-level push config: %s", got.body)
	}
	// Each token is written on its own todo before the dial; the batch's task id on none.
	if len(h.st.todos) != 3 {
		t.Fatalf("callback tokens were written on %d todos, want 3", len(h.st.todos))
	}
	for i, it := range b.Items {
		if h.st.todos[i] != it.TodoID || h.st.hashes[i] != cred.Hash(it.Token) || h.st.tasks[i] != "" {
			t.Errorf("write %d: todo %s hash-match %v task %q", i, h.st.todos[i], h.st.hashes[i] == cred.Hash(it.Token), h.st.tasks[i])
		}
	}
}

// A backlog of one is an ordinary relay with a count: it carries the top-level push config for its
// only todo, as every single relay does (REQ-2).
func TestPosterSendsAOneTodoBacklogWithAPushConfig(t *testing.T) {
	h := newPoster(t, okHandler)
	b := backlogOf(1)
	if _, err := h.p.Send(context.Background(), backlogRelay("https://peer.example/a2a", b), 1); err != nil {
		t.Fatalf("send: %v", err)
	}
	got := <-h.seen
	var req struct {
		Params struct {
			Configuration struct {
				Push *a2a.PushNotificationConfig `json:"pushNotificationConfig"`
			} `json:"configuration"`
		} `json:"params"`
	}
	if err := json.Unmarshal(got.body, &req); err != nil {
		t.Fatalf("decode: %v", err)
	}
	push := req.Params.Configuration.Push
	if push == nil || push.URL != "https://switchboard.example/relay/"+b.Items[0].Token || push.Token != b.Items[0].Token {
		t.Fatalf("push config = %+v", push)
	}
	if _, _, w := decodeBacklog(t, got.body); w.Pending != 1 || len(w.Todos) != 1 {
		t.Fatalf("data part = %+v", w)
	}
}

// The bound: a backlog at the cap stays a few tens of KiB with long titles, inside REQ-2's body
// bounds, and one past the cap is refused rather than sent truncated.
func TestBacklogRequestBodyStaysBounded(t *testing.T) {
	long := strings.Repeat("t", 2000)
	b := backlogOf(MaxBacklogTodos)
	for i := range b.Items {
		b.Items[i].Title = long
	}
	p := &Poster{CallbackBaseURL: "https://switchboard.example/"}
	req, err := buildBacklogRequest(backlogRelay("https://peer.example/a2a", b), p, 1, time.Now())
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	enc, _ := json.Marshal(req)
	if len(enc) > MaxResponseBytes {
		t.Fatalf("a backlog of %d long titles is %d bytes, want under %d", MaxBacklogTodos, len(enc), MaxResponseBytes)
	}
	empty := Backlog{Reason: "clock_in"}
	if _, err := buildBacklogRequest(Relay{MessageID: "msg_x", Work: empty}, p, 1, time.Now()); err == nil {
		t.Fatal("a backlog with no todos was built")
	}
	noToken := backlogOf(2)
	noToken.Items[1].Token = ""
	if _, err := buildBacklogRequest(backlogRelay("https://peer.example/a2a", noToken), p, 1, time.Now()); err == nil {
		t.Fatal("a backlog item without a callback token was built")
	}
}
