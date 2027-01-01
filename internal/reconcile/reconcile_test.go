package reconcile

// Tests for the reconcile pass. The provider half runs against the real GitHub and Gitea clients
// pointed at httptest servers; the store and the redriver are fakes, because what the pass owes
// them is the choice of items and the order it makes them in, and a fake records exactly that.
//
// Governing: stump.wtf/switchboard#616; ADR-0052 Decision 2, ADR-0063.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/ingest"
	"github.com/stump-wtf/switchboard/internal/provider"
	"github.com/stump-wtf/switchboard/internal/store"
)

var fixedNow = time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)

// item is one listed item a test server answers with.
type item struct {
	number  int
	title   string
	state   string
	author  string
	updated time.Time
	pull    bool
}

func (it item) row() string {
	row := fmt.Sprintf(`{"number":%d,"title":%q,"state":%q,"html_url":"https://git.test/octo/repo/issues/%d",
		"updated_at":%q,"body":"the body","user":{"login":%q,"id":7},"labels":[{"name":"bug"}]}`,
		it.number, it.title, it.state, it.number, it.updated.UTC().Format(time.RFC3339), it.author)
	if it.pull {
		row = strings.TrimSuffix(row, "}") + `,"pull_request":{"url":"https://api.test/repos/octo/repo/pulls/9"},"draft":false}`
	}
	return row
}

func rows(items []item) string {
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, it.row())
	}
	return "[" + strings.Join(parts, ",") + "]"
}

