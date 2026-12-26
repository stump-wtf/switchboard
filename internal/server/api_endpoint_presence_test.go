package server

// Operator-API endpoint presence and shift (SPEC-0022 REQ-7 "Operator Presence Controls", REQ-2
// "Shift Schedule"; issue #468), through the real router, the real OAuth guard and PostgreSQL.
// They pin what the CLI's `switchboard endpoint clock-in|clock-out|presence|shift` depends on: the
// presence verb's shape, an operator override with no cap, a foreign endpoint as the same 404 as a
// missing one, 409 on a revoked endpoint, and a shift that changes no credential. Skipped without
// SWITCHBOARD_TEST_DATABASE_URL like every DB-backed suite.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stump-wtf/switchboard/internal/store"
)

// presenceFixture is one operator, their bearer, their endpoint and a second human's endpoint.
type presenceFixture struct {
	r      http.Handler
	st     *store.Store
	ctx    context.Context
	human  store.Human
	bearer string
	ep     store.Endpoint
	other  store.Endpoint
}

// newPresenceFixture vends the two endpoints with distinct humans.
func newPresenceFixture(t *testing.T, tag string) *presenceFixture {
	t.Helper()
	r, st, ctx := newDBRouter(t)
	human, _ := mintSession(t, st, ctx, "test|presence-"+tag, "Presence Owner", "presence-"+tag+"@example.com")
	ep := consentFixture(t, st, ctx, human.ID, "present-"+tag, "present-"+tag+"-ab12cd34", "cid-present-"+tag)
	stranger, _ := mintSession(t, st, ctx, "test|presence-other-"+tag, "Someone Else", "presence-other-"+tag+"@example.com")
	other := consentFixture(t, st, ctx, stranger.ID, "other-"+tag, "other-"+tag+"-ab12cd34", "cid-present-other-"+tag)
	return &presenceFixture{r: r, st: st, ctx: ctx, human: human, bearer: mintOperatorBearer(t, st, ctx, human.ID, "cid-present-op-"+tag), ep: ep, other: other}
}

// presenceCall sends one request to an endpoint's presence or shift route and decodes the body.
func presenceCall(t *testing.T, f *presenceFixture, method, ref, tail, bearer string, body any) (int, map[string]any) {
	t.Helper()
	var rd *strings.Reader
	if body == nil {
		rd = strings.NewReader("")
	} else {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	req := httptest.NewRequest(method, "/api/v1/endpoints/"+ref+tail, rd)
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	f.r.ServeHTTP(rec, req)
	var doc map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &doc)
	return rec.Code, doc
}

// A fresh endpoint reads in by default with nothing set, and the read answers not-found for a
// foreign endpoint and for no bearer at all — the same shape the revoke route uses.
// Governing: SPEC-0022 REQ-7 scenario "Foreign endpoint"; Security (reading is owner-only too).
func TestAPIEndpointPresenceReadIsOwnerOnly(t *testing.T) {
	f := newPresenceFixture(t, "read")
	code, doc := presenceCall(t, f, http.MethodGet, f.ep.Slug, "/presence", f.bearer, nil)
	if code != http.StatusOK || doc["presence"] != "in" || doc["source"] != "default" ||
		doc["shift"] != nil || doc["until"] != nil || doc["pending"] != float64(0) {
		t.Fatalf("read own presence: %d %v", code, doc)
	}
	for label, call := range map[string]func() (int, map[string]any){
		"foreign by slug": func() (int, map[string]any) {
			return presenceCall(t, f, http.MethodGet, f.other.Slug, "/presence", f.bearer, nil)
		},
		"foreign by id": func() (int, map[string]any) {
			return presenceCall(t, f, http.MethodGet, f.other.ID, "/presence", f.bearer, nil)
		},
		"missing": func() (int, map[string]any) {
			return presenceCall(t, f, http.MethodGet, "no-such-endpoint", "/presence", f.bearer, nil)
		},
	} {
		c, d := call()
		if c != http.StatusNotFound || d["code"] != "not_found" || d["error"] != notFoundMessage || len(d) != 2 {
			t.Fatalf("%s: %d %v, want the plain not-found shape", label, c, d)
		}
	}
	if c, _ := presenceCall(t, f, http.MethodGet, f.ep.Slug, "/presence", "", nil); c != http.StatusUnauthorized {
		t.Fatalf("no bearer: %d, want 401", c)
	}
	// Nothing about the foreign endpoint is readable through the store either.
	if p, err := f.st.EndpointPresenceForHuman(f.ctx, f.other.ID, f.human.ID); err != store.ErrNotFound {
		t.Fatalf("foreign presence through the store: %+v %v", p, err)
	}
}

