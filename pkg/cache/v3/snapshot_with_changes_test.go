package cache

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	route "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

// clusterChanges returns the changes of the Cluster type for Snapshot.WithChanges.
func clusterChanges(version string, update []types.Resource, del ...string) map[resource.Type]ChangeSet {
	return map[resource.Type]ChangeSet{resource.ClusterType: {Version: version, Resources: update, Delete: del}}
}

func TestWithChangesLeavesParentDeepEqual(t *testing.T) {
	a, b := clusterAndEndpointSnapshot(t), clusterAndEndpointSnapshot(t)
	assert.True(t, reflect.DeepEqual(a, b), "separately built equal snapshots must be DeepEqual")

	_, err := a.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType: {Version: "2", Resources: []types.Resource{&cluster.Cluster{Name: "b"}}},
	})
	require.NoError(t, err)
	assert.True(t, reflect.DeepEqual(a, b), "deriving from a snapshot must not modify it")
}

func TestWithChangesCopiesOnlyTheChangedType(t *testing.T) {
	keep := &cluster.Cluster{Name: "keep"}
	gone := &cluster.Cluster{Name: "gone"}
	cla := &endpoint.ClusterLoadAssignment{ClusterName: "keep"}
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{
		resource.ClusterType:  {keep, gone},
		resource.EndpointType: {cla},
	})
	require.NoError(t, err)

	added := &cluster.Cluster{Name: "added"}
	child, err := parent.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType: {Version: "2", Resources: []types.Resource{added}, Delete: []string{"gone"}},
	})
	require.NoError(t, err)

	// The parent is unchanged.
	assert.Equal(t, "1", parent.GetVersion(resource.ClusterType))
	assert.ElementsMatch(t, []string{"keep", "gone"}, slices.Collect(maps.Keys(parent.GetResources(resource.ClusterType))))

	// The derived snapshot has the changes, and a new sotw version only for the changed type.
	assert.Equal(t, "2", child.GetVersion(resource.ClusterType))
	assert.Equal(t, "1", child.GetVersion(resource.EndpointType))
	assert.ElementsMatch(t, []string{"keep", "added"}, slices.Collect(maps.Keys(child.GetResources(resource.ClusterType))))
	assert.Same(t, keep, child.GetResources(resource.ClusterType)["keep"])

	// Unchanged types are shared, not copied.
	parentEDS := parent.Resources[types.Endpoint].Items
	childEDS := child.Resources[types.Endpoint].Items
	assert.Equal(t, reflect.ValueOf(parentEDS).Pointer(), reflect.ValueOf(childEDS).Pointer())

	// The derived snapshot records its parent and its changes.
	require.NotNil(t, child.changes)
	assert.Same(t, parent, child.changes.parent.Value())
	tc := child.changes.byIndex[types.Cluster]
	require.NotNil(t, tc)
	assert.Equal(t, resource.ClusterType, tc.typeURL)
	assert.Equal(t, []string{"gone"}, tc.deleted)
	assert.Contains(t, tc.versions, "added")
	assert.Nil(t, child.changes.byIndex[types.Endpoint], "an unchanged type has no entry")
}

func TestWithChangesVersionsUpdatedResources(t *testing.T) {
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a"}}})
	require.NoError(t, err)

	same := &cluster.Cluster{Name: "a"} // byte-identical content, new object
	child, err := parent.WithChanges(map[resource.Type]ChangeSet{resource.ClusterType: {Version: "2", Resources: []types.Resource{same}}})
	require.NoError(t, err)
	tc := child.changes.byIndex[types.Cluster]
	require.NotNil(t, tc)
	assert.Equal(t, hashResource(t, same), tc.versions["a"])
	assert.Equal(t, hashResource(t, &cluster.Cluster{Name: "a"}), tc.versions["a"], "identical content keeps an identical version")

	b, err := MarshalResource(same)
	require.NoError(t, err)
	assert.Equal(t, b, child.marshaled[resource.ClusterType]["a"])
}

func TestWithChangesDoesNotAliasToDelete(t *testing.T) {
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a"}}})
	require.NoError(t, err)
	toDelete := []string{"a"}
	child, err := parent.WithChanges(map[resource.Type]ChangeSet{resource.ClusterType: {Version: "2", Delete: toDelete}})
	require.NoError(t, err)
	toDelete[0] = "other"
	tc := child.changes.byIndex[types.Cluster]
	require.NotNil(t, tc)
	assert.Equal(t, []string{"a"}, tc.deleted)
}

func TestWithChangesAcceptsDuplicateDeleteNames(t *testing.T) {
	parent := clusterAndEndpointSnapshot(t)
	child, err := parent.WithChanges(clusterChanges("2", nil, "a", "b", "a", "b", "a"))
	require.NoError(t, err)
	assert.NotContains(t, child.GetResources(resource.ClusterType), "a")
	assert.NotContains(t, child.GetResources(resource.ClusterType), "b")
}

func TestWithChangesFromCopyRecordsTheCopy(t *testing.T) {
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a"}}})
	require.NoError(t, err)
	child, err := parent.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType: {Version: "2", Resources: []types.Resource{&cluster.Cluster{Name: "b"}}},
	})
	require.NoError(t, err)

	// A by-value copy is a different snapshot from its source.
	parentCopy := *parent
	grandchild, err := parentCopy.WithChanges(map[resource.Type]ChangeSet{resource.ClusterType: {Version: "3", Delete: []string{"a"}}})
	require.NoError(t, err)
	assert.Same(t, &parentCopy, grandchild.changes.parent.Value())
	assert.NotSame(t, parent, grandchild.changes.parent.Value())
	assert.Same(t, parent, child.changes.parent.Value())
}

func TestWithChangesKeepsTTL(t *testing.T) {
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{})
	require.NoError(t, err)
	ttl := 5 * time.Second
	child, err := parent.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType: {
			Version:          "2",
			ResourcesWithTTL: []types.ResourceWithTTL{{Resource: &cluster.Cluster{Name: "a"}, TTL: &ttl}},
		},
	})
	require.NoError(t, err)
	got := child.GetResourcesAndTTL(resource.ClusterType)["a"]
	require.NotNil(t, got.TTL)
	assert.Equal(t, ttl, *got.TTL)
}

func TestWithChangesVersionsResourcesWithTTL(t *testing.T) {
	f := newDerivedFixture(t, false)
	client := newDeltaTestClient(fixtureNode, resource.ClusterType, nil, nil)
	client.watch(t, f.cache)
	require.NotNil(t, client.drain(t))
	client.watch(t, f.cache)

	ttl := 5 * time.Second
	withTTL := &cluster.Cluster{Name: "with-ttl"}
	child, err := f.parent.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType: {Version: "2", ResourcesWithTTL: []types.ResourceWithTTL{{Resource: withTTL, TTL: &ttl}}},
	})
	require.NoError(t, err)
	require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, child))
	require.True(t, builtFromParent(child, f.parent), "the VersionMap of the child comes from the parent")

	got := client.drain(t)
	require.NotNil(t, got)
	assert.Equal(t, map[string]string{"with-ttl": freshVersionMap(t, child)[resource.ClusterType]["with-ttl"]}, got.updated)
}

// clusterAndEndpointSnapshot returns a snapshot with one Cluster and one ClusterLoadAssignment.
// Two calls return two snapshots that are built separately from the same resources.
func clusterAndEndpointSnapshot(t *testing.T) *Snapshot {
	t.Helper()
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{
		resource.ClusterType:  {&cluster.Cluster{Name: "a"}},
		resource.EndpointType: {&endpoint.ClusterLoadAssignment{ClusterName: "a"}},
	})
	require.NoError(t, err)
	return parent
}

