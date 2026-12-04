package cache

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"runtime"
	"strconv"
	"testing"
	"weak"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

// clusterSnapshot returns a snapshot of clusters with the given names. It builds the VersionMap.
func clusterSnapshot(t *testing.T, version string, names ...string) *Snapshot {
	t.Helper()
	clusters := make([]types.Resource, 0, len(names))
	for _, name := range names {
		clusters = append(clusters, diffResource(resource.ClusterType, name, 0))
	}
	snap := newClusterSnapshot(t, version, clusters...)
	require.NoError(t, snap.ConstructVersionMap())
	return snap
}

func clusterWatch(sub Subscription) DeltaResponseWatch {
	return DeltaResponseWatch{
		Request:      &DeltaRequest{Node: &core.Node{Id: "n"}, TypeUrl: resource.ClusterType, ResponseNonce: "1"},
		subscription: sub,
	}
}

func TestDeltaResponseReturnedResourcesChanges(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	first := clusterSnapshot(t, "1", "a", "b")
	require.NoError(t, c.SetSnapshot(context.Background(), "n", first))

	client := newDeltaTestClient("n", resource.ClusterType, nil, nil)
	client.watch(t, c)
	require.NotNil(t, client.drain(t))
	client.watch(t, c)

	next, err := first.WithChanges(resource.ClusterType, "2", []types.Resource{diffResource(resource.ClusterType, "a", 1)}, []string{"b"})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), "n", next))

	resp := <-client.ch
	raw, ok := resp.(*RawDeltaResponse)
	require.True(t, ok)
	updated, removed, snapshot, ok := raw.ReturnedResourcesChanges()
	require.True(t, ok)
	assert.Equal(t, map[string]string{"a": next.GetVersionMap(resource.ClusterType)["a"]}, updated)
	assert.Equal(t, []string{"b"}, removed)
	assert.Equal(t, next.deltaRef(), snapshot)
}

func TestDeltaResponseWithoutChangesInfo(t *testing.T) {
	resp := NewTestRawDeltaResponse(&DeltaRequest{}, "1", nil, nil, map[string]string{"a": "1"})
	_, _, _, ok := resp.ReturnedResourcesChanges()
	assert.False(t, ok)
	assert.Equal(t, map[string]string{"a": "1"}, resp.GetReturnedResources())
}

func TestDeltaResponseNoCloneWhenNothingToSend(t *testing.T) {
	allocs := func(n int) float64 {
		names := make([]string, n)
		for i := range names {
			names[i] = "r" + strconv.Itoa(i)
		}
		snap := clusterSnapshot(t, "1", names...)
		known := maps.Clone(snap.GetVersionMap(resource.ClusterType))
		sub := stream.NewDeltaSubscription(nil, nil, known, true)
		watch := clusterWatch(&sub)
		ref := snap.deltaRef()
		require.Nil(t, createDeltaResponse(snap, ref, watch, false))
		return testing.AllocsPerRun(20, func() {
			if createDeltaResponse(snap, ref, watch, false) != nil {
				t.Fatal("unexpected response")
			}
		})
	}
	small, large := allocs(1000), allocs(10000)
	assert.Equal(t, small, large, "allocations must not depend on the number of names")
	assert.Zero(t, small, "a delta watch with nothing to send must not allocate")
}

func TestDeltaResponseDedupesWildcardAndExplicitName(t *testing.T) {
	snap := clusterSnapshot(t, "2", "a", "b")
	sub := stream.NewDeltaSubscription([]string{"*", "a"}, nil, map[string]string{"a": "old", "b": snap.GetVersionMap(resource.ClusterType)["b"]}, true)
	require.True(t, sub.IsWildcard())

	resp := createDeltaResponse(snap, snap.deltaRef(), clusterWatch(&sub), false)
	require.NotNil(t, resp)
	assert.Equal(t, []string{"a"}, getCachedResourceNames(resp.resources))
}

func TestDeltaResponseEagerWithoutReturnedSnapshot(t *testing.T) {
	snap := clusterSnapshot(t, "2", "a", "b")
	versions := snap.GetVersionMap(resource.ClusterType)
	sub := stream.NewDeltaSubscription([]string{"a", "b"}, nil, nil, true)
	// The subscription owns its map, and it has no returned snapshot.
	sub.ApplyReturnedResources(map[string]string{"a": "old", "b": versions["b"]}, nil, nil)

	resp := createDeltaResponse(snap, snap.deltaRef(), clusterWatch(&sub), false)
	require.NotNil(t, resp)
	assert.Nil(t, resp.baseReturned, "the response must not keep the map of the subscription")
	assert.NotNil(t, resp.returnedResources, "the response must hold its own map")

	// A later change of the subscription must not change the response.
	sub.UpdateResourceSubscriptions(nil, []string{"b"})
	assert.Equal(t, map[string]string{"a": versions["a"], "b": versions["b"]}, resp.GetReturnedResources())
}

