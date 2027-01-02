package decision

// The forge service adapters against a stub forge API: the labels that already exist (the
// repository's and, on Gitea, the organization's) are added to the issue, authenticated with the
// decider's write credential as the bearer; a label that does not exist is reported absent and
// never created; and the two state actions are one PATCH each — nothing else happens (no
// comment, no retitle, no reaction).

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
// body, serves one repository label catalog and (when org is set) a Gitea organization's, and can
// fail the issue-label POST to exercise the failure path.
type stubForge struct {
	mu       sync.Mutex
	existing []string
	failAdd  bool
	calls    []stubForgeCall
	// org is the organization's label catalog: set, GET /orgs/acme/labels serves it; orgStatus
	// overrides that answer's status (403, say, to exercise the quiet fallback). Both unset, the
	// org read 404s as it does for a user owner.
	org       []string
	orgStatus int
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
	case r.Method == http.MethodGet && r.URL.Path == "/orgs/acme/labels" && (s.org != nil || s.orgStatus != 0):
		if s.orgStatus != 0 {
			w.WriteHeader(s.orgStatus)
			return
		}
		rows := make([]map[string]string, 0, len(s.org))
		for _, n := range s.org {
			rows = append(rows, map[string]string{"name": n})
		}
		_ = json.NewEncoder(w).Encode(rows)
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
	case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/widgets/issues/42":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"state":"closed"}`))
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
		s := &stubForge{existing: []string{"bug", "size/S"}}
		srv := httptest.NewServer(http.HandlerFunc(s.handler))
		t.Cleanup(srv.Close)

		a := build(srv.URL, "sekrit")
		target := Target{Forge: "gitea", Repo: "acme/widgets", Number: 42}
		err := a.Apply(context.Background(), target, []Action{
			{Kind: ActionLabel, Value: "bug"},               // exists: added
			{Kind: ActionLabel, Value: "size/S"},            // exists: added
			{Kind: ActionLabel, Value: "stage/needs-human"}, // absent: named, never created
		})
		if !errors.Is(err, ErrLabelsAbsent) {
			t.Fatalf("%s: absent label not reported: %v", name, err)
		}
		if names, ok := absentLabels(err); !ok || !contains(names, "stage/needs-human") {
			t.Fatalf("%s: absent names: %q", name, names)
		}
		got := s.paths()
		// The org label read precedes the repo's; NO label create ever happens (the taxonomy is
		// curated on the forge — a created label would be a gray duplicate).
		want := []string{
			"GET /orgs/acme/labels",
			"GET /repos/acme/widgets/labels",
			"POST /repos/acme/widgets/issues/42/labels",
		}
		if len(got) != len(want) {
			t.Fatalf("%s: calls %v, want %v (and no label creates)", name, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s: call %d: got %s, want %s (all: %v)", name, i, got[i], want[i], got)
			}
		}
		// The credential is the decider's write token, sent as the bearer.
		if len(s.calls) == 0 || s.calls[len(s.calls)-1].Bearer != "Bearer sekrit" {
			t.Fatalf("%s: bearer not sent", name)
		}
		// The issue-label POST carries only the labels that exist.
		var in struct {
			Labels []string `json:"labels"`
		}
		if err := json.Unmarshal([]byte(s.calls[len(s.calls)-1].Body), &in); err != nil {
			t.Fatalf("%s: issue labels body: %v", name, err)
		}
		if len(in.Labels) != 2 || in.Labels[0] != "bug" || in.Labels[1] != "size/S" {
			t.Fatalf("%s: issue labels: got %v, want the 2 existing labels", name, in.Labels)
		}
	}
}

// TestForgeAdapterCloseReopen pins the state actions: one PATCH per state action, escaped, and
// nothing else.
func TestForgeAdapterCloseReopen(t *testing.T) {
	for name, tc := range map[string]struct {
		kind ActionKind
		want string
	}{
		"close":  {ActionClose, "closed"},
		"reopen": {ActionReopen, "open"},
	} {
		s := &stubForge{}
		srv := httptest.NewServer(http.HandlerFunc(s.handler))
		t.Cleanup(srv.Close)
		a := NewGitea(srv.URL, "t")
		if err := a.Apply(context.Background(), Target{Repo: "acme/widgets", Number: 42},
			[]Action{{Kind: tc.kind}}); err != nil {
			t.Fatalf("%s: Apply: %v", name, err)
		}
		calls := s.paths()
		if len(calls) != 1 {
			t.Fatalf("%s: calls %v, want one PATCH", name, calls)
		}
		if calls[0] != "PATCH /repos/acme/widgets/issues/42" {
			t.Fatalf("%s: call: %s", name, calls[0])
		}
		if !contains(s.calls[0].Body, `"state":"`+tc.want+`"`) {
			t.Fatalf("%s: body: %s", name, s.calls[0].Body)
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

// TestForgeAdapterNeverCreates pins the no-create policy: no label create is ever issued, and a
// label the repository does not carry rides back as ErrLabelsAbsent with the names.
func TestForgeAdapterNeverCreates(t *testing.T) {
	s := &stubForge{existing: []string{}}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(srv.Close)
	a := NewGitea(srv.URL, "t")
	err := a.Apply(context.Background(), Target{Repo: "acme/widgets", Number: 42},
		[]Action{{Kind: ActionLabel, Value: "bug"}})
	if !errors.Is(err, ErrLabelsAbsent) {
		t.Fatalf("absent label not reported: %v", err)
	}
	for _, c := range s.paths() {
		if c == "POST /repos/acme/widgets/labels" {
			t.Fatalf("a label was created: %v", s.paths())
		}
	}
}

// TestForgeAdapterOrgLabels pins the organization read: a label the repository does not carry but
// its Gitea owner does is applied — found, so never absent and never created — and a refused org
// read (a user owner, a credential that cannot read it) falls back quietly to the repository's
// list alone.
func TestForgeAdapterOrgLabels(t *testing.T) {
	// The org carries the label; the repository does not: applied, by way of the org read.
	s := &stubForge{existing: []string{}, org: []string{"stage/needs-human"}}
	srv := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(srv.Close)
	a := NewGitea(srv.URL, "t")
	if err := a.Apply(context.Background(), Target{Repo: "acme/widgets", Number: 42},
		[]Action{{Kind: ActionLabel, Value: "stage/needs-human"}}); err != nil {
		t.Fatalf("an org label the repository lacks must be found: %v", err)
	}
	want := []string{"GET /orgs/acme/labels", "GET /repos/acme/widgets/labels", "POST /repos/acme/widgets/issues/42/labels"}
	if got := s.paths(); len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("calls %v, want %v", got, want)
	}
	if body := s.calls[len(s.calls)-1].Body; !contains(body, `"stage/needs-human"`) {
		t.Fatalf("issue labels body: %s", body)
	}

	// The org read is refused: quietly, and the repository's list alone answers — here nothing,
	// so the label is absent and no create follows.
	s = &stubForge{existing: []string{}, orgStatus: http.StatusForbidden}
	srv2 := httptest.NewServer(http.HandlerFunc(s.handler))
	t.Cleanup(srv2.Close)
	if err := NewGitea(srv2.URL, "t").Apply(context.Background(), Target{Repo: "acme/widgets", Number: 42},
		[]Action{{Kind: ActionLabel, Value: "bug"}}); !errors.Is(err, ErrLabelsAbsent) {
		t.Fatalf("a refused org read must fall back to the repository's list: %v", err)
	}
	if got, want := s.paths(), []string{"GET /orgs/acme/labels", "GET /repos/acme/widgets/labels"}; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("calls %v, want %v", got, want)
	}
}