func TestWithChangesErrors(t *testing.T) {
	a := &cluster.Cluster{Name: "a"}
	b := &cluster.Cluster{Name: "b"}
	withTTL := func(r types.Resource) types.ResourceWithTTL { return types.ResourceWithTTL{Resource: r} }
	badCluster := &cluster.Cluster{Name: "bad\xff"}
	prefix := "type " + resource.ClusterType + ": "
	const marshalError = `resource "bad\xff": string field contains invalid UTF-8`

	tests := []struct {
		name    string
		changes map[resource.Type]ChangeSet
		want    string
	}{
		{
			name:    "empty map",
			changes: map[resource.Type]ChangeSet{},
			want:    "no changes",
		},
		{
			name:    "unknown type",
			changes: map[resource.Type]ChangeSet{unknownTypeURL: {Version: "2"}},
			want:    "unknown resource type: " + unknownTypeURL,
		},
		{
			name:    "empty version",
			changes: clusterChanges("", nil),
			want:    prefix + "empty version",
		},
		{
			name:    "empty version in the second type",
			changes: map[resource.Type]ChangeSet{resource.ClusterType: {Version: "2"}, resource.EndpointType: {}},
			want:    "type " + resource.EndpointType + ": empty version",
		},
		{
			name:    "nil resource",
			changes: clusterChanges("2", []types.Resource{a, nil}),
			want:    prefix + "nil resource: index 1 of Resources",
		},
		{
			name:    "nil resource with TTL",
			changes: map[resource.Type]ChangeSet{resource.ClusterType: {Version: "2", ResourcesWithTTL: []types.ResourceWithTTL{{}}}},
			want:    prefix + "nil resource: index 0 of ResourcesWithTTL",
		},
		{
			name:    "name two times in Resources",
			changes: clusterChanges("2", []types.Resource{a, a}),
			want:    prefix + `duplicate resource "a": two times in Resources`,
		},
		{
			name: "name two times in ResourcesWithTTL",
			changes: map[resource.Type]ChangeSet{resource.ClusterType: {
				Version: "2", ResourcesWithTTL: []types.ResourceWithTTL{withTTL(b), withTTL(b)},
			}},
			want: prefix + `duplicate resource "b": two times in ResourcesWithTTL`,
		},
		{
			name: "name two times in ResourcesWithTTL with other Resources",
			changes: map[resource.Type]ChangeSet{resource.ClusterType: {
				Version: "2", Resources: []types.Resource{a}, ResourcesWithTTL: []types.ResourceWithTTL{withTTL(b), withTTL(b)},
			}},
			want: prefix + `duplicate resource "b": two times in ResourcesWithTTL`,
		},
		{
			name: "name in Resources and in ResourcesWithTTL",
			changes: map[resource.Type]ChangeSet{resource.ClusterType: {
				Version: "2", Resources: []types.Resource{a}, ResourcesWithTTL: []types.ResourceWithTTL{withTTL(a)},
			}},
			want: prefix + `duplicate resource "a": in Resources and ResourcesWithTTL`,
		},
		{
			name: "resource in Resources does not marshal",
			changes: map[resource.Type]ChangeSet{resource.ClusterType: {
				Version: "2", Resources: []types.Resource{badCluster},
			}},
			want: prefix + marshalError,
		},
		{
			name: "resource in ResourcesWithTTL does not marshal",
			changes: map[resource.Type]ChangeSet{resource.ClusterType: {
				Version: "2", ResourcesWithTTL: []types.ResourceWithTTL{withTTL(badCluster)},
			}},
			want: prefix + marshalError,
		},
		{
			name:    "name in Delete and in Resources",
			changes: clusterChanges("2", []types.Resource{a}, "a"),
			want:    prefix + `conflicting resource "a": in Delete and in Resources or ResourcesWithTTL`,
		},
		{
			name: "name in Delete and in ResourcesWithTTL",
			changes: map[resource.Type]ChangeSet{resource.ClusterType: {
				Version: "2", ResourcesWithTTL: []types.ResourceWithTTL{withTTL(a)}, Delete: []string{"a"},
			}},
			want: prefix + `conflicting resource "a": in Delete and in Resources or ResourcesWithTTL`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parent := clusterAndEndpointSnapshot(t)
			got, err := parent.WithChanges(tt.changes)
			require.EqualError(t, err, tt.want)
			assert.Nil(t, got)
			assert.True(t, reflect.DeepEqual(clusterAndEndpointSnapshot(t), parent), "a failed call must not modify the parent")
		})
	}

	t.Run("nil snapshot", func(t *testing.T) {
		var nilSnap *Snapshot
		_, err := nilSnap.WithChanges(clusterChanges("2", nil))
		require.EqualError(t, err, "nil snapshot")
	})

	t.Run("name in Delete that the snapshot does not hold", func(t *testing.T) {
		child, err := clusterAndEndpointSnapshot(t).WithChanges(clusterChanges("2", nil, "missing"))
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{"a"}, slices.Collect(maps.Keys(child.GetResources(resource.ClusterType))))
	})
}

// requireWrapsMarshalError checks that err wraps the error from the protobuf library.
func requireWrapsMarshalError(t *testing.T, err error) {
	t.Helper()
	require.ErrorContains(t, err, "invalid UTF-8")
	require.ErrorIs(t, err, proto.Error)
}

func TestWithChangesMarshalErrorLeavesParent(t *testing.T) {
	parent := clusterAndEndpointSnapshot(t)
	require.NoError(t, parent.ConstructVersionMap())
	versionMapAddress, owner := reflect.ValueOf(parent.VersionMap).Pointer(), parent.versionMapOwner
	items := [types.UnknownType]map[string]types.ResourceWithTTL{}
	for i := range parent.Resources {
		items[i] = parent.Resources[i].Items
	}

	// The resource of the Endpoint type does not marshal. The resources of the other types
	// are valid. WithChanges returns the error of the Endpoint type and no snapshot.
	got, err := parent.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType:  {Version: "2", Resources: []types.Resource{&cluster.Cluster{Name: "b"}}},
		resource.EndpointType: {Version: "3", Resources: []types.Resource{&endpoint.ClusterLoadAssignment{ClusterName: "bad\xff"}}},
		resource.RouteType:    {Version: "4", Resources: []types.Resource{&route.RouteConfiguration{Name: "r"}}},
	})
	require.ErrorContains(t, err, "type "+resource.EndpointType+": ")
	assert.NotContains(t, err.Error(), resource.ClusterType)
	assert.NotContains(t, err.Error(), resource.RouteType)
	assert.Nil(t, got)
	requireWrapsMarshalError(t, err)

	for i := range parent.Resources {
		assert.True(t, sameItems(items[i], parent.Resources[i].Items), "the parent keeps its Items map, type index %d", i)
	}
	twin := clusterAndEndpointSnapshot(t)
	require.NoError(t, twin.ConstructVersionMap())
	assert.True(t, reflect.DeepEqual(twin.Resources, parent.Resources), "the parent keeps its resources")
	assert.Equal(t, twin.VersionMap, parent.VersionMap)
	assert.Equal(t, versionMapAddress, reflect.ValueOf(parent.VersionMap).Pointer(), "the parent keeps its VersionMap")
	assert.Equal(t, owner, parent.versionMapOwner)
	assert.Nil(t, parent.changes)
}