func TestDeltaResponseLazyWithReturnedSnapshot(t *testing.T) {
	snap := clusterSnapshot(t, "2", "a", "b")
	versions := snap.GetVersionMap(resource.ClusterType)
	sub := stream.NewDeltaSubscription(nil, nil, nil, true)
	sub.ApplyReturnedResources(map[string]string{"a": "old", "b": versions["b"], "c": "old"}, nil, snap.deltaRef())

	resp := createDeltaResponse(snap, snap.deltaRef(), clusterWatch(&sub), false)
	require.NotNil(t, resp)
	assert.Nil(t, resp.returnedResources, "the response must not build the map before a caller asks")
	assert.Equal(t, reflect.ValueOf(sub.ReturnedResources()).Pointer(), reflect.ValueOf(resp.baseReturned).Pointer(),
		"the response must keep the map of the subscription")

	want := map[string]string{"a": versions["a"], "b": versions["b"]}
	first := resp.GetReturnedResources()
	assert.Equal(t, want, first)
	second := resp.GetReturnedResources()
	assert.Equal(t, reflect.ValueOf(first).Pointer(), reflect.ValueOf(second).Pointer(), "both calls must return the same map")
	assert.Equal(t, "old", sub.ReturnedResources()["c"], "the cache must not change the subscription")
}

func TestSnapshotStructCopyGetsOwnRef(t *testing.T) {
	s1 := clusterSnapshot(t, "1", "a")
	ref1 := s1.deltaRef()
	s2 := *s1
	ref2 := s2.deltaRef()
	assert.NotEqual(t, ref1, ref2)
	assert.Equal(t, ref1, s1.deltaRef(), "the original must keep its value")
	assert.Equal(t, ref2, s2.deltaRef())
}

func TestSnapshotCopyDoesNotOwnVersionMap(t *testing.T) {
	s1 := &Snapshot{}
	require.NoError(t, s1.ConstructVersionMap())
	s2 := *s1
	assert.True(t, s1.ownsVersionMap())
	assert.False(t, s2.ownsVersionMap())

	s2.VersionMap = nil
	require.NoError(t, s2.ConstructVersionMap())
	assert.True(t, s2.ownsVersionMap())
}

// otherTypeSubscription is a DeltaSubscription that returns a snapshot value of a
// type that the cache does not know.
type otherTypeSubscription struct {
	stream.Subscription
	value any
}

func (s otherTypeSubscription) ReturnedSnapshot() any { return s.value }

func TestReturnedSnapshotOfOtherTypeIsIgnored(t *testing.T) {
	for name, value := range map[string]any{"not comparable": []int{1}, "string": "x"} {
		t.Run(name, func(t *testing.T) {
			c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
			first := clusterSnapshot(t, "1", "a", "b")
			require.NoError(t, c.SetSnapshot(context.Background(), "n", first))

			base := stream.NewDeltaSubscription(nil, nil, nil, true)
			base.ApplyReturnedResources(maps.Clone(first.GetVersionMap(resource.ClusterType)), nil, nil)
			sub := otherTypeSubscription{Subscription: base, value: value}

			ch := make(chan DeltaResponse, 2)
			req := &DeltaRequest{Node: &core.Node{Id: "n"}, TypeUrl: resource.ClusterType, ResponseNonce: "1"}
			cancel, err := c.CreateDeltaWatch(req, sub, ch)
			require.NoError(t, err)
			t.Cleanup(cancel)
			require.Empty(t, ch, "the client is up to date")

			next, err := first.WithChanges(resource.ClusterType, "2", []types.Resource{diffResource(resource.ClusterType, "a", 1)}, nil)
			require.NoError(t, err)
			require.NoError(t, c.SetSnapshot(context.Background(), "n", next))

			require.Len(t, ch, 1)
			out := mustDeltaOutcome(<-ch)
			assert.Equal(t, map[string]string{"a": next.GetVersionMap(resource.ClusterType)["a"]}, out.updated)
			assert.Empty(t, out.removed)
		})
	}
}

// request sends a request to the cache and to the reference model. The snapshot is the
// snapshot that the node has, or nil.
func (c *diffClient) request(t *testing.T, cache SnapshotCache, snapshot ResourceSnapshot) {
	t.Helper()
	c.real.request(t, cache, false)
	c.reference.request(withVersionMap(t, snapshot))
}

// withVersionMap builds the VersionMap of the snapshot, like the cache does, and returns it.
// It returns nil for a nil snapshot.
func withVersionMap(t *testing.T, snapshot ResourceSnapshot) ResourceSnapshot {
	t.Helper()
	if snapshot == nil {
		return nil
	}
	require.NoError(t, snapshot.ConstructVersionMap())
	return snapshot
}

