package stream

import (
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/envoyproxy/go-control-plane/pkg/server/config"
)

func TestSotwSubscriptions(t *testing.T) {
	t.Run("legacy mode properly handled", func(t *testing.T) {
		sub := NewSotwSubscription([]string{}, true)
		assert.True(t, sub.IsWildcard())

		// Requests always set empty in legacy mode
		sub.SetResourceSubscription([]string{})
		assert.True(t, sub.IsWildcard())
		assert.Empty(t, sub.SubscribedResources())

		// Requests always set empty in legacy mode
		sub.SetResourceSubscription(nil)
		assert.True(t, sub.IsWildcard())
		assert.Empty(t, sub.SubscribedResources())

		// Set any resource, no longer wildcard
		sub.SetResourceSubscription([]string{"resource"})
		assert.False(t, sub.IsWildcard())
		assert.Equal(t, map[string]struct{}{"resource": {}}, sub.SubscribedResources())

		// No longer watch any resource, should not come back to wildcard as no longer in legacy mode
		// We end up with a watch to nothing
		sub.SetResourceSubscription(nil)
		assert.False(t, sub.IsWildcard())
		assert.Empty(t, sub.SubscribedResources())
	})

	t.Run("new wildcard mode from start", func(t *testing.T) {
		// A resource is provided so the subscription was created in wildcard
		sub := NewSotwSubscription([]string{"*"}, true)
		assert.True(t, sub.IsWildcard())
		assert.Empty(t, sub.SubscribedResources())

		// Keep wildcard, no change
		sub.SetResourceSubscription([]string{"*"})
		assert.True(t, sub.IsWildcard())
		assert.Empty(t, sub.SubscribedResources())

		// Add resource to wildcard
		sub.SetResourceSubscription([]string{"*", "resource"})
		assert.True(t, sub.IsWildcard())
		assert.Equal(t, map[string]struct{}{"resource": {}}, sub.SubscribedResources())

		// Add/Remove resource to wildcard
		sub.SetResourceSubscription([]string{"*", "otherresource"})
		assert.True(t, sub.IsWildcard())
		assert.Equal(t, map[string]struct{}{"otherresource": {}}, sub.SubscribedResources())

		// Remove wildcard
		sub.SetResourceSubscription([]string{"otherresource"})
		assert.False(t, sub.IsWildcard())
		assert.Equal(t, map[string]struct{}{"otherresource": {}}, sub.SubscribedResources())

		// Remove last resource
		sub.SetResourceSubscription([]string{})
		assert.False(t, sub.IsWildcard())
		assert.Empty(t, sub.SubscribedResources())

		// Re-subscribe to wildcard
		sub.SetResourceSubscription([]string{"*"})
		assert.True(t, sub.IsWildcard())
		assert.Empty(t, sub.SubscribedResources())
	})
}

