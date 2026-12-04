// Copyright 2020 Envoyproxy Authors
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
	"strconv"
	"strings"
	"sync"

	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/log"
)

type watch interface {
	// isDelta indicates whether the watch is a delta one.
	// It should not be used to take functional decisions, but is still currently used pending final changes.
	// It can be used to generate statistics.
	isDelta() bool
	// useResourceVersion indicates whether versions returned in the response are built using resource versions instead of cache update versions.
	useResourceVersion() bool
	// sendFullStateResponses requires that all resources matching the request, with no regards to which ones actually updated, must be provided in the response.
	// As a consequence, sending a response with no resources has a functional meaning of no matching resources available.
	sendFullStateResponses() bool

	getSubscription() Subscription
	// buildResponse computes the actual WatchResponse object to be sent on the watch.
	buildResponse(updatedResources []*cachedResource, removedResources []string, returnedVersions map[string]string, version string) WatchResponse
	// sendResponse sends the response for the watch.
	// It must be called at most once.
	sendResponse(resp WatchResponse)
}

type watches map[uint64]watch

// wildcardWatch is a wildcard watch. synced means its subscription holds exactly the cache's
// versions, so an update can only affect the modified resources.
type wildcardWatch struct {
	watch  watch
	synced bool
}

func newWatches() watches {
	return make(watches)
}

// LinearCache supports collections of opaque resources. This cache has a
// single collection indexed by resource names and manages resource versions
// internally. It implements the cache interface for a single type URL and
// should be combined with other caches via type URL muxing. It can be used to
// supply EDS entries, for example, uniformly across a fleet of proxies.
type LinearCache struct {
	// typeURL provides the type of resources managed by the cache.
	// This information is used to reject requests watching another type, as well as to make
	// decisions based on resource type (e.g. whether sotw must return full-state).
	typeURL string

	// resources contains all resources currently set in the cache and associated versions.
	resources map[string]*cachedResource

	// resourceWatches keeps track of watches currently opened specifically tracking a resource.
	// It does not contain wildcard watches.
	// It can contain resources not present in resources.
	resourceWatches map[string]watches
	// prefixWatches keeps track of watches for glob collection subscriptions (e.g. "collection/*").
	// Keyed by the prefix with the trailing glob stripped but the separator kept (e.g. "collection/").
	prefixWatches map[string]watches
	// wildcardWatches keeps track of all wildcard watches currently opened.
	wildcardWatches map[uint64]*wildcardWatch
	// currentWatchID is used to index new watches.
	currentWatchID uint64

	// version is the current version of the cache. It is incremented each time resources are updated.
	version uint64
	// changes remembers the resources modified by the latest versions. It lets a wildcard delta watch
	// find what changed since the version its client is current with, without comparing all resources.
	changes changeLog
	// versionPrefix is used to modify the version returned to clients, and can be used to uniquely identify
	// cache instances and avoid issues of version reuse.
	versionPrefix string

	watchCount int

	log log.Logger

	mu sync.RWMutex
}

var _ Cache = &LinearCache{}

// Options for modifying the behavior of the linear cache.
type LinearCacheOption func(*LinearCache)

// WithVersionPrefix sets a version prefix of the form "prefixN" in the version info.
// Version prefix can be used to distinguish replicated instances of the cache, in case
// a client re-connects to another instance.
func WithVersionPrefix(prefix string) LinearCacheOption {
	return func(cache *LinearCache) {
		cache.versionPrefix = prefix
	}
}

// WithInitialResources initializes the initial set of resources.
func WithInitialResources(resources map[string]types.Resource) LinearCacheOption {
	return func(cache *LinearCache) {
		for name, resource := range resources {
			cache.resources[name] = newCachedResource(name, resource, "")
		}
	}
}