// The operator clocks an agent out with no end: the endpoint is out with source operator, the
// override is recorded as operator:<human_id> with a set time, and it reports no end. Clocking in
// with an `until` replaces it with a time-boxed in.
// Governing: SPEC-0022 REQ-7 scenario "Operator clocks an agent out".
func TestAPIEndpointPresenceOperatorSetsAndClears(t *testing.T) {
	f := newPresenceFixture(t, "set")
	code, doc := presenceCall(t, f, http.MethodPut, f.ep.Slug, "/presence", f.bearer,
		map[string]any{"presence": "out", "until": nil})
	if code != http.StatusOK || doc["presence"] != "out" || doc["source"] != "operator" ||
		doc["until"] != nil || doc["override"] != "out" || doc["override_until"] != nil ||
		doc["override_by"] != "operator:"+f.human.ID || !strings.Contains(doc["note"].(string), "clock_in cannot end it") {
		t.Fatalf("clock out: %d %v", code, doc)
	}
	row, err := f.st.EndpointPresence(f.ctx, f.ep.ID)
	if err != nil || row.OverrideBy != "operator:"+f.human.ID || row.OverrideSetAt == nil || row.OverrideUntil != nil {
		t.Fatalf("stored row: %+v %v", row, err)
	}

	until := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Second)
	code, doc = presenceCall(t, f, http.MethodPut, f.ep.ID, "/presence", f.bearer,
		map[string]any{"presence": "in", "until": until.Format(time.RFC3339)})
	if code != http.StatusOK || doc["presence"] != "in" || doc["source"] != "operator" ||
		// `until` is when effective presence next CHANGES: in now, in after the override, so null.
		doc["until"] != nil || doc["override_until"] != until.Format(time.RFC3339) ||
		!strings.Contains(doc["note"].(string), "ends at until") {
		t.Fatalf("clock in with until: %d %v", code, doc)
	}

	code, doc = presenceCall(t, f, http.MethodDelete, f.ep.Slug, "/presence", f.bearer, nil)
	if code != http.StatusOK || doc["presence"] != "in" || doc["source"] != "default" || doc["until"] != nil {
		t.Fatalf("clear: %d %v", code, doc)
	}
	if _, ok := doc["override"]; ok {
		t.Fatalf("a cleared override is still reported: %v", doc)
	}
	row, err = f.st.EndpointPresence(f.ctx, f.ep.ID)
	if err != nil || row.Override != "" || row.OverrideSetAt != nil {
		t.Fatalf("cleared row: %+v %v", row, err)
	}
	// Addressing by id works on every route, as it does on revoke.
	if code, _ := presenceCall(t, f, http.MethodPut, f.ep.ID, "/presence", f.bearer, map[string]any{"presence": "out"}); code != http.StatusOK {
		t.Fatalf("clock out by id: %d", code)
	}
}

// A malformed body is invalid_argument and changes nothing.
func TestAPIEndpointPresenceRefusesBadBodies(t *testing.T) {
	f := newPresenceFixture(t, "bad")
	past := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	for label, body := range map[string]any{
		"no presence":       map[string]any{"until": nil},
		"unknown value":     map[string]any{"presence": "away"},
		"unknown key":       map[string]any{"presence": "out", "for": "2h"},
		"bad until":         map[string]any{"presence": "out", "until": "tomorrow"},
		"until not a time":  map[string]any{"presence": "out", "until": 42},
		"until in the past": map[string]any{"presence": "out", "until": past},
	} {
		code, doc := presenceCall(t, f, http.MethodPut, f.ep.Slug, "/presence", f.bearer, body)
		if code != http.StatusBadRequest || doc["code"] != "invalid_argument" {
			t.Fatalf("%s: %d %v, want 400 invalid_argument", label, code, doc)
		}
	}
	if row, err := f.st.EndpointPresence(f.ctx, f.ep.ID); err != nil || row.Override != "" {
		t.Fatalf("a refused body changed the row: %+v %v", row, err)
	}
}