func TestDeltaSubscriptions(t *testing.T) {
	t.Run("legacy mode properly handled", func(t *testing.T) {
		sub := NewDeltaSubscription([]string{}, []string{}, map[string]string{"resource": "version"}, true)
		assert.True(t, sub.IsWildcard())
		assert.Empty(t, sub.SubscribedResources())
		assert.Equal(t, map[string]string{"resource": "version"}, sub.ReturnedResources())

		// New request with no additional subscription
		sub.UpdateResourceSubscriptions(nil, nil)
		assert.True(t, sub.IsWildcard())
		assert.Empty(t, sub.SubscribedResources())
		assert.Equal(t, map[string]string{"resource": "version"}, sub.ReturnedResources())

		// New request adding a resource
		sub.UpdateResourceSubscriptions([]string{"resource"}, nil)
		assert.True(t, sub.IsWildcard()) // Wildcard not unsubscribed
		assert.Equal(t, map[string]struct{}{"resource": {}}, sub.SubscribedResources())
		// The resource was already returned, version is reset so it gets returned again
		assert.Equal(t, map[string]string{"resource": ""}, sub.ReturnedResources())
		sub.SetReturnedResources(map[string]string{"resource": "version"})

		// Unsubscribe from "resource", still wildcard
		sub.UpdateResourceSubscriptions(nil, []string{"resource"})
		assert.True(t, sub.IsWildcard())
		assert.Empty(t, sub.SubscribedResources())
		// Version is set to "" to trigger an update or have the resource in the "removed" field
		// when explicitly unsubscribing from wildcard, to align with
		// https://www.envoyproxy.io/docs/envoy/v1.29.0/api-docs/xds_protocol#xds-protocol-unsubscribe
		assert.Equal(t, map[string]string{"resource": ""}, sub.ReturnedResources())
	})

	t.Run("new wildcard mode", func(t *testing.T) {
		// A resource is provided so the subscription was created in wildcard
		sub := NewDeltaSubscription([]string{"*"}, []string{}, map[string]string{"resource": "version"}, true)
		assert.True(t, sub.IsWildcard())
		assert.Empty(t, sub.SubscribedResources())

		// New request with no additional subscription
		sub.UpdateResourceSubscriptions(nil, nil)
		assert.True(t, sub.IsWildcard())
		assert.Empty(t, sub.SubscribedResources())
		assert.Equal(t, map[string]string{"resource": "version"}, sub.ReturnedResources())

		// Add resource to wildcard
		sub.UpdateResourceSubscriptions([]string{"resource"}, []string{})
		assert.True(t, sub.IsWildcard())
		assert.Equal(t, map[string]struct{}{"resource": {}}, sub.SubscribedResources())
		// The resource was already returned, version is reset so it gets returned again
		assert.Equal(t, map[string]string{"resource": ""}, sub.ReturnedResources())
		sub.SetReturnedResources(map[string]string{"resource": "version"})

		// Unsubscribe from resource while wildcard
		sub.UpdateResourceSubscriptions([]string{"otherresource"}, []string{"resource"})
		assert.True(t, sub.IsWildcard())
		assert.Equal(t, map[string]struct{}{"otherresource": {}}, sub.SubscribedResources())
		// Version is set to "" to trigger an update or have the resource in the "removed" field
		// when explicitly unsubscribing from wildcard, to align with
		// https://www.envoyproxy.io/docs/envoy/v1.29.0/api-docs/xds_protocol#xds-protocol-unsubscribe
		assert.Equal(t, map[string]string{"resource": ""}, sub.ReturnedResources())

		sub.SetReturnedResources(nil)

		// Remove subscription to wildcard
		sub.UpdateResourceSubscriptions([]string{"resource"}, []string{"*"})
		assert.False(t, sub.IsWildcard())
		assert.Equal(t, map[string]struct{}{"resource": {}, "otherresource": {}}, sub.SubscribedResources())
		assert.Empty(t, sub.ReturnedResources())

		// Remove all subscriptions
		// Does not come back to wildcard
		sub.UpdateResourceSubscriptions([]string{}, []string{"resource", "otherresource"})
		assert.False(t, sub.IsWildcard())
		assert.Empty(t, sub.SubscribedResources())

		// Attempt to remove wildcard when not subscribed
		sub.UpdateResourceSubscriptions([]string{"resource"}, []string{"*"})
		assert.False(t, sub.IsWildcard())
		assert.Equal(t, map[string]struct{}{"resource": {}}, sub.SubscribedResources())

		// Resubscribe to wildcard
		sub.UpdateResourceSubscriptions([]string{"*"}, nil)
		assert.True(t, sub.IsWildcard())
		assert.Equal(t, map[string]struct{}{"resource": {}}, sub.SubscribedResources())

		// Attempt to remove not-subscribed resource. Should just be ignored
		sub.UpdateResourceSubscriptions([]string{}, []string{"otherresource"})
		assert.True(t, sub.IsWildcard())
		assert.Equal(t, map[string]struct{}{"resource": {}}, sub.SubscribedResources())
	})
}

