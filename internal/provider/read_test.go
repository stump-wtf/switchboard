package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// itemMatches pins the decoded fields of a listed item against want, and checks that Raw is the
// listing row the provider sent for it (a JSON object carrying the same number) rather than empty.
// The exact bytes are pinned by TestListedRowsKeepAuthorAndRaw; here they are noise.
func itemMatches(got, want WorkItem) error {
	raw := got.Raw
	got.Raw, want.Raw = nil, nil
	if !reflect.DeepEqual(got, want) {
		return fmt.Errorf("got %+v, want %+v", got, want)
	}
	var row struct {
		Number int `json:"number"`
	}
	if err := json.Unmarshal(raw, &row); err != nil {
		return fmt.Errorf("Raw = %q is not JSON: %v", raw, err)
	}
	if row.Number != want.Number {
		return fmt.Errorf("Raw = %s, want the listing row for #%d", raw, want.Number)
	}
	return nil
}

// TestListedRowsKeepAuthorAndRaw pins the two fields a reconcile pass (#616) synthesizes a delivery
// from: Author is the row's user.login, and Raw is the row exactly as the provider encoded it, so
// what the pass hands routing is the provider's own account of the item. A row with no user, or a
// null one, lists with Author "" rather than failing: an item whose author the provider did not
// send is still an item to diff.
func TestListedRowsKeepAuthorAndRaw(t *testing.T) {
	giteaIssueRow := `{"number":7,"title":"Fix","state":"open","html_url":"https://git.test/o/r/issues/7",
		"updated_at":"2026-10-05T00:00:00Z","body":"the body","user":{"login":"alice","id":1},
		"labels":[{"name":"bug"}]}`
	giteaPullRow := `{"number":8,"title":"Draft","state":"open","draft":true,"html_url":"https://git.test/o/r/pulls/8",
		"updated_at":"2026-10-06T00:00:00Z","user":null}`
	githubRows := `[
		{"number":7,"title":"Fix","state":"open","html_url":"https://git.test/o/r/issues/7",
			"updated_at":"2026-10-05T00:00:00Z","body":"the body","user":{"login":"bob","id":2}},
		{"number":9,"title":"PR","state":"open","html_url":"https://git.test/o/r/pull/9",
			"updated_at":"2026-10-04T00:00:00Z","user":{"login":"carol"},"pull_request":{"url":"https://git.test/o/r/pulls/9"}}
	]`
	giteaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/issues") {
			_, _ = w.Write([]byte("[" + giteaIssueRow + "]"))
			return
		}
		_, _ = w.Write([]byte("[" + giteaPullRow + "]"))
	}))
	t.Cleanup(giteaSrv.Close)
	githubSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(githubRows))
	}))
	t.Cleanup(githubSrv.Close)

	ctx := context.Background()
	repo := Repo{Owner: "o", Name: "r"}
	gitea, err := mustGitea(t, giteaSrv).ListRecentlyUpdated(ctx, repo, time.Time{}, "")
	if err != nil {
		t.Fatalf("gitea list: %v", err)
	}
	if len(gitea.Items) != 2 {
		t.Fatalf("gitea items = %+v, want the pull and the issue", gitea.Items)
	}
	pull, issue := gitea.Items[0], gitea.Items[1]
	if issue.Kind != KindIssue || issue.Author != "alice" {
		t.Errorf("issue = kind %q author %q, want issue by alice", issue.Kind, issue.Author)
	}
	if string(issue.Raw) != giteaIssueRow {
		t.Errorf("issue Raw = %s, want the provider's row verbatim", issue.Raw)
	}
	if pull.Kind != KindPullRequest || pull.Author != "" {
		t.Errorf("pull = kind %q author %q, want pull with no author (user was null)", pull.Kind, pull.Author)
	}

	github, err := mustGitHub(t, githubSrv).ListRecentlyUpdated(ctx, repo, time.Time{}, "")
	if err != nil {
		t.Fatalf("github list: %v", err)
	}
	if len(github.Items) != 2 {
		t.Fatalf("github items = %+v, want two", github.Items)
	}
	if github.Items[0].Author != "bob" || github.Items[1].Author != "carol" || github.Items[1].Kind != KindPullRequest {
		t.Errorf("authors = %q/%q, kinds = %q/%q; want bob issue, carol pull request",
			github.Items[0].Author, github.Items[1].Author, github.Items[0].Kind, github.Items[1].Kind)
	}
	var rawRow map[string]any
	if err := json.Unmarshal(github.Items[0].Raw, &rawRow); err != nil {
		t.Fatalf("github Raw is not JSON: %v", err)
	}
	if body, _ := rawRow["body"].(string); body != "the body" {
		t.Errorf("github Raw body = %q, want the row's body kept verbatim", body)
	}
}

func TestDecodeRowsNamesTheBadRow(t *testing.T) {
	if _, err := decodeRows[giteaIssue]([]byte(`{"not":"an array"}`), "gitea", "op", "issue"); err == nil ||
		!strings.Contains(err.Error(), "decode issue page") {
		t.Errorf("non-array page err = %v, want a decode issue page error", err)
	}
	if _, err := decodeRows[giteaIssue]([]byte(`[{"number":1},"nope"]`), "gitea", "op", "issue"); err == nil ||
		!strings.Contains(err.Error(), "decode issue row 1") {
		t.Errorf("bad row err = %v, want it to name row 1", err)
	}
}
