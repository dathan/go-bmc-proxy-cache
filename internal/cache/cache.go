// Package cache provides an otter-backed cache with per-entry TTL, tree invalidation,
// and stale-on-error serving.
package cache

import (
	"time"

	"github.com/maypok86/otter"
)

// Cache wraps otter with a secondary hostIndex for tree invalidation.
type Cache struct {
	otter       otter.CacheWithVariableTTL[string, *Entry]
	index       *hostIndex
	maxStaleAge time.Duration
}

// New constructs a Cache backed by otter with variable per-entry TTL.
//
// Each entry is stored with a storage TTL of entry.TTL + maxStaleAge so that
// expired entries remain available in the cache for stale-on-error serving
// until the full stale window has passed.
func New(maxEntries int, maxStaleAge time.Duration) (*Cache, error) {
	c := &Cache{
		index:       newHostIndex(),
		maxStaleAge: maxStaleAge,
	}

	oc, err := otter.MustBuilder[string, *Entry](maxEntries).
		Cost(func(_ string, _ *Entry) uint32 { return 1 }).
		DeletionListener(func(key string, _ *Entry, _ otter.DeletionCause) {
			c.index.removeKey(key)
		}).
		WithVariableTTL().
		Build()
	if err != nil {
		return nil, err
	}
	c.otter = oc
	return c, nil
}

// GetFresh returns the entry only if it is within its application TTL.
func (c *Cache) GetFresh(bmcHost, normalizedPath string) (*Entry, bool) {
	entry, ok := c.otter.Get(BuildKey(bmcHost, normalizedPath))
	if !ok {
		return nil, false
	}
	if !entry.IsFresh() {
		return nil, false
	}
	return entry, true
}

// GetStale returns the entry regardless of freshness (for stale-on-error).
// Returns nil if the entry has been fully evicted (beyond TTL + maxStaleAge).
func (c *Cache) GetStale(bmcHost, normalizedPath string) (*Entry, bool) {
	return c.otter.Get(BuildKey(bmcHost, normalizedPath))
}

// Set stores an entry. The storage TTL is entry.TTL + maxStaleAge so that
// stale serving remains possible after the app TTL expires.
func (c *Cache) Set(bmcHost, normalizedPath string, entry *Entry) {
	storageTTL := entry.TTL + c.maxStaleAge
	c.otter.Set(BuildKey(bmcHost, normalizedPath), entry, storageTTL)
	c.index.add(bmcHost, normalizedPath)
}

// Close releases otter's internal goroutines.
func (c *Cache) Close() {
	c.otter.Close()
}