// WithChangeLogLimit sets how many modified resource names the cache remembers, 65536 by default. A
// wildcard delta watch of a client which is current with a remembered version does not compare all
// resources. A client behind them, or an update modifying more resources than the limit, falls back
// to comparing all resources. A limit of 0 turns the log off.
func WithChangeLogLimit(limit int) LinearCacheOption {
	return func(cache *LinearCache) {
		cache.changes.limit = max(limit, 0)
	}
}

func WithLogger(log log.Logger) LinearCacheOption {
	return func(cache *LinearCache) {
		cache.log = log
	}
}

// NewLinearCache creates a new cache. See the comments on the struct definition.
func NewLinearCache(typeURL string, opts ...LinearCacheOption) *LinearCache {
	out := &LinearCache{
		typeURL:         typeURL,
		resources:       make(map[string]*cachedResource),
		resourceWatches: make(map[string]watches),
		prefixWatches:   make(map[string]watches),
		wildcardWatches: make(map[uint64]*wildcardWatch),
		version:         0,
		currentWatchID:  0,
		log:             log.NewDefaultLogger(),
		changes:         changeLog{limit: defaultChangeLogLimit},
	}
	for _, opt := range opts {
		opt(out)
	}
	for _, resource := range out.resources {
		resource.cacheVersion = out.getVersion()
	}
	return out
}

// isSubscribedTo checks whether resourceName is covered by the subscription,
// either as an exact match in SubscribedResources or via a SubscribedPrefixes entry.
// When there are no prefix subscriptions this is a single O(1) map lookup.
func isSubscribedTo(sub Subscription, resourceName string) bool {
	if _, ok := sub.SubscribedResources()[resourceName]; ok {
		return true
	}
	for prefix := range sub.SubscribedPrefixes() {
		if strings.HasPrefix(resourceName, prefix) {
			return true
		}
	}
	return false
}

// computeResourceChange compares the subscription known resources and the cache current state to compute the list of resources
// which have changed and should be notified to the user.
//
// The useResourceVersion argument defines what version type to use for resources:
//   - if set to false versions are based on when resources were updated in the cache.
//   - if set to true versions are a stable property of the resource, with no regard to when it was added to the cache.
func (cache *LinearCache) computeResourceChange(sub Subscription, useResourceVersion bool) (updated, removed []string, err error) {
	var changedResources []string
	var removedResources []string

	knownVersions := sub.ReturnedResources()

	if sub.IsWildcard() {
		for resourceName, resource := range cache.resources {
			knownVersion, ok := knownVersions[resourceName]
			if !ok {
				// This resource is not yet known by the client (new resource added in the cache or newly subscribed).
				changedResources = append(changedResources, resourceName)
			} else {
				resourceVersion, err := resource.getVersion(useResourceVersion)
				if err != nil {
					return nil, nil, fmt.Errorf("failed to compute version of %s: %w", resourceName, err)
				}
				if knownVersion != resourceVersion {
					// The client knows an outdated version.
					changedResources = append(changedResources, resourceName)
				}
			}
		}

		// Negative check to identify resources that have been removed in the cache.
		// Sotw does not support returning "deletions", but in the case of full state resources
		// a response must then be returned.
		for resourceName := range knownVersions {
			if _, ok := cache.resources[resourceName]; !ok {
				removedResources = append(removedResources, resourceName)
			}
		}
	} else {
		// Exact subscriptions.
		for resourceName := range sub.SubscribedResources() {
			res, exists := cache.resources[resourceName]
			if !exists {
				continue
			}
			knownVersion, known := knownVersions[resourceName]
			if !known {
				changedResources = append(changedResources, resourceName)
			} else {
				resourceVersion, err := res.getVersion(useResourceVersion)
				if err != nil {
					return nil, nil, fmt.Errorf("failed to compute version of %s: %w", resourceName, err)
				}
				if knownVersion != resourceVersion {
					changedResources = append(changedResources, resourceName)
				}
			}
		}

		// Prefix subscriptions: single pass over the cache, checking all prefixes per resource.
		subscribedPrefixes := sub.SubscribedPrefixes()
		if len(subscribedPrefixes) > 0 {
			exactSubs := sub.SubscribedResources()
			for cachedName, res := range cache.resources {
				if _, exactSub := exactSubs[cachedName]; exactSub {
					continue
				}
				for prefix := range subscribedPrefixes {
					if !strings.HasPrefix(cachedName, prefix) {
						continue
					}
					knownVersion, known := knownVersions[cachedName]
					if !known {
						changedResources = append(changedResources, cachedName)
					} else {
						resourceVersion, err := res.getVersion(useResourceVersion)
						if err != nil {
							return nil, nil, fmt.Errorf("failed to compute version of %s: %w", cachedName, err)
						}
						if knownVersion != resourceVersion {
							changedResources = append(changedResources, cachedName)
						}
					}
					break
				}
			}
		}

		// Consolidated removal: detect both cache deletion and unsubscription.
		// Cache deletion is checked first as it is O(1) and more common than
		// subscription changes; isSubscribedTo may iterate prefixes.
		for resourceName := range knownVersions {
			if _, inCache := cache.resources[resourceName]; !inCache {
				removedResources = append(removedResources, resourceName)
			} else if !isSubscribedTo(sub, resourceName) {
				removedResources = append(removedResources, resourceName)
			}
		}
	}

	return changedResources, removedResources, nil
}

