// Copyright 2018 Envoyproxy Authors
//
//   Licensed under the Apache License, Version 2.0 (the "License");
//   you may not use this file except in compliance with the License.
//   You may obtain a copy of the License at
//
//       http://www.apache.org/licenses/LICENSE-2.0
//
//   Unless required by applicable law or agreed to in writing, software
//   distributed under the License is distributed on an "AS IS" BASIS,
//   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//   See the License for the specific language governing permissions and
//   limitations under the License.

package cache

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/envoyproxy/go-control-plane/internal/clientversion"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
)

// ResourceSnapshot is an abstract snapshot of a collection of resources that
// can be stored in a SnapshotCache. This enables applications to use the
// SnapshotCache watch machinery with their own resource types. Most
// applications will use Snapshot.
type ResourceSnapshot interface {
	// GetVersion should return the current version of the resource indicated
	// by typeURL. The version string that is returned is opaque and should
	// only be compared for equality.
	GetVersion(typeURL string) string

	// GetResourcesAndTTL returns all resources of the type indicted by
	// typeURL, together with their TTL.
	GetResourcesAndTTL(typeURL string) map[string]types.ResourceWithTTL

	// GetResources returns all resources of the type indicted by
	// typeURL. This is identical to GetResourcesAndTTL, except that
	// the TTL is omitted.
	GetResources(typeURL string) map[string]types.Resource

	// ConstructVersionMap is a hint that a delta watch will soon make a
	// call to GetVersionMap. The snapshot should construct an internal
	// opaque version string for each collection of resource types.
	ConstructVersionMap() error

	// GetVersionMap returns a map of resource name to resource version for all the
	// resources of the type typeURL. Delta responses and delta heartbeats send these
	// versions. The map must have an entry for each resource. If a resource has no
	// entry, the delta response sends a version that the cache computes from the
	// resource. After a rejected heartbeat, the cache does not send that resource again.
	GetVersionMap(typeURL string) map[string]string
}

// SnapshotCache is a snapshot-based cache that maintains a single versioned
// snapshot of responses per node. SnapshotCache consistently replies with the
// latest snapshot. For the protocol to work correctly in ADS mode, EDS/RDS
// requests are responded only when all resources in the snapshot xDS response
// are named as part of the request. It is expected that the CDS response names
// all EDS clusters, and the LDS response names all RDS routes in a snapshot,
// to ensure that Envoy makes the request for all EDS clusters or RDS routes
// eventually.
//
// SnapshotCache can operate as a REST or regular xDS backend. The snapshot
// can be partial, e.g. only include RDS or EDS resources.
type SnapshotCache interface {
	Cache

	// SetSnapshot sets a response snapshot for a node. For ADS, the snapshots
	// should have distinct versions and be internally consistent (e.g. all
	// referenced resources must be included in the snapshot).
	//
	// This method will cause the server to respond to all open watches, for which
	// the version differs from the snapshot version.
	SetSnapshot(ctx context.Context, node string, snapshot ResourceSnapshot) error

	// GetSnapshots gets the snapshot for a node.
	GetSnapshot(node string) (ResourceSnapshot, error)

	// ClearSnapshot removes all status and snapshot information associated with a node.
	ClearSnapshot(node string)

	// GetStatusInfo retrieves status information for a node ID.
	GetStatusInfo(string) StatusInfo

	// GetStatusKeys retrieves node IDs for all statuses.
	GetStatusKeys() []string
}

type snapshotCache struct {
	// watchCount and deltaWatchCount are atomic counters incremented for each watch respectively. They need to
	// be the first fields in the struct to guarantee 64-bit alignment,
	// which is a requirement for atomic operations on 64-bit operands to work on
	// 32-bit machines.
	watchCount      atomic.Int64
	deltaWatchCount atomic.Int64

	// deltaUpdatesFromDiff counts the delta watches that SetSnapshot checks with a diff
	// instead of a full comparison. deltaACKsFromDiff counts the ACKs and NACKs that
	// CreateDeltaWatch checks with a diff. For an ACK from a client that is current, the
	// diff is empty and the cache does no check. Each count includes a request or watch
	// that gets no response, and a response that then fails to send. Tests read the counts.
	deltaUpdatesFromDiff atomic.Int64
	deltaACKsFromDiff    atomic.Int64

	log log.Logger

	// ads flag to hold responses until all resources are named
	ads bool

	// snapshots are cached resources indexed by node IDs
	snapshots map[string]ResourceSnapshot

	// status information for all nodes indexed by node IDs
	status map[string]*statusInfo

	// hash is the hashing function for Envoy nodes
	hash NodeHash

	// reuseUnchangedResources is set by WithReuseUnchangedResources.
	reuseUnchangedResources bool

	mu sync.RWMutex
}

// SnapshotCacheOption configures a snapshot cache.
type SnapshotCacheOption func(*snapshotCache)

// WithReuseUnchangedResources makes a snapshot reuse the delta version of every resource
// that is the same object under the same name as in the node's previous snapshot, instead
// of encoding and hashing it again, and keeps the bytes encoded for hashing to build delta
// responses. It saves CPU for control planes that rebuild snapshots from mostly unchanged
// resource objects, at the cost of holding the encoded bytes in memory.
//
// With this option, resources must not be modified once they are part of a snapshot:
// a resource modified in place and passed again keeps its previous version, so delta
// clients don't receive the change.
func WithReuseUnchangedResources() SnapshotCacheOption {
	return func(cache *snapshotCache) {
		cache.reuseUnchangedResources = true
	}
}

// missingRequestResource is returned when the request is specifically dropped due to the resources in the request not matching the snapshot content.
// This error is not returned to the user.
// TODO(valerian-roche): remove this check which is very likely no longer needed.
type missingRequestResource struct {
	resources []string
}

func (e missingRequestResource) Error() string {
	return fmt.Sprintf("missing resources in request: %v", e.resources)
}

// NewSnapshotCache initializes a simple cache.
//
// ADS flag forces a delay in responding to streaming requests until all
// resources are explicitly named in the request. This avoids the problem of a
// partial request over a single stream for a subset of resources which would
// require generating a fresh version for acknowledgement. ADS flag requires
// snapshot consistency. For non-ADS case (and fetch), multiple partial
// requests are sent across multiple streams and re-using the snapshot version
// is OK.
//
// Logger is optional.
func NewSnapshotCache(ads bool, hash NodeHash, logger log.Logger, opts ...SnapshotCacheOption) SnapshotCache {
	return newSnapshotCache(ads, hash, logger, opts...)
}

