package ntopng

import (
	"context"
	"errors"
	"iter"
	"maps"
	"slices"
	"time"
)

// scrapeHealth tracks how scraping one target on one interface is going. It's always in one of three states:
//   - fresh: the last scrape succeeded
//   - stale: the last scrape failed, but we're still serving what we got from the last success
//   - expired: the last scrape failed and the last success is too old (or never happened), so we serve nothing
type scrapeHealth struct {
	succeeded   bool
	lastSuccess time.Time
}

func (h scrapeHealth) expired(now time.Time, staleAfter time.Duration) bool {
	// Age only matters after a failure, otherwise a staleAfter shorter than the scrape interval would drop
	// good data in between cycles
	if h.succeeded {
		return false
	}
	return h.lastSuccess.IsZero() || now.Sub(h.lastSuccess) >= staleAfter
}

// stale also covers a retained empty result, since "no hosts" is an old answer too at that point
func (h scrapeHealth) stale(now time.Time, staleAfter time.Duration) bool {
	return !h.succeeded && !h.expired(now, staleAfter)
}

// scrapeResult is the outcome of a single scrape, which we then fold into that interface's snapshot
type scrapeResult[K comparable, V any] struct {
	ifName      string
	values      map[K]V
	err         error
	completedAt time.Time
}

// snapshot is what we currently serve for one target on one interface
type snapshot[K comparable, V any] struct {
	scrapeHealth
	values map[K]V
}

// after returns the snapshot that should replace s now that result is in
func (s snapshot[K, V]) after(result scrapeResult[K, V], now time.Time, staleAfter time.Duration) snapshot[K, V] {
	if result.err == nil {
		return snapshot[K, V]{
			scrapeHealth: scrapeHealth{succeeded: true, lastSuccess: result.completedAt},
			values:       result.values,
		}
	}

	// On a failure we hang on to the old values and lastSuccess until they expire
	s.succeeded = false
	if s.expired(now, staleAfter) {
		s.values = nil
	}
	return s
}

// targetSnapshots holds one target's snapshots by configured interface name. IMPORTANT: Collectors read these
// without a lock, so neither this map nor anything it references can change once it's published.
type targetSnapshots[K comparable, V any] map[string]snapshot[K, V]

type snapshots struct {
	hosts       targetSnapshots[hostKey, *ntopHost]
	interfaces  targetSnapshots[string, ntopInterfaceFull]
	l7Protocols targetSnapshots[string, ntopL7Protocol]
}

// next builds the snapshots to publish after a cycle, leaving the current ones untouched
func (t targetSnapshots[K, V]) next(results []scrapeResult[K, V], now time.Time, staleAfter time.Duration) targetSnapshots[K, V] {
	updated := make(targetSnapshots[K, V], len(results))
	maps.Copy(updated, t)
	for _, result := range results {
		// Being canceled means that we're shutting down, which says nothing about ntopng's health
		if errors.Is(result.err, context.Canceled) {
			continue
		}
		// An interface we haven't seen before starts from the zero snapshot, which counts as expired
		updated[result.ifName] = updated[result.ifName].after(result, now, staleAfter)
	}
	return updated
}

// all iterates over every unexpired value. The newest snapshot wins when interfaces report the same key,
// because Prometheus rejects the entire gather over a single duplicate series.
func (t targetSnapshots[K, V]) all(now time.Time, staleAfter time.Duration) iter.Seq[V] {
	newestFirst := t.unexpiredNewestFirst(now, staleAfter)
	return func(yield func(V) bool) {
		for i, current := range newestFirst {
			newer := newestFirst[:i]
			for key, value := range current.values {
				if anyHasKey(newer, key) {
					continue
				}
				if !yield(value) {
					return
				}
			}
		}
	}
}

func (t targetSnapshots[K, V]) unexpiredNewestFirst(now time.Time, staleAfter time.Duration) []snapshot[K, V] {
	unexpired := make([]snapshot[K, V], 0, len(t))
	for _, current := range t {
		// Snapshots can expire in between cycles, so we can't count on next having cleared their values
		if !current.expired(now, staleAfter) {
			unexpired = append(unexpired, current)
		}
	}
	slices.SortFunc(unexpired, func(a, b snapshot[K, V]) int {
		return b.lastSuccess.Compare(a.lastSuccess)
	})
	return unexpired
}

func anyHasKey[K comparable, V any](candidates []snapshot[K, V], key K) bool {
	for _, candidate := range candidates {
		if _, ok := candidate.values[key]; ok {
			return true
		}
	}
	return false
}

// Snapshot pins the published data and its expiry time for one Prometheus gather.
type Snapshot struct {
	snapshots
	now        time.Time
	staleAfter time.Duration
}

// Snapshot returns a read-only view without holding the lock while collectors send metrics.
func (c *Controller) Snapshot() Snapshot {
	c.snapshotMutex.RLock()
	defer c.snapshotMutex.RUnlock()
	return Snapshot{c.snapshots, c.now(), c.staleAfter}
}

// Hosts returns shared hosts. Don't change them.
func (s Snapshot) Hosts() iter.Seq[*ntopHost] {
	return s.hosts.all(s.now, s.staleAfter)
}

// Interfaces returns the unexpired interface data.
func (s Snapshot) Interfaces() iter.Seq[ntopInterfaceFull] {
	return s.interfaces.all(s.now, s.staleAfter)
}

// L7Protocols returns the unexpired L7 protocol data.
func (s Snapshot) L7Protocols() iter.Seq[ntopL7Protocol] {
	return s.l7Protocols.all(s.now, s.staleAfter)
}