func (cache *LinearCache) computeResponse(watch watch, replyEvenIfEmpty bool) (WatchResponse, error) {
	changedResources, removedResources, err := cache.computeResourceChange(watch.getSubscription(), watch.useResourceVersion())
	if err != nil {
		return nil, err
	}
	return cache.computeResponseFromChanges(watch, replyEvenIfEmpty, changedResources, removedResources)
}

// computeWildcardChangeFromModified is computeResourceChange for a synced wildcard subscription:
// only the given (unique) modified resources can differ, so only those are compared.
func (cache *LinearCache) computeWildcardChangeFromModified(sub Subscription, useResourceVersion bool, modified []string) (updated, removed []string, err error) {
	knownVersions := sub.ReturnedResources()
	for _, name := range modified {
		res, inCache := cache.resources[name]
		knownVersion, known := knownVersions[name]
		switch {
		case !inCache:
			if known {
				removed = append(removed, name)
			}
		case !known:
			updated = append(updated, name)
		default:
			resourceVersion, err := res.getVersion(useResourceVersion)
			if err != nil {
				return nil, nil, fmt.Errorf("failed to compute version of %s: %w", name, err)
			}
			if knownVersion != resourceVersion {
				updated = append(updated, name)
			}
		}
	}
	return updated, removed, nil
}

// uniqueNames returns names without duplicates.
func uniqueNames(names []string) []string {
	if len(names) < 2 {
		return names
	}
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		if _, dup := seen[name]; !dup {
			seen[name] = struct{}{}
			out = append(out, name)
		}
	}
	return out
}

// computeSyncedWildcardResponse is computeResponse for a synced wildcard watch.
func (cache *LinearCache) computeSyncedWildcardResponse(ww *wildcardWatch, modified []string) (WatchResponse, error) {
	changed, removed, err := cache.computeWildcardChangeFromModified(ww.watch.getSubscription(), ww.watch.useResourceVersion(), modified)
	if err != nil {
		return nil, err
	}
	response, err := cache.computeResponseFromChanges(ww.watch, false, changed, removed)
	if err == nil && response == nil && len(removed) > 0 {
		// No response is sent for a deletion in sotw (non full-state), so the subscription keeps
		// the deleted names: compare the whole cache until the next response.
		ww.synced = false
	}
	return response, err
}

