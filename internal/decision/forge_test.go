package decision

// The forge service adapters against a stub forge API: labels are created when the repository
// does not have them, added to the issue, authenticated with the connection's bearer token — and
// nothing else happens (no comment, no close, no retitle, no reaction).

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// stubForge is a stub Gitea/GitHub label API: it records every request's method, path, bearer and
// body, serves one label catalog, and can fail the issue-label POST to exercise the failure path.
type stubForge struct {
	mu       sync.Mutex
	existing []string
	failAdd  bool
	calls    []stubForgeCall
	// answerCreate overrides the create's status; createRecords makes the create record the name
	// anyway (Gitea's duplicate-race shape: the row exists even though this caller lost).
	answerCreate  int
	createRecords bool
}

type stubForgeCall struct {
	Method, Path, Bearer string
	Body                 string
}

func (s *stubForge) handler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	bearer := ""
	if auth := r.Header.Get("Authorization"); auth != "" {
		bearer = auth
	}
	body, _ := io.ReadAll(r.Body)
	s.calls = append(s.calls, stubForgeCall{Method: r.Method, Path: r.URL.Path, Bearer: bearer, Body: string(body)})
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/widgets/labels":
		rows := make([]map[string]string, 0, len(s.existing))
		for _, n := range s.existing {
			rows = append(rows, map[string]string{"name": n})
		}
		_ = json.NewEncoder(w).Encode(rows)
	case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/widgets/labels":
		var in struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(body, &in)
		if s.createRecords || s.answerCreate == 0 {
			s.existing = append(s.existing, in.Name)
		}
		if s.answerCreate != 0 {
			w.WriteHeader(s.answerCreate)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]string{"name": in.Name})
	case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/widgets/issues/42/labels":
		if s.failAdd {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`[]`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (s *stubForge) paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.calls))
	for _, c := range s.calls {
		out = append(out, c.Method+" "+c.Path)
	}
	return out
}

func TestForgeAdapterAppliesLabels(t *testing.T) {
	for name, build := range map[string]func(string, string) ServiceAdapter{
		"gitea":  NewGitea,
		"github": NewGitHub,
	} {
		s := &stubForge{existing: []string{"kind/bug"}}
		srv := httptest.NewServer(http.HandlerFunc(s.handler))
		t.Cleanup(srv.Close)

		a := build(srv.URL, "sekrit")
		target := Target{Forge: "gitea", Repo: "acme/widgets", Number: 42}
		err := a.Apply(context.Background(), target, []Action{
			{Kind: ActionLabel, Value: "kind/bug"}, // already on the repository: no create
			{Kind: ActionLabel, Value: "size/S"},   // missing: created, then added
			{Kind: ActionLabel, Value: "stage/needs-human"},
		})
		if err != nil {
			t.Fatalf("%s: Apply: %v", name, err)
		}
		got := s.paths()
		// The org label read precedes the repo's: an owner that is an organization keeps labels
		// org-wide, and a user owner's 404 fails quietly (the stub answers 404 for it).
		want := []string{
			"GET /orgs/acme/labels",
			"GET /repos/acme/widgets/labels",
			"POST /repos/acme/widgets/labels", // size/S
			"POST /repos/acme/widgets/labels", // stage/needs-human
			"POST /repos/acme/widgets/issues/42/labels",
		}
		if len(got) != len(want) {
			t.Fatalf("%s: calls %v, want %v", name, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s: call %d: got %s, want %s (all: %v)", name, i, got[i], want[i], got)
			}
		}
		// The credential is the connection's token, sent as the bearer the provider reads send.
		if len(s.calls) == 0 || s.calls[len(s.calls)-1].Bearer != "Bearer sekrit" {
			t.Fatalf("%s: bearer not sent", name)
		}
		// The issue-label POST carries the whole label set.
		var in struct {
			Labels []string `json:"labels"`
		}
		if err := json.Unmarshal([]byte(s.calls[len(s.calls)-1].Body), &in); err != nil {
			t.Fatalf("%s: issue labels body: %v", name, err)
		}
		if len(in.Labels) != 3 {
			t.Fatalf("%s: issue labels: got %v, want the 3-label set", name, in.Labels)
		}
	}
}

// TestForgeAdapterIdentities pins the acting identities: argus on Gitea, joestump-agent on GitHub
// — documentation and result naming, never a credential.
func TestForgeAdapterIdentities(t *testing.T) {
	if got := NewGitea("http://x", "t").Identity(); got != "argus" {
		t.Fatalf("gitea identity: got %q", got)
	}
	if got := NewGitHub("http://x", "t").Identity(); got != "joestump-agent" {
		t.Fatalf("github identity: got %q", got)
	}
	if got := NewGitea("http://x", "t").Name(); got != AdapterGitea {
		t.Fatalf("gitea name: got %q", got)
	}
}

// TestForgeAdapterRefusesNonLabelActions pins the react seam's honesty: an action no adapter
// implements is an error, not a silent no-op.
func TestForgeAdapterRefusesNonLabelActions(t *testing.T) {
	s := &stubForge{}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(srv.Close)
	a := NewGitea(srv.URL, "t")
	err := a.Apply(context.Background(), Target{Repo: "acme/widgets", Number: 42},
		[]Action{{Kind: ActionReact, Value: "eyes"}})
	if !errors.Is(err, ErrUnsupportedAction) {
		t.Fatalf("react action: got %v, want ErrUnsupportedAction", err)
	}
	if got := s.paths(); len(got) != 0 {
		t.Fatalf("react action dialed the forge: %v", got)
	}
}

// TestForgeAdapterApplyFailure pins the label-application failure surfacing as an error the
// enricher records, not a swallowed outcome.
func TestForgeAdapterApplyFailure(t *testing.T) {
	s := &stubForge{failAdd: true}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(srv.Close)
	a := NewGitHub(srv.URL, "t")
	err := a.Apply(context.Background(), Target{Repo: "acme/widgets", Number: 42},
		[]Action{{Kind: ActionLabel, Value: "kind/bug"}})
	if err == nil {
		t.Fatal("failed issue-label POST: Apply succeeded, want error")
	}
}

// TestNewAdapter pins the startup refusal for an unknown adapter name.
func TestNewAdapter(t *testing.T) {
	if _, err := NewAdapter("jira", "http://x", "t"); err == nil {
		t.Fatal("unknown adapter accepted")
	}
	if !KnownAdapter(AdapterGitea) || !KnownAdapter(AdapterGitHub) || KnownAdapter("jira") {
		t.Fatal("KnownAdapter disagrees with NewAdapter")
	}
}

// TestForgeAdapterDuplicateCreateTolerated pins the duplicate-create race: Gitea answers a
// duplicate label create with 500 (GitHub with 422), and a sibling adapter's create may have won
// the race between the list and the create. Whatever the status, a re-read that finds the name
// makes the create a success — the label exists, which is all the call owes.
func TestForgeAdapterDuplicateCreateTolerated(t *testing.T) {
	s := &stubForge{existing: []string{}, answerCreate: 500, createRecords: true}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(srv.Close)
	a := NewGitea(srv.URL, "t")
	err := a.Apply(context.Background(), Target{Repo: "acme/widgets", Number: 42},
		[]Action{{Kind: ActionLabel, Value: "bug"}})
	if err != nil {
		t.Fatalf("duplicate create surfaced: %v", err)
	}
}