func TestDeltaSubscriptionsResubscribe(t *testing.T) {
	t.Run("initial request keeps initial resource versions", func(t *testing.T) {
		sub := NewDeltaSubscription([]string{"A", "B"}, nil, map[string]string{"A": "v1", "B": "v1"}, true)
		assert.False(t, sub.IsWildcard())
		assert.Equal(t, map[string]string{"A": "v1", "B": "v1"}, sub.ReturnedResources())
	})

	t.Run("subscribing to a returned resource resets its version", func(t *testing.T) {
		sub := NewDeltaSubscription([]string{"A", "B"}, nil, nil, true)
		sub.SetReturnedResources(map[string]string{"A": "v1", "B": "v1"})

		// Client dropped A and subscribes again without unsubscribing first
		sub.UpdateResourceSubscriptions([]string{"A"}, nil)
		assert.Equal(t, map[string]struct{}{"A": {}, "B": {}}, sub.SubscribedResources())
		assert.Equal(t, map[string]string{"A": "", "B": "v1"}, sub.ReturnedResources())
	})

	t.Run("subscribing to a new resource does not add it to returned resources", func(t *testing.T) {
		sub := NewDeltaSubscription([]string{"A"}, nil, nil, true)
		sub.SetReturnedResources(map[string]string{"A": "v1"})

		sub.UpdateResourceSubscriptions([]string{"B"}, nil)
		assert.Equal(t, map[string]struct{}{"A": {}, "B": {}}, sub.SubscribedResources())
		assert.Equal(t, map[string]string{"A": "v1"}, sub.ReturnedResources())
	})

	t.Run("subscribing to wildcard again resets all returned versions", func(t *testing.T) {
		sub := NewDeltaSubscription([]string{"*"}, nil, nil, true)
		sub.SetReturnedResources(map[string]string{"A": "v1", "B": "v2"})

		sub.UpdateResourceSubscriptions([]string{"*"}, nil)
		assert.True(t, sub.IsWildcard())
		assert.Equal(t, map[string]string{"A": "", "B": ""}, sub.ReturnedResources())
	})

	t.Run("subscribing to a prefix again resets versions of matching resources", func(t *testing.T) {
		sub := NewDeltaSubscription([]string{"col/*", "other"}, nil, nil, true)
		sub.SetReturnedResources(map[string]string{"col/a": "v1", "col/b": "v1", "other": "v1"})

		sub.UpdateResourceSubscriptions([]string{"col/*"}, nil)
		assert.Equal(t, map[string]struct{}{"col/": {}}, sub.SubscribedPrefixes())
		assert.Equal(t, map[string]string{"col/a": "", "col/b": "", "other": "v1"}, sub.ReturnedResources())
	})

	t.Run("acks without subscription changes keep versions", func(t *testing.T) {
		sub := NewDeltaSubscription([]string{"A"}, nil, nil, true)
		sub.SetReturnedResources(map[string]string{"A": "v1"})

		sub.UpdateResourceSubscriptions(nil, nil)
		assert.Equal(t, map[string]string{"A": "v1"}, sub.ReturnedResources())
	})
}

func TestSotwSubscriptionsWithDeactivatedLegacyWildcard(t *testing.T) {
	t.Run("deactivate for all types", func(t *testing.T) {
		opts := config.NewOpts()
		deactivateOpt := config.DeactivateLegacyWildcard()
		deactivateOpt(&opts)

		typeURL := "type.googleapis.com/envoy.config.cluster.v3.Cluster"
		// Create subscription with empty resource list (would normally be legacy wildcard)
		sub := NewSotwSubscription([]string{}, opts.IsLegacyWildcardActive(typeURL))

		// With deactivated legacy wildcard, subscription should NOT be wildcard initially
		// because allowLegacyWildcard=false means empty list doesn't trigger legacy behavior
		assert.False(t, sub.IsWildcard())

		// Set empty resources - should remain non-wildcard
		sub.SetResourceSubscription([]string{})
		assert.False(t, sub.IsWildcard())

		// Can still explicitly subscribe to wildcard
		sub.SetResourceSubscription([]string{"*"})
		assert.True(t, sub.IsWildcard())
	})
}

func TestSotwSubscriptionsWithDeactivatedLegacyWildcardForTypes(t *testing.T) {
	t.Run("deactivate for multiple types", func(t *testing.T) {
		opts := config.NewOpts()
		clusterType := "type.googleapis.com/envoy.config.cluster.v3.Cluster"
		endpointType := "type.googleapis.com/envoy.config.endpoint.v3.ClusterLoadAssignment"
		routeType := "type.googleapis.com/envoy.config.route.v3.RouteConfiguration"

		deactivateOpt := config.DeactivateLegacyWildcardForTypes([]string{clusterType, endpointType})
		deactivateOpt(&opts)

		// Both cluster and endpoint should have legacy wildcard deactivated
		subCluster := NewSotwSubscription([]string{}, opts.IsLegacyWildcardActive(clusterType))
		subCluster.SetResourceSubscription([]string{})
		assert.False(t, subCluster.IsWildcard())

		subEndpoint := NewSotwSubscription([]string{}, opts.IsLegacyWildcardActive(endpointType))
		subEndpoint.SetResourceSubscription([]string{})
		assert.False(t, subEndpoint.IsWildcard())

		// Can still explicitly subscribe to wildcard
		subEndpoint.SetResourceSubscription([]string{"*"})
		assert.True(t, subEndpoint.IsWildcard())

		// Route should still have legacy wildcard enabled
		subRoute := NewSotwSubscription([]string{}, opts.IsLegacyWildcardActive(routeType))
		subRoute.SetResourceSubscription([]string{})
		assert.True(t, subRoute.IsWildcard())
	})
}