func (cache *LinearCache) computeResponseFromChanges(watch watch, replyEvenIfEmpty bool, changedResources, removedResources []string) (WatchResponse, error) {
	sub := watch.getSubscription()

	if len(changedResources) == 0 && len(removedResources) == 0 && !replyEvenIfEmpty {
		// Nothing changed.
		return nil, nil
	}

	// In sotw the list of resources to actually return depends on:
	//  - whether the type requires full-state in each reply (lds and cds).
	//  - whether the request is wildcard.
	// resourcesToReturn will include all the resource names to reply based on the changes detected.
	var resourcesToReturn []string
	switch {
	// For lds and cds, answers will always include all existing subscribed resources, with no regard to which resource was changed or removed.
	// For other types, the response only includes updated resources (sotw cannot notify for deletion).
	case !watch.sendFullStateResponses():
		// TODO(valerian-roche): remove this leak of delta/sotw behavior here.
		if !watch.isDelta() && !replyEvenIfEmpty && len(changedResources) == 0 {
			// If the request is not the initial one, and the type does not require full updates,
			// do not return if nothing is to be set.
			// For full-state resources an empty response does have a semantic meaning.
			return nil, nil
		}
		// changedResources is already filtered based on the subscription.
		resourcesToReturn = changedResources

	case sub.IsWildcard():
		// Include all resources for the type.
		resourcesToReturn = make([]string, 0, len(cache.resources))
		for resourceName := range cache.resources {
			resourcesToReturn = append(resourcesToReturn, resourceName)
		}

	default:
		// Include all resources matching the subscription, with no concern on whether it has been updated or not.
		requestedResources := sub.SubscribedResources()
		// The linear cache could be very large (e.g. containing all potential CLAs)
		// Therefore drives on the subscription requested resources.
		resourcesToReturn = make([]string, 0, len(requestedResources))
		for resourceName := range requestedResources {
			if _, ok := cache.resources[resourceName]; ok {
				resourcesToReturn = append(resourcesToReturn, resourceName)
			}
		}
		subscribedPrefixes := sub.SubscribedPrefixes()
		if len(subscribedPrefixes) > 0 {
			for cachedName := range cache.resources {
				if _, exactSub := requestedResources[cachedName]; exactSub {
					continue
				}
				for prefix := range subscribedPrefixes {
					if strings.HasPrefix(cachedName, prefix) {
						resourcesToReturn = append(resourcesToReturn, cachedName)
						break
					}
				}
			}
		}
	}

	resources := make([]*cachedResource, 0, len(resourcesToReturn))
	updated := make(map[string]string, len(resourcesToReturn))
	for _, resourceName := range resourcesToReturn {
		cachedResource := cache.resources[resourceName]
		resources = append(resources, cachedResource)
		version, err := cachedResource.getVersion(watch.useResourceVersion())
		if err != nil {
			return nil, fmt.Errorf("failed to compute version of %s: %w", resourceName, err)
		}
		updated[resourceName] = version
	}

	if dw, ok := watch.(DeltaResponseWatch); ok && sub.IsWildcard() {
		return cache.buildWildcardDeltaResponse(dw, resources, removedResources, updated), nil
	}

	// returnedVersions includes all resources currently known to the subscription and their version.
	// Clone the current returned versions. The cache should not alter the subscription
	returnedVersions := maps.Clone(sub.ReturnedResources())
	maps.Copy(returnedVersions, updated)

	// Cleanup resources no longer existing in the cache or no longer subscribed.
	// In sotw we cannot return those if not full state,
	// but this ensures we detect unsubscription then resubscription.
	for _, resourceName := range removedResources {
		delete(returnedVersions, resourceName)
	}

	return watch.buildResponse(resources, removedResources, returnedVersions, cache.getVersion()), nil
}