func TestWithChangesVersionOnly(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	const node = "node"
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{
		resource.ClusterType: {&cluster.Cluster{Name: "a"}, &cluster.Cluster{Name: "b"}},
	})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), node, parent))
	openDeltaWatch(t, c, node) // Builds the VersionMap of the parent.
	require.NotNil(t, parent.VersionMap)

	// Both clients are up to date with the parent, so their watches stay open.
	sotw := make(chan Response, 1)
	openSotwWatch(t, c, node, resource.ClusterType, nil, sotw)
	delta := newDeltaTestClient(node, resource.ClusterType, nil, maps.Clone(parent.VersionMap[resource.ClusterType]))
	delta.watch(t, c)
	first := delta.drain(t) // The first request gets an empty response. Then the watch is open.
	require.NotNil(t, first)
	require.Empty(t, first.updated)
	delta.watch(t, c)
	require.Nil(t, delta.drain(t))
	require.Empty(t, sotw)

	child, err := parent.WithChanges(map[resource.Type]ChangeSet{resource.ClusterType: {Version: "2"}})
	require.NoError(t, err)
	assert.Equal(t, "2", child.GetVersion(resource.ClusterType))
	assert.True(t, sameItems(parent.Resources[types.Cluster].Items, child.Resources[types.Cluster].Items), "the Cluster Items map is the map of the parent")

	require.NoError(t, c.SetSnapshot(context.Background(), node, child))
	require.True(t, builtFromParent(child, parent), "the VersionMap of the child comes from the parent")
	require.Len(t, sotw, 1, "the state-of-the-world watch gets the type again")
	verifyResponseResources(t, sotw, resource.ClusterType, "2", "a", "b")
	assert.Nil(t, delta.drain(t), "the delta watch gets nothing")

	// The delta watch is still open and current. It gets the next change, and only that change.
	next, err := child.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType: {Version: "3", Resources: []types.Resource{&cluster.Cluster{Name: "c"}}},
	})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), node, next))
	got := delta.drain(t)
	require.NotNil(t, got)
	assert.Equal(t, []string{"c"}, slices.Collect(maps.Keys(got.updated)))
	assert.Empty(t, got.removed)
}

func TestWithChangesSameVersionWithChanges(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{
		resource.ClusterType: {&cluster.Cluster{Name: "a"}, &cluster.Cluster{Name: "b"}},
	})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, parent))
	openDeltaWatch(t, c, fixtureNode) // Builds the VersionMap of the parent.

	// Both clients are up to date with the parent, so their watches stay open.
	sotw := make(chan Response, 1)
	openSotwWatch(t, c, fixtureNode, resource.ClusterType, nil, sotw)
	delta := newDeltaTestClient(fixtureNode, resource.ClusterType, nil, maps.Clone(parent.VersionMap[resource.ClusterType]))
	delta.watch(t, c)
	require.NotNil(t, delta.drain(t)) // The first request gets an empty response. Then the watch is open.
	delta.watch(t, c)

	// The ChangeSet has the version of the parent.
	child, err := parent.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType: {Version: "1", Resources: []types.Resource{&cluster.Cluster{Name: "c"}}, Delete: []string{"b"}},
	})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, child))

	assert.Empty(t, sotw, "the state-of-the-world watch gets nothing for the same version")
	got := delta.drain(t)
	require.NotNil(t, got, "the delta watch gets the changes")
	assert.Equal(t, []string{"c"}, slices.Collect(maps.Keys(got.updated)))
	assert.Equal(t, []string{"b"}, got.removed)
}

func TestWithChangesSameNameInTwoTypes(t *testing.T) {
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{})
	require.NoError(t, err)
	clusterA := &cluster.Cluster{Name: "a"}
	claA := &endpoint.ClusterLoadAssignment{ClusterName: "a"}

	child, err := parent.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType:  {Version: "2", Resources: []types.Resource{clusterA}},
		resource.EndpointType: {Version: "3", Resources: []types.Resource{claA}},
	})
	require.NoError(t, err)
	assert.Same(t, clusterA, child.GetResources(resource.ClusterType)["a"])
	assert.Same(t, claA, child.GetResources(resource.EndpointType)["a"])
	assert.Equal(t, "2", child.GetVersion(resource.ClusterType))
	assert.Equal(t, "3", child.GetVersion(resource.EndpointType))
}

func TestWithChangesFromLiteralAndEmptyType(t *testing.T) {
	parent := &Snapshot{} // built as a struct literal: no items
	child, err := parent.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType: {Version: "1", Resources: []types.Resource{&cluster.Cluster{Name: "a"}}},
	})
	require.NoError(t, err)
	assert.Same(t, parent, child.changes.parent.Value())
	assert.ElementsMatch(t, []string{"a"}, slices.Collect(maps.Keys(child.GetResources(resource.ClusterType))))
	assert.Nil(t, parent.Resources[types.Cluster].Items)
}

func TestWithChangesChains(t *testing.T) {
	first, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a"}}})
	require.NoError(t, err)
	second, err := first.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType: {Version: "2", Resources: []types.Resource{&cluster.Cluster{Name: "b"}}},
	})
	require.NoError(t, err)
	third, err := second.WithChanges(map[resource.Type]ChangeSet{resource.ClusterType: {Version: "3", Delete: []string{"a"}}})
	require.NoError(t, err)
	assert.Same(t, second, third.changes.parent.Value())
	assert.ElementsMatch(t, []string{"b"}, slices.Collect(maps.Keys(third.GetResources(resource.ClusterType))))
	assert.ElementsMatch(t, []string{"a", "b"}, slices.Collect(maps.Keys(second.GetResources(resource.ClusterType))))
}

func TestWithChangesDoesNotRetainParent(t *testing.T) {
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a", ConnectTimeout: durationpb.New(time.Second)}}})
	require.NoError(t, err)
	child, err := parent.WithChanges(map[resource.Type]ChangeSet{resource.ClusterType: {Version: "2", Delete: []string{"a"}}})
	require.NoError(t, err)

	wp := weak.Make(parent)
	parent = nil
	for range 5 {
		runtime.GC()
		if wp.Value() == nil {
			break
		}
	}
	assert.Nil(t, wp.Value(), "a derived snapshot must not keep its parent alive")
	runtime.KeepAlive(child)
}

// openDeltaWatch opens a wildcard delta watch for clusters on node. This makes the cache build
// the version map of the node's current snapshot.
func openDeltaWatch(t *testing.T, c SnapshotCache, node string) {
	t.Helper()
	sub := stream.NewDeltaSubscription(nil, nil, nil, true)
	_, err := c.CreateDeltaWatch(&DeltaRequest{Node: &core.Node{Id: node}, TypeUrl: resource.ClusterType}, &sub, make(chan DeltaResponse, 1))
	require.NoError(t, err)
}

// builtFromParent reports whether the cache built the VersionMap of s from the VersionMap
// of prev. A build from all resources sets the changes of s to nil, so the function returns
// false for it.
func builtFromParent(s, prev *Snapshot) bool {
	return s.ownsVersionMap() && s.changes != nil && s.changes.parent == weak.Make(prev)
}

func freshVersionMap(t *testing.T, s *Snapshot) map[string]map[string]string {
	t.Helper()
	fresh := &Snapshot{Resources: s.Resources}
	require.NoError(t, fresh.ConstructVersionMap())
	return fresh.VersionMap
}

