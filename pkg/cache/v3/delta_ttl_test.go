package cache

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

const ttlTestNode = "node"

// contentHash returns the plain content hash that a resource without a TTL has as version.
func contentHash(t *testing.T, res types.Resource) string {
	t.Helper()
	marshaled, err := MarshalResource(res)
	require.NoError(t, err)
	return HashResource(marshaled)
}

func endpointSnapshot(t *testing.T, version string, resources ...types.ResourceWithTTL) *Snapshot {
	t.Helper()
	snap, err := NewSnapshotWithTTLs(version, map[resource.Type][]types.ResourceWithTTL{resource.EndpointType: resources})
	require.NoError(t, err)
	return snap
}

func endpointWithTTL(name string, priority uint32, ttl *time.Duration) types.ResourceWithTTL {
	return types.ResourceWithTTL{
		Resource: &endpoint.ClusterLoadAssignment{ClusterName: name, Endpoints: []*endpoint.LocalityLbEndpoints{{Priority: priority}}},
		TTL:      ttl,
	}
}

func deltaRequest(nonce string) *discovery.DeltaDiscoveryRequest {
	return &discovery.DeltaDiscoveryRequest{
		Node:          &core.Node{Id: ttlTestNode},
		TypeUrl:       resource.EndpointType,
		ResponseNonce: nonce,
	}
}

// openDeltaWatch opens a wildcard delta watch and returns the first response.
func openDeltaWatch(t *testing.T, c SnapshotCache) (*RawDeltaResponse, stream.Subscription) {
	t.Helper()
	sub := stream.NewDeltaSubscription(nil, nil, nil, true)
	out := make(chan DeltaResponse, 1)
	_, err := c.CreateDeltaWatch(deltaRequest(""), sub, out)
	require.NoError(t, err)
	select {
	case resp := <-out:
		raw := resp.(*RawDeltaResponse)
		sub.SetReturnedResources(raw.GetReturnedResources())
		return raw, sub
	case <-time.After(time.Second):
		t.Fatal("no response to the delta watch")
		return nil, sub
	}
}

func resourcesByName(t *testing.T, resp DeltaResponse) map[string]*discovery.Resource {
	t.Helper()
	out, err := resp.GetDeltaDiscoveryResponse()
	require.NoError(t, err)
	byName := map[string]*discovery.Resource{}
	for _, r := range out.GetResources() {
		byName[r.GetName()] = r
	}
	return byName
}

func TestDeltaResponseHasTTL(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	withTTL := endpointWithTTL("with-ttl", 1, new(5*time.Second))
	without := endpointWithTTL("without-ttl", 2, nil)
	snap := endpointSnapshot(t, "1", withTTL, without)
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, snap))

	resp, _ := openDeltaWatch(t, c)
	got := resourcesByName(t, resp)
	require.Len(t, got, 2)

	assert.Equal(t, 5*time.Second, got["with-ttl"].GetTtl().AsDuration())
	assert.NotNil(t, got["with-ttl"].GetResource())
	assert.Nil(t, got["without-ttl"].GetTtl())

	// The version in the response is the version in the snapshot.
	versions := snap.GetVersionMap(resource.EndpointType)
	assert.Equal(t, versions["with-ttl"], got["with-ttl"].GetVersion())
	assert.Equal(t, versions["without-ttl"], got["without-ttl"].GetVersion())

	// A resource without TTL has its plain content hash as version.
	assert.Equal(t, contentHash(t, without.Resource), got["without-ttl"].GetVersion())
	assert.Equal(t, contentHash(t, withTTL.Resource)+"+ttl=5000000000", got["with-ttl"].GetVersion())
}

func TestDeltaVersionsWithReuse(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t), WithReuseUnchangedResources())
	res := endpointWithTTL("a", 1, new(time.Second))
	first := endpointSnapshot(t, "1", res)
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, first))
	require.NoError(t, first.ConstructVersionMap())

	// Same object and same TTL: the version is inherited.
	second := endpointSnapshot(t, "2", res)
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, second))
	require.NoError(t, second.ConstructVersionMap())
	assert.Equal(t, first.GetVersionMap(resource.EndpointType)["a"], second.GetVersionMap(resource.EndpointType)["a"])

	// Same object and other TTL: the version must change, so it is not inherited.
	changed := types.ResourceWithTTL{Resource: res.Resource, TTL: new(2 * time.Second)}
	third := endpointSnapshot(t, "3", changed)
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, third))
	require.NoError(t, third.ConstructVersionMap())
	want := contentHash(t, res.Resource) + "+ttl=2000000000"
	assert.Equal(t, want, third.GetVersionMap(resource.EndpointType)["a"])

	// The response carries the same version as the snapshot.
	resp, _ := openDeltaWatch(t, c)
	assert.Equal(t, want, resourcesByName(t, resp)["a"].GetVersion())
}