// buildWildcardDeltaResponse returns a response that holds the changes it makes to the returned
// resources of the client, and the state of the cache which the returned resources then match. If the
// subscription already tracks such a state, the response does not copy its returned resources.
func (cache *LinearCache) buildWildcardDeltaResponse(watch DeltaResponseWatch, resources []*cachedResource, removed []string, updated map[string]string) WatchResponse {
	resp := &RawDeltaResponse{
		DeltaRequest:      watch.Request,
		SystemVersionInfo: cache.getVersion(),
		resources:         resources,
		removedResources:  removed,
		hasChangeSet:      true,
		updated:           updated,
		returnedSnapshot:  linearRef{cache: cache, version: cache.version},
		Ctx:               context.Background(),
	}
	known := watch.subscription.ReturnedResources()
	if ds, ok := watch.subscription.(DeltaSubscription); ok {
		if _, tracked := asLinearRef(ds.ReturnedSnapshot()); tracked {
			resp.baseReturned = known
			if resp.baseReturned == nil {
				resp.baseReturned = map[string]string{}
			}
			return resp
		}
	}
	resp.returnedResources = applyReturnedChanges(known, removed, updated)
	return resp
}

func (cache *LinearCache) notifyAll(modified []string) (err error) {
	cache.changes.record(cache.version, modified)
	defer func() {
		if err != nil {
			// Watches may have missed this update: compare the whole cache on the next one.
			for _, ww := range cache.wildcardWatches {
				ww.synced = false
			}
		}
	}()

	// Gather the list of watches impacted by the modified resources.
	triggeredWatches := newWatches()
	for _, name := range modified {
		maps.Copy(triggeredWatches, cache.resourceWatches[name])
		for prefix, pw := range cache.prefixWatches {
			if strings.HasPrefix(name, prefix) {
				maps.Copy(triggeredWatches, pw)
			}
		}
	}

	// non-wildcard and prefix watches
	for watchID, watch := range triggeredWatches {
		response, err := cache.computeResponse(watch, false)
		if err != nil {
			return err
		}

		if response != nil {
			watch.sendResponse(response)
			cache.removeWatch(watchID, watch.getSubscription())
		} else {
			cache.log.Infof("[Linear cache] Watch %d detected as triggered but no change was found", watchID)
		}
	}

	// A name can be listed twice by UpdateResources when it is both updated and deleted.
	var uniqueModified []string
	if len(cache.wildcardWatches) > 0 {
		uniqueModified = uniqueNames(modified)
	}
	for watchID, ww := range cache.wildcardWatches {
		watch := ww.watch
		var response WatchResponse
		var err error
		if ww.synced {
			response, err = cache.computeSyncedWildcardResponse(ww, uniqueModified)
		} else {
			response, err = cache.computeResponse(watch, false)
		}
		if err != nil {
			return err
		}

		if response != nil {
			watch.sendResponse(response)
			cache.removeWildcardWatch(watchID)
		} else {
			cache.log.Infof("[Linear cache] Wildcard watch %d detected as triggered but no change was found", watchID)
		}
	}

	return nil
}

