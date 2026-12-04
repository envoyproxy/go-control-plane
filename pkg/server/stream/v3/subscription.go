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
		returned := s.returnedResources
		for resource := range s.returnedResources {
			if _, ok := subscribedResources[resource]; ok {
				continue
			}
			if matchesAnyPrefix(subscribedPrefixes, resource) {
				continue
			}
			if len(removed) == 0 {
				returned = maps.Clone(returned)
			}
			delete(returned, resource)
			removed = append(removed, resource)
		}
		if len(removed) > 0 {
			s.returnedResources = returned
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

	// Both loops change a copy of the returned resources, because an earlier copy of the
	// subscription can hold the current map. The copy is made at the first change.
	returned := s.returnedResources
	cloned := false

	// Handle subscriptions first
	for _, resource := range subscribed {
		if resource == explicitWildcard {
			s.wildcard = true
			if resendSubscribed {
				// Wildcard "*" in resource_names_subscribe covers every resource, so all returned resources
				// must be returned again.
				for name, version := range returned {
					if version == "" {
						continue
					}
					if !cloned {
						returned = cloneOrMake(returned)
						cloned = true
					}
					returned[name] = ""
				}
			}
			continue
		}
		if strings.HasSuffix(resource, globSuffix) {
			prefix := strings.TrimSuffix(resource, "*")
			s.subscribedPrefixes[prefix] = struct{}{}
			if resendSubscribed {
				// A prefix in resource_names_subscribe covers every resource matching it, so those
				// returned resources must be returned again.
				for name, version := range returned {
					if version == "" || !strings.HasPrefix(name, prefix) {
						continue
					}
					if !cloned {
						returned = cloneOrMake(returned)
						cloned = true
					}
					returned[name] = ""
				}
			}
			continue
		}
		s.subscribedResourceNames[resource] = struct{}{}
		if version, ok := returned[resource]; ok && version != "" && resendSubscribed {
			// The XDS protocol states that resources listed in resource_names_subscribe must be returned
			// even if the server believes the client already has their latest version, as the client
			// may have dropped them before re-subscribing. See
			// https://www.envoyproxy.io/docs/envoy/latest/api-docs/xds_protocol#subscribing-to-resources
			if !cloned {
				returned = cloneOrMake(returned)
				cloned = true
			}
			returned[resource] = ""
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
			if !cloned {
				returned = cloneOrMake(returned)
				cloned = true
			}
			returned[resource] = ""
		} else if _, ok := returned[resource]; ok {
			// Cleanup unsubscribed resources. This avoids returning a response
			// if the versions have not changed
			if !cloned {
				returned = cloneOrMake(returned)
				cloned = true
			}
			delete(returned, resource)
		}
		delete(s.subscribedResourceNames, resource)
	}
	if cloned {
		s.returnedResources = returned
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
func (s *Subscription) SetReturnedResources(resourceVersions map[string]string) {
	s.returnedResources = resourceVersions
}

// ResetReturnedVersions sets the returned version of each given name to "". The cache
// then sends the resources again with bodies, or reports them as removed. The method does
// not change the held versions.
//
// The method never changes a map that an earlier copy of the subscription holds. If no
// returned version changes, the method keeps the current map.
func (s *Subscription) ResetReturnedVersions(names iter.Seq[string]) {
	if names == nil {
		return
	}
	returned := s.returnedResources
	cloned := false
	for name := range names {
		if version, ok := returned[name]; ok && version == "" {
			continue
		}
		if !cloned {
			returned = cloneOrMake(returned)
			cloned = true
		}
		returned[name] = ""
	}
	if cloned {
		s.returnedResources = returned
	}
}

// cloneOrMake returns a copy of m. It returns an empty map if m is nil.
func cloneOrMake(m map[string]string) map[string]string {
	if m == nil {
		return make(map[string]string)
	}
	return maps.Clone(m)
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