// giteaServer answers Gitea's two listings: issues (non-PR rows) and pulls.
func giteaServer(t *testing.T, issues, pulls []item, hooks ...func(http.ResponseWriter)) *httptest.Server {
	t.Helper()
	hook := firstHook(hooks)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hook != nil {
			hook(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/issues"):
			_, _ = w.Write([]byte(rows(issues)))
		case strings.HasSuffix(r.URL.Path, "/pulls"):
			_, _ = w.Write([]byte(rows(pulls)))
		default:
			t.Errorf("unexpected request %s", r.URL)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// githubServer answers GitHub's one listing, which carries pull requests too.
func githubServer(t *testing.T, issues []item, hooks ...func(http.ResponseWriter)) *httptest.Server {
	t.Helper()
	hook := firstHook(hooks)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hook != nil {
			hook(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(rows(issues)))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// firstHook is the optional answer-override a server takes.
func firstHook(hooks []func(http.ResponseWriter)) func(http.ResponseWriter) {
	if len(hooks) == 0 {
		return nil
	}
	return hooks[0]
}

// fakeStore is the reads the pass makes, answered from memory.
type fakeStore struct {
	listErr  error
	webhooks []store.Webhook
	conn     map[string]store.ProviderConnection
	seen     map[int]time.Time
	seenErr  error
	seenArgs []struct {
		since time.Time
		max   int
	}
}

func (f *fakeStore) ProviderConnectedWebhooks(context.Context) ([]store.Webhook, error) {
	return f.webhooks, f.listErr
}

func (f *fakeStore) ProviderReadConnection(_ context.Context, webhookID string) (store.ProviderConnection, error) {
	return f.conn[webhookID], nil
}

func (f *fakeStore) RecentIntakeForWebhook(_ context.Context, _ string, since time.Time, maxEvents int) (map[int]time.Time, error) {
	f.seenArgs = append(f.seenArgs, struct {
		since time.Time
		max   int
	}{since, maxEvents})
	if f.seenErr != nil {
		return nil, f.seenErr
	}
	if f.seen == nil {
		return map[int]time.Time{}, nil
	}
	return f.seen, nil
}

// fakeRedriver records every synthesis and answers as told.
type fakeRedriver struct {
	mu     sync.Mutex
	got    []ingest.Synthesis
	answer func(ingest.Synthesis) (ingest.RedriveOutcome, error)
}

func (f *fakeRedriver) Redrive(_ context.Context, s ingest.Synthesis) (ingest.RedriveOutcome, error) {
	f.mu.Lock()
	f.got = append(f.got, s)
	f.mu.Unlock()
	if f.answer != nil {
		return f.answer(s)
	}
	return ingest.RedriveOutcome{Disposition: store.DispositionRouted, Inserted: true}, nil
}

func (f *fakeRedriver) syntheses() []ingest.Synthesis {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ingest.Synthesis(nil), f.got...)
}

// fakeMetrics records every counter increment as "family:webhook:label".
type fakeMetrics struct {
	mu    sync.Mutex
	lines []string
}

func (m *fakeMetrics) add(family, webhookID, label string) {
	m.mu.Lock()
	m.lines = append(m.lines, family+":"+webhookID+":"+label)
	m.mu.Unlock()
}

func (m *fakeMetrics) ReconcileRead(webhookID, outcome string) { m.add("read", webhookID, outcome) }
func (m *fakeMetrics) ReconcileItem(webhookID, outcome string) { m.add("item", webhookID, outcome) }
func (m *fakeMetrics) ReconcileRedriven(webhookID, disposition string) {
	m.add("redriven", webhookID, disposition)
}

func (m *fakeMetrics) count(prefix string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, l := range m.lines {
		if l == prefix {
			n++
		}
	}
	return n
}

func quietLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// newPass wires a pass whose clock is fixedNow and whose sleeps are recorded, not taken.
func newPass(t *testing.T, st Store, rd Redriver, cfg Config, origins []string) (*Pass, *fakeMetrics, *[]time.Duration) {
	t.Helper()
	m := &fakeMetrics{}
	p := New(st, rd, quietLog(), cfg, origins)
	p.SetMetrics(m)
	p.now = func() time.Time { return fixedNow }
	var sleeps []time.Duration
	p.sleep = func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		return nil
	}
	return p, m, &sleeps
}

func readyWebhook(id, source, baseURL string) store.Webhook {
	return store.Webhook{ID: id, EndpointID: "ep-" + id, SourceType: source, TargetQueue: "reviews",
		TrustedActors: []byte(`{"logins":["alice"]}`), ProviderBaseURL: baseURL, ProviderRepo: "octo/repo",
		ProviderReadTokenSet: true}
}

func readyConn(source, baseURL string) store.ProviderConnection {
	return store.ProviderConnection{BaseURL: baseURL, Repo: "octo/repo", Token: "tok", State: store.ProviderConnectionReady}
}

func minutesAgo(m int) time.Time { return fixedNow.Add(-time.Duration(m) * time.Minute) }

// TestPassDryRunIsTheDefaultAndWritesNothing is the safety story: the zero configuration is a dry
// run, the pass reads the provider, finds what intake never saw, reports each item, and hands the
// redriver nothing.
func TestPassDryRunIsTheDefaultAndWritesNothing(t *testing.T) {
	issues := []item{{number: 7, title: "Lost", state: "open", author: "alice", updated: minutesAgo(40)}}
	srv := giteaServer(t, issues, nil)
	st := &fakeStore{
		webhooks: []store.Webhook{readyWebhook("wh1", "gitea", srv.URL+"/api/v1")},
		conn:     map[string]store.ProviderConnection{"wh1": readyConn("gitea", srv.URL+"/api/v1")},
	}
	rd := &fakeRedriver{}
	p, m, sleeps := newPass(t, st, rd, Config{}, nil)
	if p.Config().Apply {
		t.Fatal("the zero configuration is not a dry run")
	}

	rep, err := p.Run(context.Background())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !rep.DryRun || rep.Webhooks != 1 || rep.Stranded != 1 || rep.Redriven != 0 {
		t.Fatalf("report = %+v, want a dry run over one webhook with one stranded item", rep)
	}
	if got := rd.syntheses(); len(got) != 0 {
		t.Fatalf("a dry run handed the redriver %d syntheses", len(got))
	}
	if len(*sleeps) != 0 {
		t.Fatalf("a dry run slept %d times", len(*sleeps))
	}
	if m.count("item:wh1:stranded") != 1 || m.count("read:wh1:read") != 1 {
		t.Fatalf("metrics = %v, want one read and one stranded item", m.lines)
	}
}

// TestPassDedupeAgainstAcceptedIntake is the dedupe: an item intake recorded at or after its
// update is not stranded, one recorded before it is, and the clock skew absorbs a delivery that
// lands just behind. The intake read is bounded by the lookback, widened by the skew.
func TestPassDedupeAgainstAcceptedIntake(t *testing.T) {
	issues := []item{
		{number: 1, title: "seen after update", state: "open", updated: minutesAgo(60)},
		{number: 2, title: "seen before update", state: "open", updated: minutesAgo(30)},
		{number: 3, title: "seen within skew", state: "open", updated: minutesAgo(45)},
		{number: 4, title: "never seen", state: "open", updated: minutesAgo(50)},
	}
	srv := giteaServer(t, issues, nil)
	st := &fakeStore{
		webhooks: []store.Webhook{readyWebhook("wh1", "gitea", srv.URL+"/api/v1")},
		conn:     map[string]store.ProviderConnection{"wh1": readyConn("gitea", srv.URL+"/api/v1")},
		seen: map[int]time.Time{
			1: minutesAgo(59),                        // after the update: seen
			2: minutesAgo(35),                        // before the update, beyond the skew: the update was never seen
			3: minutesAgo(45).Add(-90 * time.Second), // before the update but inside the 2m skew: seen
		},
	}
	rd := &fakeRedriver{}
	p, _, _ := newPass(t, st, rd, Config{Apply: true}, nil)

	rep, err := p.Run(context.Background())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	got := rd.syntheses()
	if len(got) != 2 || rep.Stranded != 2 {
		t.Fatalf("redriven %d, want items 2 and 4 only; report %+v", len(got), rep)
	}
	numbers := []string{itemNumberOf(t, got[0]), itemNumberOf(t, got[1])}
	if numbers[0] != "4" || numbers[1] != "2" { // oldest update first
		t.Errorf("redrove %v, want [4 2]", numbers)
	}
	if len(st.seenArgs) != 1 {
		t.Fatalf("intake read %d times, want once", len(st.seenArgs))
	}
	if want := fixedNow.Add(-DefaultLookback - DefaultClockSkew); !st.seenArgs[0].since.Equal(want) {
		t.Errorf("intake read since %v, want lookback widened by the skew %v", st.seenArgs[0].since, want)
	}
	if st.seenArgs[0].max != DefaultMaxEvents {
		t.Errorf("intake read cap = %d, want %d", st.seenArgs[0].max, DefaultMaxEvents)
	}
}

// itemNumberOf reads issue.number or pull_request.number out of a synthesized body.
func itemNumberOf(t *testing.T, s ingest.Synthesis) string {
	t.Helper()
	var body struct {
		Issue       *struct{ Number int } `json:"issue"`
		PullRequest *struct{ Number int } `json:"pull_request"`
	}
	if err := json.Unmarshal(s.Body, &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	switch {
	case body.Issue != nil:
		return fmt.Sprint(body.Issue.Number)
	case body.PullRequest != nil:
		return fmt.Sprint(body.PullRequest.Number)
	}
	return "none"
}

// TestPassAgeGateLeavesFreshItemsAlone: an item updated within the age gate is probably still in
// flight and is left alone, whatever intake has recorded; one past it is judged.
func TestPassAgeGateLeavesFreshItemsAlone(t *testing.T) {
	issues := []item{
		{number: 1, title: "fresh", state: "open", updated: minutesAgo(5)},
		{number: 2, title: "old enough", state: "open", updated: minutesAgo(int(DefaultAgeGate/time.Minute) + 1)},
	}
	srv := giteaServer(t, issues, nil)
	st := &fakeStore{
		webhooks: []store.Webhook{readyWebhook("wh1", "gitea", srv.URL+"/api/v1")},
		conn:     map[string]store.ProviderConnection{"wh1": readyConn("gitea", srv.URL+"/api/v1")},
	}
	rd := &fakeRedriver{}
	p, _, _ := newPass(t, st, rd, Config{Apply: true}, nil)
	if _, err := p.Run(context.Background()); err != nil {
		t.Fatalf("run: %v", err)
	}
	got := rd.syntheses()
	if len(got) != 1 || itemNumberOf(t, got[0]) != "2" {
		t.Fatalf("redrove %d items, want only the one past the age gate", len(got))
	}
}

// TestPassRedrivesOldestFirstCappedAndSpaced pins the write shape: oldest update first, at most
// batch-cap items per pass, a pause between every two, and the remainder counted as capped for the
// next pass.
func TestPassRedrivesOldestFirstCappedAndSpaced(t *testing.T) {
	var issues []item
	for n := 8; n >= 1; n-- { // listed newest first
		issues = append(issues, item{number: n, title: fmt.Sprintf("item %d", n), state: "open", updated: minutesAgo(20 + n)})
	}
	srv := giteaServer(t, issues, nil)
	st := &fakeStore{
		webhooks: []store.Webhook{readyWebhook("wh1", "gitea", srv.URL+"/api/v1")},
		conn:     map[string]store.ProviderConnection{"wh1": readyConn("gitea", srv.URL+"/api/v1")},
	}
	rd := &fakeRedriver{}
	p, m, sleeps := newPass(t, st, rd, Config{Apply: true, BatchCap: 3, Spacing: 2 * time.Second}, nil)

	rep, err := p.Run(context.Background())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	got := rd.syntheses()
	if len(got) != 3 {
		t.Fatalf("redrove %d items, want the cap of 3", len(got))
	}
	for i, want := range []string{"8", "7", "6"} { // oldest updates first: #8 was updated longest ago
		if got := itemNumberOf(t, got[i]); got != want {
			t.Errorf("redrive %d = item %s, want %s", i, got, want)
		}
	}
	if len(*sleeps) != 2 {
		t.Errorf("slept %d times for %d items, want one pause between each pair", len(*sleeps), len(got))
	}
	if rep.Capped != 5 || rep.Redriven != 3 || rep.Stranded != 8 {
		t.Errorf("report = %+v, want 8 stranded, 3 redriven, 5 capped", rep)
	}
	if m.count("item:wh1:capped") != 5 || m.count("item:wh1:stranded") != 3 || m.count("redriven:wh1:routed") != 3 {
		t.Errorf("metrics = %v", m.lines)
	}
}

// TestPassSynthesizesForgeShapedDeliveries pins what a re-drive hands intake for each forge: the
// forge's event shape around the provider's own row, who made it as the sender, the headers the
// forge sends, and a delivery id that is the same for the same update and new for a new one.
func TestPassSynthesizesForgeShapedDeliveries(t *testing.T) {
	giteaSrv := giteaServer(t,
		[]item{{number: 7, title: "Closed issue", state: "closed", author: "alice", updated: minutesAgo(30)}},
		[]item{{number: 9, title: "Open PR", state: "open", author: "bob", updated: minutesAgo(35), pull: true}})
	githubSrv := githubServer(t, []item{
		{number: 7, title: "Open issue", state: "open", author: "carol", updated: minutesAgo(30)},
		{number: 9, title: "Draft PR", state: "open", author: "dave", updated: minutesAgo(35), pull: true},
	})
	st := &fakeStore{
		webhooks: []store.Webhook{
			readyWebhook("g", "gitea", giteaSrv.URL+"/api/v1"),
			readyWebhook("h", "github", githubSrv.URL),
		},
		conn: map[string]store.ProviderConnection{
			"g": readyConn("gitea", giteaSrv.URL+"/api/v1"),
			"h": readyConn("github", githubSrv.URL),
		},
	}
	rd := &fakeRedriver{}
	p, _, _ := newPass(t, st, rd, Config{Apply: true}, nil)
	if _, err := p.Run(context.Background()); err != nil {
		t.Fatalf("run: %v", err)
	}
	got := rd.syntheses()
	if len(got) != 4 {
		t.Fatalf("redrove %d items, want two per forge", len(got))
	}
	byKey := map[string]ingest.Synthesis{}
	for _, s := range got {
		byKey[s.Webhook.SourceType+":"+itemNumberOf(t, s)] = s
	}

	gi := byKey["gitea:7"]
	if gi.Event != "issues" || gi.Headers.Get("X-Gitea-Event") != "issues" ||
		gi.Headers.Get("X-Gitea-Event-Type") != "issue_closed" || gi.Headers.Get("Content-Type") != "application/json" {
		t.Errorf("gitea issue headers = %v, want issues / issues_closed", gi.Headers)
	}
	if gi.DeliveryID != fmt.Sprintf("reconcile:issue:7:%d", minutesAgo(30).Unix()) {
		t.Errorf("gitea issue delivery id = %q", gi.DeliveryID)
	}
	var giteaBody struct {
		Action      string          `json:"action"`
		Issue       json.RawMessage `json:"issue"`
		PullRequest json.RawMessage `json:"pull_request"`
		Repository  struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Sender struct{ Login string } `json:"sender"`
	}
	if err := json.Unmarshal(gi.Body, &giteaBody); err != nil {
		t.Fatalf("gitea body: %v", err)
	}
	if giteaBody.Action != "closed" || giteaBody.Repository.FullName != "octo/repo" || giteaBody.Sender.Login != "alice" {
		t.Errorf("gitea issue body = action %q repo %q sender %q", giteaBody.Action, giteaBody.Repository.FullName, giteaBody.Sender.Login)
	}
	if len(giteaBody.PullRequest) != 0 || !strings.Contains(string(giteaBody.Issue), `"title":"Closed issue"`) {
		t.Errorf("gitea issue body carries pull_request %s or lost the row %s", giteaBody.PullRequest, giteaBody.Issue)
	}

	gp := byKey["gitea:9"]
	if gp.Event != "pull_request" || gp.Headers.Get("X-Gitea-Event") != "pull_request" ||
		gp.Headers.Get("X-Gitea-Event-Type") != "pull_request_opened" {
		t.Errorf("gitea PR headers = %v", gp.Headers)
	}
	var giteaPull struct {
		Action      string                 `json:"action"`
		Issue       json.RawMessage        `json:"issue"`
		PullRequest json.RawMessage        `json:"pull_request"`
		Sender      struct{ Login string } `json:"sender"`
	}
	if err := json.Unmarshal(gp.Body, &giteaPull); err != nil {
		t.Fatalf("gitea PR body: %v", err)
	}
	if giteaPull.Action != "opened" || giteaPull.Sender.Login != "bob" || len(giteaPull.Issue) != 0 ||
		!strings.Contains(string(giteaPull.PullRequest), `"title":"Open PR"`) {
		t.Errorf("gitea PR body = action %q sender %q issue %s pull %s", giteaPull.Action, giteaPull.Sender.Login, giteaPull.Issue, giteaPull.PullRequest)
	}

	hi := byKey["github:7"]
	if hi.Event != "issues" || hi.Headers.Get("X-GitHub-Event") != "issues" || hi.Headers.Get("X-GitHub-Delivery") != hi.DeliveryID ||
		hi.Headers.Get("X-Gitea-Event") != "" || hi.Headers.Get("X-Gitea-Delivery") != "" {
		t.Errorf("github issue = event %q delivery %q headers %v, want the GitHub headers only", hi.Event, hi.DeliveryID, hi.Headers)
	}
	var githubBody struct {
		Action string                 `json:"action"`
		Issue  json.RawMessage        `json:"issue"`
		Sender struct{ Login string } `json:"sender"`
	}
	if err := json.Unmarshal(hi.Body, &githubBody); err != nil {
		t.Fatalf("github body: %v", err)
	}
	if githubBody.Action != "opened" || githubBody.Sender.Login != "carol" || !strings.Contains(string(githubBody.Issue), `"login":"carol"`) {
		t.Errorf("github issue body = action %q sender %q row %s", githubBody.Action, githubBody.Sender.Login, githubBody.Issue)
	}
	hp := byKey["github:9"]
	if hp.Event != "pull_request" || hp.Headers.Get("X-GitHub-Event") != "pull_request" {
		t.Errorf("github PR = event %q headers %v, want pull_request", hp.Event, hp.Headers)
	}

	// The same item and update synthesize the same delivery id; a new update is a new delivery.
	wh := readyWebhook("g", "gitea", giteaSrv.URL)
	one, _ := synthesize(wh, provider.Repo{Owner: "octo", Name: "repo"}, provider.WorkItem{Kind: provider.KindIssue, Number: 7, State: "closed", UpdatedAt: minutesAgo(30), Raw: []byte(`{"number":7}`)})
	two, _ := synthesize(wh, provider.Repo{Owner: "octo", Name: "repo"}, provider.WorkItem{Kind: provider.KindIssue, Number: 7, State: "closed", UpdatedAt: minutesAgo(30), Raw: []byte(`{"number":7}`)})
	if one.DeliveryID != two.DeliveryID || one.DeliveryID != gi.DeliveryID {
		t.Errorf("delivery ids differ for one update: %q %q %q", one.DeliveryID, two.DeliveryID, gi.DeliveryID)
	}
	if string(one.Body) != string(two.Body) {
		t.Errorf("bodies differ for one update:\n%s\n%s", one.Body, two.Body)
	}
	again, _ := synthesize(wh, provider.Repo{Owner: "octo", Name: "repo"}, provider.WorkItem{Kind: provider.KindIssue, Number: 7, State: "closed", UpdatedAt: minutesAgo(29), Raw: []byte(`{"number":7}`)})
	if again.DeliveryID == one.DeliveryID {
		t.Errorf("a new update kept the delivery id %q", again.DeliveryID)
	}
	if _, err := synthesize(wh, provider.Repo{Owner: "octo", Name: "repo"}, provider.WorkItem{Kind: provider.KindIssue, Number: 7, State: "open", UpdatedAt: minutesAgo(29)}); err == nil {
		t.Errorf("an item without its listing row synthesized a delivery")
	}
}

// TestPassSkipsWhatItCannotRead: a webhook awaiting its credential is skipped without a request, so
// is one whose address the operator's allowlist no longer admits, and neither counts as stranded.
func TestPassSkipsWhatItCannotRead(t *testing.T) {
	requests := 0
	srv := giteaServer(t, nil, nil, func(w http.ResponseWriter) { requests++; w.WriteHeader(500) })
	awaiting := readyWebhook("w1", "gitea", srv.URL+"/api/v1")
	awaiting.ProviderReadTokenSet = false
	disallowed := readyWebhook("w2", "gitea", "https://elsewhere.test/api/v1")
	st := &fakeStore{
		webhooks: []store.Webhook{awaiting, disallowed},
		conn: map[string]store.ProviderConnection{
			"w1": {BaseURL: srv.URL + "/api/v1", Repo: "octo/repo", State: store.ProviderConnectionAwaitingCredential},
			"w2": readyConn("gitea", "https://elsewhere.test/api/v1"),
		},
	}
	rd := &fakeRedriver{}
	p, m, _ := newPass(t, st, rd, Config{Apply: true}, []string{srv.URL})
	rep, err := p.Run(context.Background())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if rep.Skipped != 2 || rep.Stranded != 0 || rep.Unreadable != 0 || requests != 0 {
		t.Fatalf("report = %+v with %d requests, want two skipped and nothing read", rep, requests)
	}
	if m.count("read:w1:skipped") != 1 || m.count("read:w2:skipped") != 1 || len(rd.syntheses()) != 0 {
		t.Errorf("metrics = %v, redrives = %d", m.lines, len(rd.syntheses()))
	}
}

// TestPassFailsClosedWhenItCannotDiff: a provider error, an intake window past its cap, and a
// listing walk past its page cap each make the webhook unreadable, and nothing is re-driven —
// because the items a partial answer did not reach look exactly like stranded ones.
func TestPassFailsClosedWhenItCannotDiff(t *testing.T) {
	stranded := []item{{number: 7, title: "Lost", state: "open", updated: minutesAgo(40)}}

	t.Run("provider error", func(t *testing.T) {
		srv := giteaServer(t, stranded, nil, func(w http.ResponseWriter) { w.WriteHeader(http.StatusForbidden) })
		st := &fakeStore{
			webhooks: []store.Webhook{readyWebhook("wh", "gitea", srv.URL+"/api/v1")},
			conn:     map[string]store.ProviderConnection{"wh": readyConn("gitea", srv.URL+"/api/v1")},
		}
		rd := &fakeRedriver{}
		p, m, _ := newPass(t, st, rd, Config{Apply: true}, nil)
		rep, err := p.Run(context.Background())
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if rep.Unreadable != 1 || len(rd.syntheses()) != 0 || m.count("read:wh:unreadable") != 1 || len(st.seenArgs) != 0 {
			t.Fatalf("report = %+v metrics = %v, want one unreadable webhook and no diff", rep, m.lines)
		}
	})
	t.Run("intake window past the cap", func(t *testing.T) {
		srv := giteaServer(t, stranded, nil)
		st := &fakeStore{
			webhooks: []store.Webhook{readyWebhook("wh", "gitea", srv.URL+"/api/v1")},
			conn:     map[string]store.ProviderConnection{"wh": readyConn("gitea", srv.URL+"/api/v1")},
			seenErr:  store.ErrIntakeWindowTooLarge,
		}
		rd := &fakeRedriver{}
		p, _, _ := newPass(t, st, rd, Config{Apply: true}, nil)
		rep, err := p.Run(context.Background())
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if rep.Unreadable != 1 || len(rd.syntheses()) != 0 {
			t.Fatalf("report = %+v redrives = %d, want nothing re-driven on a partial intake read", rep, len(rd.syntheses()))
		}
	})
	t.Run("listing walk past the page cap", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Link", `<`+srv.URL+`/repos/octo/repo/issues?page=next>; rel="next"`)
			_, _ = w.Write([]byte(rows(stranded)))
		}))
		t.Cleanup(srv.Close)
		st := &fakeStore{
			webhooks: []store.Webhook{readyWebhook("wh", "github", srv.URL)},
			conn:     map[string]store.ProviderConnection{"wh": readyConn("github", srv.URL)},
		}
		rd := &fakeRedriver{}
		p, _, _ := newPass(t, st, rd, Config{Apply: true}, nil)
		rep, err := p.Run(context.Background())
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if rep.Unreadable != 1 || len(rd.syntheses()) != 0 {
			t.Fatalf("report = %+v redrives = %d, want nothing re-driven on a truncated walk", rep, len(rd.syntheses()))
		}
	})
}