func TestSetSnapshotBuildsVersionMapFromParent(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "reuse"}[reuse], func(t *testing.T) {
			var opts []SnapshotCacheOption
			if reuse {
				opts = append(opts, WithReuseUnchangedResources())
			}
			c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t), opts...)
			const node = "node"

			kept := &cluster.Cluster{Name: "kept"}
			parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{
				resource.ClusterType:  {kept, &cluster.Cluster{Name: "gone"}},
				resource.EndpointType: {&endpoint.ClusterLoadAssignment{ClusterName: "kept"}},
			})
			require.NoError(t, err)
			require.NoError(t, c.SetSnapshot(context.Background(), node, parent))
			openDeltaWatch(t, c, node) // builds parent's version map
			require.NotNil(t, parent.VersionMap)
			keptVersion := parent.VersionMap[resource.ClusterType]["kept"]

			// This change breaks the immutability rule. It shows that the cache does not hash "kept" again.
			kept.AltStatName = "mutated"

			child, err := parent.WithChanges(clusterChanges("2", []types.Resource{&cluster.Cluster{Name: "added"}}, "gone"))
			require.NoError(t, err)
			require.NoError(t, c.SetSnapshot(context.Background(), node, child))
			require.NotNil(t, child.VersionMap, "SetSnapshot must build the child's map from the parent's")

			assert.Equal(t, keptVersion, child.VersionMap[resource.ClusterType]["kept"], "unchanged resource keeps its version")
			tc := child.changes.byIndex[types.Cluster]
			require.NotNil(t, tc)
			assert.Equal(t, tc.versions["added"], child.VersionMap[resource.ClusterType]["added"])
			assert.NotContains(t, child.VersionMap[resource.ClusterType], "gone")
			assert.Equal(t, parent.VersionMap[resource.EndpointType], child.VersionMap[resource.EndpointType])

			// The version map of the parent is unchanged.
			assert.Contains(t, parent.VersionMap[resource.ClusterType], "gone")
			assert.NotContains(t, parent.VersionMap[resource.ClusterType], "added")

			if reuse {
				want, err := MarshalResource(&cluster.Cluster{Name: "added"})
				require.NoError(t, err)
				assert.Equal(t, want, child.getMarshaledResource(resource.ClusterType, "added"))
			} else {
				assert.Nil(t, child.getMarshaledResource(resource.ClusterType, "added"), "the cache keeps no bytes without the reuse option")
			}
		})
	}
}

func TestSetSnapshotVersionMapFromParentEqualsFreshMap(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	const node = "node"
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{
		resource.ClusterType: {&cluster.Cluster{Name: "a"}, &cluster.Cluster{Name: "b"}},
	})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), node, parent))
	openDeltaWatch(t, c, node)

	child, err := parent.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType: {
			Version:   "2",
			Resources: []types.Resource{&cluster.Cluster{Name: "b", AltStatName: "new"}, &cluster.Cluster{Name: "c"}},
			Delete:    []string{"a"},
		},
	})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), node, child))
	require.NotNil(t, child.VersionMap, "SetSnapshot must build the version map from the parent's")
	require.NoError(t, child.ConstructVersionMap())

	assert.Equal(t, freshVersionMap(t, child), child.VersionMap)
}

func TestSetSnapshotFallsBackWhenParentIsNotCurrent(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	kept := &cluster.Cluster{Name: "kept"}
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {kept}})
	require.NoError(t, err)
	other, err := NewSnapshot("x", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "other"}}})
	require.NoError(t, err)

	require.NoError(t, c.SetSnapshot(context.Background(), "a", parent))
	openDeltaWatch(t, c, "a")
	require.NoError(t, c.SetSnapshot(context.Background(), "b", other))
	openDeltaWatch(t, c, "b")

	kept.AltStatName = "mutated" // visible only if "kept" is hashed again
	child, err := parent.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType: {Version: "2", Resources: []types.Resource{&cluster.Cluster{Name: "added"}}},
	})
	require.NoError(t, err)

	// The current snapshot of node "b" is not the parent. Thus, the cache builds the version map
	// from all resources and hashes "kept" again.
	require.NoError(t, c.SetSnapshot(context.Background(), "b", child))
	openDeltaWatch(t, c, "b") // on the fallback path the map is built by the next watch
	require.NotNil(t, child.VersionMap)
	assert.Equal(t, hashResource(t, kept), child.VersionMap[resource.ClusterType]["kept"])
	assert.NotEqual(t, parent.VersionMap[resource.ClusterType]["kept"], child.VersionMap[resource.ClusterType]["kept"])
}

func TestSetSnapshotDoesNotUseParentMapForEditedCopies(t *testing.T) {
	// An edited by-value copy of the parent, set as the current snapshot of the node, is not the
	// parent. An edited by-value copy of the derived snapshot does not use the parent's map.
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a"}}})
	require.NoError(t, err)
	child, err := parent.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType: {Version: "2", Resources: []types.Resource{&cluster.Cluster{Name: "b"}}},
	})
	require.NoError(t, err)
	// Take the copies before any cache builds the VersionMap of child. A full build clears
	// the changes of the snapshot, so a later copy has no changes to build from the parent.
	plainCopy, childCopy := *child, *child
	require.NotNil(t, childCopy.changes, "the copy shares the changes of the child")

	parentCopy := *parent
	parentCopy.Resources[types.Cluster] = NewResources("1", []types.Resource{&cluster.Cluster{Name: "a", AltStatName: "edited"}})
	require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, &parentCopy))
	openDeltaWatch(t, c, fixtureNode)
	require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, child))
	openDeltaWatch(t, c, fixtureNode)
	assert.Equal(t, freshVersionMap(t, child), child.VersionMap, "a copy of the parent is not the parent")

	c2 := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	require.NoError(t, c2.SetSnapshot(context.Background(), fixtureNode, parent))
	openDeltaWatch(t, c2, fixtureNode)
	childCopy.Resources[types.Cluster] = NewResources("2", []types.Resource{&cluster.Cluster{Name: "a"}, &cluster.Cluster{Name: "b", AltStatName: "edited"}})
	require.NoError(t, c2.SetSnapshot(context.Background(), fixtureNode, &childCopy))
	openDeltaWatch(t, c2, fixtureNode)
	assert.Equal(t, freshVersionMap(t, &childCopy), childCopy.VersionMap, "an edited copy of the child must not use the parent's map")

	// An unedited copy of the derived snapshot has the same Resources. Thus, building its map
	// from the parent's map is correct.
	c3 := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	require.NoError(t, c3.SetSnapshot(context.Background(), fixtureNode, parent))
	openDeltaWatch(t, c3, fixtureNode)
	require.NoError(t, c3.SetSnapshot(context.Background(), fixtureNode, &plainCopy))
	require.NotNil(t, plainCopy.VersionMap, "an unedited copy of the child uses the parent's map")
	assert.True(t, builtFromParent(&plainCopy, parent), "the copy builds its map from the parent")
	assert.Equal(t, freshVersionMap(t, &plainCopy), plainCopy.VersionMap)
}

func TestBuildVersionMapFromParentWithoutVersionsOfTheType(t *testing.T) {
	// The VersionMap of the parent has no entry for the changed type.
	parent := &Snapshot{VersionMap: map[string]map[string]string{}}
	child, err := parent.WithChanges(clusterChanges("2", []types.Resource{&cluster.Cluster{Name: "a"}}))
	require.NoError(t, err)

	require.True(t, child.buildVersionMapFromParent(parent))
	assert.Equal(t, freshVersionMap(t, child)[resource.ClusterType], child.VersionMap[resource.ClusterType])
}

func TestSetSnapshotBuildsVersionMapFromLiteralParent(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	parent := &Snapshot{}
	parent.Resources[types.Cluster] = NewResources("1", []types.Resource{&cluster.Cluster{Name: "a"}})
	require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, parent))
	openDeltaWatch(t, c, fixtureNode)

	child, err := parent.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType: {Version: "2", Resources: []types.Resource{&cluster.Cluster{Name: "b"}}},
	})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, child))
	require.NotNil(t, child.VersionMap)
	assert.Equal(t, parent.VersionMap[resource.ClusterType]["a"], child.VersionMap[resource.ClusterType]["a"])
}

func TestSetSnapshotFallsBackWhenParentMapNotBuilt(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a"}}})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, parent)) // no delta watch: parent map stays nil
	require.Nil(t, parent.VersionMap)

	child, err := parent.WithChanges(map[resource.Type]ChangeSet{resource.ClusterType: {Version: "2"}})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, child))
	assert.Nil(t, child.VersionMap, "with no parent map and no delta watch the child stays lazy, as today")
}

