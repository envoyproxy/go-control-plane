package stream

import (
	"iter"
	"maps"
	"slices"
	"strings"
)

const (
	explicitWildcard = "*"
	globSuffix       = "/*"
)

// Subscription stores the server view of a given type subscription in a stream.
//
// A copy of a Subscription value shares the returned resources map with the
// original.
//
// A type that embeds Subscription also gets ReturnedSnapshot. Such a type can
// change the returned resources other than through the Subscription methods.
// For example, it can override ReturnedResources, or write to the map that
// ReturnedResources returns. If it does, it must override ReturnedSnapshot or
// call SetReturnedResources after the change.
type Subscription struct {
	// wildcard indicates if the subscription currently has a wildcard watch.
	wildcard bool

	// allowLegacyWildcard indicates that the stream never provided any resource
	// and is de facto wildcard.
	// As soon as a resource or an explicit subscription to wildcard is provided,
	// this flag will be set to false
	allowLegacyWildcard bool

	// subscribedResourceNames provides the resources explicitly requested by the client.
	// Prefix glob subscriptions (e.g. "collection/*") are stored separately in subscribedPrefixes.
	// This list might be non-empty even when set as wildcard.
	subscribedResourceNames map[string]struct{}

	// subscribedPrefixes stores the extracted prefixes from glob collection subscriptions
	// (e.g. subscribing to "collection/*" stores "collection/" here).
	subscribedPrefixes map[string]struct{}

	// returnedResources contains the resources acknowledged by the client and the acknowledged versions.
	returnedResources map[string]string

	// heldVersions contains, for each name, the version that the client holds if it
	// differs from the returned version. The value "" means that the client holds no
	// version that a heartbeat can refresh. The map is nil when there are no entries.
	heldVersions map[string]string

	// returnedSnapshot is an opaque value that identifies the snapshot that
	// returnedResources matches. It is nil if it is unknown.
	returnedSnapshot any

	// ownsReturnedResources is true only if this Subscription allocated
	// returnedResources. If it is true, the Subscription changes the map in
	// place. If it is false, the Subscription copies the map before its first
	// in-place change.
	ownsReturnedResources bool
}

// newSubscription initializes a subscription state.
func newSubscription(emptyRequest, allowLegacyWildcard bool, initialResourceVersions map[string]string) Subscription {
	// By default we set the subscription as a wildcard only if the request was empty
	// and in legacy mode. Later on, outside of this constructor, when we actually
	// process the request, if the request was non-empty, it may have an
	// explicit wildcard subscription, in which case
	// we will set the wildcard field on the subscription accordingly.
	wildcard := emptyRequest && allowLegacyWildcard

	state := Subscription{
		wildcard:                wildcard,
		allowLegacyWildcard:     allowLegacyWildcard,
		subscribedResourceNames: map[string]struct{}{},
		subscribedPrefixes:      map[string]struct{}{},
		returnedResources:       initialResourceVersions,
	}

	if initialResourceVersions == nil {
		state.returnedResources = make(map[string]string)
		state.ownsReturnedResources = true
	}

	return state
}

func NewSotwSubscription(subscribed []string, allowLegacyWildcard bool) Subscription {
	sub := newSubscription(len(subscribed) == 0, allowLegacyWildcard, nil)
	sub.SetResourceSubscription(subscribed)
	return sub
}