func TestDeltaSubscriptionsWithDeactivatedLegacyWildcard(t *testing.T) {
	t.Run("deactivate for all types", func(t *testing.T) {
		opts := config.NewOpts()
		deactivateOpt := config.DeactivateLegacyWildcard()
		deactivateOpt(&opts)

		typeURL := "type.googleapis.com/envoy.config.cluster.v3.Cluster"
		// Create subscription with empty resource list (would normally be legacy wildcard)
		sub := NewDeltaSubscription([]string{}, []string{}, map[string]string{"resource": "version"}, opts.IsLegacyWildcardActive(typeURL))

		// With deactivated legacy wildcard, subscription should NOT be wildcard initially
		assert.False(t, sub.IsWildcard())
		assert.Empty(t, sub.SubscribedResources())

		// New request with no additional subscription
		sub.UpdateResourceSubscriptions(nil, nil)
		assert.False(t, sub.IsWildcard())
		assert.Empty(t, sub.SubscribedResources())

		// Can still explicitly subscribe to wildcard
		sub.UpdateResourceSubscriptions([]string{"*"}, nil)
		assert.True(t, sub.IsWildcard())
	})
}

func TestDeltaSubscriptionsWithDeactivatedLegacyWildcardForTypes(t *testing.T) {
	t.Run("deactivate for multiple types", func(t *testing.T) {
		opts := config.NewOpts()
		clusterType := "type.googleapis.com/envoy.config.cluster.v3.Cluster"
		endpointType := "type.googleapis.com/envoy.config.endpoint.v3.ClusterLoadAssignment"
		routeType := "type.googleapis.com/envoy.config.route.v3.RouteConfiguration"

		deactivateOpt := config.DeactivateLegacyWildcardForTypes([]string{clusterType, endpointType})
		deactivateOpt(&opts)

		// Both cluster and endpoint should have legacy wildcard deactivated
		subCluster := NewDeltaSubscription([]string{}, []string{}, map[string]string{}, opts.IsLegacyWildcardActive(clusterType))
		subCluster.UpdateResourceSubscriptions(nil, nil)
		assert.False(t, subCluster.IsWildcard())

		subEndpoint := NewDeltaSubscription([]string{}, []string{}, map[string]string{}, opts.IsLegacyWildcardActive(endpointType))
		subEndpoint.UpdateResourceSubscriptions(nil, nil)
		assert.False(t, subEndpoint.IsWildcard())

		// Can still explicitly subscribe to wildcard
		subEndpoint.UpdateResourceSubscriptions([]string{"*"}, nil)
		assert.True(t, subEndpoint.IsWildcard())

		// Route should still have legacy wildcard enabled
		subRoute := NewDeltaSubscription([]string{}, []string{}, map[string]string{}, opts.IsLegacyWildcardActive(routeType))
		subRoute.UpdateResourceSubscriptions(nil, nil)
		assert.True(t, subRoute.IsWildcard())
	})
}

func TestRecordHeldVersionsRecordsAndReplaces(t *testing.T) {
	sub := NewDeltaSubscription(nil, nil, map[string]string{"a": "v3", "b": "v2"}, false)
	assert.Empty(t, sub.HeldVersions())

	sub.RecordHeldVersions(map[string]string{"a": "v2"})
	assert.Equal(t, map[string]string{"a": "v2"}, sub.HeldVersions())

	sub.RecordHeldVersions(map[string]string{"b": ""})
	assert.Equal(t, map[string]string{"a": "v2", "b": ""}, sub.HeldVersions())

	sub.RecordHeldVersions(map[string]string{"a": "v1"})
	assert.Equal(t, map[string]string{"a": "v1", "b": ""}, sub.HeldVersions())
}

func TestRecordHeldVersionsDoesNotKeepArgument(t *testing.T) {
	sub := NewDeltaSubscription(nil, nil, nil, false)
	held := map[string]string{"a": "v1"}
	sub.RecordHeldVersions(held)
	held["a"] = "v9"
	assert.Equal(t, map[string]string{"a": "v1"}, sub.HeldVersions())
}

func TestRecordHeldVersionsDoesNotChangeEarlierCopies(t *testing.T) {
	sub := NewDeltaSubscription(nil, nil, nil, false)
	sub.RecordHeldVersions(map[string]string{"a": "v1"})
	cp := sub

	sub.RecordHeldVersions(map[string]string{"a": "v0", "b": ""})
	assert.Equal(t, map[string]string{"a": "v0", "b": ""}, sub.HeldVersions())
	assert.Equal(t, map[string]string{"a": "v1"}, cp.HeldVersions())
}