func TestWithChangesConcurrentWithCache(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t), WithReuseUnchangedResources())
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a"}}})
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 200 {
			_, err := parent.WithChanges(map[resource.Type]ChangeSet{
				resource.ClusterType:  {Version: "2", Resources: []types.Resource{&cluster.Cluster{Name: "b"}}},
				resource.EndpointType: {Version: "2", Resources: []types.Resource{&endpoint.ClusterLoadAssignment{ClusterName: "b"}}},
			})
			assert.NoError(t, err)
		}
	})
	for i := range 200 {
		node := "n" + string(rune('a'+i%26))
		require.NoError(t, c.SetSnapshot(context.Background(), node, parent))
		openDeltaWatch(t, c, node)
	}
	wg.Wait()
}

// derivedFixture is a node whose current snapshot is a parent with a built version map.
type derivedFixture struct {
	cache  SnapshotCache
	parent *Snapshot
	kept   *cluster.Cluster
}

const (
	// fixtureNode is the node ID of derivedFixture.
	fixtureNode = "n"
	// unknownTypeURL is a type URL that is not a known resource type.
	unknownTypeURL = "type.googleapis.com/unknown"
)

func newDerivedFixture(t *testing.T, reuse bool) *derivedFixture {
	t.Helper()
	var opts []SnapshotCacheOption
	if reuse {
		opts = append(opts, WithReuseUnchangedResources())
	}
	return newDerivedFixtureOn(t, NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t), opts...))
}

// newDerivedFixtureOn returns a derivedFixture on the cache c.
func newDerivedFixtureOn(t *testing.T, c SnapshotCache) *derivedFixture {
	t.Helper()
	f := &derivedFixture{cache: c, kept: &cluster.Cluster{Name: "kept"}}
	var err error
	f.parent, err = NewSnapshot("1", map[resource.Type][]types.Resource{
		resource.ClusterType: {f.kept, &cluster.Cluster{Name: "changed"}, &cluster.Cluster{Name: "gone"}},
		resource.EndpointType: {
			&endpoint.ClusterLoadAssignment{ClusterName: "kept"},
			&endpoint.ClusterLoadAssignment{ClusterName: "changed"},
		},
	})
	require.NoError(t, err)
	require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, f.parent))
	openDeltaWatch(t, f.cache, fixtureNode) // Builds the parent's version map.
	require.NotNil(t, f.parent.VersionMap)
	return f
}

// derive returns a snapshot derived from the parent. It updates "changed" and "added", and
// it deletes "gone".
func (f *derivedFixture) derive(t *testing.T) *Snapshot {
	t.Helper()
	cs := derivedClusterChangeSet()
	child, err := f.parent.WithChanges(clusterChanges(cs.Version, cs.Resources, cs.Delete...))
	require.NoError(t, err)
	return child
}

// derivedClusterChangeSet returns the ChangeSet of Clusters that the derive method uses. The
// ChangeSet holds "changed" and "added" in Resources, and "gone" in Delete.
func derivedClusterChangeSet() ChangeSet {
	return ChangeSet{
		Version:   "2",
		Resources: []types.Resource{&cluster.Cluster{Name: "changed", AltStatName: "new"}, &cluster.Cluster{Name: "added"}},
		Delete:    []string{"gone"},
	}
}

// deriveSeveralTypes returns a snapshot that changes two types of the parent. For Clusters, it
// uses the ChangeSet of the derive method. For ClusterLoadAssignments, it updates "changed" and "added",
// and it deletes "kept".
func (f *derivedFixture) deriveSeveralTypes(t *testing.T) *Snapshot {
	t.Helper()
	child, err := f.parent.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType: derivedClusterChangeSet(),
		resource.EndpointType: {
			Version: "3",
			Resources: []types.Resource{
				&endpoint.ClusterLoadAssignment{ClusterName: "changed", Policy: &endpoint.ClusterLoadAssignment_Policy{WeightedPriorityHealth: true}},
				&endpoint.ClusterLoadAssignment{ClusterName: "added"},
			},
			Delete: []string{"kept"},
		},
	})
	require.NoError(t, err)
	return child
}

// openSotwWatch opens a state-of-the-world watch for typeURL on node. The client is up to date
// with the snapshot of the node, so the watch stays open. A nil names slice makes the watch a
// wildcard watch.
func openSotwWatch(t *testing.T, c SnapshotCache, node, typeURL string, names []string, ch chan Response) {
	t.Helper()
	snapshot, err := c.GetSnapshot(node)
	require.NoError(t, err)
	version := snapshot.GetVersion(typeURL)
	req := &Request{Node: &core.Node{Id: node}, TypeUrl: typeURL, VersionInfo: version, ResourceNames: names}
	sub := stream.NewSotwSubscription(names, true)
	known := map[string]string{}
	for name := range snapshot.GetResources(typeURL) {
		known[name] = version
	}
	sub.SetReturnedResources(known)
	_, err = c.CreateWatch(req, sub, ch)
	require.NoError(t, err)
}

func TestSetSnapshotBuildsVersionMapFromParentForSeveralTypes(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "reuse"}[reuse], func(t *testing.T) {
			f := newDerivedFixture(t, reuse)
			child := f.deriveSeveralTypes(t)
			require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, child))

			require.NotNil(t, child.VersionMap, "SetSnapshot builds the VersionMap from the parent")
			assert.True(t, builtFromParent(child, f.parent))
			assert.Equal(t, freshVersionMap(t, child), child.VersionMap)
			assert.Contains(t, f.parent.VersionMap[resource.ClusterType], "gone", "the VersionMap of the parent is unchanged")
			assert.Contains(t, f.parent.VersionMap[resource.EndpointType], "kept", "the VersionMap of the parent is unchanged")
		})
	}
}

func TestSetSnapshotFallsBackWhenOneChangedTypeIsEdited(t *testing.T) {
	replaceItems := func(child *Snapshot, index types.ResponseType) {
		r := child.Resources[index]
		r.Items = maps.Clone(r.Items)
		child.Resources[index] = r
	}
	tests := []struct {
		name string
		edit func(child *Snapshot)
	}{
		{"replacing the Items map of Clusters", func(child *Snapshot) { replaceItems(child, types.Cluster) }},
		{"replacing the Items map of ClusterLoadAssignments", func(child *Snapshot) { replaceItems(child, types.Endpoint) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newDerivedFixture(t, false)
			child := f.deriveSeveralTypes(t)
			tt.edit(child)
			require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, child))
			openDeltaWatch(t, f.cache, fixtureNode) // On the full path, the next delta watch builds the VersionMap.

			require.NotNil(t, child.VersionMap)
			assert.False(t, builtFromParent(child, f.parent), "the cache builds the VersionMap from all resources")
			assert.Equal(t, freshVersionMap(t, child), child.VersionMap)
		})
	}
}

