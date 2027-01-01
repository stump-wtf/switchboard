package server

// The production reaper reconciles an expired A2A relay with its peer before running the ordinary
// lease sweep. The ordinary sweep excludes relay A2A claims so a claim expiring between the list and
// the sweep cannot be requeued without a query. Keeping this as a store wrapper leaves the store's
// crash-safety primitive and its tests unchanged: the wrapper is the composition used by the server,
// not a second reaper policy.

import (
	"context"
	"errors"

	"github.com/stump-wtf/switchboard/internal/relay"
	"github.com/stump-wtf/switchboard/internal/store"
)

type relayReapStore struct {
	*store.Store
	poster *relay.Poster
}

func (s *relayReapStore) ReapExpired(ctx context.Context) (int64, error) {
	if s.poster == nil {
		return s.Store.ReapExpired(ctx)
	}
	reconcileErr := relay.ReconcileExpired(ctx, s.Store, s.poster)
	n, sweepErr := s.Store.ReapExpiredSkippingRelayA2A(ctx)
	// A reconciliation failure must not disable crash recovery for every other todo. Run the
	// ordinary sweep regardless and preserve both errors for the reaper's log.
	return n, errors.Join(reconcileErr, sweepErr)
}
