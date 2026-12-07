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
	"google.golang.org/protobuf/types/known/durationpb"

	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

func TestWithChangesLeavesParentDeepEqual(t *testing.T) {
	build := func() *Snapshot {
		s, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a"}}})
		require.NoError(t, err)
		return s
	}
	a, b := build(), build()
	assert.True(t, reflect.DeepEqual(a, b), "separately built equal snapshots must be DeepEqual")

	_, err := a.WithChanges(resource.ClusterType, "2", []types.Resource{&cluster.Cluster{Name: "b"}}, nil)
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
	child, err := parent.WithChanges(resource.ClusterType, "2", []types.Resource{added}, []string{"gone"})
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
	assert.Equal(t, resource.ClusterType, child.changes.typeURL)
	assert.Equal(t, []string{"gone"}, child.changes.deleted)
	assert.Contains(t, child.changes.versions, "added")
}

func TestWithChangesVersionsUpdatedResources(t *testing.T) {
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a"}}})
	require.NoError(t, err)

	same := &cluster.Cluster{Name: "a"} // byte-identical content, new object
	child, err := parent.WithChanges(resource.ClusterType, "2", []types.Resource{same}, nil)
	require.NoError(t, err)
	assert.Equal(t, hashResource(t, same), child.changes.versions["a"])
	assert.Equal(t, hashResource(t, &cluster.Cluster{Name: "a"}), child.changes.versions["a"], "identical content keeps an identical version")

	b, err := MarshalResource(same)
	require.NoError(t, err)
	assert.Equal(t, b, child.changes.marshaled["a"])
}

func TestWithChangesDoesNotAliasToDelete(t *testing.T) {
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a"}}})
	require.NoError(t, err)
	toDelete := []string{"a"}
	child, err := parent.WithChanges(resource.ClusterType, "2", nil, toDelete)
	require.NoError(t, err)
	toDelete[0] = "other"
	assert.Equal(t, []string{"a"}, child.changes.deleted)
}

func TestWithChangesFromCopyRecordsTheCopy(t *testing.T) {
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a"}}})
	require.NoError(t, err)
	child, err := parent.WithChanges(resource.ClusterType, "2", []types.Resource{&cluster.Cluster{Name: "b"}}, nil)
	require.NoError(t, err)

	// A by-value copy is a different snapshot from its source.
	parentCopy := *parent
	grandchild, err := parentCopy.WithChanges(resource.ClusterType, "3", nil, []string{"a"})
	require.NoError(t, err)
	assert.Same(t, &parentCopy, grandchild.changes.parent.Value())
	assert.NotSame(t, parent, grandchild.changes.parent.Value())
	assert.Same(t, parent, child.changes.parent.Value())
}

func TestWithChangesWithTTLsKeepsTTL(t *testing.T) {
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{})
	require.NoError(t, err)
	ttl := 5 * time.Second
	child, err := parent.WithChangesWithTTLs(resource.ClusterType, "2",
		[]types.ResourceWithTTL{{Resource: &cluster.Cluster{Name: "a"}, TTL: &ttl}}, nil)
	require.NoError(t, err)
	got := child.GetResourcesAndTTL(resource.ClusterType)["a"]
	require.NotNil(t, got.TTL)
	assert.Equal(t, ttl, *got.TTL)
}

func TestWithChangesErrors(t *testing.T) {
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a"}}})
	require.NoError(t, err)

	_, err = parent.WithChanges("type.googleapis.com/unknown", "2", nil, nil)
	require.Error(t, err)

	_, err = parent.WithChanges(resource.ClusterType, "2", []types.Resource{&cluster.Cluster{Name: "a"}}, []string{"a"})
	require.Error(t, err)

	_, err = parent.WithChanges(resource.ClusterType, "2", []types.Resource{nil}, nil)
	require.Error(t, err)

	var nilSnap *Snapshot
	_, err = nilSnap.WithChanges(resource.ClusterType, "2", nil, nil)
	require.Error(t, err)

	// WithChanges ignores a name in toDelete that is not in the snapshot.
	child, err := parent.WithChanges(resource.ClusterType, "2", nil, []string{"missing"})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"a"}, slices.Collect(maps.Keys(child.GetResources(resource.ClusterType))))
}

func TestWithChangesFromLiteralAndEmptyType(t *testing.T) {
	parent := &Snapshot{} // built as a struct literal: no items
	child, err := parent.WithChanges(resource.ClusterType, "1", []types.Resource{&cluster.Cluster{Name: "a"}}, nil)
	require.NoError(t, err)
	assert.Same(t, parent, child.changes.parent.Value())
	assert.ElementsMatch(t, []string{"a"}, slices.Collect(maps.Keys(child.GetResources(resource.ClusterType))))
	assert.Nil(t, parent.Resources[types.Cluster].Items)
}