// A foreign endpoint is not-found on every write, by slug and by id, and its row does not move.
// Governing: SPEC-0022 REQ-7 scenario "Foreign endpoint"; Security.
func TestAPIEndpointPresenceWritesAreOwnerOnly(t *testing.T) {
	f := newPresenceFixture(t, "foreign")
	before, _ := f.st.EndpointPresence(f.ctx, f.other.ID)
	for label, call := range map[string]func() (int, map[string]any){
		"set presence": func() (int, map[string]any) {
			return presenceCall(t, f, http.MethodPut, f.other.Slug, "/presence", f.bearer, map[string]any{"presence": "out"})
		},
		"clear": func() (int, map[string]any) {
			return presenceCall(t, f, http.MethodDelete, f.other.ID, "/presence", f.bearer, nil)
		},
		"set shift": func() (int, map[string]any) {
			return presenceCall(t, f, http.MethodPut, f.other.ID, "/shift", f.bearer, map[string]any{"shift": "Mon 09:00-13:00"})
		},
		"clear shift": func() (int, map[string]any) {
			return presenceCall(t, f, http.MethodPut, f.other.Slug, "/shift", f.bearer, map[string]any{"shift": nil})
		},
	} {
		code, doc := call()
		if code != http.StatusNotFound || doc["code"] != "not_found" || len(doc) != 2 {
			t.Fatalf("%s on a foreign endpoint: %d %v, want the plain not-found shape", label, code, doc)
		}
	}
	if after, _ := f.st.EndpointPresence(f.ctx, f.other.ID); after != before {
		t.Fatalf("a foreign write changed the row: %+v -> %+v", before, after)
	}
}

// A revoked endpoint answers 409 on every write, and its row does not move.
func TestAPIEndpointPresenceRevokedIsConflict(t *testing.T) {
	f := newPresenceFixture(t, "revoked")
	if err := f.st.RevokeEndpoint(f.ctx, f.ep.ID, f.human.ID); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	for label, call := range map[string]func() (int, map[string]any){
		"set presence": func() (int, map[string]any) {
			return presenceCall(t, f, http.MethodPut, f.ep.Slug, "/presence", f.bearer, map[string]any{"presence": "out"})
		},
		"clear": func() (int, map[string]any) {
			return presenceCall(t, f, http.MethodDelete, f.ep.Slug, "/presence", f.bearer, nil)
		},
		"set shift": func() (int, map[string]any) {
			return presenceCall(t, f, http.MethodPut, f.ep.Slug, "/shift", f.bearer, map[string]any{"shift": "Mon 09:00-13:00"})
		},
		"bad shift still 409": func() (int, map[string]any) {
			return presenceCall(t, f, http.MethodPut, f.ep.Slug, "/shift", f.bearer, map[string]any{"shift": "Mon 09:00-09:00"})
		},
	} {
		code, doc := call()
		if code != http.StatusConflict || doc["code"] != "conflict" || doc["state"] != "revoked" {
			t.Fatalf("%s on a revoked endpoint: %d %v, want 409 conflict", label, code, doc)
		}
	}
	if row, _ := f.st.EndpointPresence(f.ctx, f.ep.ID); row.Override != "" || row.Shift != nil {
		t.Fatalf("a refused write changed a revoked row: %+v", row)
	}
	// The read still answers: a revoked endpoint's presence is history.
	if code, _ := presenceCall(t, f, http.MethodGet, f.ep.Slug, "/presence", f.bearer, nil); code != http.StatusOK {
		t.Fatalf("read a revoked endpoint: %d, want 200", code)
	}
}