func TestSetSnapshotOneResponseForSeveralTypes(t *testing.T) {
	f := newDerivedFixtureOn(t, NewSnapshotCache(true, IDHash{}, log.NewTestLogger(t)))

	// Each channel can hold two responses, so a second response to a watch shows in its length.
	sotw := map[resource.Type]chan Response{
		resource.ClusterType:  make(chan Response, 2),
		resource.EndpointType: make(chan Response, 2),
	}
	delta := map[resource.Type]*deltaTestClient{}
	for _, typ := range []resource.Type{resource.ClusterType, resource.EndpointType} {
		openSotwWatch(t, f.cache, fixtureNode, typ, nil, sotw[typ])
		delta[typ] = newDeltaTestClient(fixtureNode, typ, nil, nil)
		delta[typ].watch(t, f.cache)
		require.NotNil(t, delta[typ].drain(t))
		delta[typ].watch(t, f.cache)
	}

	child := f.deriveSeveralTypes(t)
	require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, child))
	require.True(t, builtFromParent(child, f.parent), "the VersionMap of the child comes from the parent")

	for typ, ch := range sotw {
		require.Len(t, ch, 1, "one response to the state-of-the-world watch of %s", typ)
	}
	verifyResponseResources(t, sotw[resource.ClusterType], resource.ClusterType, "2", "kept", "changed", "added")
	verifyResponseResources(t, sotw[resource.EndpointType], resource.EndpointType, "3", "changed", "added")

	fresh := freshVersionMap(t, child)
	wantUpdated := map[resource.Type]map[string]string{
		resource.ClusterType:  {},
		resource.EndpointType: {},
	}
	for typ := range wantUpdated {
		for _, name := range []string{"changed", "added"} {
			wantUpdated[typ][name] = fresh[typ][name]
		}
	}
	wantRemoved := map[resource.Type][]string{resource.ClusterType: {"gone"}, resource.EndpointType: {"kept"}}
	for typ, client := range delta {
		got := client.drain(t)
		require.NotNil(t, got, "a response to the delta watch of %s", typ)
		assert.Equal(t, wantUpdated[typ], got.updated, typ)
		assert.Equal(t, wantRemoved[typ], got.removed, typ)
		assert.Nil(t, client.drain(t), "one response to the delta watch of %s", typ)
	}
}

func TestSetSnapshotDerivedReuseModeRetainsBytesOfEveryChangedType(t *testing.T) {
	f := newDerivedFixture(t, true)
	require.Len(t, f.parent.marshaled[resource.ClusterType], 3)
	require.Len(t, f.parent.marshaled[resource.EndpointType], 2)

	child := f.deriveSeveralTypes(t)
	require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, child))
	require.True(t, builtFromParent(child, f.parent), "the VersionMap of the child comes from the parent")

	assert.Len(t, child.marshaled, 2)
	for _, typ := range []resource.Type{resource.ClusterType, resource.EndpointType} {
		assert.Len(t, child.marshaled[typ], 2, typ)
		assert.NotNil(t, child.getMarshaledResource(typ, "changed"), typ)
		assert.NotNil(t, child.getMarshaledResource(typ, "added"), typ)
	}
	assert.Nil(t, child.getMarshaledResource(resource.ClusterType, "kept"), "an unchanged resource retains no bytes")

	// Responses still include every resource that a client requests.
	for _, typ := range []resource.Type{resource.ClusterType, resource.EndpointType} {
		client := newDeltaTestClient(fixtureNode, typ, nil, nil)
		client.watch(t, f.cache)
		got := client.drain(t)
		require.NotNil(t, got)
		for name, r := range child.GetResources(typ) {
			b, err := MarshalResource(r)
			require.NoError(t, err)
			assert.Equal(t, fmt.Sprintf("%x", b), got.encoded[name], "%s %s", typ, name)
		}
	}
}

// TestSetSnapshotSotwClusterChangeSendsEndpointsAfterClusters checks that SetSnapshot sends the
// Cluster response before the ClusterLoadAssignment response, on one ordered channel. The
// ClusterLoadAssignment response holds the ClusterLoadAssignment that the client requests. The
// cache has ads set to true, and the snapshot holds only the ClusterLoadAssignments that the
// client requests.
func TestSetSnapshotSotwClusterChangeSendsEndpointsAfterClusters(t *testing.T) {
	c := NewSnapshotCache(true, IDHash{}, log.NewTestLogger(t))
	edsCluster := func(altStatName string) *cluster.Cluster {
		return &cluster.Cluster{
			Name:                 "a",
			AltStatName:          altStatName,
			ClusterDiscoveryType: &cluster.Cluster_Type{Type: cluster.Cluster_EDS},
		}
	}
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{
		resource.ClusterType:  {edsCluster("")},
		resource.EndpointType: {&endpoint.ClusterLoadAssignment{ClusterName: "a"}},
	})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, parent))
	openDeltaWatch(t, c, fixtureNode) // Builds the VersionMap of the parent.

	// SetSnapshot sends the responses while it holds the lock of the cache, so the channel
	// holds both responses.
	ordered := make(chan Response, 2)
	// The test opens the ClusterLoadAssignment watch first. So the order of the responses
	// comes from the types, not from the order of the watches.
	openSotwWatch(t, c, fixtureNode, resource.EndpointType, []string{"a"}, ordered)
	openSotwWatch(t, c, fixtureNode, resource.ClusterType, nil, ordered)
	require.Empty(t, ordered)

	child, err := parent.WithChanges(map[resource.Type]ChangeSet{
		resource.ClusterType:  {Version: "2", Resources: []types.Resource{edsCluster("changed")}},
		resource.EndpointType: {Version: "2"},
	})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, child))
	require.True(t, builtFromParent(child, parent), "the VersionMap of the child comes from the parent")

	require.Len(t, ordered, 2)
	verifyResponseResources(t, ordered, resource.ClusterType, "2", "a")
	verifyResponseResources(t, ordered, resource.EndpointType, "2", "a")
}

func TestSetSnapshotFallsBackWhenChildResourcesAreEdited(t *testing.T) {
	edited := NewResources("2", []types.Resource{&endpoint.ClusterLoadAssignment{
		ClusterName: "changed",
		Policy:      &endpoint.ClusterLoadAssignment_Policy{WeightedPriorityHealth: true},
	}})
	tests := []struct {
		name             string
		edit             func(child *Snapshot)
		endpointsChanged bool
	}{
		{"replacing an unchanged type", func(child *Snapshot) { child.Resources[types.Endpoint] = edited }, true},
		{"replacing the changed type", func(child *Snapshot) {
			child.Resources[types.Cluster] = NewResources("2", []types.Resource{&cluster.Cluster{Name: "other"}})
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newDerivedFixture(t, false)
			// A wildcard watch on endpoints receives the edited endpoint resources.
			client := newDeltaTestClient(fixtureNode, resource.EndpointType, nil, nil)
			client.watch(t, f.cache)
			require.NotNil(t, client.drain(t))
			client.watch(t, f.cache)

			child := f.derive(t)
			tt.edit(child)
			require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, child))

			require.NotNil(t, child.VersionMap)
			assert.Equal(t, freshVersionMap(t, child), child.VersionMap, "edited child takes the full path")
			if tt.endpointsChanged {
				got := client.drain(t)
				require.NotNil(t, got, "the changed endpoint resource must be sent")
				assert.Equal(t, child.VersionMap[resource.EndpointType]["changed"], got.updated["changed"])
			}
		})
	}
}

// clusterSnapshot returns a snapshot of clusters with the given names. It builds the VersionMap.
func clusterSnapshot(t *testing.T, version string, names ...string) *Snapshot {
	t.Helper()
	clusters := make([]types.Resource, 0, len(names))
	for _, name := range names {
		clusters = append(clusters, &cluster.Cluster{Name: name})
	}
	snap := newClusterSnapshot(t, version, clusters...)
	require.NoError(t, snap.ConstructVersionMap())
	return snap
}

// withExtraCluster adds the cluster "extra" to the resources of s, like a caller that edits
// a snapshot before it sets the snapshot. It sets a new Items map on s.
func withExtraCluster(s *Snapshot) {
	index := GetResponseType(resource.ClusterType)
	edited := s.Resources[index]
	edited.Items = maps.Clone(edited.Items)
	edited.Items["extra"] = types.ResourceWithTTL{Resource: &cluster.Cluster{Name: "extra"}}
	s.Resources[index] = edited
}

