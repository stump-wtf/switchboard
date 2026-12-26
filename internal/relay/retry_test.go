package relay

// Governing: SPEC-0040 REQ-4 (the retry classification).

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		err    error
		want   string
		retry  bool
	}{
		{"2xx", 200, nil, Result2xx, false},
		{"204", 204, nil, Result2xx, false},
		{"301", 301, nil, Result3xx, false},
		{"304", 304, nil, Result3xx, false},
		{"400", 400, nil, Result4xx, false},
		{"404", 404, nil, Result4xx, false},
		{"401", 401, nil, Result4xx, false},
		{"408", 408, nil, Result4xx, true},
		{"409", 409, nil, Result4xx, false},
		{"429", 429, nil, Result4xx, true},
		{"500", 500, nil, Result5xx, true},
		{"503", 503, nil, Result5xx, true},
		{"599", 599, nil, Result5xx, true},
		{"ssrf", 0, ErrRejectedSSRF, ResultRejectedSSRF, false},
		{"wrapped ssrf", 0, errors.Join(errors.New("x"), ErrRejectedSSRF), ResultRejectedSSRF, false},
		{"timeout", 0, ErrTimeout, ResultTimeout, true},
		{"deadline", 0, context.DeadlineExceeded, ResultTimeout, true},
		{"tls", 0, ErrTLS, ResultTLS, true},
		{"network", 0, errors.New("dial tcp: connection refused"), ResultNetwork, true},
		{"no response", 0, nil, ResultNetwork, true},
	} {
		result, classed, retry := classify(context.Background(), tc.status, tc.err)
		if result != tc.want || retry != tc.retry {
			t.Errorf("%s: classify = %q retry=%v, want %q retry=%v", tc.name, result, retry, tc.want, tc.retry)
		}
		if (classed == nil) != (tc.err == nil && tc.status/100 == 2) {
			t.Errorf("%s: classed = %v", tc.name, classed)
		}
		if retry != retryable(classed) {
			t.Errorf("%s: retryable(%v) disagrees with classify", tc.name, classed)
		}
		if classed != nil && !retry && !errors.Is(classed, ErrPermanent) {
			t.Errorf("%s: a non-retried failure is permanent, got %v", tc.name, classed)
		}
	}
	if _, e, _ := classify(context.Background(), 0, ErrRejectedSSRF); errors.Is(e, ErrRetryable) {
		t.Error("rejected_ssrf must never be retryable")
	}
	// A redirect is a status, never a retry and never an instruction to follow.
	if _, e, r := classify(context.Background(), http.StatusTemporaryRedirect, nil); r || !errors.Is(e, ErrPermanent) {
		t.Errorf("307: %v retry=%v", e, r)
	}
}