func TestRecordHeldVersionsWithoutChangeKeepsMap(t *testing.T) {
	sub := NewDeltaSubscription(nil, nil, nil, false)
	sub.RecordHeldVersions(map[string]string{"a": "v1"})
	before := reflect.ValueOf(sub.HeldVersions()).Pointer()

	sub.RecordHeldVersions(map[string]string{"a": "v1"})
	sub.RecordHeldVersions(nil)
	assert.Equal(t, before, reflect.ValueOf(sub.HeldVersions()).Pointer())
	assert.Equal(t, map[string]string{"a": "v1"}, sub.HeldVersions())
}

func TestClearHeldVersions(t *testing.T) {
	sub := NewDeltaSubscription(nil, nil, nil, false)
	sub.RecordHeldVersions(map[string]string{"a": "v1", "b": ""})
	cp := sub

	sub.ClearHeldVersions(slices.Values([]string{"a", "missing"}))
	assert.Equal(t, map[string]string{"b": ""}, sub.HeldVersions())
	assert.Equal(t, map[string]string{"a": "v1", "b": ""}, cp.HeldVersions())

	sub.ClearHeldVersions(slices.Values([]string{"b"}))
	assert.Nil(t, sub.HeldVersions())
}

func TestClearHeldVersionsWithoutMatchKeepsMap(t *testing.T) {
	sub := NewDeltaSubscription(nil, nil, nil, false)
	sub.RecordHeldVersions(map[string]string{"a": "v1"})
	before := reflect.ValueOf(sub.HeldVersions()).Pointer()

	sub.ClearHeldVersions(slices.Values([]string{"b", "c"}))
	sub.ClearHeldVersions(slices.Values([]string(nil)))
	assert.Equal(t, before, reflect.ValueOf(sub.HeldVersions()).Pointer())
}

func TestClearHeldVersionsWithoutEntriesDoesNotReadNames(t *testing.T) {
	sub := NewDeltaSubscription(nil, nil, nil, false)
	names := func(yield func(string) bool) {
		t.Error("ClearHeldVersions read the names")
		yield("a")
	}

	sub.ClearHeldVersions(names)
	assert.Empty(t, sub.HeldVersions())
}

func TestClearHeldVersionsIgnoresNilNames(t *testing.T) {
	sub := NewDeltaSubscription(nil, nil, nil, false)
	sub.RecordHeldVersions(map[string]string{"a": "v1"})

	assert.NotPanics(t, func() { sub.ClearHeldVersions(nil) })
	assert.Equal(t, map[string]string{"a": "v1"}, sub.HeldVersions())
}

func TestUnsubscribeClearsHeldVersion(t *testing.T) {
	sub := NewDeltaSubscription([]string{"a", "b"}, nil, map[string]string{"a": "v2", "b": "v2"}, false)
	sub.RecordHeldVersions(map[string]string{"a": "v1", "b": "v1"})
	cp := sub

	sub.UpdateResourceSubscriptions(nil, []string{"a"})
	assert.Equal(t, map[string]string{"b": "v1"}, sub.HeldVersions())
	assert.Equal(t, map[string]string{"a": "v1", "b": "v1"}, cp.HeldVersions())

	// A new subscription does not bring the old held version back.
	sub.UpdateResourceSubscriptions([]string{"a"}, nil)
	assert.NotContains(t, sub.HeldVersions(), "a")
}

func TestResetReturnedVersions(t *testing.T) {
	sub := NewDeltaSubscription(nil, nil, map[string]string{"a": "v2", "b": "v2"}, false)
	sub.RecordHeldVersions(map[string]string{"a": "v1", "b": "v1"})
	cp := sub

	sub.ResetReturnedVersions(slices.Values([]string{"a", "new"}))
	assert.Equal(t, map[string]string{"a": "", "b": "v2", "new": ""}, sub.ReturnedResources())
	assert.Equal(t, map[string]string{"a": "v2", "b": "v2"}, cp.ReturnedResources())
	// The method does not change the held versions.
	assert.Equal(t, map[string]string{"a": "v1", "b": "v1"}, sub.HeldVersions())
}