// SetResourceSubscription updates the subscribed resources (including the wildcard state)
// based on the full state of subscribed resources provided in the request
// Used in sotw subscriptions
// Behavior is based on
// https://www.envoyproxy.io/docs/envoy/latest/api-docs/xds_protocol#how-the-client-specifies-what-resources-to-return
func (s *Subscription) SetResourceSubscription(subscribed []string) {
	s.returnedSnapshot = nil

	if s.allowLegacyWildcard {
		if len(subscribed) == 0 {
			// We were wildcard based on legacy behavior and still don't request any resource
			// The watch remains wildcard
			return
		}

		// A resource was provided (might be an explicit wildcard)
		// Documentation states that we should no longer allow to fallback to the previous case
		// and no longer setting wildcard would no longer subscribe to anything
		s.allowLegacyWildcard = false
	}

	subscribedResources := make(map[string]struct{}, len(subscribed))
	subscribedPrefixes := make(map[string]struct{})
	explicitWildcardSet := false
	for _, resource := range subscribed {
		switch {
		case resource == explicitWildcard:
			explicitWildcardSet = true
		case strings.HasSuffix(resource, globSuffix):
			subscribedPrefixes[strings.TrimSuffix(resource, "*")] = struct{}{}
		default:
			subscribedResources[resource] = struct{}{}
		}
	}

	if !explicitWildcardSet {
		// Cleanup resources no longer subscribed to.
		// This ensures later subscriptions will trigger responses,
		// even if the version has not changed
		var removed []string
		for resource := range s.returnedResources {
			if _, ok := subscribedResources[resource]; ok {
				continue
			}
			if matchesAnyPrefix(subscribedPrefixes, resource) {
				continue
			}
			s.ownReturnedResources()
			delete(s.returnedResources, resource)
			removed = append(removed, resource)
		}
		if len(removed) > 0 {
			// A held version of an unsubscribed name must not survive a new subscription.
			s.ClearHeldVersions(slices.Values(removed))
		}
	}

	// Explicit subscription to wildcard as we are not in legacy wildcard behavior
	s.wildcard = explicitWildcardSet
	s.subscribedResourceNames = subscribedResources
	s.subscribedPrefixes = subscribedPrefixes
}

func NewDeltaSubscription(subscribed, unsubscribed []string, initialResourceVersions map[string]string, allowLegacyWildcard bool) Subscription {
	sub := newSubscription(len(subscribed) == 0, allowLegacyWildcard, initialResourceVersions)
	// Subscriptions in the first request of a stream do not force a resend. returnedResources is
	// seeded from the initial_resource_versions, so it reflects what the client holds right now.
	// Subscribed resources missing from initial_resource_versions or with an outdated version are
	// still sent to the client in the response.
	sub.updateResourceSubscriptions(subscribed, unsubscribed, false)
	return sub
}

// UpdateResourceSubscriptions updates the subscribed resources (including the wildcard state)
// based on newly subscribed or unsubscribed resources
// Used in delta subscriptions.
func (s *Subscription) UpdateResourceSubscriptions(subscribed, unsubscribed []string) {
	s.updateResourceSubscriptions(subscribed, unsubscribed, true)
}

func (s *Subscription) updateResourceSubscriptions(subscribed, unsubscribed []string, resendSubscribed bool) {
	if len(subscribed) > 0 || len(unsubscribed) > 0 {
		s.returnedSnapshot = nil
	}

	// Handles legacy wildcard behavior first to exit if we are still in this behavior
	if s.allowLegacyWildcard {
		// The protocol (as of v1.36.0) only references subscribed as triggering
		// exiting legacy wildcard behavior, so we currently not check unsubscribed
		if len(subscribed) == 0 {
			// We were wildcard based on legacy behavior and still don't request any resource
			// The watch remains wildcard
			return
		}

		// A resource was provided (might be an explicit wildcard)
		// Documentation states that we should no longer allow to fallback to the previous case
		// and no longer setting wildcard would no longer subscribe to anything
		// The watch does remain wildcard if not explicitly unsubscribed (from the example in
		// https://www.envoyproxy.io/docs/envoy/v1.29.0/api-docs/xds_protocol#how-the-client-specifies-what-resources-to-return)
		s.allowLegacyWildcard = false
	}

	// Handle subscriptions first
	for _, resource := range subscribed {
		if resource == explicitWildcard {
			s.wildcard = true
			if resendSubscribed && len(s.returnedResources) > 0 {
				// Wildcard "*" in resource_names_subscribe covers every resource, so all returned resources
				// must be returned again.
				for name, version := range s.returnedResources {
					if version != "" {
						s.resetReturned(name)
					}
				}
			}
			continue
		}
		if strings.HasSuffix(resource, globSuffix) {
			prefix := strings.TrimSuffix(resource, "*")
			s.subscribedPrefixes[prefix] = struct{}{}
			if resendSubscribed && len(s.returnedResources) > 0 {
				// A prefix in resource_names_subscribe covers every resource matching it, so those
				// returned resources must be returned again.
				for name, version := range s.returnedResources {
					if version != "" && strings.HasPrefix(name, prefix) {
						s.resetReturned(name)
					}
				}
			}
			continue
		}
		s.subscribedResourceNames[resource] = struct{}{}
		if version, ok := s.returnedResources[resource]; ok && version != "" && resendSubscribed {
			// The XDS protocol states that resources listed in resource_names_subscribe must be returned
			// even if the server believes the client already has their latest version, as the client
			// may have dropped them before re-subscribing. See
			// https://www.envoyproxy.io/docs/envoy/latest/api-docs/xds_protocol#subscribing-to-resources
			s.resetReturned(resource)
		}
	}

	// Then unsubscriptions.
	for _, resource := range unsubscribed {
		if resource == explicitWildcard {
			s.wildcard = false
			continue
		}
		if strings.HasSuffix(resource, globSuffix) {
			prefix := strings.TrimSuffix(resource, "*")
			delete(s.subscribedPrefixes, prefix)
			continue
		}
		if _, ok := s.subscribedResourceNames[resource]; ok && s.wildcard {
			// The XDS protocol states that:
			// * if a watch is currently wildcard
			// * a resource is explicitly unsubscribed by name
			// Then the control-plane must return in the response whether the resource is removed (if no longer present for this node)
			// or still existing. In the latter case the entire resource must be returned, same as if it had been created or updated
			// To achieve that, we mark the resource as having been returned with an empty version. While creating the response, the cache will either:
			// * detect the version change, and return the resource (as an update)
			// * detect the resource deletion, and set it as removed in the response
			s.resetReturned(resource)
		} else if _, ok := s.returnedResources[resource]; ok {
			// Cleanup unsubscribed resources. This avoids returning a response
			// if the versions have not changed
			s.ownReturnedResources()
			delete(s.returnedResources, resource)
		}
		delete(s.subscribedResourceNames, resource)
	}
	// A held version of an unsubscribed name must not survive a new subscription.
	s.ClearHeldVersions(slices.Values(unsubscribed))
}