// setSnapshot sets the snapshot on the node and checks the response of each client on the
// node against the reference model. It returns the outcome of each client.
func setSnapshot(t *testing.T, cache SnapshotCache, node string, snapshot ResourceSnapshot, clients ...*diffClient) []*deltaOutcome {
	t.Helper()
	require.NoError(t, cache.SetSnapshot(context.Background(), node, snapshot))
	out := make([]*deltaOutcome, len(clients))
	for i, c := range clients {
		c.reference.onSnapshot(withVersionMap(t, snapshot))
		out[i] = c.compare(t, fmt.Sprintf("client %d after set", i))
	}
	return out
}

// settled opens the client at the snapshot, checks the first response, and sends the ACK
// so that the cache has an open watch for the client.
func (c *diffClient) settled(t *testing.T, cache SnapshotCache, snapshot ResourceSnapshot) {
	t.Helper()
	c.request(t, cache, snapshot)
	c.compare(t, "first response")
	c.request(t, cache, snapshot)
	require.Nil(t, c.compare(t, "ack"))
}

// withExtraCluster adds the cluster "extra" to the resources of s, like a caller that edits
// a snapshot before it sets the snapshot. It gives s its own Items map.
func withExtraCluster(s *Snapshot) {
	index := GetResponseType(resource.ClusterType)
	edited := s.Resources[index]
	edited.Items = maps.Clone(edited.Items)
	edited.Items["extra"] = types.ResourceWithTTL{Resource: diffResource(resource.ClusterType, "extra", 0)}
	s.Resources[index] = edited
}

func updateOf(name string, gen int) []types.Resource {
	return []types.Resource{diffResource(resource.ClusterType, name, gen)}
}

func numberedNames(n int) []string {
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("r%04d", i)
	}
	return names
}

func TestDeltaUpdateFromDiffUsesChangedNames(t *testing.T) {
	cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	base := clusterSnapshot(t, "1", numberedNames(1000)...)
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", base))
	client := newDiffClient("n", resource.ClusterType, nil, nil)
	client.settled(t, cache, base)

	next, err := base.WithChanges(resource.ClusterType, "2",
		[]types.Resource{diffResource(resource.ClusterType, "r0001", 1), diffResource(resource.ClusterType, "r0002", 1)},
		[]string{"r0003"})
	require.NoError(t, err)
	got := setSnapshot(t, cache, "n", next, client)[0]

	require.NotNil(t, got)
	assert.Len(t, got.updated, 2)
	assert.Equal(t, []string{"r0003"}, got.removed)
	assert.EqualValues(t, 1, acksFromDiff(cache), "the cache checks one ACK with a diff: the ACK that settled the client")
	assert.EqualValues(t, 1, updatesFromDiff(cache))
}

func TestDeltaUpdateFromDiffRemovalOnly(t *testing.T) {
	cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	base := clusterSnapshot(t, "1", "a", "b", "c")
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", base))
	subscribedToB := newDiffClient("n", resource.ClusterType, []string{"a", "b"}, nil)
	notSubscribed := newDiffClient("n", resource.ClusterType, []string{"a"}, nil)
	subscribedToB.settled(t, cache, base)
	notSubscribed.settled(t, cache, base)

	next, err := base.WithChanges(resource.ClusterType, "2", nil, []string{"b"})
	require.NoError(t, err)
	got := setSnapshot(t, cache, "n", next, subscribedToB, notSubscribed)

	require.NotNil(t, got[0])
	assert.Equal(t, []string{"b"}, got[0].removed)
	assert.Empty(t, got[0].updated)
	assert.Nil(t, got[1], "a watch that does not name the deleted resource stays open")
	assert.Equal(t, 1, cache.GetStatusInfo("n").GetNumDeltaWatches())
	update := updatesFromDiff(cache)
	assert.EqualValues(t, 2, update)
}

func TestDeltaUpdateFromDiffSendsNewlySubscribedName(t *testing.T) {
	cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	base := clusterSnapshot(t, "1", "a", "b")
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", base))
	client := newDiffClient("n", resource.ClusterType, []string{"a", "later"}, nil)
	client.settled(t, cache, base)

	next, err := base.WithChanges(resource.ClusterType, "2", updateOf("later", 0), nil)
	require.NoError(t, err)
	got := setSnapshot(t, cache, "n", next, client)[0]

	require.NotNil(t, got)
	assert.Contains(t, got.updated, "later")
	assert.Len(t, got.updated, 1)
	update := updatesFromDiff(cache)
	assert.EqualValues(t, 1, update)
}