// TestPassCountsRedriveOutcomesAndFailures: what intake did with a re-drive is counted by its
// disposition and logged; a re-drive intake refused or could not record is failed, still stranded,
// and does not stop the rest of the pass.
func TestPassCountsRedriveOutcomesAndFailures(t *testing.T) {
	var issues []item
	for n := 1; n <= 4; n++ {
		issues = append(issues, item{number: n, title: fmt.Sprintf("item %d", n), state: "open", updated: minutesAgo(20 + n)})
	}
	srv := giteaServer(t, issues, nil)
	st := &fakeStore{
		webhooks: []store.Webhook{readyWebhook("wh", "gitea", srv.URL+"/api/v1")},
		conn:     map[string]store.ProviderConnection{"wh": readyConn("gitea", srv.URL+"/api/v1")},
	}
	rd := &fakeRedriver{answer: func(s ingest.Synthesis) (ingest.RedriveOutcome, error) {
		switch itemNumberOf(t, s) {
		case "1":
			return ingest.RedriveOutcome{Disposition: store.DispositionQuarantined, Inserted: true}, nil
		case "2":
			return ingest.RedriveOutcome{}, errors.New("store down")
		case "3":
			return ingest.RedriveOutcome{Refused: true}, nil
		default:
			return ingest.RedriveOutcome{Disposition: store.DispositionDropped, Inserted: true}, nil
		}
	}}
	p, m, _ := newPass(t, st, rd, Config{Apply: true}, nil)
	rep, err := p.Run(context.Background())
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if rep.Redriven != 2 || rep.Failed != 2 || rep.Stranded != 4 {
		t.Fatalf("report = %+v, want 2 redriven, 2 failed, 4 stranded", rep)
	}
	if m.count("item:wh:failed") != 2 || m.count("redriven:wh:quarantined") != 1 || m.count("redriven:wh:dropped") != 1 || m.count("redriven:wh:routed") != 0 {
		t.Errorf("metrics = %v", m.lines)
	}
}

