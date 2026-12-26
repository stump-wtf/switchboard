package main

// The fake deployment's presence and shift routes (issue #468): PUT and DELETE
// /api/v1/endpoints/{ref}/presence and PUT /api/v1/endpoints/{ref}/shift, answering the shape the
// real routes do. The state is a fixed answer the test sets, not a model: these tests are about
// what the CLI sends and prints.

import (
	"encoding/json"
	"net/http"
	"strings"
)

// servePresence answers the presence and shift routes, and reports whether the request was one.
func (f *fakeDeployment) servePresence(w http.ResponseWriter, r *http.Request) bool {
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/v1/endpoints/")
	if !ok {
		return false
	}
	ref, tail, isPresence := strings.Cut(rest, "/presence")
	kind := "/presence"
	if !isPresence {
		kind = "/shift"
		ref, tail, isPresence = strings.Cut(rest, "/shift")
	}
	if !isPresence || ref == "" || tail != "" {
		return false
	}
	method := r.Method + " " + kind
	switch method {
	case "GET /presence", "PUT /presence", "DELETE /presence", "PUT /shift":
	default:
		return false
	}
	// The caller (serve) holds f.mu across the /api/v1 branch, as it does for f.apiCalls.
	f.presenceCalls = append(f.presenceCalls, method+" "+ref)
	f.presenceBody = nil
	if r.Method == http.MethodPut {
		var in map[string]any
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, "invalid JSON body", 400)
			return true
		}
		f.presenceBody = in
	}
	if f.presenceFail != 0 {
		writeJSONResponse(w, f.presenceFail, map[string]any{
			"error": "no endpoint by that name or id belongs to you", "code": "not_found"})
		return true
	}
	state := map[string]any{"slug": ref, "presence": "in", "source": "default", "until": nil,
		"shift": nil, "override_until": nil, "pending": 0}
	for k, v := range f.presenceState {
		state[k] = v
	}
	if f.presenceNote != "" {
		state["note"] = f.presenceNote
	}
	if p, ok := f.presenceBody["presence"].(string); ok && method == "PUT /presence" { //nolint:staticcheck // a nil map reads as absent
		state["presence"], state["source"], state["override"] = p, "operator", p
		// A time-boxed override is reported back as its own end, and as the next change.
		if u, ok := f.presenceBody["until"].(string); ok {
			state["override_until"], state["until"] = u, u
		}
	}
	if s, ok := f.presenceBody["shift"].(string); ok && method == "PUT /shift" {
		state["shift"] = s
	}
	writeJSONResponse(w, 200, state)
	return true
}