func TestDeltaDiffSharedAcrossNodes(t *testing.T) {
	const nodes = 50
	cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	prev := clusterSnapshot(t, "1", numberedNames(100)...)
	clients := make([]*diffClient, nodes)
	for i := range clients {
		node := fmt.Sprintf("n%d", i)
		require.NoError(t, cache.SetSnapshot(context.Background(), node, prev))
		clients[i] = newDiffClient(node, resource.ClusterType, nil, nil)
		clients[i].settled(t, cache, prev)
	}

	next, err := prev.WithChanges(resource.ClusterType, "2", updateOf("r0001", 1), []string{"r0002"})
	require.NoError(t, err)
	for i, c := range clients {
		got := setSnapshot(t, cache, c.real.node, next, c)[0]
		require.NotNil(t, got, "node %d", i)
	}

	assert.Len(t, next.delta.diffs, 1, "the cache must compute the diff of one type one time")
	update := updatesFromDiff(cache)
	assert.EqualValues(t, nodes, update)
}

func TestDeltaDiffBoundEvictsOldestPrev(t *testing.T) {
	const prevs = 20
	cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	prevSnapshots := make([]*Snapshot, prevs)
	for i := range prevSnapshots {
		prevSnapshots[i] = clusterSnapshot(t, "1", append(numberedNames(5), fmt.Sprintf("only%d", i))...)
	}
	next := clusterSnapshot(t, "2", numberedNames(5)...)
	require.Greater(t, prevs, maxSnapshotDiffs)

	// The second round has nodes whose prev diff the first round evicted.
	var clients []*diffClient
	for i := range 2 * prevs {
		node := fmt.Sprintf("n%d", i)
		require.NoError(t, cache.SetSnapshot(context.Background(), node, prevSnapshots[i%prevs]))
		c := newDiffClient(node, resource.ClusterType, nil, nil)
		c.settled(t, cache, prevSnapshots[i%prevs])
		clients = append(clients, c)
	}
	for i, c := range clients {
		got := setSnapshot(t, cache, c.real.node, next, c)[0]
		require.NotNil(t, got, "node %d", i)
		assert.Equal(t, []string{fmt.Sprintf("only%d", i%prevs)}, got.removed)
		assert.LessOrEqual(t, len(next.delta.diffs), maxSnapshotDiffs)
		if i != prevs-1 {
			continue
		}
		// After one node for each prev, the cache keeps the diffs of the newest
		// maxSnapshotDiffs prevs.
		for j, prev := range prevSnapshots {
			kept := next.delta.storedDiff(prev.deltaRef()) != nil
			assert.Equal(t, j >= prevs-maxSnapshotDiffs, kept, "diff of prev %d", j)
		}
	}
}

func TestDeltaWatchNotReachedBySetSnapshotFallsBack(t *testing.T) {
	// ADS orders the watches by type, so the cluster watch is first.
	cache := NewSnapshotCache(true, IDHash{}, log.NewTestLogger(t))
	build := func(version string, clusterGen, endpointGen int) *Snapshot {
		snap, err := NewSnapshot(version, map[resource.Type][]types.Resource{
			resource.ClusterType:  {diffResource(resource.ClusterType, "c", clusterGen)},
			resource.EndpointType: {diffResource(resource.EndpointType, "e", endpointGen)},
		})
		require.NoError(t, err)
		return snap
	}
	first := build("1", 0, 0)
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", first))
	require.NoError(t, first.ConstructVersionMap())

	// The cluster watch has a channel that nobody reads.
	blocked := stream.NewDeltaSubscription(nil, nil, maps.Clone(first.GetVersionMap(resource.ClusterType)), true)
	cancelBlocked, err := cache.CreateDeltaWatch(
		&DeltaRequest{Node: &core.Node{Id: "n"}, TypeUrl: resource.ClusterType, ResponseNonce: "1"}, &blocked, make(chan DeltaResponse),
	)
	require.NoError(t, err)

	endpoints := newDiffClient("n", resource.EndpointType, nil, nil)
	endpoints.settled(t, cache, first)

	second := build("2", 1, 1)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, cache.SetSnapshot(ctx, "n", second), context.Canceled)
	require.Nil(t, endpoints.real.drain(t))
	before := updatesFromDiff(cache)

	cancelBlocked()
	third := build("3", 2, 2)
	got := setSnapshot(t, cache, "n", third, endpoints)[0]
	require.NotNil(t, got)
	assert.Contains(t, got.updated, "e")
	after := updatesFromDiff(cache)
	assert.Equal(t, before, after, "the endpoint watch is two snapshots behind, so the cache must compare all resources")
}

func TestDeltaChangesIgnoredWhenResourcesEditedAfterWithChanges(t *testing.T) {
	cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	base := clusterSnapshot(t, "1", "a", "b")
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", base))
	client := newDiffClient("n", resource.ClusterType, nil, nil)
	client.settled(t, cache, base)

	next, err := base.WithChanges(resource.ClusterType, "2", updateOf("a", 1), nil)
	require.NoError(t, err)
	withExtraCluster(next)

	got := setSnapshot(t, cache, "n", next, client)[0]
	require.NotNil(t, got)
	assert.Contains(t, got.updated, "extra")
	assert.Contains(t, got.updated, "a")
}

