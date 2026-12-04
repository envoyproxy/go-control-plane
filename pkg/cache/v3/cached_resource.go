package cache

import (
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
)

// cachedResource is used to track resources added by the user in the cache.
// It contains the resource itself and its associated version (currently in two different modes).
type cachedResource struct {
	name string

	// resource must not be modified once the cachedResource is created.
	resource types.Resource
	ttl      *time.Duration

	// cacheVersion is the version of the cache at the time of last update, used in sotw.
	cacheVersion string

	marshalFunc                func() ([]byte, error)
	computeResourceVersionFunc func() (string, error)
}

func newCachedResource(name string, res types.Resource, cacheVersion string) *cachedResource {
	marshalFunc := sync.OnceValues(func() ([]byte, error) {
		return MarshalResource(res)
	})
	c := &cachedResource{
		name:         name,
		resource:     res,
		cacheVersion: cacheVersion,
		marshalFunc:  marshalFunc,
	}
	// The function reads c.ttl when it runs for the first time. The callers set the
	// TTL before they ask for the version.
	c.computeResourceVersionFunc = sync.OnceValues(func() (string, error) {
		marshaled, err := marshalFunc()
		if err != nil {
			return "", fmt.Errorf("marshaling resource: %w", err)
		}
		return resourceVersion(HashResource(marshaled), c.ttl), nil
	})
	return c
}

// resourceVersion returns the delta version of a resource from its content hash and
// its TTL.
//
// A resource without a TTL has the content hash as its version. A resource with a TTL
// has the version "<hash>+ttl=<nanoseconds>". The TTL is part of the version, so a
// change of the TTL, or the removal of the TTL, changes the version. The cache then
// sends the resource again with the new TTL.
//
// Every code that computes a delta version must call this function. The version in a
// response must equal the version in the VersionMap of the snapshot.
func resourceVersion(hash string, ttl *time.Duration) string {
	if ttl == nil {
		return hash
	}
	return hash + "+ttl=" + strconv.FormatInt(ttl.Nanoseconds(), 10)
}

func newCachedResourceWithTTL(name string, res types.ResourceWithTTL, cacheVersion string) *cachedResource {
	cachedRes := newCachedResource(name, res.Resource, cacheVersion)
	cachedRes.ttl = res.TTL
	return cachedRes
}

// newMarshaledCachedResourceWithTTL creates a cachedResource from bytes and a resource
// version already computed for res, so neither is computed again. The version must
// include the TTL, as resourceVersion builds it.
func newMarshaledCachedResourceWithTTL(name string, res types.ResourceWithTTL, cacheVersion string, marshaled []byte, resourceVersion string) *cachedResource {
	return &cachedResource{
		name:         name,
		resource:     res.Resource,
		ttl:          res.TTL,
		cacheVersion: cacheVersion,
		marshalFunc: func() ([]byte, error) {
			return marshaled, nil
		},
		computeResourceVersionFunc: func() (string, error) {
			return resourceVersion, nil
		},
	}
}

// getMarshaledResource lazily marshals the resource and returns the bytes.
func (c *cachedResource) getMarshaledResource() ([]byte, error) {
	return c.marshalFunc()
}

// getResourceVersion lazily hashes the resource and returns the stable delta version used
// to track changes. The version includes the TTL, as resourceVersion builds it.
func (c *cachedResource) getResourceVersion() (string, error) {
	return c.computeResourceVersionFunc()
}

// getVersion returns the requested version.
func (c *cachedResource) getVersion(useResourceVersion bool) (string, error) {
	if !useResourceVersion {
		return c.cacheVersion, nil
	}

	return c.getResourceVersion()
}