// The owner sets a standing shift: the endpoint is governed by it, its credential and scope are
// byte-identical afterwards, and the shift is nowhere in the scope. An invalid expression is
// invalid_argument naming shift and leaves the stored value unchanged; null clears it.
// Governing: SPEC-0022 REQ-2 scenarios "Owner sets a shift", "Invalid shift".
func TestAPIEndpointShiftOwnerSetsClearsAndRefusesInvalid(t *testing.T) {
	f := newPresenceFixture(t, "shift")
	scopeBefore, err := f.st.EndpointScopeForHuman(f.ctx, f.ep.ID, f.human.ID)
	if err != nil {
		t.Fatalf("read scope: %v", err)
	}
	scopeJSON, _ := json.Marshal(scopeBefore)
	shift := "TZ=America/Los_Angeles Mon-Fri 09:00-13:00"

	code, doc := presenceCall(t, f, http.MethodPut, f.ep.Slug, "/shift", f.bearer, map[string]any{"shift": shift})
	if code != http.StatusOK || doc["shift"] != shift || doc["shift_zone"] != "America/Los_Angeles" || doc["source"] != "shift" {
		t.Fatalf("set shift: %d %v", code, doc)
	}
	if _, ok := doc["note"]; ok {
		t.Fatalf("a shift that carries TZ= needs no UTC note: %v", doc["note"])
	}
	// No re-vend: the same credential hash still authenticates the same endpoint, and the scope
	// is the same bytes, with the shift in no list of them.
	auth, err := f.st.EndpointByCredHash(f.ctx, "cred-hash-"+f.ep.Slug)
	if err != nil || auth.ID != f.ep.ID {
		t.Fatalf("the credential no longer authenticates: %+v %v", auth, err)
	}
	scopeAfter, _ := f.st.EndpointScopeForHuman(f.ctx, f.ep.ID, f.human.ID)
	afterJSON, _ := json.Marshal(scopeAfter)
	if string(afterJSON) != string(scopeJSON) {
		t.Fatalf("setting a shift changed the scope:\n before %s\n after  %s", scopeJSON, afterJSON)
	}
	for _, v := range scopeAfter.ScopeVerbs {
		if strings.Contains(v, "shift") || strings.Contains(v, "Mon") {
			t.Fatalf("the shift leaked into scope.verbs: %v", scopeAfter.ScopeVerbs)
		}
	}

	// An invalid expression names the field and leaves the stored shift as it was.
	for label, bad := range map[string]string{
		"equal ends":   "Mon 09:00-09:00",
		"malformed":    "Mon 25:00-26:00",
		"unknown zone": "TZ=Mars/Olympus_Mons Mon 09:00-13:00",
		"blank":        "  ",
		"not a string": "",
	} {
		body := map[string]any{"shift": bad}
		if label == "not a string" {
			body = map[string]any{"shift": 7}
		}
		code, doc := presenceCall(t, f, http.MethodPut, f.ep.Slug, "/shift", f.bearer, body)
		if code != http.StatusBadRequest || doc["code"] != "invalid_argument" ||
			!strings.HasPrefix(doc["error"].(string), "shift") || !strings.Contains(doc["error"].(string), "TZ=") {
			t.Fatalf("%s shift: %d %v, want 400 invalid_argument naming shift and TZ=", label, code, doc)
		}
	}
	if row, _ := f.st.EndpointPresence(f.ctx, f.ep.ID); row.Shift == nil || *row.Shift != shift {
		t.Fatalf("a refused shift changed the stored one: %+v", row)
	}
	// A missing key is refused too: there is nothing else the route could mean.
	if code, doc := presenceCall(t, f, http.MethodPut, f.ep.Slug, "/shift", f.bearer, map[string]any{}); code != http.StatusBadRequest ||
		!strings.HasPrefix(doc["error"].(string), "shift is required") {
		t.Fatalf("no shift key: %d %v", code, doc)
	}

	// A shift with no zone prefix is stored as written and the response says it is read in UTC.
	code, doc = presenceCall(t, f, http.MethodPut, f.ep.Slug, "/shift", f.bearer, map[string]any{"shift": "Sat-Sun 09:00-13:00"})
	if code != http.StatusOK || doc["shift_zone"] != "UTC" || !strings.Contains(doc["note"].(string), "no TZ= prefix is read in UTC") {
		t.Fatalf("a shift without TZ=: %d %v", code, doc)
	}

	code, doc = presenceCall(t, f, http.MethodPut, f.ep.Slug, "/shift", f.bearer, map[string]any{"shift": nil})
	if code != http.StatusOK || doc["shift"] != nil || doc["source"] != "default" || doc["note"] != "shift cleared by you" {
		t.Fatalf("clear shift: %d %v", code, doc)
	}
	if row, _ := f.st.EndpointPresence(f.ctx, f.ep.ID); row.Shift != nil {
		t.Fatalf("the shift is still stored: %+v", row)
	}
	auth, err = f.st.EndpointByCredHash(f.ctx, "cred-hash-"+f.ep.Slug)
	if err != nil || auth.ID != f.ep.ID {
		t.Fatalf("the credential no longer authenticates after clearing: %+v %v", auth, err)
	}
}

