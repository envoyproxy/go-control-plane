package cache

import (
	"errors"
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

	marshalFunc func() ([]byte, error)

	// computeResourceVersionFunc computes the delta version. If it is nil, version is
	// the delta version.
	computeResourceVersionFunc func() (string, error)
	version                    string
}

// errHeartbeatResource is the error that getMarshaledResource returns for a heartbeat
// resource.
var errHeartbeatResource = errors.New("heartbeat resource has no marshaled bytes")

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
	// This function reads c.ttl on the first call. Callers must set c.ttl before they
	// get the version.
	c.computeResourceVersionFunc = sync.OnceValues(func() (string, error) {
		marshaled, err := marshalFunc()
		if err != nil {
			return "", fmt.Errorf("marshaling resource: %w", err)
		}
		return deltaVersion(HashResource(marshaled), c.ttl), nil
	})
	return c
}

// deltaVersion returns the delta version of a resource from its content hash and
// its TTL.
//
// A resource without a TTL has the content hash as its version. A resource with a TTL
// has the version "<hash>+ttl=<nanoseconds>". The TTL is part of the version, so a
// change of the TTL, or the removal of the TTL, changes the version. The cache then
// sends the resource again with the new TTL.
//
// All code that computes a delta version must call this function. The version in a
// response must be equal to the version in the VersionMap of the snapshot.
func deltaVersion(hash string, ttl *time.Duration) string {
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

// newMarshaledCachedResourceWithTTL creates a cachedResource with a fixed delta version.
// The version is the version in the version map of the snapshot. If marshaled is nil,
// the resource marshals res on the first call that needs the bytes. Otherwise, the
// resource uses marshaled and does not marshal res again.
func newMarshaledCachedResourceWithTTL(name string, res types.ResourceWithTTL, cacheVersion string, marshaled []byte, version string) *cachedResource {
	c := &cachedResource{
		name:         name,
		resource:     res.Resource,
		ttl:          res.TTL,
		cacheVersion: cacheVersion,
		version:      version,
	}
	if marshaled == nil {
		c.marshalFunc = sync.OnceValues(func() ([]byte, error) {
			return MarshalResource(res.Resource)
		})
	} else {
		c.marshalFunc = func() ([]byte, error) {
			return marshaled, nil
		}
	}
	return c
}

// newHeartbeatCachedResource creates a cachedResource for a heartbeat response. The
// resource has a name, a version and a TTL. Use it only for heartbeats. The function
// does not allocate closures. For this resource, getMarshaledResource returns
// errHeartbeatResource.
func newHeartbeatCachedResource(name string, res types.ResourceWithTTL, cacheVersion, version string) *cachedResource {
	return &cachedResource{
		name:         name,
		resource:     res.Resource,
		ttl:          res.TTL,
		cacheVersion: cacheVersion,
		version:      version,
		marshalFunc:  heartbeatMarshal,
	}
}

func heartbeatMarshal() ([]byte, error) {
	return nil, errHeartbeatResource
}

// getMarshaledResource lazily marshals the resource and returns the bytes.
func (c *cachedResource) getMarshaledResource() ([]byte, error) {
	return c.marshalFunc()
}

// getResourceVersion returns the delta version of the resource. If the resource has a
// fixed version, getResourceVersion returns that version. Otherwise, it computes the
// version on the first call.
func (c *cachedResource) getResourceVersion() (string, error) {
	if c.computeResourceVersionFunc == nil {
		return c.version, nil
	}
	return c.computeResourceVersionFunc()
}

// getVersion returns the requested version.
func (c *cachedResource) getVersion(useResourceVersion bool) (string, error) {
	if !useResourceVersion {
		return c.cacheVersion, nil
	}

	return c.getResourceVersion()
}
