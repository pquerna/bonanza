package tag

import (
	"context"
)

// CacheControl can be attached to the context of calls to
// Resolver.ResolveTag() to interact with implementations of Resolver
// that cache results. Implementations that don't cache ignore it.
type CacheControl struct {
	// Set by the caller to request that the tag is resolved
	// without consulting the cache. The cache is updated with the
	// result.
	Bypass bool

	// Set by the caller in addition to Bypass to request that the
	// result is not stored in the cache, and that any existing
	// entry is removed. This should be used if the caller is about
	// to update the tag.
	NoStore bool

	// Set by the cache if the result was served from the cache,
	// meaning that it may be outdated.
	ServedFromCache bool
}

type cacheControlKey struct{}

// NewContextWithCacheControl attaches a CacheControl to a context.
func NewContextWithCacheControl(ctx context.Context, cacheControl *CacheControl) context.Context {
	return context.WithValue(ctx, cacheControlKey{}, cacheControl)
}

// CacheControlFromContext returns the CacheControl that is attached to
// a context, if any.
func CacheControlFromContext(ctx context.Context) *CacheControl {
	cacheControl, _ := ctx.Value(cacheControlKey{}).(*CacheControl)
	return cacheControl
}

// StorageStateChecker is implemented by resolvers that cache results,
// and need to be told when to check whether storage has lost data.
// Callers are expected to invoke it once before every unit of work
// that relies on previously resolved tags (e.g., a build).
type StorageStateChecker interface {
	CheckStorageState(ctx context.Context) error
}