// replacedUpdateBytes derives a child that updates "a" to a1. Then it replaces the Resources of
// the child so that they hold a2 under "a", and calls prepare on the child. It sets the child on
// a node with a delta watch, and returns the hex of the bytes that the client receives for "a".
// The cache has the reuse option when reuse is true.
func replacedUpdateBytes(t *testing.T, reuse bool, a1, a2 types.Resource, prepare func(child *Snapshot)) string {
	t.Helper()
	var opts []SnapshotCacheOption
	if reuse {
		opts = append(opts, WithReuseUnchangedResources())
	}
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t), opts...)
	parent := clusterSnapshot(t, "1", "a", "b")
	require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, parent))
	client := newDeltaTestClient(fixtureNode, resource.ClusterType, nil, nil)
	client.watch(t, c)
	require.NotNil(t, client.drain(t))
	client.watch(t, c)

	child, err := parent.WithChanges(clusterChanges("2", []types.Resource{a1}))
	require.NoError(t, err)
	child.Resources[types.Cluster] = NewResources("3", []types.Resource{a2, &cluster.Cluster{Name: "b"}})
	prepare(child)
	require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, child))

	got := client.drain(t)
	require.NotNil(t, got)
	return got.encoded["a"]
}

func TestSetSnapshotServesBytesOfTheResourcesThatTheSnapshotHolds(t *testing.T) {
	a1 := &cluster.Cluster{Name: "a", AltStatName: "one"}
	a2 := &cluster.Cluster{Name: "a", AltStatName: "two"}
	b1, err := MarshalResource(a1)
	require.NoError(t, err)
	b2, err := MarshalResource(a2)
	require.NoError(t, err)
	require.NotEqual(t, b1, b2)

	tests := []struct {
		name    string
		prepare func(child *Snapshot)
	}{
		{"the cache builds the VersionMap", func(*Snapshot) {}},
		{"the caller sets the VersionMap", func(child *Snapshot) { child.VersionMap = freshVersionMap(t, child) }},
	}
	for _, tt := range tests {
		for _, reuse := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reuse=%t", tt.name, reuse), func(t *testing.T) {
				got := replacedUpdateBytes(t, reuse, a1, a2, tt.prepare)
				assert.Equal(t, fmt.Sprintf("%x", b2), got, "the client receives the replacement resource")
				assert.NotEqual(t, fmt.Sprintf("%x", b1), got)
			})
		}
	}
}

func TestSetSnapshotInheritsVersionsWithoutBuildFromParent(t *testing.T) {
	tests := []struct {
		name string
		// setup runs after the fixture opens its delta watch, and returns the edit for the child.
		setup func(t *testing.T, f *derivedFixture) func(child *Snapshot)
	}{
		{"the child resources are edited", func(*testing.T, *derivedFixture) func(*Snapshot) { return withExtraCluster }},
		{"the node holds another snapshot", func(t *testing.T, f *derivedFixture) func(*Snapshot) {
			t.Helper()
			other := newClusterSnapshot(t, "x", f.kept, &cluster.Cluster{Name: "x"})
			require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, other))
			openDeltaWatch(t, f.cache, fixtureNode)
			return func(*Snapshot) {}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newDerivedFixture(t, true)
			edit := tt.setup(t, f)
			child := f.derive(t)
			edit(child)

			// This change breaks the immutability rule. It shows that the cache does not hash "kept" again.
			f.kept.AltStatName = "mutated"
			require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, child))
			openDeltaWatch(t, f.cache, fixtureNode) // On the full path, the next delta watch builds the VersionMap.

			require.NotNil(t, child.VersionMap)
			assert.False(t, builtFromParent(child, f.parent))
			assert.Equal(t, f.parent.VersionMap[resource.ClusterType]["kept"], child.VersionMap[resource.ClusterType]["kept"],
				"the child inherits the version of the unchanged object")
		})
	}
}

func TestSetSnapshotBuildsVersionMapAcrossHopsAndFallsBackOnSkippedLinks(t *testing.T) {
	t.Run("multi-hop", func(t *testing.T) {
		f := newDerivedFixture(t, false)
		c1 := f.derive(t)
		require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, c1))
		require.NotNil(t, c1.VersionMap, "first hop builds from the parent's map")
		c2, err := c1.WithChanges(map[resource.Type]ChangeSet{
			resource.ClusterType: {Version: "3", Resources: []types.Resource{&cluster.Cluster{Name: "again"}}, Delete: []string{"added"}},
		})
		require.NoError(t, err)
		require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, c2))
		require.NotNil(t, c2.VersionMap, "second hop builds from the first hop's map")
		assert.Equal(t, freshVersionMap(t, c2), c2.VersionMap)
		assert.NotContains(t, c2.VersionMap[resource.ClusterType], "added")
	})

	t.Run("skipped link", func(t *testing.T) {
		f := newDerivedFixture(t, false)
		c1 := f.derive(t)
		c2, err := c1.WithChanges(map[resource.Type]ChangeSet{
			resource.ClusterType: {Version: "3", Resources: []types.Resource{&cluster.Cluster{Name: "again"}}},
		})
		require.NoError(t, err)

		f.kept.AltStatName = "mutated" // Visible only if "kept" is hashed again.
		require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, c2))
		openDeltaWatch(t, f.cache, fixtureNode)
		require.NotNil(t, c2.VersionMap)
		assert.Equal(t, hashResource(t, f.kept), c2.VersionMap[resource.ClusterType]["kept"], "c1 was never set, so c2 takes the full path")
		assert.Equal(t, freshVersionMap(t, c2), c2.VersionMap)
	})
}

func TestSetSnapshotDerivedChildOnASecondNode(t *testing.T) {
	f := newDerivedFixture(t, false)
	other, err := NewSnapshot("x", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "other"}}})
	require.NoError(t, err)
	require.NoError(t, f.cache.SetSnapshot(context.Background(), "second", other))
	openDeltaWatch(t, f.cache, "second")

	child := f.derive(t)
	require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, child))
	require.NotNil(t, child.VersionMap, "built from the parent's map on the node whose current snapshot is the parent")
	built := child.VersionMap

	// On the node whose current snapshot is not the parent, the cache uses the map that it
	// already built.
	require.NoError(t, f.cache.SetSnapshot(context.Background(), "second", child))
	assert.Equal(t, freshVersionMap(t, child), child.VersionMap)
	assert.Equal(t, reflect.ValueOf(built).Pointer(), reflect.ValueOf(child.VersionMap).Pointer(), "the map is not rebuilt")

	client := newDeltaTestClient("second", resource.ClusterType, nil, nil)
	client.watch(t, f.cache)
	got := client.drain(t)
	require.NotNil(t, got)
	assert.Equal(t, child.VersionMap[resource.ClusterType], got.updated)
}

func TestSetSnapshotDerivedReuseModeRetainsOnlyUpdatedBytes(t *testing.T) {
	f := newDerivedFixture(t, true)
	// The parent was set first, so the cache keeps the marshaled bytes of all its resources.
	require.Len(t, f.parent.marshaled[resource.ClusterType], 3)

	c1 := f.derive(t)
	require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, c1))
	require.NotNil(t, c1.VersionMap)
	assert.Len(t, c1.marshaled, 1)
	assert.Len(t, c1.marshaled[resource.ClusterType], 2)
	assert.NotNil(t, c1.getMarshaledResource(resource.ClusterType, "changed"))
	assert.NotNil(t, c1.getMarshaledResource(resource.ClusterType, "added"))
	assert.Nil(t, c1.getMarshaledResource(resource.ClusterType, "kept"), "an unchanged resource retains no bytes")
	assert.Nil(t, c1.getMarshaledResource(resource.EndpointType, "kept"), "an unchanged resource retains no bytes")

	c2, err := c1.WithChanges(map[resource.Type]ChangeSet{resource.ClusterType: {Version: "3", Resources: []types.Resource{&cluster.Cluster{Name: "again"}}}})
	require.NoError(t, err)
	require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, c2))
	require.NotNil(t, c2.VersionMap)
	assert.Len(t, c2.marshaled[resource.ClusterType], 1, "bytes do not accumulate along a chain")

	// Responses still include every resource that a client requests.
	client := newDeltaTestClient(fixtureNode, resource.ClusterType, nil, nil)
	client.watch(t, f.cache)
	got := client.drain(t)
	require.NotNil(t, got)
	for name, r := range c2.GetResources(resource.ClusterType) {
		b, err := MarshalResource(r)
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf("%x", b), got.encoded[name], name)
	}
}

