package cache

import (
	"path"
	"strings"
)

// BuildKey constructs a cache key from a BMC hostname and request path.
// Format: "<lowerHost>|<normalizedPath>"
// The pipe separator is chosen because it cannot appear unencoded in a URL path.
func BuildKey(bmcHost, requestPath string) string {
	return strings.ToLower(bmcHost) + "|" + NormalizePath(requestPath)
}

// SplitKey splits a cache key back into (bmcHost, normalizedPath).
func SplitKey(key string) (bmcHost, normalizedPath string) {
	idx := strings.IndexByte(key, '|')
	if idx < 0 {
		return key, "/"
	}
	return key[:idx], key[idx+1:]
}

// NormalizePath strips query string, fragment, lowercases, and cleans the path.
func NormalizePath(p string) string {
	if i := strings.IndexByte(p, '?'); i >= 0 {
		p = p[:i]
	}
	if i := strings.IndexByte(p, '#'); i >= 0 {
		p = p[:i]
	}
	p = path.Clean(strings.ToLower(p))
	if p == "." {
		return "/"
	}
	return p
}
