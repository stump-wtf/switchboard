package mcp

// The presence fake for the self-verb tests: fakeStore plus the presence seam the verbs consume
// (presence_verbs.go presenceStore), with a settable clock the store would stamp override_set_at
// with and a count of writes, so idempotence is asserted on "nothing was written" and not on the
// answer alone.

import (
	"context"
	"sync"
	"time"

	"github.com/stump-wtf/switchboard/internal/presence"
	"github.com/stump-wtf/switchboard/internal/store"
)

type presenceFake struct {
	*fakeStore

	mu      sync.Mutex
	rows    map[string]store.EndpointPresence // by endpoint id
	writes  []string                          // every override write, in call order
	now     time.Time
	pending map[string]int
	readErr error
}

func newPresenceFake(now time.Time) *presenceFake {
	return &presenceFake{fakeStore: newFakeStore(), rows: map[string]store.EndpointPresence{}, now: now, pending: map[string]int{}}
}

// seed sets an endpoint's presence row: its shift and whatever override it starts with.
func (f *presenceFake) seed(endpointID string, shift string, override string, until *time.Time, by string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row := store.EndpointPresence{Override: override, OverrideUntil: until, OverrideBy: by, Seen: presence.In}
	if override != "" {
		set := f.now
		row.OverrideSetAt = &set
	}
	if shift != "" {
		row.Shift = &shift
	}
	f.rows[endpointID] = row
}

// row is an endpoint's stored presence, for asserting on the columns rather than the verb's view.
func (f *presenceFake) row(endpointID string) store.EndpointPresence {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rows[endpointID]
}

func (f *presenceFake) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.writes)
}

func (f *presenceFake) EndpointPresence(_ context.Context, endpointID string) (store.EndpointPresence, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readErr != nil {
		return store.EndpointPresence{}, f.readErr
	}
	row, ok := f.rows[endpointID]
	if !ok {
		return store.EndpointPresence{}, store.ErrNotFound
	}
	return row, nil
}

func (f *presenceFake) SetEndpointOverride(_ context.Context, endpointID string, o store.Override) (store.EndpointPresence, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.rows[endpointID]
	if !ok {
		return store.EndpointPresence{}, store.ErrNotFound
	}
	set := f.now
	row.Override, row.OverrideBy, row.OverrideUntil, row.OverrideSetAt = o.Presence, o.By, o.Until, &set
	f.rows[endpointID] = row
	f.writes = append(f.writes, "set "+o.Presence)
	return row, nil
}

func (f *presenceFake) ClearEndpointOverride(_ context.Context, endpointID string, _ ...string) (store.EndpointPresence, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	row, ok := f.rows[endpointID]
	if !ok {
		return store.EndpointPresence{}, store.ErrNotFound
	}
	if row.Override != "" {
		f.writes = append(f.writes, "clear")
	}
	row.Override, row.OverrideBy, row.OverrideUntil, row.OverrideSetAt = "", "", nil, nil
	f.rows[endpointID] = row
	return row, nil
}

func (f *presenceFake) CountPendingDoorbellTodos(_ context.Context, endpointID string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pending[endpointID], nil
}
