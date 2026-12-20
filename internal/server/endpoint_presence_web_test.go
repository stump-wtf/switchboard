package server

// Endpoint presence on the operator's endpoint card, through the real router + PostgreSQL as a
// no-JS browser: the card states the effective presence, its source and when it next changes; the
// clock in/out, clear and shift forms are CSRF-guarded and owner-scoped; a refused shift renders
// the parser's reason inline with what was typed; held todos are a count by queue, never a title;
// and a revoked card has no controls. Skipped without SWITCHBOARD_TEST_DATABASE_URL.
//
// Governing: ADR-0027, SPEC-0022 REQ-7 "Operator Presence Controls", REQ-5 "Held Doorbells".

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// cardPresenceForm posts one of the card's presence forms and returns code, body and location.
func cardPresenceForm(c *wizClient, csrf, path string, form url.Values) (int, string, string) {
	if form == nil {
		form = url.Values{}
	}
	form.Set("csrf_token", csrf)
	rec := c.do(http.MethodPost, path, form)
	return rec.Code, rec.Body.String(), rec.Header().Get("Location")
}

func TestEndpointCardShowsPresenceAndClocksTheAgentOut(t *testing.T) {
	r, st, ctx := newDBRouter(t)
	alice, aliceSession := mintSession(t, st, ctx, "test|presence-card-a", "Alice Ames", "alice@example.com")
	_, bobSession := mintSession(t, st, ctx, "test|presence-card-b", "Bob Bell", "bob@example.com")
	ep := seedEndpoint(t, st, ctx, alice.ID, "nightly", "hash-presence-card", "sbk_presence", "reviews")
	c := newWizClient(t, r, aliceSession)
	page := c.get("/endpoints").Body.String()
	for _, want := range []string{`data-sb-ep-presence-ctl`, `action="/endpoints/` + ep.ID + `/presence"`, `action="/endpoints/` + ep.ID + `/shift"`, "on shift", "in — default, no end"} {
		if !strings.Contains(page, want) {
			t.Errorf("card: missing %q", want)
		}
	}
	csrf := scrapeCSRF(t, page)

	// Scenario "Operator clocks an agent out": the card then reads off shift, by you, with no end.
	code, _, loc := cardPresenceForm(c, csrf, "/endpoints/"+ep.ID+"/presence", url.Values{"presence": {"out"}})
	if code != http.StatusSeeOther || !strings.HasSuffix(loc, "/endpoints#sb-ep-"+ep.ID) {
		t.Fatalf("clock out: %d %q, want 303 back to the card", code, loc)
	}
	page = c.get("/endpoints").Body.String()
	for _, want := range []string{"off shift", "out — operator, no end", `action="/endpoints/` + ep.ID + `/presence/clear"`, "clock in"} {
		if !strings.Contains(page, want) {
			t.Errorf("card after clock out: missing %q", want)
		}
	}
	if strings.Contains(page, "clock out</button>") {
		t.Error("an out card still offers clock out")
	}

	// A refused until is a refusal on the card, not a 500, and changes nothing.
	code, body, _ := cardPresenceForm(c, csrf, "/endpoints/"+ep.ID+"/presence", url.Values{"presence": {"in"}, "until": {"yesterday"}})
	if code != http.StatusBadRequest || !strings.Contains(body, "until must be an RFC 3339 time") {
		t.Fatalf("bad until: %d, want 400 with the reason on the card", code)
	}
	if p, _ := st.EndpointPresence(ctx, ep.ID); p.Override != "out" {
		t.Fatalf("a refused until changed the override to %q", p.Override)
	}

	// CSRF is required, like every session mutation.
	if code, _, _ := cardPresenceForm(c, "not-the-token", "/endpoints/"+ep.ID+"/presence", url.Values{"presence": {"in"}}); code != http.StatusForbidden {
		t.Fatalf("missing CSRF: got %d, want 403", code)
	}

	// Bob reaches nothing: every form is a plain 404 and changes nothing.
	bob := newWizClient(t, r, bobSession)
	bobCSRF := scrapeCSRF(t, bob.get("/endpoints").Body.String())
	for path, form := range map[string]url.Values{
		"/endpoints/" + ep.ID + "/presence":       {"presence": {"in"}},
		"/endpoints/" + ep.ID + "/presence/clear": nil,
		"/endpoints/" + ep.ID + "/shift":          {"shift": {"TZ=UTC Mon-Fri 09:00-13:00"}},
	} {
		if code, _, _ := cardPresenceForm(bob, bobCSRF, path, form); code != http.StatusNotFound {
			t.Errorf("bob posting %s: got %d, want 404", path, code)
		}
	}
	if p, _ := st.EndpointPresence(ctx, ep.ID); p.Override != "out" || p.Shift != nil {
		t.Fatalf("bob changed alice's presence: %+v", p)
	}

	// A WRONG token is refused like a missing one, on each form, and changes nothing: the token
	// is checked server-side, not merely present in the form.
	before, _ := st.EndpointPresence(ctx, ep.ID)
	for _, path := range []string{"/endpoints/" + ep.ID + "/presence", "/endpoints/" + ep.ID + "/presence/clear", "/endpoints/" + ep.ID + "/shift"} {
		form := url.Values{"presence": {"out"}, "shift": {"Mon 09:00-13:00"}}
		form.Set("csrf_token", "not-the-sessions-token")
		rec := c.do(http.MethodPost, path, form)
		if rec.Code != http.StatusForbidden {
			t.Errorf("wrong CSRF token on %s: got %d, want 403", path, rec.Code)
		}
	}
	if p, _ := st.EndpointPresence(ctx, ep.ID); p.Override != before.Override || p.OverrideBy != before.OverrideBy || (p.Shift == nil) != (before.Shift == nil) {
		t.Fatalf("a CSRF-refused post changed the endpoint: %+v (was %+v)", p, before)
	}

	// Clock in, then clear: both return to the card and the card follows.
	if code, _, _ := cardPresenceForm(c, csrf, "/endpoints/"+ep.ID+"/presence", url.Values{"presence": {"in"}}); code != http.StatusSeeOther {
		t.Fatalf("clock in: %d", code)
	}
	if code, _, _ := cardPresenceForm(c, csrf, "/endpoints/"+ep.ID+"/presence/clear", nil); code != http.StatusSeeOther {
		t.Fatalf("clear: %d", code)
	}
	if p, _ := st.EndpointPresence(ctx, ep.ID); p.Override != "" {
		t.Fatalf("clear left the override %q", p.Override)
	}

	// A revoked card has no controls, and a POST to it is a 409.
	if err := st.RevokeEndpoint(ctx, ep.ID, alice.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if page := c.get("/endpoints").Body.String(); strings.Contains(page, "data-sb-ep-presence-ctl") {
		t.Error("a revoked card still renders the presence controls")
	}
	if code, _, _ := cardPresenceForm(c, csrf, "/endpoints/"+ep.ID+"/presence", url.Values{"presence": {"out"}}); code != http.StatusConflict {
		t.Fatalf("clock out on a revoked endpoint: got %d, want 409", code)
	}
}

func TestEndpointCardShiftEditorSurfacesTheFieldError(t *testing.T) {
	r, st, ctx := newDBRouter(t)
	alice, aliceSession := mintSession(t, st, ctx, "test|shift-card-a", "Alice Ames", "alice@example.com")
	ep := seedEndpoint(t, st, ctx, alice.ID, "shifty", "hash-shift-card", "sbk_shift", "reviews")
	c := newWizClient(t, r, aliceSession)
	csrf := scrapeCSRF(t, c.get("/endpoints").Body.String())

	// A valid shift is stored, and the card states it with its zone and the next change.
	good := "TZ=America/Los_Angeles Mon-Fri 09:00-13:00"
	if code, _, _ := cardPresenceForm(c, csrf, "/endpoints/"+ep.ID+"/shift", url.Values{"shift": {good}}); code != http.StatusSeeOther {
		t.Fatalf("set shift: %d", code)
	}
	page := c.get("/endpoints").Body.String()
	for _, want := range []string{`name="shift" value="` + good + `"`, `name="clear_shift"`, "America/Los_Angeles"} {
		if !strings.Contains(page, want) {
			t.Errorf("card with a shift: missing %q", want)
		}
	}

	// An invalid expression is refused with the parser's reason naming shift, inline, and the
	// stored shift is unchanged. The typed text is kept so a typo is a one-character fix.
	bad := "Mon 09:00-09:00"
	code, body, _ := cardPresenceForm(c, csrf, "/endpoints/"+ep.ID+"/shift", url.Values{"shift": {bad}})
	if code != http.StatusBadRequest || !strings.Contains(body, "data-sb-ep-shift-error") ||
		!strings.Contains(body, "start and end must not be equal") || !strings.Contains(body, "shift:") ||
		!strings.Contains(body, `aria-invalid="true"`) || !strings.Contains(body, `value="`+bad+`"`) {
		t.Fatalf("invalid shift: %d, want 400 with the field error on the card (%.500s)", code, body)
	}
	if p, _ := st.EndpointPresence(ctx, ep.ID); p.Shift == nil || *p.Shift != good {
		t.Fatalf("a refused shift changed the stored shift to %v", p.Shift)
	}
	for _, bad := range []string{"Mon 25:00-26:00", "TZ=Mars/Olympus Mon 09:00-13:00", "sometimes", " "} {
		code, body, _ := cardPresenceForm(c, csrf, "/endpoints/"+ep.ID+"/shift", url.Values{"shift": {bad}})
		if code != http.StatusBadRequest || !strings.Contains(body, "data-sb-ep-shift-error") {
			t.Errorf("shift %q: got %d, want the field error on the card", bad, code)
		}
	}

	// What was typed is echoed back ESCAPED: an attribute-breaking expression never yields markup.
	// It is refused before the store, so the stored shift is the good one still.
	hostile := `"><script>alert(1)</script><b x="`
	code, body, _ = cardPresenceForm(c, csrf, "/endpoints/"+ep.ID+"/shift", url.Values{"shift": {hostile}})
	if code != http.StatusBadRequest || strings.Contains(body, hostile) || strings.Contains(body, "<script>") ||
		!strings.Contains(body, `value="&#34;&gt;&lt;script&gt;`) {
		t.Fatalf("hostile shift: %d, want it re-rendered escaped (%.300s)", code, body)
	}
	if p, _ := st.EndpointPresence(ctx, ep.ID); p.Shift == nil || *p.Shift != good {
		t.Fatalf("a refused hostile shift changed the stored shift to %v", p.Shift)
	}

	// The help says to write TZ=, and that a bare shift is UTC.
	if !strings.Contains(body, "no TZ= prefix is read in UTC") {
		t.Error("the shift help does not say that a bare shift is read in UTC")
	}

	// Clearing the shift works from the card.
	if code, _, _ := cardPresenceForm(c, csrf, "/endpoints/"+ep.ID+"/shift", url.Values{"clear_shift": {"1"}}); code != http.StatusSeeOther {
		t.Fatalf("clear shift: %d", code)
	}
	if p, _ := st.EndpointPresence(ctx, ep.ID); p.Shift != nil {
		t.Fatalf("clear left the shift %q", *p.Shift)
	}
}

// Held todos on the card: while the endpoint is out, the card says how many todos are HELD and
// until when, as a count by queue — never a title, never "undelivered". Clocking back in clears the
// line. The counts are the operator routes' own, so the card and the CLI agree.
func TestEndpointCardShowsHeldTodosAsHeldWhileOut(t *testing.T) {
	r, st, ctx := newDBRouter(t)
	alice, aliceSession := mintSession(t, st, ctx, "test|held-card-a", "Alice Ames", "alice@example.com")
	ep := consentFixture(t, st, ctx, alice.ID, "held-card", "held-card-ab12cd34", "cid-held-card")
	bearer := mintOperatorBearer(t, st, ctx, alice.ID, "cid-held-card-op")
	for _, td := range []struct{ title, queue string }{
		{"secret thing one", "github"}, {"secret thing two", "github"}, {"secret thing three", "ci"},
	} {
		if code, doc := pushVia(t, r, bearer, ep.Slug, map[string]any{"title": td.title, "queue": td.queue,
			"payload": map[string]any{"n": td.title}, "key": "held-" + td.title}); code != http.StatusCreated {
			t.Fatalf("push %q: %d %v", td.title, code, doc)
		}
	}
	c := newWizClient(t, r, aliceSession)
	csrf := scrapeCSRF(t, c.get("/endpoints").Body.String())

	// In: nothing is held, and the card says nothing about holding.
	if page := c.get("/endpoints").Body.String(); strings.Contains(page, "data-sb-ep-held") {
		t.Fatal("an in card shows a held line")
	}

	if code, _, _ := cardPresenceForm(c, csrf, "/endpoints/"+ep.ID+"/presence", url.Values{"presence": {"out"}, "until": {"2126-01-01T13:00:00Z"}}); code != http.StatusSeeOther {
		t.Fatalf("clock out: %d", code)
	}
	page := c.get("/endpoints").Body.String()
	for _, want := range []string{`data-sb-ep-held`, "3 held", "github 2", "ci 1", "until it is back in", "2126"} {
		if !strings.Contains(page, want) {
			t.Errorf("out card: missing %q", want)
		}
	}
	// No title reaches the surface, and "undelivered" is not the vocabulary.
	for _, banned := range []string{"secret thing", "undelivered", "deaf"} {
		if strings.Contains(page, banned) {
			t.Errorf("the held line leaks %q", banned)
		}
	}
	if n, err := st.CountPendingDoorbellTodos(ctx, ep.ID); err != nil || n != 3 {
		t.Fatalf("the operator routes' own count is %d (%v); the card's total must match", n, err)
	}

	// Clock in: the held line is gone.
	if code, _, _ := cardPresenceForm(c, csrf, "/endpoints/"+ep.ID+"/presence", url.Values{"presence": {"in"}}); code != http.StatusSeeOther {
		t.Fatalf("clock in: %d", code)
	}
	if page := c.get("/endpoints").Body.String(); strings.Contains(page, "data-sb-ep-held") {
		t.Fatal("an in card still shows a held line after clocking in")
	}
}
