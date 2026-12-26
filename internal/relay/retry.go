package relay

// The retry classification of SPEC-0040 REQ-4. A network error, a timeout, 408, 429 and a 5xx
// retry; every other status, every 3xx included, ends the relay; an address the SSRF guard rejects
// is rejected_ssrf and is never retried. The classification is a function of what one attempt
// produced, so it needs no I/O and is tested table-wide.
//
// Governing: ADR-0060, SPEC-0040 REQ-4 (retry classification), REQ-8 (sentinel errors).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

// Attempt results, the bounded label set of SPEC-0040 REQ-7.
const (
	Result2xx          = "2xx"
	Result3xx          = "3xx"
	Result4xx          = "4xx"
	Result5xx          = "5xx"
	ResultTimeout      = "timeout"
	ResultNetwork      = "network"
	ResultTLS          = "tls"
	ResultRejectedSSRF = "rejected_ssrf"
)

// Sentinel errors classify a failed attempt. A Sender wraps the one its attempt hit; classify
// maps any other error to a network error, which REQ-4 retries.
var (
	// ErrRejectedSSRF: the peer's address failed the SSRF guard. Nothing was dialled, and this is
	// never retried.
	ErrRejectedSSRF = errors.New("relay: peer address rejected by the ssrf guard")
	// ErrTimeout: the attempt did not finish inside its per-attempt deadline.
	ErrTimeout = errors.New("relay: attempt timed out")
	// ErrTLS: the TLS handshake or certificate check failed.
	ErrTLS = errors.New("relay: tls handshake failed")
	// ErrRetryable: a failure REQ-4 retries.
	ErrRetryable = errors.New("relay: attempt failed; retryable")
	// ErrPermanent: a status REQ-4 does not retry, or any other failure.
	ErrPermanent = errors.New("relay: attempt failed; not retryable")
)

// classify maps one attempt's outcome to its result label, a sentinel error for a failed attempt,
// and whether REQ-4 retries it. status is the HTTP status the peer answered, zero when the attempt
// failed before a response. The message is the class and the status only: transport errors quote
// the request URL, which must never reach a log line.
func classify(ctx context.Context, status int, err error) (result string, classed error, retry bool) {
	if err != nil {
		switch {
		case errors.Is(err, ErrRejectedSSRF):
			return ResultRejectedSSRF, fmt.Errorf("%w: %w", ErrPermanent, err), false
		case errors.Is(err, ErrTimeout) || errors.Is(err, context.DeadlineExceeded) ||
			ctx.Err() == context.DeadlineExceeded:
			return ResultTimeout, fmt.Errorf("%w", ErrTimeout), true
		case errors.Is(err, ErrTLS):
			return ResultTLS, fmt.Errorf("%w", ErrTLS), true
		default:
			return ResultNetwork, fmt.Errorf("%w: network", ErrRetryable), true
		}
	}
	switch {
	case status >= 200 && status < 300:
		return Result2xx, nil, false
	case status >= 300 && status < 400:
		// A redirect is never followed: its Location has not been SSRF-validated.
		return Result3xx, fmt.Errorf("%w: status %d", ErrPermanent, status), false
	case status == http.StatusRequestTimeout || status == http.StatusTooManyRequests:
		return Result4xx, fmt.Errorf("%w: status %d", ErrRetryable, status), true
	case status >= 500 && status < 600:
		return Result5xx, fmt.Errorf("%w: status %d", ErrRetryable, status), true
	case status >= 400 && status < 500:
		return Result4xx, fmt.Errorf("%w: status %d", ErrPermanent, status), false
	default:
		// No status and no error is not a response the peer gave.
		return ResultNetwork, fmt.Errorf("%w: no response", ErrRetryable), true
	}
}

// retryable reports whether a failed attempt retries.
func retryable(classed error) bool {
	return errors.Is(classed, ErrRetryable) || errors.Is(classed, ErrTimeout) || errors.Is(classed, ErrTLS)
}