func newSnapshotCache(ads bool, hash NodeHash, logger log.Logger, opts ...SnapshotCacheOption) *snapshotCache {
	if logger == nil {
		logger = log.NewDefaultLogger()
	}

	cache := &snapshotCache{
		log:       logger,
		ads:       ads,
		snapshots: make(map[string]ResourceSnapshot),
		status:    make(map[string]*statusInfo),
		hash:      hash,
	}
	for _, opt := range opts {
		opt(cache)
	}

	return cache
}

// NewSnapshotCacheWithHeartbeating makes a snapshot cache that sends heartbeats for
// resources with a TTL to open sotw and delta watches. A watch gets a heartbeat only
// after the client answers the previous response.
//
// Use a heartbeat interval that is less than half of the shortest TTL. A longer interval
// can let a TTL expire between heartbeats. If a TTL expires, the client removes the
// resource, and Envoy rejects the next heartbeat that has this resource. Each heartbeat
// costs work for each resource with a TTL in each watch. With many streams and many such
// resources, use a longer interval.
//
// Use this cache only with clients that support TTLs. A client that rejects every
// heartbeat makes the cache send every resource with a TTL again at each interval.
//
// The delta server knows the version of each resource with a TTL that the client holds,
// because the client answers each response in order. A heartbeat carries that version.
// The cache sends no heartbeat for a resource that has an update that the client has not
// answered.
//
// If Envoy rejects an update, Envoy keeps the version that it had. Then:
//   - The cache sends heartbeats for the held version, with the TTL of the current
//     resource.
//   - The cache does not send the rejected content again until the content changes.
//   - The cache sends no heartbeat for a resource that Envoy had no version of.
//
// The second rule has one exception. In a rejected update with more than one resource,
// the cache sends again each resource with a TTL that Envoy had no version of. The cache
// sends these resources in smaller responses to find the resource that Envoy rejects. If
// Envoy rejects a resource that the cache sends alone, the cache does not send that
// resource again.
//
// If Envoy rejects a heartbeat, a resource of the heartbeat expired. Then:
//   - The cache sends again, with their bodies, the resources whose current content the
//     client accepted before.
//   - For the other resources, the cache sends heartbeats in smaller groups to find the
//     resource that Envoy rejects. The cache then sends that resource again, alone and
//     with its body.
//   - If Envoy rejects that resource, the cache stops the heartbeats for that resource
//     only. Envoy then removes the resource when its TTL expires.
//
// Do not set TTLs on VirtualHost resources. The cache sends no heartbeats for these
// resources, so Envoy removes them when the TTL expires.
//
// ADS flag forces a delay in responding to streaming requests until all
// resources are explicitly named in the request. This avoids the problem of a
// partial request over a single stream for a subset of resources which would
// require generating a fresh version for acknowledgement. ADS flag requires
// snapshot consistency. For non-ADS case (and fetch), multiple partial
// requests are sent across multiple streams and re-using the snapshot version
// is OK.
//
// Logger is optional.
//
// The context provides a way to cancel the heartbeating routine, while the heartbeatInterval
// parameter controls how often heartbeating occurs.
func NewSnapshotCacheWithHeartbeating(ctx context.Context, ads bool, hash NodeHash, logger log.Logger, heartbeatInterval time.Duration, opts ...SnapshotCacheOption) SnapshotCache {
	cache := newSnapshotCache(ads, hash, logger, opts...)
	go func() {
		t := time.NewTicker(heartbeatInterval)

		for {
			select {
			case <-t.C:
				cache.mu.Lock()
				for node := range cache.status {
					// TODO(snowp): Omit heartbeats if a real response has been sent recently.
					cache.sendHeartbeats(ctx, node)
				}
				cache.mu.Unlock()
			case <-ctx.Done():
				return
			}
		}
	}()
	return cache
}

func (cache *snapshotCache) sendHeartbeats(ctx context.Context, node string) {
	snapshot, ok := cache.snapshots[node]
	if !ok {
		return
	}

	if info, ok := cache.status[node]; ok {
		info.mu.Lock()
		for id, watch := range info.watches {
			if !hasHeartbeatResources(snapshot, watch.Request.GetTypeUrl()) {
				continue
			}
			// Respond with the current version regardless of whether the version has changed.
			version := snapshot.GetVersion(watch.Request.GetTypeUrl())
			resources := snapshot.GetResourcesAndTTL(watch.Request.GetTypeUrl())

			resourcesToReturn := make([]*cachedResource, 0, heartbeatCapacity(snapshot, watch.Request.GetTypeUrl(), watch.subscription))
			forEachHeartbeatResource(snapshot, watch.Request.GetTypeUrl(), resources, watch.subscription, func(name string, res types.ResourceWithTTL) {
				resourcesToReturn = append(resourcesToReturn, newCachedResourceWithTTL(name, res, version))
			})

			if len(resourcesToReturn) == 0 {
				continue
			}

			resp := &RawResponse{
				Request:   watch.Request,
				Version:   version,
				resources: resourcesToReturn,
				// Do not alter it. Those TTLs do not touch what's actually in watches.
				returnedResources: watch.subscription.ReturnedResources(),
				Heartbeat:         true,
				Ctx:               ctx,
			}

			cache.log.Debugf("respond open watch %d %v with heartbeat for version %q", id, watch.Request.GetResourceNames(), version)
			err := cache.respond(ctx, watch, resp)
			if err != nil {
				cache.log.Errorf("received error when attempting to respond to watches: %v", err)
			} else {
				// The watch must be deleted and we must rely on the client to ack this response to create a new watch.
				delete(info.watches, id)
			}
		}
		cache.sendDeltaHeartbeats(ctx, info, snapshot)
		info.mu.Unlock()
	}
}

