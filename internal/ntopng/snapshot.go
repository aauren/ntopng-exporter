package ntopng

import (
	"iter"
	"maps"
)

// snapshots holds the results of the last scrape cycle. IMPORTANT: Collectors read these without a lock, so
// neither the maps nor anything they reference can change once they're published.
type snapshots struct {
	hosts       map[hostKey]ntopHost
	interfaces  map[string]ntopInterfaceFull
	l7Protocols map[string]ntopL7Protocol
}

func (c *Controller) currentSnapshots() snapshots {
	c.snapshotMutex.RLock()
	defer c.snapshotMutex.RUnlock()
	return c.snapshots
}

// Hosts returns the hosts that were published at the time of the call. We never hold the lock while the
// caller iterates, so a slow consumer can't delay the next scrape cycle.
func (c *Controller) Hosts() iter.Seq[ntopHost] {
	return maps.Values(c.currentSnapshots().hosts)
}

// Interfaces is the interface data counterpart to Hosts
func (c *Controller) Interfaces() iter.Seq[ntopInterfaceFull] {
	return maps.Values(c.currentSnapshots().interfaces)
}

// L7Protocols is the L7 protocol counterpart to Hosts
func (c *Controller) L7Protocols() iter.Seq[ntopL7Protocol] {
	return maps.Values(c.currentSnapshots().l7Protocols)
}