func TestDeltaTTLOnlyChangeSendsUpdate(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	res := endpointWithTTL("a", 1, new(time.Second))
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, endpointSnapshot(t, "1", res)))
	resp, sub := openDeltaWatch(t, c)
	require.Contains(t, resourcesByName(t, resp), "a")

	out := make(chan DeltaResponse, 1)
	_, err := c.CreateDeltaWatch(deltaRequest("nonce"), sub, out)
	require.NoError(t, err)
	require.Empty(t, out)

	// Only the TTL changes.
	changed := types.ResourceWithTTL{Resource: res.Resource, TTL: new(3 * time.Second)}
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, endpointSnapshot(t, "2", changed)))
	var update DeltaResponse
	select {
	case update = <-out:
	case <-time.After(time.Second):
		t.Fatal("a TTL change did not produce an update")
	}
	got := resourcesByName(t, update)["a"]
	require.NotNil(t, got)
	assert.NotNil(t, got.GetResource())
	assert.Equal(t, 3*time.Second, got.GetTtl().AsDuration())
	sub.SetReturnedResources(update.GetReturnedResources())

	// The TTL goes away.
	out = make(chan DeltaResponse, 1)
	_, err = c.CreateDeltaWatch(deltaRequest("nonce"), sub, out)
	require.NoError(t, err)
	require.Empty(t, out)
	removed := types.ResourceWithTTL{Resource: res.Resource}
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, endpointSnapshot(t, "3", removed)))
	select {
	case update = <-out:
	case <-time.After(time.Second):
		t.Fatal("removing the TTL did not produce an update")
	}
	got = resourcesByName(t, update)["a"]
	require.NotNil(t, got)
	assert.NotNil(t, got.GetResource())
	assert.Nil(t, got.GetTtl())
	assert.Equal(t, contentHash(t, res.Resource), got.GetVersion())
}

func TestRawDeltaResponseHeartbeatHasNoBody(t *testing.T) {
	res := endpointWithTTL("a", 1, new(time.Second))
	resp := &RawDeltaResponse{
		DeltaRequest: deltaRequest(""),
		resources:    []*cachedResource{newCachedResourceWithTTL("a", res, "1")},
		Heartbeat:    true,
	}
	out, err := resp.GetDeltaDiscoveryResponse()
	require.NoError(t, err)
	require.Len(t, out.GetResources(), 1)
	got := out.GetResources()[0]
	assert.Nil(t, got.GetResource())
	assert.Equal(t, "a", got.GetName())
	assert.Equal(t, contentHash(t, res.Resource)+"+ttl=1000000000", got.GetVersion())
	assert.Equal(t, time.Second, got.GetTtl().AsDuration())
}

// heartbeatCache returns a cache with a snapshot with three endpoints, and a delta watch
// that has no response to send. The endpoints a and b have a TTL. The endpoint c has none.
func heartbeatCache(t *testing.T) (*snapshotCache, *Snapshot, stream.Subscription, chan DeltaResponse) {
	t.Helper()
	c := newSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	snap := endpointSnapshot(t, "1",
		endpointWithTTL("a", 1, new(time.Second)),
		endpointWithTTL("b", 2, new(2*time.Second)),
		endpointWithTTL("c", 3, nil),
	)
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, snap))
	resp, sub := openDeltaWatch(t, c)
	require.Len(t, resp.GetReturnedResources(), 3)

	out := make(chan DeltaResponse, 1)
	_, err := c.CreateDeltaWatch(deltaRequest("nonce"), sub, out)
	require.NoError(t, err)
	require.Empty(t, out)
	require.Equal(t, 1, c.GetStatusInfo(ttlTestNode).GetNumDeltaWatches())
	return c, snap, sub, out
}

func TestDeltaHeartbeat(t *testing.T) {
	c, snap, sub, out := heartbeatCache(t)
	before := maps.Clone(sub.ReturnedResources())

	c.mu.Lock()
	c.sendHeartbeats(context.Background(), ttlTestNode)
	c.mu.Unlock()

	var resp *RawDeltaResponse
	select {
	case r := <-out:
		resp = r.(*RawDeltaResponse)
	default:
		t.Fatal("no heartbeat")
	}

	assert.True(t, resp.Heartbeat)
	assert.Equal(t, "1", resp.GetResponseVersion())
	got := resourcesByName(t, resp)
	require.Len(t, got, 2, "only the resources with a TTL")
	versions := snap.GetVersionMap(resource.EndpointType)
	for name, ttl := range map[string]time.Duration{"a": time.Second, "b": 2 * time.Second} {
		r := got[name]
		require.NotNil(t, r, name)
		assert.Nil(t, r.GetResource(), "%s has no body", name)
		assert.Equal(t, versions[name], r.GetVersion())
		assert.Equal(t, ttl, r.GetTtl().AsDuration())
	}

	// The client state does not change.
	assert.Equal(t, before, resp.GetReturnedResources())

	// The watch is gone.
	assert.Zero(t, c.GetStatusInfo(ttlTestNode).GetNumDeltaWatches())
}

func TestDeltaHeartbeatOnlyForKnownVersions(t *testing.T) {
	c, _, sub, out := heartbeatCache(t)

	// The client has a version of b that is not the current one. A heartbeat can not
	// refresh it. The subscription shares the map with the watch.
	sub.ReturnedResources()["b"] = "stale"

	c.mu.Lock()
	c.sendHeartbeats(context.Background(), ttlTestNode)
	c.mu.Unlock()

	select {
	case r := <-out:
		got := resourcesByName(t, r)
		require.Len(t, got, 1)
		assert.Contains(t, got, "a")
		assert.Equal(t, "stale", r.GetReturnedResources()["b"])
	default:
		t.Fatal("no heartbeat")
	}
}

func TestDeltaHeartbeatSkipsWatchWithoutResources(t *testing.T) {
	c, _, sub, out := heartbeatCache(t)
	delete(sub.ReturnedResources(), "a")
	delete(sub.ReturnedResources(), "b")

	c.mu.Lock()
	c.sendHeartbeats(context.Background(), ttlTestNode)
	c.mu.Unlock()

	assert.Empty(t, out)
	assert.Equal(t, 1, c.GetStatusInfo(ttlTestNode).GetNumDeltaWatches())
}