func TestResetReturnedVersionsWithoutChangeKeepsMap(t *testing.T) {
	sub := NewDeltaSubscription(nil, nil, map[string]string{"a": ""}, false)
	before := reflect.ValueOf(sub.ReturnedResources()).Pointer()

	sub.ResetReturnedVersions(slices.Values([]string{"a"}))
	sub.ResetReturnedVersions(slices.Values([]string(nil)))
	sub.ResetReturnedVersions(nil)
	assert.Equal(t, before, reflect.ValueOf(sub.ReturnedResources()).Pointer())
}

func TestSubscribeAgainDoesNotChangeEarlierCopies(t *testing.T) {
	tests := map[string]struct {
		subscribe []string
		want      map[string]string
	}{
		"name":     {subscribe: []string{"a"}, want: map[string]string{"a": "", "b": "v1", "x/c": "v1"}},
		"prefix":   {subscribe: []string{"x/*"}, want: map[string]string{"a": "v1", "b": "v1", "x/c": ""}},
		"wildcard": {subscribe: []string{"*"}, want: map[string]string{"a": "", "b": "", "x/c": ""}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			sub := NewDeltaSubscription([]string{"a", "b", "x/c"}, nil, nil, false)
			returned := map[string]string{"a": "v1", "b": "v1", "x/c": "v1"}
			sub.SetReturnedResources(returned)
			cp := sub

			// The client subscribes again, so the server returns the resources again.
			sub.UpdateResourceSubscriptions(tc.subscribe, nil)

			assert.Equal(t, tc.want, sub.ReturnedResources())
			assert.Equal(t, map[string]string{"a": "v1", "b": "v1", "x/c": "v1"}, cp.ReturnedResources())
			assert.Equal(t, map[string]string{"a": "v1", "b": "v1", "x/c": "v1"}, returned)
		})
	}
}

func TestApplyReturnedResourcesCopiesMapItDoesNotOwn(t *testing.T) {
	m := map[string]string{"a": "1"}
	sub := NewDeltaSubscription([]string{"a"}, nil, m, false)

	sub.ApplyReturnedResources(map[string]string{"b": "2"}, []string{"a"}, "s1")
	assert.Equal(t, map[string]string{"a": "1"}, m)
	assert.Equal(t, map[string]string{"b": "2"}, sub.ReturnedResources())
	assert.Equal(t, "s1", sub.ReturnedSnapshot())
	first := reflect.ValueOf(sub.ReturnedResources()).Pointer()
	assert.NotEqual(t, reflect.ValueOf(m).Pointer(), first)

	sub.ApplyReturnedResources(map[string]string{"c": "3"}, nil, "s2")
	assert.Equal(t, map[string]string{"b": "2", "c": "3"}, sub.ReturnedResources())
	assert.Equal(t, "s2", sub.ReturnedSnapshot())
	assert.Equal(t, first, reflect.ValueOf(sub.ReturnedResources()).Pointer())
}

func TestApplyReturnedResourcesOwnsMapItAllocates(t *testing.T) {
	t.Run("delta", func(t *testing.T) {
		sub := NewDeltaSubscription([]string{"a"}, nil, nil, false)
		before := reflect.ValueOf(sub.ReturnedResources()).Pointer()
		sub.ApplyReturnedResources(map[string]string{"a": "1"}, nil, "s1")
		assert.Equal(t, before, reflect.ValueOf(sub.ReturnedResources()).Pointer())
	})
	t.Run("sotw", func(t *testing.T) {
		sub := NewSotwSubscription([]string{"a"}, false)
		before := reflect.ValueOf(sub.ReturnedResources()).Pointer()
		sub.ApplyReturnedResources(map[string]string{"a": "1"}, nil, "s1")
		assert.Equal(t, before, reflect.ValueOf(sub.ReturnedResources()).Pointer())
	})
}

func TestApplyReturnedResourcesNilArgs(t *testing.T) {
	sub := NewDeltaSubscription([]string{"a"}, nil, nil, false)
	sub.ApplyReturnedResources(map[string]string{"a": "1"}, nil, "s1")

	sub.ApplyReturnedResources(nil, nil, "s1")
	assert.Equal(t, map[string]string{"a": "1"}, sub.ReturnedResources())
	assert.Equal(t, "s1", sub.ReturnedSnapshot())

	sub.ApplyReturnedResources(nil, nil, nil)
	assert.Equal(t, map[string]string{"a": "1"}, sub.ReturnedResources())
	assert.Nil(t, sub.ReturnedSnapshot())
}