func TestWithChangesChains(t *testing.T) {
	first, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a"}}})
	require.NoError(t, err)
	second, err := first.WithChanges(resource.ClusterType, "2", []types.Resource{&cluster.Cluster{Name: "b"}}, nil)
	require.NoError(t, err)
	third, err := second.WithChanges(resource.ClusterType, "3", nil, []string{"a"})
	require.NoError(t, err)
	assert.Same(t, second, third.changes.parent.Value())
	assert.ElementsMatch(t, []string{"b"}, slices.Collect(maps.Keys(third.GetResources(resource.ClusterType))))
	assert.ElementsMatch(t, []string{"a", "b"}, slices.Collect(maps.Keys(second.GetResources(resource.ClusterType))))
}

func TestWithChangesDoesNotRetainParent(t *testing.T) {
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a", ConnectTimeout: durationpb.New(time.Second)}}})
	require.NoError(t, err)
	child, err := parent.WithChanges(resource.ClusterType, "2", nil, []string{"a"})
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

			child, err := parent.WithChanges(resource.ClusterType, "2",
				[]types.Resource{&cluster.Cluster{Name: "added"}}, []string{"gone"})
			require.NoError(t, err)
			require.NoError(t, c.SetSnapshot(context.Background(), node, child))
			require.NotNil(t, child.VersionMap, "SetSnapshot must build the child's map from the parent's")

			assert.Equal(t, keptVersion, child.VersionMap[resource.ClusterType]["kept"], "unchanged resource keeps its version")
			assert.Equal(t, child.changes.versions["added"], child.VersionMap[resource.ClusterType]["added"])
			assert.NotContains(t, child.VersionMap[resource.ClusterType], "gone")
			assert.Equal(t, parent.VersionMap[resource.EndpointType], child.VersionMap[resource.EndpointType])

			// The version map of the parent is unchanged.
			assert.Contains(t, parent.VersionMap[resource.ClusterType], "gone")
			assert.NotContains(t, parent.VersionMap[resource.ClusterType], "added")

			if reuse {
				assert.Equal(t, child.changes.marshaled["added"], child.getMarshaledResource(resource.ClusterType, "added"))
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

	child, err := parent.WithChanges(resource.ClusterType, "2",
		[]types.Resource{&cluster.Cluster{Name: "b", AltStatName: "new"}, &cluster.Cluster{Name: "c"}}, []string{"a"})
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
	child, err := parent.WithChanges(resource.ClusterType, "2", []types.Resource{&cluster.Cluster{Name: "added"}}, nil)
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
	child, err := parent.WithChanges(resource.ClusterType, "2", []types.Resource{&cluster.Cluster{Name: "b"}}, nil)
	require.NoError(t, err)

	parentCopy := *parent
	parentCopy.Resources[types.Cluster] = NewResources("1", []types.Resource{&cluster.Cluster{Name: "a", AltStatName: "edited"}})
	require.NoError(t, c.SetSnapshot(context.Background(), "n", &parentCopy))
	openDeltaWatch(t, c, "n")
	require.NoError(t, c.SetSnapshot(context.Background(), "n", child))
	openDeltaWatch(t, c, "n")
	assert.Equal(t, freshVersionMap(t, child), child.VersionMap, "a copy of the parent is not the parent")

	c2 := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	require.NoError(t, c2.SetSnapshot(context.Background(), "n", parent))
	openDeltaWatch(t, c2, "n")
	childCopy := *child
	childCopy.VersionMap = nil // The child's map was built by the first node.
	childCopy.Resources[types.Cluster] = NewResources("2", []types.Resource{&cluster.Cluster{Name: "a"}, &cluster.Cluster{Name: "b", AltStatName: "edited"}})
	require.NoError(t, c2.SetSnapshot(context.Background(), "n", &childCopy))
	openDeltaWatch(t, c2, "n")
	assert.Equal(t, freshVersionMap(t, &childCopy), childCopy.VersionMap, "an edited copy of the child must not use the parent's map")

	// An unedited copy of the derived snapshot has the same Resources. Thus, building its map
	// from the parent's map is correct.
	c3 := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	require.NoError(t, c3.SetSnapshot(context.Background(), "n", parent))
	openDeltaWatch(t, c3, "n")
	plainCopy := *child
	plainCopy.VersionMap = nil
	require.NoError(t, c3.SetSnapshot(context.Background(), "n", &plainCopy))
	require.NotNil(t, plainCopy.VersionMap, "an unedited copy of the child uses the parent's map")
	assert.Equal(t, freshVersionMap(t, &plainCopy), plainCopy.VersionMap)
}

func TestSetSnapshotBuildsVersionMapFromLiteralParent(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	parent := &Snapshot{}
	parent.Resources[types.Cluster] = NewResources("1", []types.Resource{&cluster.Cluster{Name: "a"}})
	require.NoError(t, c.SetSnapshot(context.Background(), "n", parent))
	openDeltaWatch(t, c, "n")

	child, err := parent.WithChanges(resource.ClusterType, "2", []types.Resource{&cluster.Cluster{Name: "b"}}, nil)
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), "n", child))
	require.NotNil(t, child.VersionMap)
	assert.Equal(t, parent.VersionMap[resource.ClusterType]["a"], child.VersionMap[resource.ClusterType]["a"])
}

