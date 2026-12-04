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
	// versions. The map must have an entry for each resource. Otherwise, the delta
	// response sends the resource with an empty version.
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
// after the client acknowledges the previous response.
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
// The delta server knows the version of each TTL resource that the client holds, because
// the client answers each response in order. A heartbeat carries that version. The cache
// sends no heartbeat for a resource while the client has not answered an update of it.
// If Envoy rejects an update, it keeps the version that it had. The cache sends
// heartbeats for that version, with the TTL of the current resource. It does not send the
// rejected content again until the content changes. The exception is a resource with a
// TTL that Envoy had no version of, in a rejected update with more than one resource. The
// cache sends these resources again in smaller responses to find the resource that Envoy
// rejects. It stops a resource that Envoy rejects alone. If Envoy had no version, the
// cache sends no heartbeat for the resource.
//
// If Envoy rejects a heartbeat, a resource of the heartbeat expired. The cache sends
// again the resources whose current content the client accepted before, with their
// bodies. For the other resources, it sends heartbeats in smaller groups to find the
// resource that Envoy rejects. It sends that resource again with its body, alone. If Envoy
// rejects it, the cache stops the heartbeats for that resource only. Envoy then removes
// that resource when its TTL expires.
//
// Do not set TTLs on VirtualHost resources. The cache sends no heartbeats for them, so
// Envoy removes them when the TTL expires.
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
// heartbeat, it deletes the watch. The client acks the heartbeat, and the server then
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
			// Envoy is written not to treat VirtualHost resources as heartbeats. The
			// cache sends none, so a rejected heartbeat cannot cause a resend.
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
// version map has it.
func ttlNames(snapshot ResourceSnapshot, typeURL string) ([]string, bool) {
	s, ok := snapshot.(*Snapshot)
	if !ok || s.VersionMap == nil || s.ttlNames == nil {
		return nil, false
	}
	return s.ttlNames[typeURL], true
}

// hasHeartbeatResources reports whether the snapshot can have a resource of the type
// typeURL with a TTL. If the snapshot has a TTL index, it does not scan the resources.
// If the snapshot has no index, it returns true.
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
	if next, ok := snapshot.(*Snapshot); ok && cache.reuseUnchangedResources {
		next.keepMarshaled = true
		if prev, ok := cache.snapshots[node].(*Snapshot); ok {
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
		return cache.respondDeltaWatches(ctx, info, snapshot)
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

func (cache *snapshotCache) respondDeltaWatches(ctx context.Context, info *statusInfo, snapshot ResourceSnapshot) error {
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

	replyWatch := func(watch DeltaResponseWatch, id int64) error {
		resp := createDeltaResponse(snapshot, watch, false)
		// If we receive a nil response here, that means there has been no state change
		// so we don't want to respond or remove any existing resource watches
		if resp == nil {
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
			// Nothing's changed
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
		err := snapshot.ConstructVersionMap()
		if err != nil {
			return func() {}, fmt.Errorf("computing version map: %w", err)
		}

		resp := createDeltaResponse(snapshot, watch, sub.IsWildcard() && request.ResponseNonce == "")
		if resp != nil {
			err := cache.respondDelta(context.Background(), watch, resp)
			if err != nil {
				cache.log.Errorf("failed to respond with delta response: %s", err)
				return func() {}, fmt.Errorf("responding: %w", err)
			}
			return func() {}, nil
		}

		// We did not reply, fallthrough to watch tracking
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

func createDeltaResponse(snapshot ResourceSnapshot, watch DeltaResponseWatch, replyIfEmpty bool) *RawDeltaResponse {
	typeURL := watch.Request.TypeUrl

	version := snapshot.GetVersion(typeURL)
	resources := snapshot.GetResourcesAndTTL(typeURL)
	versionMap := snapshot.GetVersionMap(typeURL)
	subscribed := watch.subscription.SubscribedResources()
	s, _ := snapshot.(*Snapshot)

	var resourcesToReturn []*cachedResource
	var deletedResources []string
	returnedResources := maps.Clone(watch.subscription.ReturnedResources())

	if watch.subscription.IsWildcard() {
		resourcesToReturn = make([]*cachedResource, 0, len(resources)+len(subscribed))
	} else {
		resourcesToReturn = make([]*cachedResource, 0, len(subscribed))
	}

	// Check if a resource was not previously returned or has changed version.
	addIfChanged := func(name string, res types.ResourceWithTTL) {
		resVersion := versionMap[name] // Version in snapshot
		knownVersion, known := returnedResources[name]
		if known && knownVersion == resVersion {
			return
		}
		// The version on the wire is always the version in the version map.
		var marshaled []byte
		if s != nil {
			marshaled = s.getMarshaledResource(typeURL, name)
		}
		resourcesToReturn = append(resourcesToReturn, newMarshaledCachedResourceWithTTL(name, res, version, marshaled, resVersion))
		returnedResources[name] = resVersion
	}

	if watch.subscription.IsWildcard() {
		for name, res := range resources {
			addIfChanged(name, res)
		}
	}

	for name := range subscribed {
		res, exist := resources[name]
		if !exist {
			continue
		}
		addIfChanged(name, res)
	}

	for name := range returnedResources {
		_, exist := resources[name]
		if !exist {
			deletedResources = append(deletedResources, name)
			delete(returnedResources, name)
			continue
		}

		if watch.subscription.IsWildcard() {
			continue
		}
		if _, watched := subscribed[name]; !watched {
			// Resource is no longer watched.
			deletedResources = append(deletedResources, name)
			delete(returnedResources, name)
		}
	}

	if len(resourcesToReturn) == 0 && len(deletedResources) == 0 && !replyIfEmpty {
		// Nothing's changed
		return nil
	}

	return &RawDeltaResponse{
		DeltaRequest:      watch.Request,
		SystemVersionInfo: version,
		resources:         resourcesToReturn,
		removedResources:  deletedResources,
		returnedResources: returnedResources,
	}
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