func TestSetReturnedResourcesClearsReturnedSnapshot(t *testing.T) {
	sub := NewDeltaSubscription([]string{"a"}, nil, nil, false)
	sub.ApplyReturnedResources(map[string]string{"a": "1"}, nil, "s1")

	m := map[string]string{"a": "1", "b": "2"}
	sub.SetReturnedResources(m)
	assert.Nil(t, sub.ReturnedSnapshot())

	sub.ApplyReturnedResources(map[string]string{"c": "3"}, []string{"a"}, "s2")
	assert.Equal(t, map[string]string{"a": "1", "b": "2"}, m)
	assert.Equal(t, map[string]string{"b": "2", "c": "3"}, sub.ReturnedResources())
	assert.Equal(t, "s2", sub.ReturnedSnapshot())
}

func TestUpdateResourceSubscriptionsClearsReturnedSnapshot(t *testing.T) {
	tests := []struct {
		name         string
		legacy       bool
		subscribed   []string
		unsubscribed []string
		wantCleared  bool
	}{
		{name: "subscribe one name", subscribed: []string{"b"}, wantCleared: true},
		{name: "unsubscribe one name", unsubscribed: []string{"a"}, wantCleared: true},
		{name: "unsubscribe a name not subscribed", unsubscribed: []string{"z"}, wantCleared: true},
		{name: "legacy wildcard with unsubscribe only", legacy: true, unsubscribed: []string{"a"}, wantCleared: true},
		{name: "no names", wantCleared: false},
		{name: "legacy wildcard with no names", legacy: true, wantCleared: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var sub Subscription
			if tc.legacy {
				sub = NewDeltaSubscription(nil, nil, nil, true)
			} else {
				sub = NewDeltaSubscription([]string{"a"}, nil, nil, false)
			}
			sub.ApplyReturnedResources(map[string]string{"a": "1"}, nil, "s1")

			sub.UpdateResourceSubscriptions(tc.subscribed, tc.unsubscribed)
			if tc.wantCleared {
				assert.Nil(t, sub.ReturnedSnapshot())
			} else {
				assert.Equal(t, "s1", sub.ReturnedSnapshot())
			}
		})
	}
}

func TestSubscribeAgainWithoutChangeKeepsMap(t *testing.T) {
	sub := NewDeltaSubscription([]string{"a"}, nil, nil, false)
	returned := map[string]string{"a": ""}
	sub.SetReturnedResources(returned)

	// The returned version of a is already "", so nothing changes and no copy is made.
	sub.UpdateResourceSubscriptions([]string{"a", "*"}, nil)

	assert.Equal(t, reflect.ValueOf(returned).Pointer(), reflect.ValueOf(sub.ReturnedResources()).Pointer())
}

func TestUnsubscribeDoesNotChangeEarlierCopies(t *testing.T) {
	t.Run("delta", func(t *testing.T) {
		returned := map[string]string{"a": "v1", "b": "v1", "c": "v1"}
		sub := NewDeltaSubscription([]string{"*", "a", "b"}, nil, returned, false)
		cp := sub

		// The watch is a wildcard, so the server resets b. The server deletes c.
		sub.UpdateResourceSubscriptions(nil, []string{"b", "c"})

		assert.Equal(t, map[string]string{"a": "v1", "b": ""}, sub.ReturnedResources())
		assert.NotContains(t, sub.ReturnedResources(), "c")
		assert.Equal(t, map[string]string{"a": "v1", "b": "v1", "c": "v1"}, cp.ReturnedResources())
		assert.Equal(t, map[string]string{"a": "v1", "b": "v1", "c": "v1"}, returned)
	})

	t.Run("sotw", func(t *testing.T) {
		returned := map[string]string{"a": "v1", "b": "v1"}
		sub := NewSotwSubscription([]string{"a", "b"}, false)
		sub.SetReturnedResources(returned)
		cp := sub

		sub.SetResourceSubscription([]string{"a"})
		assert.Equal(t, map[string]string{"a": "v1"}, sub.ReturnedResources())
		assert.Equal(t, map[string]string{"a": "v1", "b": "v1"}, cp.ReturnedResources())
		assert.Equal(t, map[string]string{"a": "v1", "b": "v1"}, returned)
	})
}