// TestDryRunReportsEachStrandingOnce: a dry run writes nothing, so the same items are stranded on
// every pass; each is reported once per process until updated again.
func TestDryRunReportsEachStrandingOnce(t *testing.T) {
	issues := []item{{number: 7, title: "Lost", state: "open", updated: minutesAgo(40)}}
	srv := giteaServer(t, issues, nil)
	st := &fakeStore{
		webhooks: []store.Webhook{readyWebhook("wh", "gitea", srv.URL+"/api/v1")},
		conn:     map[string]store.ProviderConnection{"wh": readyConn("gitea", srv.URL+"/api/v1")},
	}
	p, m, _ := newPass(t, st, &fakeRedriver{}, Config{}, nil)
	for pass := 1; pass <= 3; pass++ {
		rep, err := p.Run(context.Background())
		if err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		want := 0
		if pass == 1 {
			want = 1
		}
		if rep.Stranded != want {
			t.Errorf("pass %d reported %d stranded, want %d", pass, rep.Stranded, want)
		}
	}
	if m.count("item:wh:stranded") != 1 {
		t.Errorf("metrics = %v, want the item counted once", m.lines)
	}
	// An applied pass reports every stranded item: the recorded event is what retires it.
	issues[0].updated = minutesAgo(41)
	srv2 := giteaServer(t, issues, nil)
	st.webhooks = []store.Webhook{readyWebhook("wh", "gitea", srv2.URL+"/api/v1")}
	st.conn = map[string]store.ProviderConnection{"wh": readyConn("gitea", srv2.URL+"/api/v1")}
	rd := &fakeRedriver{answer: func(ingest.Synthesis) (ingest.RedriveOutcome, error) {
		return ingest.RedriveOutcome{Refused: true}, nil
	}}
	p2, _, _ := newPass(t, st, rd, Config{Apply: true}, nil)
	for pass := 1; pass <= 2; pass++ {
		rep, err := p2.Run(context.Background())
		if err != nil {
			t.Fatalf("apply pass %d: %v", pass, err)
		}
		if rep.Failed != 1 || rep.Stranded != 1 {
			t.Errorf("apply pass %d: report = %+v, want the still-stranded item heard again", pass, rep)
		}
	}
}