func TestDeltaStructCopyMatrix(t *testing.T) {
	t.Parallel()
	for mask := range 64 {
		copyBeforeSet := mask&1 != 0
		mapBuilt := mask&2 != 0
		refAssigned := mask&4 != 0
		copyNilMap := mask&8 != 0
		copyEdited := mask&16 != 0
		skipFresh := mask&32 != 0
		name := fmt.Sprintf("copyBeforeSet=%t,mapBuilt=%t,refAssigned=%t,copyNilMap=%t,copyEdited=%t,skipFresh=%t",
			copyBeforeSet, mapBuilt, refAssigned, copyNilMap, copyEdited, skipFresh)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
			parent := clusterSnapshot(t, "1", "a", "b", "c")
			for _, node := range []string{"a", "b"} {
				require.NoError(t, cache.SetSnapshot(context.Background(), node, parent))
			}
			atParent := newDiffClient("a", resource.ClusterType, nil, nil)
			atParent.settled(t, cache, parent)
			original := newDiffClient("b", resource.ClusterType, nil, nil)
			original.settled(t, cache, parent)
			fresh := newDiffClient("x", resource.ClusterType, nil, nil)
			fresh.request(t, cache, nil)

			orig, err := parent.WithChanges(resource.ClusterType, "2", updateOf("a", 1), []string{"c"})
			require.NoError(t, err)
			if mapBuilt {
				require.NoError(t, orig.ConstructVersionMap())
			}
			if refAssigned {
				orig.deltaRef()
			}
			var cp Snapshot
			makeCopy := func() {
				cp = *orig
				if copyNilMap {
					cp.VersionMap = nil
				}
				if copyEdited {
					withExtraCluster(&cp)
				}
			}
			if copyBeforeSet {
				makeCopy()
			}
			setSnapshot(t, cache, "b", orig, original)
			if !copyBeforeSet {
				makeCopy()
			}
			// Without the set on a node with no snapshot, the copy goes first to a node at
			// the parent.
			if !skipFresh {
				setSnapshot(t, cache, "x", &cp, fresh)
			}
			setSnapshot(t, cache, "a", &cp, atParent)
		})
	}
}

func TestDeltaSameSnapshotSetAgainNoDiff(t *testing.T) {
	cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	snap := clusterSnapshot(t, "1", "a", "b")
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", snap))
	client := newDiffClient("n", resource.ClusterType, nil, nil)
	client.settled(t, cache, snap)

	for range 2 {
		require.Nil(t, setSnapshot(t, cache, "n", snap, client)[0])
	}
	require.NotNil(t, snap.delta)
	assert.Empty(t, snap.delta.diffs)
	assert.Equal(t, 1, cache.GetStatusInfo("n").GetNumDeltaWatches())
}

func TestSnapshotChangedNames(t *testing.T) {
	base := clusterSnapshot(t, "1", "a", "b", "c")
	require.NoError(t, base.ConstructVersionMap())
	derived, err := base.WithChanges(resource.ClusterType, "2", updateOf("a", 1), []string{"c", "c"})
	require.NoError(t, err)
	derived.buildVersionMapFromParent(base)
	require.Equal(t, weak.Make(base), derived.origin.builtFrom, "the VersionMap of derived must come from base")
	rebuilt := clusterSnapshot(t, "3", "a", "b", "d")

	tests := []struct {
		name    string
		next    *Snapshot
		prev    *Snapshot
		typeURL string
		want    []string // The names, if the cache proves the diff.
		ok      bool
	}{
		{name: "changes of the changed type", next: derived, prev: base, typeURL: resource.ClusterType, want: []string{"a", "c"}, ok: true},
		{name: "changes of another type", next: derived, prev: base, typeURL: resource.EndpointType, want: []string{}, ok: true},
		{name: "compare VersionMaps", next: rebuilt, prev: base, typeURL: resource.ClusterType, want: []string{"c", "d"}, ok: true},
		{name: "same snapshot", next: base, prev: base, typeURL: resource.ClusterType},
		{name: "nil prev", next: base, typeURL: resource.ClusterType},
		{name: "prev without VersionMap", next: base, prev: &Snapshot{}, typeURL: resource.ClusterType},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var prevRef any
			if tc.prev != nil {
				prevRef = tc.prev.deltaRef()
			}
			got, ok := tc.next.changedNames(tc.next.deltaRef(), tc.prev, prevRef, tc.typeURL)
			assert.Equal(t, tc.ok, ok)
			if !tc.ok {
				assert.Nil(t, got)
				return
			}
			assert.ElementsMatch(t, tc.want, got)
			assert.NotNil(t, got)
		})
	}
}