func TestUpdateResourceSubscriptionsDoesNotChangeMapItDoesNotOwn(t *testing.T) {
	t.Run("delete", func(t *testing.T) {
		m := map[string]string{"a": "1", "b": "2"}
		sub := NewDeltaSubscription([]string{"a", "b"}, nil, m, false)
		sub.UpdateResourceSubscriptions(nil, []string{"a"})
		assert.Equal(t, map[string]string{"a": "1", "b": "2"}, m)
		assert.Equal(t, map[string]string{"b": "2"}, sub.ReturnedResources())
	})
	t.Run("unsubscribe of an unknown name does not copy", func(t *testing.T) {
		m := map[string]string{"a": "1"}
		sub := NewDeltaSubscription([]string{"a"}, nil, m, false)
		sub.UpdateResourceSubscriptions(nil, []string{"unknown"})
		assert.False(t, sub.ownsReturnedResources)
		assert.Equal(t, map[string]string{"a": "1"}, sub.ReturnedResources())
	})
	t.Run("wildcard unsubscribe writes empty version", func(t *testing.T) {
		m := map[string]string{"a": "1"}
		sub := NewDeltaSubscription([]string{"*", "a"}, nil, m, false)
		sub.UpdateResourceSubscriptions(nil, []string{"a"})
		assert.Equal(t, map[string]string{"a": "1"}, m)
		assert.Equal(t, map[string]string{"a": ""}, sub.ReturnedResources())
	})
}

func TestSetResourceSubscriptionClearsReturnedSnapshot(t *testing.T) {
	sub := NewSotwSubscription([]string{"a"}, false)
	sub.ApplyReturnedResources(map[string]string{"a": "1"}, nil, "s1")
	sub.SetResourceSubscription([]string{"a", "b"})
	assert.Nil(t, sub.ReturnedSnapshot())
}

func TestSetResourceSubscriptionDoesNotChangeMapItDoesNotOwn(t *testing.T) {
	m := map[string]string{"a": "1", "b": "2"}
	sub := NewSotwSubscription([]string{"a", "b"}, false)
	sub.SetReturnedResources(m)
	sub.SetResourceSubscription([]string{"a"})
	assert.Equal(t, map[string]string{"a": "1", "b": "2"}, m)
	assert.Equal(t, map[string]string{"a": "1"}, sub.ReturnedResources())
}

func TestSetResourceSubscriptionLegacyWildcardClearsReturnedSnapshot(t *testing.T) {
	sub := NewSotwSubscription(nil, true)
	sub.ApplyReturnedResources(map[string]string{"a": "1"}, nil, "s1")
	sub.SetResourceSubscription(nil)
	assert.Nil(t, sub.ReturnedSnapshot())
}

func TestResetReturnedVersionsClearsReturnedSnapshot(t *testing.T) {
	tests := map[string]struct {
		names       []string
		wantCleared bool
	}{
		"version changes":          {names: []string{"a"}, wantCleared: true},
		"name without a version":   {names: []string{"new"}, wantCleared: true},
		"version is empty already": {names: []string{"empty"}, wantCleared: false},
		"no names":                 {names: nil, wantCleared: false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			sub := NewDeltaSubscription(nil, nil, nil, true)
			sub.ApplyReturnedResources(map[string]string{"a": "1", "empty": ""}, nil, "s1")

			sub.ResetReturnedVersions(slices.Values(tc.names))
			if tc.wantCleared {
				assert.Nil(t, sub.ReturnedSnapshot())
			} else {
				assert.Equal(t, "s1", sub.ReturnedSnapshot())
			}
		})
	}
}

// TestChangesToReturnedVersionsOwnTheMapOnce checks that the methods that change the returned
// versions other than through a response share one copy-on-write rule: they never write to a
// map that the caller handed in, they copy it at the first change, and they write to the copy
// afterwards.
func TestChangesToReturnedVersionsOwnTheMapOnce(t *testing.T) {
	handed := map[string]string{"a": "1", "b": "2", "c": "3"}
	sub := NewDeltaSubscription([]string{"*", "a", "b", "c"}, nil, handed, false)

	sub.ResetReturnedVersions(slices.Values([]string{"a"}))
	first := reflect.ValueOf(sub.ReturnedResources()).Pointer()
	assert.NotEqual(t, reflect.ValueOf(handed).Pointer(), first, "the first change copies the map")
	assert.Equal(t, map[string]string{"a": "1", "b": "2", "c": "3"}, handed)

	sub.UpdateResourceSubscriptions(nil, []string{"b", "c"})
	assert.Equal(t, first, reflect.ValueOf(sub.ReturnedResources()).Pointer(), "the owned copy is written in place")
	assert.Equal(t, map[string]string{"a": "", "b": "", "c": ""}, sub.ReturnedResources())
	assert.Equal(t, map[string]string{"a": "1", "b": "2", "c": "3"}, handed)
}