// UpdateResource updates a resource in the collection.
func (cache *LinearCache) UpdateResource(name string, res types.Resource) error {
	if res == nil {
		return errors.New("nil resource")
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()

	cache.version++
	cache.resources[name] = newCachedResource(name, res, cache.getVersion())

	return cache.notifyAll([]string{name})
}

// DeleteResource removes a resource in the collection.
func (cache *LinearCache) DeleteResource(name string) error {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	cache.version++
	delete(cache.resources, name)

	return cache.notifyAll([]string{name})
}

// UpdateResources updates/deletes a list of resources in the cache.
// Calling UpdateResources instead of iterating on UpdateResource and DeleteResource
// is significantly more efficient when using delta or wildcard watches.
func (cache *LinearCache) UpdateResources(toUpdate map[string]types.Resource, toDelete []string) error {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	cache.version++
	version := cache.getVersion()
	modified := make([]string, 0, len(toUpdate)+len(toDelete))
	for name, resource := range toUpdate {
		cache.resources[name] = newCachedResource(name, resource, version)
		modified = append(modified, name)
	}
	for _, name := range toDelete {
		delete(cache.resources, name)
		modified = append(modified, name)
	}

	return cache.notifyAll(modified)
}

// SetResources replaces current resources with a new set of resources.
// Given the use of lazy serialization, if most resources are actually the same
// using UpdateResources instead will be much more efficient.
func (cache *LinearCache) SetResources(resources map[string]types.Resource) error {
	cache.mu.Lock()
	defer cache.mu.Unlock()

	cache.version++
	version := cache.getVersion()

	modified := make([]string, 0, len(resources))
	// Collect deleted resource names.
	for name := range cache.resources {
		if _, found := resources[name]; !found {
			delete(cache.resources, name)
			modified = append(modified, name)
		}
	}

	// We assume all resources passed to SetResources are changed.
	// Otherwise we would have to do proto.Equal on resources which is pretty expensive operation
	for name, resource := range resources {
		cache.resources[name] = newCachedResource(name, resource, version)
		modified = append(modified, name)
	}

	if err := cache.notifyAll(modified); err != nil {
		cache.log.Errorf("Failed to notify watches: %s", err.Error())
		return err
	}

	return nil
}

// GetResources returns current resources stored in the cache.
func (cache *LinearCache) GetResources() map[string]types.Resource {
	cache.mu.RLock()
	defer cache.mu.RUnlock()

	// create a copy of our internal storage to avoid data races
	// involving mutations of our backing map
	resources := make(map[string]types.Resource, len(cache.resources))
	for k, v := range cache.resources {
		resources[k] = v.resource
	}
	return resources
}

// The implementations of sotw and delta watches handling is nearly identical. The main distinctions are:
//   - handling of version in sotw when the request is the first of a subscription. Delta has a proper handling based on the request providing known versions.
//   - building the initial resource versions in delta if they've not been computed yet.
//   - computeSotwResponse and computeDeltaResponse has slightly different implementations due to sotw requirements to return full state for certain resources only.
func (cache *LinearCache) CreateWatch(request *Request, sub Subscription, value chan Response) (func(), error) {
	if request.GetTypeUrl() != cache.typeURL {
		return nil, fmt.Errorf("request type %s does not match cache type %s", request.GetTypeUrl(), cache.typeURL)
	}

	// If the request does not include a version the client considers it has no current state.
	// In this case we will always reply to allow proper initialization of dependencies in the client.
	replyEvenIfEmpty := request.GetVersionInfo() == ""
	if !strings.HasPrefix(request.GetVersionInfo(), cache.versionPrefix) {
		// If the version of the request does not match the cache prefix, we will send a response in all cases to match the legacy behavior.
		replyEvenIfEmpty = true
		cache.log.Debugf("[linear cache] received watch with version %s not matching the cache prefix %s. Will return all known resources", request.GetVersionInfo(), cache.versionPrefix)
	}

	// A major difference between delta and sotw is the ability to not resend everything when connecting to a new control-plane
	// In delta the request provides the version of the resources it does know, even if the request is wildcard or does request more resources
	// In sotw the request only provides the global version of the control-plane, and there is no way for the control-plane to know if resources have
	// been added since in the requested resources. In the context of generalized wildcard, even wildcard could be new, and taking the assumption
	// that wildcard implies that the client already knows all resources at the given version is no longer true.
	// We could optimize the reconnection case here if:
	//  - we take the assumption that clients will not start requesting wildcard while providing a version. We could then ignore requests providing the resources.
	//  - we use the version as some form of hash of resources known, and we can then consider it as a way to correctly verify whether all resources are unchanged.
	// For now it is not done as:
	//  - for the first case, while the protocol documentation does not explicitly mention the case, it does not mark it impossible and explicitly references unsubscribing from wildcard.
	//  - for the second one we could likely do it with little difficulty if need be, but if users rely on the current monotonic version it could impact their callbacks implementations.
	watch := ResponseWatch{
		Request:            request,
		Response:           value,
		subscription:       sub,
		fullStateResponses: ResourceRequiresFullStateInSotw(cache.typeURL),
	}

	cache.mu.Lock()
	defer cache.mu.Unlock()

	changed, removed, err := cache.computeResourceChange(sub, watch.useResourceVersion())
	if err != nil {
		return nil, fmt.Errorf("failed to compute the watch response: %w", err)
	}
	response, err := cache.computeResponseFromChanges(watch, replyEvenIfEmpty, changed, removed)
	if err != nil {
		return nil, fmt.Errorf("failed to compute the watch response: %w", err)
	}
	if response != nil {
		cache.log.Debugf("[linear cache] replying to the watch with resources %v (subscription values %v, known %v)", response.GetReturnedResources(), sub.SubscribedResources(), sub.ReturnedResources())
		watch.sendResponse(response)
		return func() {}, nil
	}

	return cache.trackWatch(watch, len(changed) == 0 && len(removed) == 0), nil
}

func (cache *LinearCache) CreateDeltaWatch(request *DeltaRequest, sub Subscription, value chan DeltaResponse) (func(), error) {
	if request.GetTypeUrl() != cache.typeURL {
		return nil, fmt.Errorf("request type %s does not match cache type %s", request.GetTypeUrl(), cache.typeURL)
	}

	watch := DeltaResponseWatch{Request: request, Response: value, subscription: sub}

	// On first request on a wildcard subscription, envoy does expect a response to come in to
	// conclude initialization.
	replyEvenIfEmpty := sub.IsWildcard() && request.GetResponseNonce() == ""

	cache.mu.Lock()
	defer cache.mu.Unlock()

	changed, removed, fromLog, err := cache.computeChangeSinceReturned(request, sub)
	if err == nil && !fromLog {
		changed, removed, err = cache.computeResourceChange(sub, watch.useResourceVersion())
	}
	if err != nil {
		return nil, fmt.Errorf("failed to compute the watch response: %w", err)
	}
	response, err := cache.computeResponseFromChanges(watch, replyEvenIfEmpty, changed, removed)
	if err != nil {
		return nil, fmt.Errorf("failed to compute the watch response: %w", err)
	}

	if response != nil {
		cache.log.Debugf("[linear cache] replying to the delta watch (subscription values %v, known %v)", sub.SubscribedResources(), sub.ReturnedResources())
		watch.sendResponse(response)
		return nil, nil
	}

	return cache.trackWatch(watch, len(changed) == 0 && len(removed) == 0), nil
}

// computeChangeSinceReturned is computeResourceChange for a wildcard delta request that follows a
// response of this cache. The subscription then holds the cache as of the version of that response,
// so only the resources modified since can differ. It returns false if it cannot tell, and the caller
// must compare all resources. Must be called under lock.
func (cache *LinearCache) computeChangeSinceReturned(request *DeltaRequest, sub Subscription) (updated, removed []string, ok bool, err error) {
	ds, tracks := sub.(DeltaSubscription)
	if !tracks || !sub.IsWildcard() || request.GetResponseNonce() == "" ||
		len(request.GetResourceNamesSubscribe()) > 0 || len(request.GetResourceNamesUnsubscribe()) > 0 {
		return nil, nil, false, nil
	}
	ref, ok := asLinearRef(ds.ReturnedSnapshot())
	if !ok || ref.cache != cache || ref.version > cache.version {
		return nil, nil, false, nil
	}
	modified, ok := cache.changes.since(ref.version)
	if !ok {
		return nil, nil, false, nil
	}
	updated, removed, err = cache.computeWildcardChangeFromModified(sub, true, uniqueNames(modified))
	return updated, removed, true, err
}

func (cache *LinearCache) nextWatchID() uint64 {
	cache.currentWatchID++
	if cache.currentWatchID == 0 {
		panic("watch id count overflow")
	}
	return cache.currentWatchID
}

// trackWatch registers a watch with nothing to send. synced tells whether a wildcard watch holds
// exactly the cache's versions.
//
// Must be called under lock.
func (cache *LinearCache) trackWatch(watch watch, synced bool) func() {
	cache.watchCount++

	watchID := cache.nextWatchID()
	sub := watch.getSubscription()

	if sub.IsWildcard() {
		cache.log.Infof("[linear cache] open watch %d (delta: %t) for %s all resources", watchID, watch.isDelta(), cache.typeURL)
		cache.log.Debugf("[linear cache] subscription details for watch %d: known versions %v, system version %q", watchID, sub.ReturnedResources(), cache.getVersion())
		cache.wildcardWatches[watchID] = &wildcardWatch{watch: watch, synced: synced}
		return func() {
			cache.mu.Lock()
			defer cache.mu.Unlock()
			cache.removeWildcardWatch(watchID)
		}
	}

	cache.log.Infof("[linear cache] open watch %d (delta: %t) for %s resources %v prefixes %v", watchID, watch.isDelta(), cache.typeURL, sub.SubscribedResources(), sub.SubscribedPrefixes())
	cache.log.Debugf("[linear cache] subscription details for watch %d: known versions %v, system version %q", watchID, sub.ReturnedResources(), cache.getVersion())
	for name := range sub.SubscribedResources() {
		watches, exists := cache.resourceWatches[name]
		if !exists {
			watches = newWatches()
			cache.resourceWatches[name] = watches
		}
		watches[watchID] = watch
	}
	for prefix := range sub.SubscribedPrefixes() {
		pw, exists := cache.prefixWatches[prefix]
		if !exists {
			pw = newWatches()
			cache.prefixWatches[prefix] = pw
		}
		pw[watchID] = watch
	}
	return func() {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		cache.removeWatch(watchID, sub)
	}
}

// Must be called under lock.
func (cache *LinearCache) removeWildcardWatch(watchID uint64) {
	cache.watchCount--
	delete(cache.wildcardWatches, watchID)
}

// Must be called under lock.
func (cache *LinearCache) removeWatch(watchID uint64, sub Subscription) {
	// Make sure we clean the watch for ALL resources it might be associated with,
	// as the channel will no longer be listened to
	for resource := range sub.SubscribedResources() {
		resourceWatches := cache.resourceWatches[resource]
		delete(resourceWatches, watchID)
		if len(resourceWatches) == 0 {
			delete(cache.resourceWatches, resource)
		}
	}
	for prefix := range sub.SubscribedPrefixes() {
		pw := cache.prefixWatches[prefix]
		delete(pw, watchID)
		if len(pw) == 0 {
			delete(cache.prefixWatches, prefix)
		}
	}
	cache.watchCount--
}

func (cache *LinearCache) getVersion() string {
	return cache.versionPrefix + strconv.FormatUint(cache.version, 10)
}

func (cache *LinearCache) Fetch(context.Context, *Request) (Response, error) {
	return nil, errors.New("fetch is not implemented by LinearCache")
}

// NumResources returns the number of resources currently in the cache.
// As GetResources is building a clone it is expensive to get metrics otherwise.
func (cache *LinearCache) NumResources() int {
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	return len(cache.resources)
}

// NumWatches returns the number of active watches for a resource name, including wildcard and prefix ones.
func (cache *LinearCache) NumWatches(name string) int {
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	count := len(cache.resourceWatches[name]) + len(cache.wildcardWatches)
	for prefix, pw := range cache.prefixWatches {
		if strings.HasPrefix(name, prefix) {
			count += len(pw)
		}
	}
	return count
}

// NumPrefixWatches returns the total number of active prefix watches.
func (cache *LinearCache) NumPrefixWatches() int {
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	count := 0
	for _, pw := range cache.prefixWatches {
		count += len(pw)
	}
	return count
}

// NumWildcardWatches returns the number of wildcard watches.
func (cache *LinearCache) NumWildcardWatches() int {
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	return len(cache.wildcardWatches)
}

// NumCacheWatches returns the number of active watches on the cache in general.
func (cache *LinearCache) NumCacheWatches() int {
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	return cache.watchCount
}
