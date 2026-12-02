package stream

import (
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
