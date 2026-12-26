package server

// Serving and stopping the HTTP surface.
//
// Run hands its server to serve, which owns the one ordering that matters at a stop: the requests
// in flight are answered before anything they depend on (the workers, the MCP sessions, the
// database pool) is torn down, and before the process exits.
//
// @joestump 12/25/2026 - Added. Run used to return as soon as Shutdown was called, so a deploy cut
// off the requests being served.

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// shutdownGrace is how long a stop waits for the requests being served. It sits under the 10
// seconds Docker gives a container between SIGTERM and SIGKILL, which leaves the rest for joining
// the background workers and closing the database pool.
const shutdownGrace = 8 * time.Second

// serve runs srv on ln until it fails or ctx is cancelled. On cancel it stops accepting and returns
// only once every request in flight has been answered, or grace has passed and the connections still
// open have been closed.
//
// The wait is the point: Serve returns the moment Shutdown is CALLED, not when it finishes, so a
// caller that returns after Serve exits the process under the requests still being served.
//
// Shutdown does not cancel the contexts of open requests, so a long-lived stream would hold it for
// the whole grace. Whoever owns one registers its end with srv.RegisterOnShutdown.
func serve(ctx context.Context, srv *http.Server, ln net.Listener, grace time.Duration, log *slog.Logger) error {
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}

	log.Info("switchboard shutting down", "grace", grace)
	drain, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if err := srv.Shutdown(drain); err != nil {
		log.Warn("shutdown grace ran out; closing the connections still open", "grace", grace, "err", err)
		_ = srv.Close()
	}
	return nil
}
