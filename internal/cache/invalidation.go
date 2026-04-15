package cache

import (
	"strings"
	"sync"
)

// hostIndex tracks which normalized paths are currently cached per BMC host.
// It is the secondary index used for tree invalidation.
type hostIndex struct {
	mu    sync.RWMutex
	paths map[string]map[string]struct{} // bmcHost → set<normalizedPath>
}

func newHostIndex() *hostIndex {
	return &hostIndex{paths: make(map[string]map[string]struct{})}
}

func (h *hostIndex) add(bmcHost, normalizedPath string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.paths[bmcHost] == nil {
		h.paths[bmcHost] = make(map[string]struct{})
	}
	h.paths[bmcHost][normalizedPath] = struct{}{}
}

// removeKey removes a single key from the index; called by the otter DeletionListener.
func (h *hostIndex) removeKey(key string) {
	bmcHost, normalizedPath := SplitKey(key)
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.paths[bmcHost], normalizedPath)
	if len(h.paths[bmcHost]) == 0 {
		delete(h.paths, bmcHost)
	}
}

// InvalidateTree evicts all cache entries for bmcHost whose path is an ancestor of,
// equal to, or a descendant of any ancestor of writePath.
// Returns the number of entries evicted.
func (c *Cache) InvalidateTree(bmcHost, writePath string) int {
	normalized := NormalizePath(writePath)
	ancestors := ancestorPaths(normalized)
	ancestorSet := make(map[string]struct{}, len(ancestors))
	for _, a := range ancestors {
		ancestorSet[a] = struct{}{}
	}

	// Collect paths to evict while holding the index write lock,
	// then delete from otter outside the lock to avoid potential contention.
	c.index.mu.Lock()
	var toEvict []string
	for cachedPath := range c.index.paths[bmcHost] {
		if pathMatchesTree(cachedPath, ancestorSet) {
			toEvict = append(toEvict, cachedPath)
		}
	}
	for _, p := range toEvict {
		delete(c.index.paths[bmcHost], p)
	}
	if len(c.index.paths[bmcHost]) == 0 {
		delete(c.index.paths, bmcHost)
	}
	c.index.mu.Unlock()

	for _, p := range toEvict {
		c.otter.Delete(BuildKey(bmcHost, p))
	}
	return len(toEvict)
}

// pathMatchesTree returns true if cachedPath is equal to, is an ancestor of,
// or is a descendant of any path in ancestorSet.
func pathMatchesTree(cachedPath string, ancestorSet map[string]struct{}) bool {
	if _, ok := ancestorSet[cachedPath]; ok {
		return true
	}
	for ancestor := range ancestorSet {
		prefix := ancestor
		if !strings.HasSuffix(prefix, "/") {
			prefix += "/"
		}
		if strings.HasPrefix(cachedPath, prefix) {
			return true
		}
	}
	return false
}

// ancestorPaths returns all path prefixes from root to p, inclusive.
// e.g. "/redfish/v1/Systems/1" → ["/redfish", "/redfish/v1", "/redfish/v1/Systems", "/redfish/v1/Systems/1"]
func ancestorPaths(p string) []string {
	segments := strings.Split(strings.Trim(p, "/"), "/")
	var result []string
	current := ""
	for _, seg := range segments {
		if seg == "" {
			continue
		}
		current += "/" + seg
		result = append(result, current)
	}
	if len(result) == 0 {
		result = []string{"/"}
	}
	return result
}