// The read reports the endpoint's own push-eligible pending count, and only its own.
func TestAPIEndpointPresenceReportsOwnPending(t *testing.T) {
	f := newPresenceFixture(t, "pending")
	code, doc := pushVia(t, f.r, f.bearer, f.ep.Slug, map[string]any{"title": "held while out", "queue": "ci"})
	if code != http.StatusCreated {
		t.Fatalf("push a todo: %d %v", code, doc)
	}
	if code, doc = presenceCall(t, f, http.MethodPut, f.ep.Slug, "/presence", f.bearer, map[string]any{"presence": "out"}); code != http.StatusOK || doc["pending"] != float64(1) {
		t.Fatalf("clock out with one pending: %d %v", code, doc)
	}
	if code, doc = presenceCall(t, f, http.MethodGet, f.ep.Slug, "/presence", f.bearer, nil); code != http.StatusOK || doc["pending"] != float64(1) {
		t.Fatalf("read with one pending: %d %v", code, doc)
	}
	// The count never crosses humans: the other endpoint's is not readable at all.
	if code, doc = presenceCall(t, f, http.MethodGet, f.other.Slug, "/presence", f.bearer, nil); code != http.StatusNotFound {
		t.Fatalf("the foreign endpoint's count leaked: %d %v", code, doc)
	}
}

// The presence and shift writes draw from the same per-human write bucket as the edit route, so
// one operator cannot hammer them; the read is not a write and is not spent by them.
// Governing: SPEC-0022 Security (the routes inherit the existing rate limits); SPEC-0035.
func TestAPIEndpointPresenceWritesShareTheWriteBucket(t *testing.T) {
	const burst = 20
	frozen := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	rl := newRateLimiter(5, burst)
	rl.SetClock(func() time.Time { return frozen })
	r, st, ctx := newDBRouterWriteRL(t, rl)
	owner, _ := mintSession(t, st, ctx, "test|presence-rl", "Owner", "prl@example.com")
	f := &presenceFixture{r: r, st: st, ctx: ctx, human: owner,
		bearer: mintOperatorBearer(t, st, ctx, owner.ID, "cid-presence-rl"),
		ep:     consentFixture(t, st, ctx, owner.ID, "limited-presence", "limited-presence-ab12cd34", "cid-presence-rl-fx")}
	for i := 0; i < burst; i++ {
		if code, doc := presenceCall(t, f, http.MethodPut, f.ep.Slug, "/shift", f.bearer, map[string]any{"shift": "Mon 09:00-13:00"}); code != http.StatusOK {
			t.Fatalf("PUT shift %d before the burst is spent: %d %v", i, code, doc)
		}
	}
	for label, call := range map[string]func() (int, map[string]any){
		"shift": func() (int, map[string]any) {
			return presenceCall(t, f, http.MethodPut, f.ep.Slug, "/shift", f.bearer, map[string]any{"shift": nil})
		},
		"presence": func() (int, map[string]any) {
			return presenceCall(t, f, http.MethodPut, f.ep.Slug, "/presence", f.bearer, map[string]any{"presence": "out"})
		},
		"clear": func() (int, map[string]any) {
			return presenceCall(t, f, http.MethodDelete, f.ep.Slug, "/presence", f.bearer, nil)
		},
	} {
		if code, doc := call(); code != http.StatusTooManyRequests || doc["code"] != "rate_limited" {
			t.Fatalf("%s after the burst is spent: %d %v, want 429 rate_limited", label, code, doc)
		}
	}
	if code, _ := presenceCall(t, f, http.MethodGet, f.ep.Slug, "/presence", f.bearer, nil); code != http.StatusOK {
		t.Fatalf("the read is not a write: %d, want 200", code)
	}
}
