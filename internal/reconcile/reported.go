package reconcile

import (
	"strconv"

	"github.com/stump-wtf/switchboard/internal/provider"
)

// reportedSet is the dry run's memory of the strandings it has already reported. A dry run writes
// nothing, so the same stranded items would otherwise be counted and logged by every pass until
// they fall out of the lookback; the set lets each one be heard once per process. It is keyed by
// the item's update, so an item updated again is reported again, and it is bounded: the oldest
// entries are forgotten first, and a forgotten item is simply reported once more.
type reportedSet struct {
	seen   map[string]struct{}
	oldest []string
	max    int
}

func newReportedSet(max int) *reportedSet {
	return &reportedSet{seen: map[string]struct{}{}, max: max}
}

// first returns the items not yet reported, and records them.
func (r *reportedSet) first(webhookID string, items []provider.WorkItem) []provider.WorkItem {
	var out []provider.WorkItem
	for _, item := range items {
		key := webhookID + ":" + string(item.Kind) + ":" + strconv.Itoa(item.Number) + ":" + strconv.FormatInt(item.UpdatedAt.UnixNano(), 10)
		if _, have := r.seen[key]; have {
			continue
		}
		out = append(out, item)
		r.remember(key)
	}
	return out
}

func (r *reportedSet) remember(key string) {
	if r.max <= 0 {
		return
	}
	for len(r.oldest) >= r.max {
		delete(r.seen, r.oldest[0])
		r.oldest = r.oldest[1:]
	}
	r.seen[key] = struct{}{}
	r.oldest = append(r.oldest, key)
}