func TestSetSnapshotDerivedDeltaResponses(t *testing.T) {
	for _, reuse := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "reuse"}[reuse], func(t *testing.T) {
			f := newDerivedFixture(t, reuse)
			// A client that is up to date with the parent has an open watch when the derived snapshot
			// is set.
			client := newDeltaTestClient(fixtureNode, resource.ClusterType, nil, nil)
			client.watch(t, f.cache)
			require.NotNil(t, client.drain(t))
			// The server changes the map of the subscription in place, so keep a copy.
			known := maps.Clone(client.sub.ReturnedResources())
			client.watch(t, f.cache)

			child := f.derive(t)
			require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, child))
			require.True(t, builtFromParent(child, f.parent), "SetSnapshot builds the VersionMap from the parent")

			got := client.drain(t)
			require.NotNil(t, got)
			assert.ElementsMatch(t, []string{"changed", "added"}, slices.Collect(maps.Keys(got.updated)))
			assert.Equal(t, []string{"gone"}, got.removed)
			assert.Equal(t, child.VersionMap[resource.ClusterType]["changed"], got.updated["changed"])
			assert.NotEqual(t, known["changed"], got.updated["changed"])

			// A client that was up to date with the parent, and that connects after the derived
			// snapshot is set, receives the same update.
			late := newDeltaTestClient(fixtureNode, resource.ClusterType, nil, known)
			late.watch(t, f.cache)
			lateGot := late.drain(t)
			require.NotNil(t, lateGot)
			assert.Equal(t, got.updated, lateGot.updated)
			assert.Equal(t, got.removed, lateGot.removed)
		})
	}
}

func TestSetSnapshotFallsBackWhenParentResourcesWereReplaced(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	original := &cluster.Cluster{Name: "a"}
	p, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {original}})
	require.NoError(t, err)
	child, err := p.WithChanges(map[resource.Type]ChangeSet{resource.ClusterType: {Version: "2", Resources: []types.Resource{&cluster.Cluster{Name: "b"}}}})
	require.NoError(t, err)

	// The Resources of the parent are replaced after WithChanges. Then the parent is set, and
	// the cache builds its version map from the replacement.
	p.Resources[types.Cluster] = NewResources("1b", []types.Resource{&cluster.Cluster{Name: "a", AltStatName: "edited"}})
	require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, p))
	client := newDeltaTestClient(fixtureNode, resource.ClusterType, nil, nil)
	client.watch(t, c)
	first := client.drain(t)
	require.NotNil(t, first)
	client.watch(t, c)

	require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, child))
	got := client.drain(t)
	require.NotNil(t, got, "the child's original resource differs from the edited one the client has")
	assert.Equal(t, hashResource(t, original), got.updated["a"])
	assert.Contains(t, got.updated, "b")
	openDeltaWatch(t, c, fixtureNode)
	assert.Equal(t, freshVersionMap(t, child), child.VersionMap)
}

func TestSetSnapshotFallsBackWhenParentVersionMapDiffersFromItsResources(t *testing.T) {
	a := &cluster.Cluster{Name: "a"}
	tests := []struct {
		name string
		// replaced holds the Clusters that replace the Clusters of the parent after the cache
		// builds the VersionMap of the parent. That VersionMap has "a" and "b".
		replaced []types.Resource
	}{
		// The VersionMap still has "b".
		{"a name that the Resources lack", []types.Resource{a}},
		// The number of names stays the same, and the VersionMap has no entry for "added".
		{"a name that the VersionMap lacks", []types.Resource{a, &cluster.Cluster{Name: "added"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
			p, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {a, &cluster.Cluster{Name: "b"}}})
			require.NoError(t, err)
			require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, p))
			openDeltaWatch(t, c, fixtureNode) // The cache builds the VersionMap of p, which has "a" and "b".

			p.Resources[types.Cluster] = NewResources("1", tt.replaced)
			child, err := p.WithChanges(map[resource.Type]ChangeSet{
				resource.ClusterType: {Version: "2", Resources: []types.Resource{&cluster.Cluster{Name: "c"}}},
			})
			require.NoError(t, err)
			require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, child))
			openDeltaWatch(t, c, fixtureNode)

			require.NotNil(t, child.VersionMap)
			assert.False(t, builtFromParent(child, p), "the cache builds the VersionMap from all resources")
			assert.NotContains(t, child.VersionMap[resource.ClusterType], "b")
			assert.Equal(t, freshVersionMap(t, child), child.VersionMap)
		})
	}
}

func TestSetSnapshotFallsBackWhenVersionMapOfOneChangedTypeDiffers(t *testing.T) {
	clusterA := &cluster.Cluster{Name: "a"}
	claA := &endpoint.ClusterLoadAssignment{ClusterName: "a"}
	tests := []struct {
		name string
		// index is the position of the type whose Resources the test replaces in the parent.
		// replaced is the one resource of the new Resources, "a". The VersionMap of the parent
		// still has "b".
		index    types.ResponseType
		replaced types.Resource
	}{
		{"Clusters", types.Cluster, clusterA},
		{"ClusterLoadAssignments", types.Endpoint, claA},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
			p, err := NewSnapshot("1", map[resource.Type][]types.Resource{
				resource.ClusterType:  {clusterA, &cluster.Cluster{Name: "b"}},
				resource.EndpointType: {claA, &endpoint.ClusterLoadAssignment{ClusterName: "b"}},
			})
			require.NoError(t, err)
			require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, p))
			openDeltaWatch(t, c, fixtureNode) // The cache builds the VersionMap of p.

			p.Resources[tt.index] = NewResources("1", []types.Resource{tt.replaced})
			child, err := p.WithChanges(map[resource.Type]ChangeSet{
				resource.ClusterType:  {Version: "2", Resources: []types.Resource{&cluster.Cluster{Name: "c"}}},
				resource.EndpointType: {Version: "2", Resources: []types.Resource{&endpoint.ClusterLoadAssignment{ClusterName: "c"}}},
			})
			require.NoError(t, err)
			require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, child))
			openDeltaWatch(t, c, fixtureNode)

			require.NotNil(t, child.VersionMap)
			assert.False(t, builtFromParent(child, p), "the cache builds the VersionMap from all resources")
			assert.Equal(t, freshVersionMap(t, child), child.VersionMap)
		})
	}
}

func TestSetSnapshotDerivedWithDeltaWatchOfUnknownType(t *testing.T) {
	f := newDerivedFixture(t, false)
	client := newDeltaTestClient(fixtureNode, unknownTypeURL, nil, nil)
	client.watch(t, f.cache)
	client.drain(t)
	client.watch(t, f.cache)

	child := f.derive(t)
	require.NotPanics(t, func() {
		require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, child))
	})
	require.True(t, builtFromParent(child, f.parent), "the VersionMap of the child comes from the parent")
	assert.Nil(t, client.drain(t), "a derived snapshot changes no resource of an unknown type")
}