// sendDeltaHeartbeats sends a heartbeat to each open delta watch of the node. The caller
// must hold cache.mu and info.mu.
//
// A heartbeat contains each resource that has all of these properties:
//   - it has a TTL;
//   - the subscription tracks it;
//   - the client holds a version of it that a heartbeat can refresh: the held version of
//     the subscription, or else the current version.
//
// A heartbeat carries the version that the client holds.
//
// If a watch has no such resource, it gets no heartbeat. After this function sends a
// heartbeat, it deletes the watch. The client answers the heartbeat, and the server then
// creates a new watch.
func (cache *snapshotCache) sendDeltaHeartbeats(ctx context.Context, info *statusInfo, snapshot ResourceSnapshot) {
	if len(info.deltaWatches) == 0 {
		return
	}
	if err := snapshot.ConstructVersionMap(); err != nil {
		cache.log.Errorf("failed to compute the version map for delta heartbeats: %v", err)
		return
	}

	for id, watch := range info.deltaWatches {
		typeURL := watch.Request.GetTypeUrl()
		if typeURL == resource.VirtualHostType {
			// Envoy does not treat VirtualHost resources as heartbeats. The cache sends
			// no heartbeats for them, so a rejected heartbeat cannot cause a resend.
			continue
		}
		if !hasHeartbeatResources(snapshot, typeURL) {
			continue
		}
		version := snapshot.GetVersion(typeURL)
		resources := snapshot.GetResourcesAndTTL(typeURL)
		versionMap := snapshot.GetVersionMap(typeURL)
		returned := watch.subscription.ReturnedResources()
		held := heldVersionsOf(watch.subscription)

		resourcesToReturn := make([]*cachedResource, 0, heartbeatCapacity(snapshot, typeURL, watch.subscription))
		forEachHeartbeatResource(snapshot, typeURL, resources, watch.subscription, func(name string, res types.ResourceWithTTL) {
			clientVersion, send := clientversion.Heartbeat(held, returned, versionMap[name], name)
			if !send {
				// The client holds no version that a heartbeat can refresh.
				return
			}
			resourcesToReturn = append(resourcesToReturn, newHeartbeatCachedResource(name, res, version, clientVersion))
		})

		if len(resourcesToReturn) == 0 {
			continue
		}

		resp := &RawDeltaResponse{
			DeltaRequest:      watch.Request,
			SystemVersionInfo: version,
			resources:         resourcesToReturn,
			// Keep the returned resources. A heartbeat does not change what the
			// client has.
			returnedResources: returned,
			Heartbeat:         true,
		}

		cache.log.Debugf("respond open delta watch %d %v with heartbeat for version %q", id, watch.Request.GetResourceNamesSubscribe(), version)
		if err := cache.respondDelta(ctx, watch, resp); err != nil {
			cache.log.Errorf("received error when attempting to respond to delta watches: %v", err)
			continue
		}
		delete(info.deltaWatches, id)
	}
}

// ttlNames returns the names of the resources of the type typeURL that have a TTL. The
// second result is false if the snapshot has no such index. Only a *Snapshot that has a
// version map has the index.
func ttlNames(snapshot ResourceSnapshot, typeURL string) ([]string, bool) {
	s, ok := snapshot.(*Snapshot)
	// A struct copy shares the VersionMap and the index of the original, so only the
	// owner of the VersionMap uses the index.
	if !ok || !s.ownsVersionMap() || s.ttlNames == nil {
		return nil, false
	}
	return s.ttlNames[typeURL], true
}

// hasHeartbeatResources reports whether the snapshot can have a resource of the type
// typeURL with a TTL. If the snapshot has a TTL index, the function reads the index and
// does not scan the resources. If the snapshot has no index, the function returns true.
func hasHeartbeatResources(snapshot ResourceSnapshot, typeURL string) bool {
	if names, ok := ttlNames(snapshot, typeURL); ok {
		return len(names) > 0
	}
	return true
}

// heartbeatCapacity returns the largest number of resources that
// forEachHeartbeatResource can give for sub. It returns 0 if the snapshot has no TTL
// index.
func heartbeatCapacity(snapshot ResourceSnapshot, typeURL string, sub Subscription) int {
	names, indexed := ttlNames(snapshot, typeURL)
	if !indexed {
		return 0
	}
	if sub.IsWildcard() {
		return len(names)
	}
	return min(len(names), len(sub.SubscribedResources()))
}

// forEachHeartbeatResource calls fn for each resource that a heartbeat for sub can
// contain. These are the resources that have a TTL, and that sub tracks: all resources
// for a wildcard subscription, and the subscribed names otherwise. It calls fn at most
// one time for a name. It uses the TTL index of the snapshot if there is one.
func forEachHeartbeatResource(snapshot ResourceSnapshot, typeURL string, resources map[string]types.ResourceWithTTL, sub Subscription, fn func(name string, res types.ResourceWithTTL)) {
	names, indexed := ttlNames(snapshot, typeURL)

	if sub.IsWildcard() {
		if indexed {
			for _, name := range names {
				if res, ok := resources[name]; ok && res.TTL != nil {
					fn(name, res)
				}
			}
			return
		}
		for name, res := range resources {
			if res.TTL != nil {
				fn(name, res)
			}
		}
		return
	}

	subscribed := sub.SubscribedResources()
	if indexed && len(names) < len(subscribed) {
		for _, name := range names {
			if _, ok := subscribed[name]; !ok {
				continue
			}
			if res, ok := resources[name]; ok && res.TTL != nil {
				fn(name, res)
			}
		}
		return
	}
	for name := range subscribed {
		if res, ok := resources[name]; ok && res.TTL != nil {
			fn(name, res)
		}
	}
}

// SetSnapshotCache updates a snapshot for a node.
func (cache *snapshotCache) SetSnapshot(ctx context.Context, node string, snapshot ResourceSnapshot) error {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	cache.log.Debugf("setting snapshot for node %s", node)
	// The previous snapshot of the node, if it is a *Snapshot.
	prev, _ := cache.snapshots[node].(*Snapshot)
	if next, ok := snapshot.(*Snapshot); ok {
		if cache.reuseUnchangedResources {
			next.keepMarshaled = true
		}
		// If WithChanges derived next from prev, build the VersionMap of next from the
		// VersionMap of prev. With the reuse option, any other snapshot can inherit the
		// versions of unchanged objects from prev.
		next.buildVersionMapFromParent(prev)
		if cache.reuseUnchangedResources {
			next.inheritVersions(prev)
		}
	}
	// update the existing entry
	cache.snapshots[node] = snapshot

	// trigger existing watches for which version changed
	if info, ok := cache.status[node]; ok {
		info.mu.Lock()
		defer info.mu.Unlock()

		// Respond to SOTW watches for the node.
		if err := cache.respondSOTWWatches(ctx, info, snapshot); err != nil {
			return err
		}

		// Respond to delta watches for the node.
		return cache.respondDeltaWatches(ctx, info, prev, snapshot)
	}

	return nil
}