func TestSnapshotChangedNamesRejectsForeignRef(t *testing.T) {
	base := clusterSnapshot(t, "1", "a", "b")
	next := clusterSnapshot(t, "2", "a")
	next.deltaRef()
	prevRef := base.deltaRef()

	// The copy has the delta state of next, because it did not call deltaRef. A ref of
	// another snapshot must not give access to the state that the copy shares.
	cp := *next
	names, ok := cp.changedNames(base.deltaRef(), base, prevRef, resource.ClusterType)
	assert.False(t, ok)
	assert.Nil(t, names)
	assert.Empty(t, next.delta.diffs, "the copy must not write to the state of the original")

	// With its own ref, the copy has its own state.
	_, ok = cp.changedNames(cp.deltaRef(), base, prevRef, resource.ClusterType)
	assert.False(t, ok, "the copy does not own the VersionMap that it shares")
	assert.Empty(t, next.delta.diffs, "the copy must not write to the state of the original")
}

// acksFromDiff returns the value of the deltaACKsFromDiff counter of the cache.
func acksFromDiff(cache SnapshotCache) int64 {
	return cache.(*snapshotCache).deltaACKsFromDiff.Load()
}

// updatesFromDiff returns the value of the deltaUpdatesFromDiff counter of the cache.
func updatesFromDiff(cache SnapshotCache) int64 {
	return cache.(*snapshotCache).deltaUpdatesFromDiff.Load()
}

// dropWatch cancels the open watch of the client, so that a later SetSnapshot does not
// reach it. The client keeps its known versions.
func (c *diffClient) dropWatch() {
	if c.real.cancel != nil {
		c.real.cancel()
	}
	c.real.clear()
	c.reference.clear()
}

// nack sends a NACK to the cache and to the reference model.
func (c *diffClient) nack(t *testing.T, cache SnapshotCache, snapshot ResourceSnapshot) {
	t.Helper()
	c.real.request(t, cache, true)
	c.reference.request(withVersionMap(t, snapshot))
}

// updateSubscriptions changes the subscription of the cache client and of the reference
// model, like a request with names does.
func (c *diffClient) updateSubscriptions(subscribe, unsubscribe []string) {
	c.real.sub.UpdateResourceSubscriptions(subscribe, unsubscribe)
	c.reference.sub.UpdateResourceSubscriptions(subscribe, unsubscribe)
}

func TestDeltaACKUpToDateOpensWatchWithoutComparison(t *testing.T) {
	cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	base := clusterSnapshot(t, "1", numberedNames(100)...)
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", base))
	client := newDiffClient("n", resource.ClusterType, nil, nil)
	client.settled(t, cache, base)

	before := acksFromDiff(cache)
	client.request(t, cache, base)
	require.Nil(t, client.compare(t, "ack"))
	assert.EqualValues(t, 1, acksFromDiff(cache)-before)
	assert.Equal(t, 1, cache.GetStatusInfo("n").GetNumDeltaWatches())
}

func TestDeltaACKUpToDateAllocationsDoNotDependOnResources(t *testing.T) {
	allocs := func(n int) float64 {
		// The test logger stores each message, so its allocations vary between runs.
		cache := NewSnapshotCache(false, IDHash{}, log.LoggerFuncs{})
		base := clusterSnapshot(t, "1", numberedNames(n)...)
		require.NoError(t, cache.SetSnapshot(context.Background(), "n", base))
		client := newDiffClient("n", resource.ClusterType, nil, nil)
		client.settled(t, cache, base)

		before := acksFromDiff(cache)
		runs := 20
		got := testing.AllocsPerRun(runs, func() {
			client.real.request(t, cache, false)
		})
		// AllocsPerRun calls the function one more time for a warm-up.
		require.EqualValues(t, runs+1, acksFromDiff(cache)-before, "the cache must check every ACK with a diff")
		return got
	}
	small, large := allocs(1000), allocs(10000)
	assert.Equal(t, small, large, "allocations must not depend on the number of resources")
}

func TestDeltaACKOneSnapshotBehindUsesDiff(t *testing.T) {
	cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	base := clusterSnapshot(t, "1", numberedNames(100)...)
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", base))
	client := newDiffClient("n", resource.ClusterType, nil, nil)
	client.settled(t, cache, base)
	client.dropWatch()

	next, err := base.WithChanges(resource.ClusterType, "2", updateOf("r0001", 1), []string{"r0002"})
	require.NoError(t, err)
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", next))

	before := acksFromDiff(cache)
	client.request(t, cache, next)
	got := client.compare(t, "ack one snapshot behind")
	require.NotNil(t, got)
	assert.Len(t, got.updated, 1)
	assert.Equal(t, []string{"r0002"}, got.removed)
	assert.EqualValues(t, 1, acksFromDiff(cache)-before)

	// The next ACK is current.
	client.request(t, cache, next)
	require.Nil(t, client.compare(t, "ack after the response"))
	assert.EqualValues(t, 2, acksFromDiff(cache)-before)
}