func TestSetSnapshotFallsBackWhenParentMapNotBuilt(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a"}}})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), "n", parent)) // no delta watch: parent map stays nil
	require.Nil(t, parent.VersionMap)

	child, err := parent.WithChanges(resource.ClusterType, "2", nil, nil)
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), "n", child))
	assert.Nil(t, child.VersionMap, "with no parent map and no delta watch the child stays lazy, as today")
}

func TestWithChangesConcurrentWithCache(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t), WithReuseUnchangedResources())
	parent, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {&cluster.Cluster{Name: "a"}}})
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Go(func() {
		for range 200 {
			_, err := parent.WithChanges(resource.ClusterType, "2", []types.Resource{&cluster.Cluster{Name: "b"}}, nil)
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

const fixtureNode = "n"

func newDerivedFixture(t *testing.T, reuse bool) *derivedFixture {
	t.Helper()
	var opts []SnapshotCacheOption
	if reuse {
		opts = append(opts, WithReuseUnchangedResources())
	}
	f := &derivedFixture{
		cache: NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t), opts...),
		kept:  &cluster.Cluster{Name: "kept"},
	}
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
	child, err := f.parent.WithChanges(resource.ClusterType, "2",
		[]types.Resource{&cluster.Cluster{Name: "changed", AltStatName: "new"}, &cluster.Cluster{Name: "added"}}, []string{"gone"})
	require.NoError(t, err)
	return child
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

func TestSetSnapshotBuildsVersionMapAcrossHopsAndFallsBackOnSkippedLinks(t *testing.T) {
	t.Run("multi-hop", func(t *testing.T) {
		f := newDerivedFixture(t, false)
		c1 := f.derive(t)
		require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, c1))
		require.NotNil(t, c1.VersionMap, "first hop builds from the parent's map")
		c2, err := c1.WithChanges(resource.ClusterType, "3", []types.Resource{&cluster.Cluster{Name: "again"}}, []string{"added"})
		require.NoError(t, err)
		require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, c2))
		require.NotNil(t, c2.VersionMap, "second hop builds from the first hop's map")
		assert.Equal(t, freshVersionMap(t, c2), c2.VersionMap)
		assert.NotContains(t, c2.VersionMap[resource.ClusterType], "added")
	})

	t.Run("skipped link", func(t *testing.T) {
		f := newDerivedFixture(t, false)
		c1 := f.derive(t)
		c2, err := c1.WithChanges(resource.ClusterType, "3", []types.Resource{&cluster.Cluster{Name: "again"}}, nil)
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

	c2, err := c1.WithChanges(resource.ClusterType, "3", []types.Resource{&cluster.Cluster{Name: "again"}}, nil)
	require.NoError(t, err)
	require.NoError(t, f.cache.SetSnapshot(context.Background(), fixtureNode, c2))
	require.NotNil(t, c2.VersionMap)
	assert.Len(t, c2.marshaled[resource.ClusterType], 1, "bytes do not accumulate along a chain")

	// Responses still include every resource a client asks for.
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
			require.NotNil(t, child.VersionMap, "SetSnapshot builds the version map from the parent's")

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
	child, err := p.WithChanges(resource.ClusterType, "2", []types.Resource{&cluster.Cluster{Name: "b"}}, nil)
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

func TestSetSnapshotFallsBackWhenParentVersionMapHasExtraNames(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	a := &cluster.Cluster{Name: "a"}
	p, err := NewSnapshot("1", map[resource.Type][]types.Resource{resource.ClusterType: {a, &cluster.Cluster{Name: "b"}}})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, p))
	openDeltaWatch(t, c, fixtureNode) // The cache builds the VersionMap of p, which has "a" and "b".

	// Replace the Resources of p after the cache builds its VersionMap. Remove "b", and keep
	// the same object for "a". The VersionMap of p still has "b".
	p.Resources[types.Cluster] = NewResources("1", []types.Resource{a})
	child, err := p.WithChanges(resource.ClusterType, "2", []types.Resource{&cluster.Cluster{Name: "c"}}, nil)
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), fixtureNode, child))
	openDeltaWatch(t, c, fixtureNode)

	require.NotNil(t, child.VersionMap)
	assert.NotContains(t, child.VersionMap[resource.ClusterType], "b")
	assert.Equal(t, freshVersionMap(t, child), child.VersionMap)
}