// SubscribedResources returns the list of resources currently explicitly subscribed to.
// If the request is set to wildcard it may be empty.
func (s Subscription) SubscribedResources() map[string]struct{} {
	return s.subscribedResourceNames
}

// SubscribedPrefixes returns the set of prefix glob subscriptions, keyed by prefix
// (e.g. subscribing to "collection/*" yields the key "collection/").
func (s Subscription) SubscribedPrefixes() map[string]struct{} {
	return s.subscribedPrefixes
}

func matchesAnyPrefix(prefixes map[string]struct{}, name string) bool {
	for prefix := range prefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// IsWildcard returns whether or not the subscription currently has a wildcard watch.
func (s Subscription) IsWildcard() bool {
	return s.wildcard
}

// ReturnedResources returns the list of resources returned to the client
// and their version.
func (s Subscription) ReturnedResources() map[string]string {
	return s.returnedResources
}

// SetReturnedResources sets a list of resource versions currently known by the client
// The cache can use this state to compute resources added/updated/deleted.
//
// It sets the returned snapshot to nil. The subscription does not own the map,
// so it copies the map before its first in-place change.
func (s *Subscription) SetReturnedResources(resourceVersions map[string]string) {
	s.returnedResources = resourceVersions
	s.returnedSnapshot = nil
	s.ownsReturnedResources = false
}

// ReturnedSnapshot returns an opaque value that identifies the snapshot that
// ReturnedResources matches, or nil if it is unknown. ApplyReturnedResources
// sets it. SetReturnedResources and SetResourceSubscription set it to nil.
// UpdateResourceSubscriptions sets it to nil when it receives a name to
// subscribe or unsubscribe.
func (s Subscription) ReturnedSnapshot() any {
	return s.returnedSnapshot
}

// ApplyReturnedResources records a response that the client received. It sets
// the versions in updated, removes the names in removed, and sets the returned
// snapshot. If updated or removed is nil, it makes no change of that kind. A
// nil snapshot sets the returned snapshot to nil. The subscription does not
// keep updated or removed.
//
// ApplyReturnedResources changes the map in place. After this call, a map from
// ReturnedResources or from GetReturnedResources of an earlier response for
// this subscription is not valid. Copies of a Subscription value share the
// map, so only the copy that the server keeps is valid after the call.
func (s *Subscription) ApplyReturnedResources(updated map[string]string, removed []string, snapshot any) {
	s.ownReturnedResources()
	// This applies the same rule as applyReturnedChanges in the cache package, in the same order.
	for _, name := range removed {
		delete(s.returnedResources, name)
	}
	maps.Copy(s.returnedResources, updated)
	s.returnedSnapshot = snapshot
}

// ownReturnedResources copies the returned resources map if this Subscription did not
// allocate it. It is the only way that a method writes to the map, so no method changes
// a map that the caller handed in, or that SetReturnedResources set. Call it right before
// the first write that changes the map, so that a call that changes nothing copies
// nothing.
//
// The server cancels the watch of the cache before it calls a method that changes the
// returned versions other than a response, so the cache does not read the map during the
// write. A copy of the Subscription value that the caller made earlier shares the map
// after the first write, as the type documents.
func (s *Subscription) ownReturnedResources() {
	if s.ownsReturnedResources {
		return
	}
	owned := make(map[string]string, len(s.returnedResources))
	maps.Copy(owned, s.returnedResources)
	s.returnedResources = owned
	s.ownsReturnedResources = true
}

// resetReturned sets the returned version of name to "" and sets the returned snapshot
// to nil. If the returned version of name is already "", resetReturned changes nothing
// and copies nothing. The cache then compares the version of the name again. The next
// response has the name if the snapshot still has it, or reports the name as removed.
// A change other than a response must set a returned version to "" only through
// resetReturned, because the snapshot that the cache recorded for an earlier response
// does not describe the name any more.
func (s *Subscription) resetReturned(name string) {
	if version, ok := s.returnedResources[name]; ok && version == "" {
		return
	}
	s.ownReturnedResources()
	s.returnedResources[name] = ""
	s.returnedSnapshot = nil
}

// ResetReturnedVersions sets the returned version of each given name to "". The cache
// then sends the resources again with bodies, or reports them as removed. The method
// sets the returned snapshot to nil if it changes a version, because the cache then
// must compare all resources, not only the changes of a snapshot. The method does not
// change the held versions.
//
// The method never changes a map that the caller handed in, or that an earlier copy of
// the subscription holds before its first change. If no returned version changes, the
// method keeps the current map.
func (s *Subscription) ResetReturnedVersions(names iter.Seq[string]) {
	if names == nil {
		return
	}
	for name := range names {
		s.resetReturned(name)
	}
}

// RecordHeldVersions records the versions that the client holds. The argument maps each
// resource name to the version that the client holds. This version can differ from the
// returned version. The value "" means that the client holds no version that a heartbeat
// can refresh. An entry replaces any earlier entry for the same name.
//
// The method never changes a map that an earlier copy of the subscription holds. If the
// call adds or replaces no entry, the method keeps the current map. The method does not
// keep the argument map.
func (s *Subscription) RecordHeldVersions(held map[string]string) {
	changed := false
	for name, version := range held {
		if current, ok := s.heldVersions[name]; !ok || current != version {
			changed = true
			break
		}
	}
	if !changed {
		return
	}

	updated := make(map[string]string, len(s.heldVersions)+len(held))
	maps.Copy(updated, s.heldVersions)
	maps.Copy(updated, held)
	s.heldVersions = updated
}

// ClearHeldVersions deletes the held versions of the given names. A name without an
// entry has no effect. If there are no entries, or if names is nil, the method does not
// read the names.
//
// The method never changes a map that an earlier copy of the subscription holds. If the
// call deletes no entry, the method keeps the current map.
func (s *Subscription) ClearHeldVersions(names iter.Seq[string]) {
	if len(s.heldVersions) == 0 || names == nil {
		return
	}
	if updated, changed := clearNames(s.heldVersions, names); changed {
		s.heldVersions = nilIfEmpty(updated)
	}
}

// clearNames returns a copy of m without the given names. It returns m and false if none
// of the names is in m. The function does not capture the subscription, so callers keep
// their subscription on the stack.
func clearNames(m map[string]string, names iter.Seq[string]) (map[string]string, bool) {
	updated := m
	changed := false
	for name := range names {
		if _, ok := updated[name]; !ok {
			continue
		}
		if !changed {
			updated = maps.Clone(m)
			changed = true
		}
		delete(updated, name)
	}
	return updated, changed
}

// nilIfEmpty returns nil if the map is empty. Otherwise, it returns the map.
func nilIfEmpty(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	return m
}

// HeldVersions returns, for each name, the version that the client holds if it differs
// from the returned version. The value "" means that the client holds no version that a
// heartbeat can refresh. The map can be nil. The caller must not change the map.
func (s Subscription) HeldVersions() map[string]string {
	return s.heldVersions
}