func TestDeltaACKOneSnapshotBehindOpensWatchWhenNothingChanged(t *testing.T) {
	cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	base := clusterSnapshot(t, "1", "a", "b")
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", base))
	client := newDiffClient("n", resource.ClusterType, []string{"a"}, nil)
	client.settled(t, cache, base)
	client.dropWatch()

	next, err := base.WithChanges(resource.ClusterType, "2", updateOf("b", 1), nil)
	require.NoError(t, err)
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", next))

	before := acksFromDiff(cache)
	client.request(t, cache, next)
	require.Nil(t, client.compare(t, "ack"), "the client does not subscribe to b")
	assert.EqualValues(t, 1, acksFromDiff(cache)-before)
	assert.Equal(t, 1, cache.GetStatusInfo("n").GetNumDeltaWatches())

	// The watch holds the returned snapshot of next, so the cache answers the next update
	// from a diff.
	later, err := next.WithChanges(resource.ClusterType, "3", updateOf("a", 1), nil)
	require.NoError(t, err)
	got := setSnapshot(t, cache, "n", later, client)[0]
	require.NotNil(t, got)
	update := updatesFromDiff(cache)
	assert.EqualValues(t, 1, update)
}

// TestDeltaACKTwoSnapshotsBehindMatchesReference covers a client that ACKs two snapshots
// late. The snapshot of the client is still in memory, so the cache diffs it against the
// current snapshot and answers the ACK from the diff. The response must equal the response
// of the reference.
func TestDeltaACKTwoSnapshotsBehindMatchesReference(t *testing.T) {
	cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	base := clusterSnapshot(t, "1", numberedNames(100)...)
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", base))
	client := newDiffClient("n", resource.ClusterType, nil, nil)
	client.settled(t, cache, base)
	client.dropWatch()

	middle, err := base.WithChanges(resource.ClusterType, "2", updateOf("r0001", 1), []string{"r0002"})
	require.NoError(t, err)
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", middle))
	// The second change reverts r0001 and changes r0003.
	last, err := middle.WithChanges(resource.ClusterType, "3", []types.Resource{
		diffResource(resource.ClusterType, "r0001", 0), diffResource(resource.ClusterType, "r0003", 1),
	}, nil)
	require.NoError(t, err)
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", last))

	before := acksFromDiff(cache)
	client.request(t, cache, last)
	got := client.compare(t, "ack two snapshots behind")
	assert.EqualValues(t, 1, acksFromDiff(cache)-before)
	require.NotNil(t, got)
	assert.Equal(t, []string{"r0002"}, got.removed)
	assert.Len(t, got.updated, 1, "r0001 is back at the version of the client")
	assert.Contains(t, got.updated, "r0003")
}

func TestDeltaACKWithSubscribeChangeUsesFullComparison(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  func(*DeltaRequest)
		sub  func(*diffClient)
	}{
		{
			name: "subscribe",
			req:  func(r *DeltaRequest) { r.ResourceNamesSubscribe = []string{"b"} },
			sub:  func(c *diffClient) { c.updateSubscriptions([]string{"b"}, nil) },
		},
		{
			name: "unsubscribe",
			req:  func(r *DeltaRequest) { r.ResourceNamesUnsubscribe = []string{"a"} },
			sub:  func(c *diffClient) { c.updateSubscriptions(nil, []string{"a"}) },
		},
		{
			// For a request with names, the cache must compare all resources, even if the
			// subscription kept its returned snapshot.
			name: "names with an unchanged subscription",
			req:  func(r *DeltaRequest) { r.ResourceNamesSubscribe = []string{"a"} },
			sub:  func(*diffClient) {},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
			base := clusterSnapshot(t, "1", "a", "b")
			require.NoError(t, cache.SetSnapshot(context.Background(), "n", base))
			client := newDiffClient("n", resource.ClusterType, []string{"a"}, nil)
			client.settled(t, cache, base)
			client.dropWatch()

			tc.sub(client)
			req := &DeltaRequest{Node: &core.Node{Id: "n"}, TypeUrl: resource.ClusterType, ResponseNonce: "1"}
			tc.req(req)
			before := acksFromDiff(cache)
			cancel, err := cache.CreateDeltaWatch(req, &client.real.sub, client.real.ch)
			require.NoError(t, err)
			t.Cleanup(cancel)
			client.reference.request(withVersionMap(t, base))
			client.compare(t, tc.name)
			assert.Zero(t, acksFromDiff(cache)-before)
		})
	}
}