// TestPassStopsBetweenItemsWhenCancelled: the spacing honours the context, so a shutting-down
// server does not wait out a pass.
func TestPassStopsBetweenItemsWhenCancelled(t *testing.T) {
	var issues []item
	for n := 1; n <= 3; n++ {
		issues = append(issues, item{number: n, title: fmt.Sprintf("item %d", n), state: "open", updated: minutesAgo(20 + n)})
	}
	srv := giteaServer(t, issues, nil)
	st := &fakeStore{
		webhooks: []store.Webhook{readyWebhook("wh", "gitea", srv.URL+"/api/v1")},
		conn:     map[string]store.ProviderConnection{"wh": readyConn("gitea", srv.URL+"/api/v1")},
	}
	rd := &fakeRedriver{}
	p, _, _ := newPass(t, st, rd, Config{Apply: true}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	p.sleep = func(context.Context, time.Duration) error {
		cancel()
		return context.Canceled
	}
	if _, err := p.Run(ctx); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(rd.syntheses()) != 1 {
		t.Fatalf("redrove %d items after cancellation, want only the first", len(rd.syntheses()))
	}
}

// TestRunReturnsOnlyWhenItCannotBegin: a failed listing is the one error Run returns, because no
// webhook can be reached without it.
func TestRunReturnsOnlyWhenItCannotBegin(t *testing.T) {
	st := &fakeStore{listErr: errors.New("pool closed")}
	p, _, _ := newPass(t, st, &fakeRedriver{}, Config{}, nil)
	if _, err := p.Run(context.Background()); err == nil {
		t.Fatal("a failed listing ran a pass")
	}
}

// TestConfigNormalizedFillsDefaultsAndClamps: zero fields take the defaults; a negative spacing is
// no configuration and takes the default too; a cap of zero would re-drive nothing and takes the
// default instead.
func TestConfigNormalizedFillsDefaultsAndClamps(t *testing.T) {
	c := Config{}.normalized()
	if c != DefaultConfig() || c.Apply {
		t.Fatalf("zero config normalized to %+v, want the dry-run defaults %+v", c, DefaultConfig())
	}
	c = Config{Apply: true, BatchCap: 2, Spacing: -time.Second, AgeGate: time.Minute}.normalized()
	if c.BatchCap != 2 || c.Spacing != DefaultSpacing || c.AgeGate != time.Minute || c.Lookback != DefaultLookback || !c.Apply {
		t.Errorf("normalized = %+v", c)
	}
}

// TestReportedSetForgetsOldestFirst bounds the dry-run memory.
func TestReportedSetForgetsOldestFirst(t *testing.T) {
	r := newReportedSet(2)
	items := []provider.WorkItem{{Number: 1, UpdatedAt: fixedNow}, {Number: 2, UpdatedAt: fixedNow}}
	if got := r.first("wh", items); len(got) != 2 {
		t.Fatalf("first pass kept %d, want both", len(got))
	}
	if got := r.first("wh", items); len(got) != 0 {
		t.Fatalf("second pass kept %d, want none", len(got))
	}
	if got := r.first("wh", []provider.WorkItem{{Number: 3, UpdatedAt: fixedNow}}); len(got) != 1 {
		t.Fatal("a new item was not kept")
	}
	// The cap is two: item 1 was forgotten and is reported again, item 2 may or may not be.
	if got := r.first("wh", items[:1]); len(got) != 1 {
		t.Errorf("the oldest entry was not forgotten first: %d kept", len(got))
	}
}

// TestNewReaderCarriesTheTokenInTransport: the production reader puts the stored credential in an
// Authorization header on every request to either forge, and nothing else about the request
// carries it; a source with no read client is an error.
func TestNewReaderCarriesTheTokenInTransport(t *testing.T) {
	var seen []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Clone())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(srv.Close)
	repo := provider.Repo{Owner: "octo", Name: "repo"}
	ctx := context.Background()

	gitea, err := NewReader("gitea", srv.URL+"/api/v1", "tok_gitea", 5*time.Second)
	if err != nil {
		t.Fatalf("gitea reader: %v", err)
	}
	if _, err := gitea.ListRecentlyUpdated(ctx, repo, time.Time{}, ""); err != nil {
		t.Fatalf("gitea list: %v", err)
	}
	github, err := NewReader("github", srv.URL, "tok_github", 5*time.Second)
	if err != nil {
		t.Fatalf("github reader: %v", err)
	}
	if _, err := github.ListRecentlyUpdated(ctx, repo, time.Time{}, ""); err != nil {
		t.Fatalf("github list: %v", err)
	}
	if len(seen) != 3 {
		t.Fatalf("%d requests, want two gitea streams and one github listing", len(seen))
	}
	for i, want := range []string{"Bearer tok_gitea", "Bearer tok_gitea", "Bearer tok_github"} {
		if got := seen[i].Get("Authorization"); got != want {
			t.Errorf("request %d Authorization = %q, want %q", i, got, want)
		}
	}
	if _, err := NewReader("gitlab", srv.URL, "tok", time.Second); err == nil {
		t.Errorf("a source with no read client built a reader")
	}
}