func (cache *snapshotCache) respondSOTWWatches(ctx context.Context, info *statusInfo, snapshot ResourceSnapshot) error {
	// responder callback for SOTW watches
	respond := func(watch ResponseWatch, id int64) error {
		version := snapshot.GetVersion(watch.Request.GetTypeUrl())
		if version == watch.Request.GetVersionInfo() {
			// Snapshot did not change, no reply.
			return nil
		}

		cache.log.Debugf("consider open watch %d %s %v with new version %q", id, watch.Request.GetTypeUrl(), watch.Request.GetResourceNames(), version)
		resp, err := createResponse(snapshot, watch, cache.ads)
		if errors.As(err, &missingRequestResource{}) {
			return nil
		}
		if err != nil {
			return err
		}
		if resp != nil {
			cache.log.Debugf("respond open watch %d %s %v with new version %q", id, watch.Request.GetTypeUrl(), watch.Request.GetResourceNames(), version)
			err := cache.respond(ctx, watch, resp)
			if err != nil {
				return err
			}
			// discard the watch
			delete(info.watches, id)
		}
		// If we did not reply we just keep the watch
		return nil
	}

	// If ADS is enabled we need to order response watches so we guarantee
	// sending them in the correct order. Go's default implementation
	// of maps are randomized order when ranged over.
	if cache.ads {
		info.orderResponseWatches()
		for _, key := range info.orderedWatches {
			err := respond(info.watches[key.ID], key.ID)
			if err != nil {
				return err
			}
		}
	} else {
		for id, watch := range info.watches {
			err := respond(watch, id)
			if err != nil {
				return err
			}
		}
	}

	return nil
}