// TestDeltaRequestWithoutNonceIsNotAnACK covers a wildcard client that is current with the
// snapshot and sends a request with no names and no response nonce. The cache must answer
// with an empty response, like for a new stream, and must compare all resources.
func TestDeltaRequestWithoutNonceIsNotAnACK(t *testing.T) {
	cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	base := clusterSnapshot(t, "1", "a", "b")
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", base))
	client := newDiffClient("n", resource.ClusterType, nil, nil)
	client.settled(t, cache, base)
	client.dropWatch()
	client.real.nonce = ""
	client.reference.nonce = ""

	before := acksFromDiff(cache)
	client.request(t, cache, base)
	got := client.compare(t, "request without a nonce")
	require.NotNil(t, got, "a wildcard request without a nonce gets a response")
	assert.Empty(t, got.updated)
	assert.Empty(t, got.removed)
	assert.Zero(t, acksFromDiff(cache)-before)
}

func TestDeltaNACKFollowsACKRules(t *testing.T) {
	cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	base := clusterSnapshot(t, "1", numberedNames(50)...)
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", base))
	client := newDiffClient("n", resource.ClusterType, nil, nil)
	client.settled(t, cache, base)

	t.Run("up to date", func(t *testing.T) {
		before := acksFromDiff(cache)
		client.nack(t, cache, base)
		require.Nil(t, client.compare(t, "nack"))
		assert.EqualValues(t, 1, acksFromDiff(cache)-before)
	})

	t.Run("one snapshot behind", func(t *testing.T) {
		client.dropWatch()
		next, err := base.WithChanges(resource.ClusterType, "2", updateOf("r0001", 1), nil)
		require.NoError(t, err)
		require.NoError(t, cache.SetSnapshot(context.Background(), "n", next))

		before := acksFromDiff(cache)
		client.nack(t, cache, next)
		require.NotNil(t, client.compare(t, "nack"))
		assert.EqualValues(t, 1, acksFromDiff(cache)-before)
	})
}

func TestDeltaACKAfterPrevCollectedFallsBack(t *testing.T) {
	cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	client := newDiffClient("n", resource.ClusterType, nil, nil)
	var gone weak.Pointer[Snapshot]
	var next *Snapshot
	func() {
		base := clusterSnapshot(t, "1", numberedNames(20)...)
		require.NoError(t, cache.SetSnapshot(context.Background(), "n", base))
		client.settled(t, cache, base)
		client.dropWatch()

		var err error
		next, err = base.WithChanges(resource.ClusterType, "2", updateOf("r0001", 1), nil)
		require.NoError(t, err)
		gone = weak.Make(base)
	}()
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", next))

	for range 100 {
		if gone.Value() == nil {
			break
		}
		runtime.GC()
	}
	require.Nil(t, gone.Value(), "the garbage collector must collect the earlier snapshot")

	before := acksFromDiff(cache)
	client.request(t, cache, next)
	got := client.compare(t, "ack after the earlier snapshot is gone")
	require.NotNil(t, got)
	assert.Len(t, got.updated, 1)
	assert.Zero(t, acksFromDiff(cache)-before)
}

// TestDeltaACKUsesOwnRefOfStructCopy covers a current snapshot that is a struct copy of the
// snapshot of the client. The copy has its own delta state. The cache must read the diff
// through the deltaRef value of the copy. It must not use the subscription value.
func TestDeltaACKUsesOwnRefOfStructCopy(t *testing.T) {
	cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	orig := clusterSnapshot(t, "1", "a", "b")
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", orig))
	client := newDiffClient("n", resource.ClusterType, nil, nil)
	client.settled(t, cache, orig)
	client.dropWatch()

	// The copy gets its own Items and its own VersionMap, like a caller that edits a copy.
	cp := *orig
	withExtraCluster(&cp)
	cp.VersionMap = nil
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", &cp))

	before := acksFromDiff(cache)
	client.request(t, cache, &cp)
	got := client.compare(t, "ack on a struct copy")
	require.NotNil(t, got)
	assert.Contains(t, got.updated, "extra")
	assert.EqualValues(t, 1, acksFromDiff(cache)-before, "the cache can diff a copy that owns its VersionMap")
}

func TestDeltaACKOnStructCopyWithSharedVersionMapFallsBack(t *testing.T) {
	cache := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	orig := clusterSnapshot(t, "1", "a", "b")
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", orig))
	client := newDiffClient("n", resource.ClusterType, nil, nil)
	client.settled(t, cache, orig)
	client.dropWatch()

	cp := *orig
	require.NoError(t, cache.SetSnapshot(context.Background(), "n", &cp))

	before := acksFromDiff(cache)
	client.request(t, cache, &cp)
	require.Nil(t, client.compare(t, "ack on a struct copy"))
	assert.Zero(t, acksFromDiff(cache)-before, "the copy does not own the VersionMap that it shares")
}
