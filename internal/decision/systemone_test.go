package decision

// The systemone provider's contract, against a stub HTTP server: the request shape (state plus
// the fixed question set), the tolerant answer parsing (answer/value and probability/confidence
// aliases, string and bool values), and the call failures that surface as errors.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// stubSystemOne answers one canned body and records the last request it saw.
type stubSystemOne struct {
	body   string
	status int
	gotReq requestOut
	got    int
}

func (s *stubSystemOne) handler(w http.ResponseWriter, r *http.Request) {
	s.got++
	s.gotReq = requestOut{}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&s.gotReq); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if s.status != 0 {
		w.WriteHeader(s.status)
	}
	_, _ = w.Write([]byte(s.body))
}

func newStubSystemOne(t *testing.T, body string, status int) (*stubSystemOne, *SystemOne) {
	t.Helper()
	s := &stubSystemOne{body: body, status: status}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(srv.Close)
	p, err := newSystemOne(srv.URL, srv.Client())
	if err != nil {
		t.Fatalf("newSystemOne: %v", err)
	}
	return s, p
}

// TestSystemOneRequestShape pins the call: one POST with the state and the four fixed questions,
// kind as a choice over the org's four kind labels (unprefixed; docs is a flag, not a kind), size
// and risk as scores (risk's middle band spelled "med", matching risk/med), safe as a bool.
func TestSystemOneRequestShape(t *testing.T) {
	s, p := newStubSystemOne(t, `{"answers":[{"id":"safe","answer":true}]}`, 0)
	if _, err := p.Decide(context.Background(), Input{State: "Fix the flake"}); err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if s.got != 1 {
		t.Fatalf("calls: got %d, want 1", s.got)
	}
	if s.gotReq.State != "Fix the flake" {
		t.Fatalf("state: got %q", s.gotReq.State)
	}
	if len(s.gotReq.Questions) != 4 {
		t.Fatalf("questions: got %d, want 4", len(s.gotReq.Questions))
	}
	want := map[string][2]string{
		"kind": {"choice", "bug,feature,toil,story"},
		"size": {"score", "S,M,L,XL"},
		"risk": {"score", "low,med,high"},
		"safe": {"bool", ""},
	}
	for _, q := range s.gotReq.Questions {
		k, ok := want[q.ID]
		if !ok {
			t.Fatalf("unexpected question %q", q.ID)
		}
		if q.Kind != k[0] || strings.Join(q.Options, ",") != k[1] {
			t.Fatalf("question %q: got kind %q options %q, want %q %q", q.ID, q.Kind, strings.Join(q.Options, ","), k[0], k[1])
		}
	}
}

// TestSystemOneTolerantParsing pins the aliases: "value" beside "answer", "confidence" beside
// "probability", a boolean answer normalized to its string form, and a duplicate answer keeping
// its first occurrence.
func TestSystemOneTolerantParsing(t *testing.T) {
	body := `{"answers":[
		{"id":"kind","answer":"bug","probability":0.93},
		{"id":"size","value":"M","confidence":0.85},
		{"id":"safe","answer":false,"probability":0.99},
		{"id":"risk","answer":"low","probability":0.9},
		{"id":"risk","value":"high","probability":1.0}
	]}`
	_, p := newStubSystemOne(t, body, 0)
	res, err := p.Decide(context.Background(), Input{State: "s"})
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	for id, want := range map[string]Answer{
		"kind": {ID: "kind", Value: "bug", Probability: 0.93},
		"size": {ID: "size", Value: "M", Probability: 0.85},
		"safe": {ID: "safe", Value: "false", Probability: 0.99},
		// first occurrence wins: a revision mid-flight cannot flip an answer already parsed
		"risk": {ID: "risk", Value: "low", Probability: 0.9},
	} {
		got := res.Answer(id)
		if got == nil {
			t.Fatalf("answer %q missing", id)
		}
		if got.Value != want.Value || got.Probability != want.Probability {
			t.Fatalf("answer %q: got %+v, want %+v", id, *got, want)
		}
	}
}

// TestSystemOneCallFailures pins which responses are errors the caller retries on: a non-2xx
// status, a body with no answers, and answers that name no question.
func TestSystemOneCallFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		status int
	}{
		"server error":      {`{}`, http.StatusInternalServerError},
		"no answers":        {`{"answers":[]}`, 0},
		"no question named": {`{"answers":[{"id":"","answer":"bug"}]}`, 0},
		"unparseable body":  {`not json`, 0},
	} {
		_, p := newStubSystemOne(t, tc.body, tc.status)
		if _, err := p.Decide(context.Background(), Input{State: "s"}); err == nil {
			t.Fatalf("%s: Decide succeeded, want error", name)
		}
	}
}

// TestNewProviderUnknown pins the startup refusal: a name no provider matches is an error the
// configuration surfaces, not a silently-disabled enrichment.
func TestNewProviderUnknown(t *testing.T) {
	if _, err := NewProvider("hosted-jev", "http://x.example", nil); err == nil || !UnknownProvider(err) {
		t.Fatalf("unknown provider: got %v, want an unknown-provider error", err)
	}
	if !KnownProvider(ProviderSystemOne) {
		t.Fatal("KnownProvider(systemone) is false")
	}
	if _, err := NewProvider(ProviderSystemOne, "not a url", nil); err == nil {
		t.Fatal("malformed endpoint accepted")
	}
	if _, err := NewProvider(ProviderSystemOne, "http://user:pass@x.example", nil); err == nil {
		t.Fatal("endpoint with credentials accepted")
	}
}