// respondDeltaWatches responds to the open delta watches of a node after SetSnapshot moved
// the node from prev to snapshot. prev is nil if the node had no *Snapshot.
//
// If the client is current with prev and the cache can diff prev against snapshot, the
// cache checks only the changed names of the diff. Otherwise the cache compares all
// resources, as createDeltaResponse does. Both methods give the same responses.
//
// A watch that stays open records the snapshot that it is current with. A watch that
// this function does not reach, because an earlier watch fails, keeps its old value, and
// the next call uses the full comparison for it.
//
// What stays O(n):
//   - The full comparison.
//   - The diff from prev to a snapshot that WithChanges did not make from prev. The cache
//     compares the VersionMaps of one type one time for all nodes that move between the two
//     snapshots.
//   - The first response after a subscription change. It still clones the known versions,
//     because the subscription has no returned snapshot yet.
func (cache *snapshotCache) respondDeltaWatches(ctx context.Context, info *statusInfo, prev *Snapshot, snapshot ResourceSnapshot) error {
	// We only calculate version hashes when using delta. We don't
	// want to do this when using SOTW so we can avoid unnecessary
	// computational cost if not using delta.
	if len(info.deltaWatches) == 0 {
		return nil
	}

	err := snapshot.ConstructVersionMap()
	if err != nil {
		return err
	}

	// Compute the deltaRef values one time for all watches.
	move := deltaMove{snapshot: snapshot, prev: prev, nextRef: snapshotRefOf(snapshot)}
	if move.nextRef != nil && prev != nil {
		move.prevRef = prev.existingRef()
	}

	replyWatch := func(watch DeltaResponseWatch, id int64) error {
		resp := cache.deltaResponseAfterSet(move, watch)
		// If we receive a nil response here, that means there has been no state change
		// so we don't want to respond or remove any existing resource watches
		if resp == nil {
			// The client is current with the new snapshot. The map holds copies of the
			// watch, so write it back. The key exists, so this does not add a key.
			watch.returnedSnapshot = move.nextRef
			info.deltaWatches[id] = watch
			return nil
		}

		err := cache.respondDelta(ctx, watch, resp)
		if err != nil {
			return err
		}
		delete(info.deltaWatches, id)
		return nil
	}

	// If ADS is enabled we need to order response delta watches so we guarantee
	// sending them in the correct order. Go's default implementation
	// of maps are randomized order when ranged over.
	if cache.ads {
		info.orderResponseDeltaWatches()
		for _, key := range info.orderedDeltaWatches {
			watch := info.deltaWatches[key.ID]
			err := replyWatch(watch, key.ID)
			if err != nil {
				return err
			}
		}
	} else {
		for id, watch := range info.deltaWatches {
			err := replyWatch(watch, id)
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// deltaMove describes how SetSnapshot moves a node from prev to snapshot.
type deltaMove struct {
	snapshot ResourceSnapshot
	// prev is the earlier snapshot of the node, or nil.
	prev *Snapshot
	// nextRef is the deltaRef value of snapshot, or nil if snapshot is not a *Snapshot.
	// prevRef is the deltaRef value that prev owns. It is nil if prev or nextRef is nil, or
	// if prev owns no deltaRef value.
	nextRef, prevRef any
}

// deltaResponseAfterSet returns the response for a watch of a node that SetSnapshot moved,
// or nil if the watch has nothing to receive. It checks only the changed names if the client
// is current with the earlier snapshot and the cache has a diff. Otherwise it compares all
// resources.
func (cache *snapshotCache) deltaResponseAfterSet(m deltaMove, watch DeltaResponseWatch) *RawDeltaResponse {
	if m.prevRef != nil && watch.returnedSnapshot == m.prevRef {
		// A prevRef that is not nil means that snapshot is a *Snapshot.
		next := m.snapshot.(*Snapshot)
		if resp, ok := responseFromDiff(next, m.nextRef, m.prev, m.prevRef, watch); ok {
			cache.deltaUpdatesFromDiff.Add(1)
			return resp
		}
	}
	return createDeltaResponse(m.snapshot, m.nextRef, watch, false)
}

// snapshotRefOf returns the deltaRef value of the snapshot, or nil if the snapshot is not
// a *Snapshot.
func snapshotRefOf(snapshot ResourceSnapshot) any {
	if s, ok := snapshot.(*Snapshot); ok && s != nil {
		return s.deltaRef()
	}
	return nil
}

// GetSnapshot gets the snapshot for a node, and returns an error if not found.
func (cache *snapshotCache) GetSnapshot(node string) (ResourceSnapshot, error) {
	cache.mu.RLock()
	defer cache.mu.RUnlock()

	snap, ok := cache.snapshots[node]
	if !ok {
		return nil, fmt.Errorf("no snapshot found for node %s", node)
	}
	return snap, nil
}

// ClearSnapshot clears snapshot and info for a node.
func (cache *snapshotCache) ClearSnapshot(node string) {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	delete(cache.snapshots, node)
	delete(cache.status, node)
}

// CreateWatch returns a watch for an xDS request.  A nil function may be
// returned if an error occurs.
func (cache *snapshotCache) CreateWatch(request *Request, sub Subscription, value chan Response) (func(), error) {
	nodeID := cache.hash.ID(request.GetNode())

	cache.mu.Lock()
	defer cache.mu.Unlock()

	info, ok := cache.status[nodeID]
	if !ok {
		info = newStatusInfo(request.GetNode())
		cache.status[nodeID] = info
	}

	// update last watch request time
	info.setLastWatchRequestTime(time.Now())

	createWatch := func(watch ResponseWatch) func() {
		watchID := cache.nextWatchID()
		cache.log.Debugf("open watch %d for %s %v from nodeID %q, version %q", watchID, request.GetTypeUrl(), sub.SubscribedResources(), nodeID, request.GetVersionInfo())
		info.mu.Lock()
		info.watches[watchID] = watch
		info.mu.Unlock()
		return cache.cancelWatch(nodeID, watchID)
	}

	watch := ResponseWatch{Request: request, Response: value, subscription: sub, fullStateResponses: ResourceRequiresFullStateInSotw(request.GetTypeUrl())}

	snapshot, exists := cache.snapshots[nodeID]
	if !exists {
		return createWatch(watch), nil
	}

	resp, err := createResponse(snapshot, watch, cache.ads)
	// Specific legacy case. We explicitly drop the request (and therefore do not reply or track the watch) while keeping the stream opened.
	// TODO(valerian-roche): this is likely unneeded now, to be cleaned
	if errors.As(err, &missingRequestResource{}) {
		cache.log.Warnf("ADS mode: not responding to request %s %v: %v", request.GetTypeUrl(), request.GetResourceNames(), err)
		return func() {}, nil
	}
	if err != nil {
		return func() {}, fmt.Errorf("failed to create response: %w", err)
	}
	if resp != nil {
		if err := cache.respond(context.Background(), watch, resp); err != nil {
			cache.log.Errorf("failed to send a response for %s%v to nodeID %q: %s", request.GetTypeUrl(),
				sub.SubscribedResources(), nodeID, err)
			return nil, fmt.Errorf("failed to send the response: %w", err)
		}
		return func() {}, nil
	}

	return createWatch(watch), nil
}

func (cache *snapshotCache) nextWatchID() int64 {
	return cache.watchCount.Add(1)
}

// cancellation function for cleaning stale watches.
func (cache *snapshotCache) cancelWatch(nodeID string, watchID int64) func() {
	return func() {
		// uses the cache mutex
		cache.mu.RLock()
		defer cache.mu.RUnlock()
		if info, ok := cache.status[nodeID]; ok {
			info.mu.Lock()
			delete(info.watches, watchID)
			info.mu.Unlock()
		}
	}
}

// difference returns the names present in resources but not in names.
func difference[T any](resources map[string]types.ResourceWithTTL, names map[string]T) []string {
	var diff []string
	for resourceName := range resources {
		if _, exists := names[resourceName]; !exists {
			diff = append(diff, resourceName)
		}
	}
	return diff
}

// createResponse evaluates the provided watch against the given snapshot to build the response to return.
// It may return a nil response to indicate the watch is up-to-date for the given snapshot.
// It is currently inefficient as not evaluating known resources intrisic versions, but only the snapshot one.
// Further work may be performed to optimize this.
func createResponse(snapshot ResourceSnapshot, watch ResponseWatch, ads bool) (*RawResponse, error) {
	typeURL := watch.Request.TypeUrl
	resources := snapshot.GetResourcesAndTTL(typeURL)

	// for ADS, the request names must match the snapshot names
	// if they do not, then the watch is never responded, and it is expected that envoy makes another request
	if !watch.subscription.IsWildcard() && ads {
		if missing := difference(resources, watch.subscription.SubscribedResources()); len(missing) > 0 {
			return nil, missingRequestResource{missing}
		}
	}

	// This implementation can seem more complex than needed, as it does not blindly rely on the request version.
	// This allows for a more generic implemenentation when considering wildcard + subscribed, or partial replies.

	reqVersion := watch.Request.VersionInfo
	version := snapshot.GetVersion(typeURL)

	subscribedResources := watch.subscription.SubscribedResources()
	knownResources := watch.subscription.ReturnedResources()

	// Only populated if version has not changed.
	var changedResources map[string]struct{} // Use a map to merge wildcard and subscription.
	var deletedResources []string

	if version == reqVersion {
		// Check if a resource was not previously returned (e.g. if the watch is newly wildcard).
		if watch.subscription.IsWildcard() {
			changedResources = make(map[string]struct{}, len(resources))
			for name := range resources {
				_, known := knownResources[name]
				if known {
					continue
				}
				changedResources[name] = struct{}{}
			}
		} else {
			changedResources = make(map[string]struct{}, len(subscribedResources))
		}

		for name := range subscribedResources {
			_, exist := resources[name]
			if !exist {
				continue
			}
			_, known := knownResources[name]
			if known {
				continue
			}
			changedResources[name] = struct{}{}
		}

		if len(changedResources) == 0 && !watch.sendFullStateResponses() {
			// If full state responses are needed we need to trigger if only deletions occurred,
			// otherwise we can just bail out.
			return nil, nil
		}

		for name := range knownResources {
			_, exist := resources[name]
			if !exist {
				deletedResources = append(deletedResources, name)
				continue
			}

			if watch.subscription.IsWildcard() {
				continue
			}
			_, watched := subscribedResources[name]
			if !watched {
				// Resource is no longer watched.
				deletedResources = append(deletedResources, name)
				continue
			}
		}

		if len(changedResources) == 0 && len(deletedResources) == 0 {
			// Nothing changed.
			return nil, nil
		}
	}

	// Now compute the response.
	var resourcesToReturn []*cachedResource
	var returnedResources map[string]string
	if version != reqVersion || watch.sendFullStateResponses() {
		// Return all resources, with no regard to known version.
		if watch.subscription.IsWildcard() {
			resourcesToReturn = make([]*cachedResource, 0, len(resources))
			returnedResources = make(map[string]string, len(resources))
			for name, resource := range resources {
				resourcesToReturn = append(resourcesToReturn, newCachedResourceWithTTL(name, resource, version))
				returnedResources[name] = version
			}
		} else {
			resourcesToReturn = make([]*cachedResource, 0, len(subscribedResources))
			returnedResources = make(map[string]string, len(subscribedResources))
		}
		for name := range subscribedResources {
			resource, ok := resources[name]
			if !ok {
				continue
			}
			resourcesToReturn = append(resourcesToReturn, newCachedResourceWithTTL(name, resource, version))
			returnedResources[name] = version
		}
	} else {
		// Same version and not full state, only return newly subscribed resources.
		returnedResources = maps.Clone(knownResources)
		for name := range changedResources {
			resource, ok := resources[name]
			if !ok {
				// Should never occur.
				continue
			}
			resourcesToReturn = append(resourcesToReturn, newCachedResourceWithTTL(name, resource, version))
			returnedResources[name] = version
		}
		for _, name := range deletedResources {
			// Cleanup resources no longer subscribed to make sure we resend them if re-subscribed later.
			delete(returnedResources, name)
		}
	}

	return &RawResponse{
		Request:           watch.Request,
		Version:           version,
		resources:         resourcesToReturn,
		returnedResources: returnedResources,
	}, nil
}

func (cache *snapshotCache) respond(ctx context.Context, watch ResponseWatch, response *RawResponse) error {
	request := watch.Request
	cache.log.Debugf("respond %s (requested %v) version %q with version %q and resources %v", request.GetTypeUrl(), request.GetResourceNames(), request.GetVersionInfo(), response.Version, slices.Collect(maps.Keys(response.GetReturnedResources())))
	response.Ctx = ctx

	select {
	case watch.Response <- response:
		return nil
	case <-ctx.Done():
		return context.Canceled
	}
}

// CreateDeltaWatch returns a watch for a delta xDS request which implements the Simple SnapshotCache.
func (cache *snapshotCache) CreateDeltaWatch(request *DeltaRequest, sub Subscription, value chan DeltaResponse) (func(), error) {
	nodeID := cache.hash.ID(request.GetNode())
	t := request.GetTypeUrl()

	cache.mu.Lock()
	defer cache.mu.Unlock()

	info, ok := cache.status[nodeID]
	if !ok {
		info = newStatusInfo(request.GetNode())
		cache.status[nodeID] = info
	}

	// update last watch request time
	info.setLastDeltaWatchRequestTime(time.Now())

	watch := DeltaResponseWatch{Request: request, Response: value, subscription: sub}

	// find the current cache snapshot for the provided node
	snapshot, exists := cache.snapshots[nodeID]
	if exists {
		resp, ref, err := cache.deltaResponseForNewWatch(snapshot, watch)
		if err != nil {
			return func() {}, err
		}
		if resp != nil {
			err := cache.respondDelta(context.Background(), watch, resp)
			if err != nil {
				cache.log.Errorf("failed to respond with delta response: %s", err)
				return func() {}, fmt.Errorf("responding: %w", err)
			}
			return func() {}, nil
		}

		// The cache did not reply. The client is current with the snapshot, so the watch
		// records it and the code continues to watch tracking.
		watch.returnedSnapshot = ref
	}

	// There are two different cases that leads to a delayed watch trigger:
	// - no snapshot exists for the requested nodeID
	// - we attempted to issue a response, but the caller is already up to date
	watchID := cache.nextDeltaWatchID()
	if exists {
		cache.log.Infof("open delta watch ID:%d for %s Resources:%v from nodeID: %q,  version %q", watchID, t, sub.SubscribedResources(), nodeID, snapshot.GetVersion(t))
	} else {
		cache.log.Infof("open delta watch ID:%d for %s Resources:%v from nodeID: %q", watchID, t, sub.SubscribedResources(), nodeID)
	}

	info.setDeltaResponseWatch(watchID, watch)
	return cache.cancelDeltaWatch(nodeID, watchID), nil
}

// deltaResponseForNewWatch returns the response for a new delta watch on a node that has
// the snapshot, or nil if the client has nothing to receive. It also returns the
// deltaRef value of the snapshot, or nil if the snapshot is not a *Snapshot.
//
// If a request that acknowledges a response qualifies, the cache checks it with a diff
// instead of a full comparison. Each qualifying request adds 1 to deltaACKsFromDiff. A
// request qualifies if all of these are true:
//   - The subscription is a DeltaSubscription with a returned snapshot of the cache.
//   - The request has a response nonce and does not subscribe or unsubscribe names.
//   - The snapshot is a *Snapshot.
//   - The client is current with the snapshot, or with an earlier snapshot that is still
//     in memory and that changedNames can diff against the snapshot.
//
// A NACK follows the same rules, because the cache does not read the error detail. Any
// other request uses createDeltaResponse. The caller must hold the lock of the cache
// exclusively.
func (cache *snapshotCache) deltaResponseForNewWatch(snapshot ResourceSnapshot, watch DeltaResponseWatch) (*RawDeltaResponse, any, error) {
	ref := snapshotRefOf(snapshot)
	if resp, fromDiff, err := cache.deltaResponseForACK(snapshot, ref, watch); err != nil || fromDiff {
		return resp, ref, err
	}
	if err := snapshot.ConstructVersionMap(); err != nil {
		return nil, nil, fmt.Errorf("computing version map: %w", err)
	}
	replyIfEmpty := watch.subscription.IsWildcard() && watch.Request.ResponseNonce == ""
	return createDeltaResponse(snapshot, ref, watch, replyIfEmpty), ref, nil
}

// deltaResponseForACK checks an ACK for deltaResponseForNewWatch with a diff. If the client
// is current with cur, the diff is empty and it returns a nil response. Otherwise it diffs
// the snapshot of the client against cur. If fromDiff is false, the request does not
// qualify and the caller must use createDeltaResponse. ref must be the deltaRef value of
// cur.
func (cache *snapshotCache) deltaResponseForACK(cur ResourceSnapshot, ref any, watch DeltaResponseWatch) (resp *RawDeltaResponse, fromDiff bool, err error) {
	req := watch.Request
	ds, ok := watch.subscription.(DeltaSubscription)
	if !ok || ref == nil || req.GetResponseNonce() == "" ||
		len(req.GetResourceNamesSubscribe()) > 0 || len(req.GetResourceNamesUnsubscribe()) > 0 {
		return nil, false, nil
	}
	r, ok := asSnapshotRef(ds.ReturnedSnapshot())
	if !ok {
		return nil, false, nil
	}
	if any(r) == ref {
		// The client is current with cur. The response that recorded ref built the
		// VersionMap of cur.
		cache.deltaACKsFromDiff.Add(1)
		return nil, true, nil
	}

	// The subscription value identifies an earlier snapshot if that snapshot is still in
	// memory and its deltaRef value equals the subscription value. Pass the deltaRef value
	// of cur to changedNames. Do not pass the subscription value. cur can be a struct copy
	// that shares the delta state of the earlier snapshot.
	next, ok := cur.(*Snapshot)
	prev := r.p.Value()
	if !ok || prev == nil || prev.existingRef() != any(r) {
		return nil, false, nil
	}
	if err := next.ConstructVersionMap(); err != nil {
		return nil, false, fmt.Errorf("computing version map: %w", err)
	}
	resp, ok = responseFromDiff(next, ref, prev, any(r), watch)
	if !ok {
		return nil, false, nil
	}
	cache.deltaACKsFromDiff.Add(1)
	return resp, true, nil
}

// responseFromDiff returns the response for a client that is current with prev, from the
// changed names between prev and next. It returns false if the cache has no diff. Then the
// caller must compare all resources. The response is nil if the client has nothing to
// receive. nextRef and prevRef must be the deltaRef values of next and prev.
func responseFromDiff(next *Snapshot, nextRef any, prev *Snapshot, prevRef any, watch DeltaResponseWatch) (*RawDeltaResponse, bool) {
	names, ok := next.changedNames(nextRef, prev, prevRef, watch.Request.TypeUrl)
	if !ok {
		return nil, false
	}
	return createDeltaResponseForNames(next, nextRef, watch, names), true
}

// deltaScan is the result of comparing the returned resources of a client with a snapshot.
type deltaScan struct {
	// resources are the resources to send.
	resources []*cachedResource
	// updated holds the version of each resource in resources, by name. It is nil if
	// resources is empty.
	updated map[string]string
	// removed holds the names that the client must drop.
	removed []string
}

// empty reports whether the scan found nothing to send.
func (d deltaScan) empty() bool {
	return len(d.resources) == 0 && len(d.removed) == 0
}

// deltaScanner holds the inputs of the per-name rules of a delta scan. Its methods do not
// write to these maps.
type deltaScanner struct {
	// snapshot is the snapshot as a *Snapshot, or nil. It provides marshaled resources.
	snapshot   *Snapshot
	typeURL    string
	version    string
	resources  map[string]types.ResourceWithTTL
	versionMap map[string]string
	subscribed map[string]struct{}
	known      map[string]string
	wildcard   bool
}

func newDeltaScanner(snapshot ResourceSnapshot, typeURL string, sub Subscription) deltaScanner {
	s, _ := snapshot.(*Snapshot)
	return deltaScanner{
		snapshot:   s,
		typeURL:    typeURL,
		version:    snapshot.GetVersion(typeURL),
		resources:  snapshot.GetResourcesAndTTL(typeURL),
		versionMap: snapshot.GetVersionMap(typeURL),
		subscribed: sub.SubscribedResources(),
		known:      sub.ReturnedResources(),
		wildcard:   sub.IsWildcard(),
	}
}

// watches reports whether the subscription watches name: it is wildcard, or it names the
// resource. A prefix does not match.
func (d *deltaScanner) watches(name string) bool {
	if d.wildcard {
		return true
	}
	_, subscribed := d.subscribed[name]
	return subscribed
}

// addIfChanged adds a resource that the client did not receive or that has a new version.
// A name that is in scan.updated is already in the response.
func (d *deltaScanner) addIfChanged(scan *deltaScan, name string, res types.ResourceWithTTL) {
	resVersion, inVersionMap := d.versionMap[name] // Version in snapshot
	if knownVersion, ok := d.known[name]; ok && knownVersion == resVersion {
		return
	}
	if _, added := scan.updated[name]; added {
		return
	}
	var cached *cachedResource
	if inVersionMap {
		// The version on the wire is the version in the version map.
		var marshaled []byte
		if d.snapshot != nil {
			marshaled = d.snapshot.getMarshaledResource(d.typeURL, name)
		}
		cached = newMarshaledCachedResourceWithTTL(name, res, d.version, marshaled, resVersion)
	} else {
		// The version map has no entry for the resource, for example because the caller
		// replaced an entry of Resources after the cache built the map. The resource
		// computes its own version.
		cached = newCachedResourceWithTTL(name, res, d.version)
	}
	if scan.updated == nil {
		scan.updated = make(map[string]string)
	}
	scan.resources = append(scan.resources, cached)
	scan.updated[name] = resVersion
}

// removeIfDropped adds name to the removed names if the client knows it and the client must
// drop it: the snapshot does not have it, or the client no longer watches it.
func (d *deltaScanner) removeIfDropped(scan *deltaScan, name string) {
	if _, known := d.known[name]; !known {
		return
	}
	if _, exist := d.resources[name]; !exist {
		scan.removed = append(scan.removed, name)
		return
	}
	if !d.watches(name) {
		// Resource is no longer watched.
		scan.removed = append(scan.removed, name)
	}
}

// scanDelta compares the returned resources of the subscription with the resources of the
// snapshot. It does not write to a map of the subscription. It allocates only when it
// finds a resource to send or a name to remove.
func scanDelta(snapshot ResourceSnapshot, typeURL string, sub Subscription) deltaScan {
	d := newDeltaScanner(snapshot, typeURL, sub)
	var scan deltaScan

	if d.wildcard {
		for name, res := range d.resources {
			d.addIfChanged(&scan, name, res)
		}
	}

	for name := range d.subscribed {
		res, exist := d.resources[name]
		if !exist {
			continue
		}
		d.addIfChanged(&scan, name, res)
	}

	// The loop reads only known. A name that is only in updated is in resources and is
	// watched, so it is never removed.
	for name := range d.known {
		d.removeIfDropped(&scan, name)
	}
	return scan
}

// scanDeltaNames applies the rules of scanDelta to names only. The caller must know that
// the client has nothing to receive for any other name. Then the result is the same as the
// result of scanDelta.
func scanDeltaNames(snapshot ResourceSnapshot, typeURL string, sub Subscription, names []string) deltaScan {
	d := newDeltaScanner(snapshot, typeURL, sub)
	var scan deltaScan

	for _, name := range names {
		if res, exist := d.resources[name]; exist && d.watches(name) {
			d.addIfChanged(&scan, name, res)
		}
		d.removeIfDropped(&scan, name)
	}
	return scan
}

// attachReturnedResources sets how r provides the returned resources of the
// client after the response. If sub tracks a returned snapshot, the server
// applies the changes to the map of sub, so r keeps that map and builds the full
// map on demand. Otherwise, the server can replace its map with the map of r, so
// r holds a map of its own.
func (r *RawDeltaResponse) attachReturnedResources(sub Subscription) {
	known := sub.ReturnedResources()
	if ds, ok := sub.(DeltaSubscription); ok {
		if _, ok := asSnapshotRef(ds.ReturnedSnapshot()); ok {
			r.baseReturned = known
			if r.baseReturned == nil {
				r.baseReturned = map[string]string{}
			}
			return
		}
	}
	r.returnedResources = applyReturnedChanges(known, r.removedResources, r.updated)
}

// createDeltaResponse compares the returned resources of the client with the resources of
// the snapshot. It returns nil if the client is up to date, unless replyIfEmpty is true.
// ref must be snapshotRefOf(snapshot).
//
// It does not write to the maps of the subscription. It allocates only if it has a response
// to return.
func createDeltaResponse(snapshot ResourceSnapshot, ref any, watch DeltaResponseWatch, replyIfEmpty bool) *RawDeltaResponse {
	scan := scanDelta(snapshot, watch.Request.TypeUrl, watch.subscription)
	if scan.empty() && !replyIfEmpty {
		// Nothing changed.
		return nil
	}
	return buildDeltaResponse(snapshot, ref, watch, scan)
}

// createDeltaResponseForNames is createDeltaResponse for a client that is current except
// for names. For each name:
//   - If the snapshot has the name and the watch is wildcard or subscribes to it, the name
//     goes into the updated resources when its version differs from the known version.
//   - If the client knows the name and the snapshot does not have it, or the watch no
//     longer subscribes to it, the name goes into the removed names.
//
// It returns nil if both are empty. The caller must know that the client has nothing to
// receive for any other name. ref must be snapshotRefOf(snapshot). The same rule about
// the maps of the subscription as for createDeltaResponse applies.
func createDeltaResponseForNames(snapshot *Snapshot, ref any, watch DeltaResponseWatch, names []string) *RawDeltaResponse {
	scan := scanDeltaNames(snapshot, watch.Request.TypeUrl, watch.subscription, names)
	if scan.empty() {
		return nil
	}
	return buildDeltaResponse(snapshot, ref, watch, scan)
}

// buildDeltaResponse returns the response for scan. ref is the returned snapshot value of
// the response.
func buildDeltaResponse(snapshot ResourceSnapshot, ref any, watch DeltaResponseWatch, scan deltaScan) *RawDeltaResponse {
	typeURL := watch.Request.TypeUrl
	resp := &RawDeltaResponse{
		DeltaRequest:      watch.Request,
		SystemVersionInfo: snapshot.GetVersion(typeURL),
		resources:         scan.resources,
		removedResources:  scan.removed,
		hasChangeSet:      true,
		updated:           scan.updated,
		returnedSnapshot:  ref,
	}
	resp.attachReturnedResources(watch.subscription)
	return resp
}

// Respond to a delta watch with the provided snapshot value. If the response is nil, there has been no state change.
func (cache *snapshotCache) respondDelta(ctx context.Context, watch DeltaResponseWatch, resp *RawDeltaResponse) error {
	cache.log.Debugf("node: %s, sending delta response for typeURL %s with resources: %v removed resources: %v with wildcard: %t",
		watch.Request.GetNode().GetId(), watch.Request.GetTypeUrl(), getCachedResourceNames(resp.resources), resp.removedResources, watch.subscription.IsWildcard())
	resp.Ctx = ctx
	select {
	case watch.Response <- resp:
		return nil
	case <-ctx.Done():
		return context.Canceled
	}
}

func (cache *snapshotCache) nextDeltaWatchID() int64 {
	return cache.deltaWatchCount.Add(1)
}

// cancellation function for cleaning stale delta watches.
func (cache *snapshotCache) cancelDeltaWatch(nodeID string, watchID int64) func() {
	return func() {
		cache.mu.RLock()
		defer cache.mu.RUnlock()
		if info, ok := cache.status[nodeID]; ok {
			info.mu.Lock()
			delete(info.deltaWatches, watchID)
			info.mu.Unlock()
		}
	}
}

// Fetch implements the cache fetch function.
// Fetch is called on multiple streams, so responding to individual names with the same version works.
func (cache *snapshotCache) Fetch(ctx context.Context, request *Request) (Response, error) {
	nodeID := cache.hash.ID(request.GetNode())

	cache.mu.RLock()
	defer cache.mu.RUnlock()

	snapshot, exists := cache.snapshots[nodeID]
	if !exists {
		return nil, fmt.Errorf("missing snapshot for %q", nodeID)
	}

	// Respond only if the request version is distinct from the current snapshot state.
	// It might be beneficial to hold the request since Envoy will re-attempt the refresh.
	version := snapshot.GetVersion(request.GetTypeUrl())
	if request.GetVersionInfo() == version {
		cache.log.Warnf("skip fetch: version up to date")
		return nil, &types.SkipFetchError{}
	}

	resources := snapshot.GetResourcesAndTTL(request.GetTypeUrl())
	var resourcesToReturn []*cachedResource
	if len(request.ResourceNames) == 0 {
		resourcesToReturn = make([]*cachedResource, 0, len(resources))
		for name, res := range resources {
			resourcesToReturn = append(resourcesToReturn, newCachedResourceWithTTL(name, res, version))
		}
	} else {
		for _, name := range request.ResourceNames {
			res, ok := resources[name]
			if !ok {
				continue
			}
			resourcesToReturn = append(resourcesToReturn, newCachedResourceWithTTL(name, res, version))
		}
	}

	return &RawResponse{
		Request:   request,
		Version:   version,
		resources: resourcesToReturn,
		Ctx:       ctx,
	}, nil
}

// GetStatusInfo retrieves the status info for the node.
func (cache *snapshotCache) GetStatusInfo(node string) StatusInfo {
	cache.mu.RLock()
	defer cache.mu.RUnlock()

	info, exists := cache.status[node]
	if !exists {
		cache.log.Warnf("node does not exist")
		return nil
	}

	return info
}

// GetStatusKeys retrieves all node IDs in the status map.
func (cache *snapshotCache) GetStatusKeys() []string {
	cache.mu.RLock()
	defer cache.mu.RUnlock()

	out := make([]string, 0, len(cache.status))
	for id := range cache.status {
		out = append(out, id)
	}

	return out
}
