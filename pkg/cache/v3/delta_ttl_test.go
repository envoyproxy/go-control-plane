package cache

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	route "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

const ttlTestNode = "node"

// contentHash returns the content hash of res. A resource without a TTL has this
// hash as its version.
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

// openTTLWatch opens a wildcard delta watch and returns the first response.
func openTTLWatch(t *testing.T, c SnapshotCache) (*RawDeltaResponse, stream.Subscription) {
	t.Helper()
	return openTTLWatchFor(t, c, nil)
}

// openTTLWatchFor opens a delta watch for the names, or a wildcard watch if there are
// no names. It returns the first response.
func openTTLWatchFor(t *testing.T, c SnapshotCache, names []string) (*RawDeltaResponse, stream.Subscription) {
	t.Helper()
	sub := stream.NewDeltaSubscription(names, nil, nil, true)
	req := deltaRequest("")
	req.ResourceNamesSubscribe = names
	out := make(chan DeltaResponse, 1)
	_, err := c.CreateDeltaWatch(req, sub, out)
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

	resp, _ := openTTLWatch(t, c)
	got := resourcesByName(t, resp)
	require.Len(t, got, 2)

	assert.Equal(t, 5*time.Second, got["with-ttl"].GetTtl().AsDuration())
	assert.NotNil(t, got["with-ttl"].GetResource())
	assert.Nil(t, got["without-ttl"].GetTtl())

	// The version in the response is the version in the snapshot.
	versions := snap.GetVersionMap(resource.EndpointType)
	assert.Equal(t, versions["with-ttl"], got["with-ttl"].GetVersion())
	assert.Equal(t, versions["without-ttl"], got["without-ttl"].GetVersion())

	// A resource without a TTL has its content hash as its version.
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

	// Same object and another TTL: the version changes, so the snapshot does not
	// inherit it.
	changed := types.ResourceWithTTL{Resource: res.Resource, TTL: new(2 * time.Second)}
	third := endpointSnapshot(t, "3", changed)
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, third))
	require.NoError(t, third.ConstructVersionMap())
	want := contentHash(t, res.Resource) + "+ttl=2000000000"
	assert.Equal(t, want, third.GetVersionMap(resource.EndpointType)["a"])

	// The response carries the same version as the snapshot.
	resp, _ := openTTLWatch(t, c)
	assert.Equal(t, want, resourcesByName(t, resp)["a"].GetVersion())
}

func TestDeltaTTLOnlyChangeSendsUpdate(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	res := endpointWithTTL("a", 1, new(time.Second))
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, endpointSnapshot(t, "1", res)))
	resp, sub := openTTLWatch(t, c)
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

// heartbeatCache returns a cache, a snapshot with three endpoints, and a delta watch
// that has no response to send. Endpoints a and b have a TTL. Endpoint c has no TTL.
func heartbeatCache(t *testing.T) (*snapshotCache, *Snapshot, stream.Subscription, chan DeltaResponse) {
	t.Helper()
	c := newSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	snap := endpointSnapshot(t, "1",
		endpointWithTTL("a", 1, new(time.Second)),
		endpointWithTTL("b", 2, new(2*time.Second)),
		endpointWithTTL("c", 3, nil),
	)
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, snap))
	resp, sub := openTTLWatch(t, c)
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

	// The client has a version of b that is not the current one. A heartbeat cannot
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

func TestDeltaHeartbeatNonWildcardWatch(t *testing.T) {
	c := newSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	snap := endpointSnapshot(t, "1",
		endpointWithTTL("a", 1, new(time.Second)),
		endpointWithTTL("b", 2, new(2*time.Second)),
		endpointWithTTL("c", 3, nil),
	)
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, snap))
	resp, sub := openTTLWatchFor(t, c, []string{"a", "c"})
	require.Len(t, resp.GetReturnedResources(), 2)

	out := make(chan DeltaResponse, 1)
	req := deltaRequest("nonce")
	req.ResourceNamesSubscribe = []string{"a", "c"}
	_, err := c.CreateDeltaWatch(req, sub, out)
	require.NoError(t, err)
	require.Empty(t, out)

	c.mu.Lock()
	c.sendHeartbeats(context.Background(), ttlTestNode)
	c.mu.Unlock()

	select {
	case r := <-out:
		got := resourcesByName(t, r)
		require.Len(t, got, 1)
		assert.Contains(t, got, "a")
	default:
		t.Fatal("no heartbeat")
	}
}

// customSnapshot hides the *Snapshot type and gives its own versions, like a user
// implementation of ResourceSnapshot.
type customSnapshot struct {
	*Snapshot
}

func (s customSnapshot) GetVersionMap(typeURL string) map[string]string {
	out := map[string]string{}
	for name := range s.Snapshot.GetVersionMap(typeURL) {
		out[name] = "custom-" + name
	}
	return out
}

func TestDeltaVersionsOfCustomSnapshot(t *testing.T) {
	c := newSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	snap := customSnapshot{endpointSnapshot(t, "1",
		endpointWithTTL("a", 1, new(time.Second)),
		endpointWithTTL("c", 3, nil),
	)}
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, snap))

	// The response sends the versions of GetVersionMap.
	resp, sub := openTTLWatch(t, c)
	got := resourcesByName(t, resp)
	require.Len(t, got, 2)
	assert.Equal(t, "custom-a", got["a"].GetVersion())
	assert.Equal(t, "custom-c", got["c"].GetVersion())
	assert.NotNil(t, got["a"].GetResource())
	assert.Equal(t, time.Second, got["a"].GetTtl().AsDuration())

	// The heartbeat also sends the versions of GetVersionMap.
	out := make(chan DeltaResponse, 1)
	_, err := c.CreateDeltaWatch(deltaRequest("nonce"), sub, out)
	require.NoError(t, err)
	require.Empty(t, out)
	c.mu.Lock()
	c.sendHeartbeats(context.Background(), ttlTestNode)
	c.mu.Unlock()
	select {
	case r := <-out:
		beat := resourcesByName(t, r)
		require.Len(t, beat, 1)
		assert.Equal(t, "custom-a", beat["a"].GetVersion())
		assert.Nil(t, beat["a"].GetResource())
	default:
		t.Fatal("no heartbeat")
	}
}

func TestSnapshotTTLNames(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t), WithReuseUnchangedResources())
	a := endpointWithTTL("a", 1, new(time.Second))
	b := endpointWithTTL("b", 2, nil)

	first := endpointSnapshot(t, "1", a, b)
	assert.Nil(t, first.ttlNames, "no index before ConstructVersionMap")
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, first))
	require.NoError(t, first.ConstructVersionMap())
	assert.Equal(t, []string{"a"}, first.ttlNames[resource.EndpointType])

	// The name of an inherited resource is in the index too.
	second := endpointSnapshot(t, "2", a, b)
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, second))
	require.NoError(t, second.ConstructVersionMap())
	assert.Equal(t, []string{"a"}, second.ttlNames[resource.EndpointType])

	third := endpointSnapshot(t, "3", b)
	require.NoError(t, third.ConstructVersionMap())
	assert.Empty(t, third.ttlNames[resource.EndpointType])
}

func TestHeartbeatResourceHasNoBytes(t *testing.T) {
	res := endpointWithTTL("a", 1, new(time.Second))
	r := newHeartbeatCachedResource("a", res, "1", "v")
	_, err := r.getMarshaledResource()
	require.ErrorIs(t, err, errHeartbeatResource)
	version, err := r.getResourceVersion()
	require.NoError(t, err)
	assert.Equal(t, "v", version)
}

// indexedSubscriptionSnapshot has a TTL index with 2 names, a and b. A watch that
// subscribes to a, c and d has more subscribed names than TTL names, so the heartbeat
// uses the index. The watch does not subscribe to b.
func indexedSubscriptionSnapshot(t *testing.T) *Snapshot {
	t.Helper()
	snap := endpointSnapshot(t, "1",
		endpointWithTTL("a", 1, new(time.Second)),
		endpointWithTTL("b", 2, new(2*time.Second)),
		endpointWithTTL("c", 3, nil),
		endpointWithTTL("d", 4, nil),
	)
	require.NoError(t, snap.ConstructVersionMap())
	require.Len(t, snap.ttlNames[resource.EndpointType], 2)
	return snap
}

func TestHeartbeatIndexedSubscriptionDelta(t *testing.T) {
	c := newSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	snap := indexedSubscriptionSnapshot(t)
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, snap))
	names := []string{"a", "c", "d"}
	_, sub := openTTLWatchFor(t, c, names)

	out := make(chan DeltaResponse, 1)
	req := deltaRequest("nonce")
	req.ResourceNamesSubscribe = names
	_, err := c.CreateDeltaWatch(req, sub, out)
	require.NoError(t, err)
	require.Empty(t, out)
	// The client has b at the current version, but the subscription excludes it. The
	// subscription shares the map with the watch, so the change does not trigger a response.
	sub.ReturnedResources()["b"] = snap.GetVersionMap(resource.EndpointType)["b"]

	c.mu.Lock()
	c.sendHeartbeats(context.Background(), ttlTestNode)
	c.mu.Unlock()

	select {
	case r := <-out:
		got := resourcesByName(t, r)
		require.Len(t, got, 1)
		assert.Contains(t, got, "a")
	default:
		t.Fatal("no heartbeat")
	}
}

func TestHeartbeatIndexedSubscriptionSotw(t *testing.T) {
	c := newSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, indexedSubscriptionSnapshot(t)))
	names := []string{"a", "c", "d"}
	req := &Request{
		Node:          &core.Node{Id: ttlTestNode},
		TypeUrl:       resource.EndpointType,
		ResourceNames: names,
		VersionInfo:   "1",
	}
	out := make(chan Response, 1)
	sub := stream.NewSotwSubscription(names, true)
	sub.SetReturnedResources(map[string]string{"a": "1", "c": "1", "d": "1"})
	_, err := c.CreateWatch(req, sub, out)
	require.NoError(t, err)
	require.Empty(t, out)

	c.mu.Lock()
	c.sendHeartbeats(context.Background(), ttlTestNode)
	c.mu.Unlock()

	select {
	case r := <-out:
		raw := r.(*RawResponse)
		require.True(t, raw.Heartbeat)
		got := raw.GetRawResources()
		require.Len(t, got, 1)
		assert.Equal(t, "a", GetResourceName(got[0].Resource))
	default:
		t.Fatal("no heartbeat")
	}
}

// heldHeartbeatCache is like heartbeatCache, but the subscription holds the versions in
// held when the cache stores the watch.
func heldHeartbeatCache(t *testing.T, held map[string]string) (*snapshotCache, *Snapshot, chan DeltaResponse) {
	t.Helper()
	c := newSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	snap := endpointSnapshot(t, "1",
		endpointWithTTL("a", 1, new(time.Second)),
		endpointWithTTL("b", 2, new(2*time.Second)),
		endpointWithTTL("c", 3, nil),
	)
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, snap))
	_, sub := openTTLWatch(t, c)
	sub.RecordHeldVersions(held)

	out := make(chan DeltaResponse, 1)
	_, err := c.CreateDeltaWatch(deltaRequest("nonce"), sub, out)
	require.NoError(t, err)
	require.Empty(t, out)
	return c, snap, out
}

func heartbeatOnce(t *testing.T, c *snapshotCache, out chan DeltaResponse) DeltaResponse {
	t.Helper()
	c.mu.Lock()
	c.sendHeartbeats(context.Background(), ttlTestNode)
	c.mu.Unlock()
	select {
	case r := <-out:
		return r
	default:
		return nil
	}
}

func TestDeltaHeartbeatSendsHeldVersion(t *testing.T) {
	c, snap, out := heldHeartbeatCache(t, map[string]string{"a": "held-a"})

	r := heartbeatOnce(t, c, out)
	require.NotNil(t, r, "no heartbeat")
	got := resourcesByName(t, r)
	require.Len(t, got, 2)
	currentVersions := snap.GetVersionMap(resource.EndpointType)
	assert.Equal(t, "held-a", got["a"].GetVersion(), "a has the held version")
	assert.Nil(t, got["a"].GetResource())
	assert.Equal(t, time.Second, got["a"].GetTtl().AsDuration(), "a has its current TTL")
	assert.Equal(t, currentVersions["b"], got["b"].GetVersion(), "b has the current version")
	assert.Nil(t, got["b"].GetResource())
	assert.True(t, r.(*RawDeltaResponse).Heartbeat)
}

func TestDeltaHeartbeatSkipsNameHeldAsEmpty(t *testing.T) {
	c, snap, out := heldHeartbeatCache(t, map[string]string{"a": ""})

	r := heartbeatOnce(t, c, out)
	require.NotNil(t, r, "no heartbeat")
	got := resourcesByName(t, r)
	require.Len(t, got, 1)
	assert.Equal(t, snap.GetVersionMap(resource.EndpointType)["b"], got["b"].GetVersion())
}

func TestDeltaHeartbeatHeldVersionWithoutReturnedVersion(t *testing.T) {
	// The client holds a at a version that the cache does not return as the current
	// one, and the returned map has no entry for a. The held entry still decides.
	c, _, out := heldHeartbeatCache(t, map[string]string{"a": "held-a"})
	c.mu.Lock()
	for _, w := range c.status[ttlTestNode].deltaWatches {
		delete(w.subscription.ReturnedResources(), "a")
	}
	c.mu.Unlock()

	r := heartbeatOnce(t, c, out)
	require.NotNil(t, r, "no heartbeat")
	assert.Equal(t, "held-a", resourcesByName(t, r)["a"].GetVersion())
}

// plainHeldSubscription hides every method of the subscription except those of the
// Subscription interface.
type plainHeldSubscription struct {
	Subscription
}

func TestDeltaHeartbeatWithoutHeldVersionsInterface(t *testing.T) {
	c := newSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	snap := endpointSnapshot(t, "1",
		endpointWithTTL("a", 1, new(time.Second)),
		endpointWithTTL("b", 2, new(2*time.Second)),
	)
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, snap))
	_, sub := openTTLWatch(t, c)
	sub.RecordHeldVersions(map[string]string{"a": "held-a"})
	plain := plainHeldSubscription{sub}
	_, isHeld := Subscription(plain).(HeldVersionsSubscription)
	require.False(t, isHeld)

	out := make(chan DeltaResponse, 1)
	_, err := c.CreateDeltaWatch(deltaRequest("nonce"), plain, out)
	require.NoError(t, err)

	r := heartbeatOnce(t, c, out)
	require.NotNil(t, r, "no heartbeat")
	got := resourcesByName(t, r)
	require.Len(t, got, 2)
	versions := snap.GetVersionMap(resource.EndpointType)
	assert.Equal(t, versions["a"], got["a"].GetVersion())
	assert.Equal(t, versions["b"], got["b"].GetVersion())
}

func TestHeartbeatIndexNeedsVersionMap(t *testing.T) {
	snap := endpointSnapshot(t, "1",
		endpointWithTTL("a", 1, nil),
		endpointWithTTL("b", 2, nil),
	)
	require.NoError(t, snap.ConstructVersionMap())
	require.Empty(t, snap.ttlNames[resource.EndpointType])

	// The copy keeps the stale index but has no version map. Then give a a TTL.
	stale := *snap
	stale.VersionMap = nil
	stale.Resources[types.Endpoint].Items["a"] = endpointWithTTL("a", 1, new(time.Second))
	_, indexed := ttlNames(&stale, resource.EndpointType)
	assert.False(t, indexed)

	c := newSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, &stale))
	names := []string{"a", "b"}
	req := &Request{
		Node:          &core.Node{Id: ttlTestNode},
		TypeUrl:       resource.EndpointType,
		ResourceNames: names,
		VersionInfo:   "1",
	}
	out := make(chan Response, 1)
	sub := stream.NewSotwSubscription(names, true)
	sub.SetReturnedResources(map[string]string{"a": "1", "b": "1"})
	_, err := c.CreateWatch(req, sub, out)
	require.NoError(t, err)
	require.Empty(t, out)

	c.mu.Lock()
	c.sendHeartbeats(context.Background(), ttlTestNode)
	c.mu.Unlock()

	select {
	case r := <-out:
		got := r.(*RawResponse).GetRawResources()
		require.Len(t, got, 1)
		assert.Equal(t, "a", GetResourceName(got[0].Resource))
	default:
		t.Fatal("no heartbeat")
	}
}

// failingSnapshot fails to construct its version map.
type failingSnapshot struct {
	*Snapshot
}

func (failingSnapshot) ConstructVersionMap() error { return errors.New("no version map") }

func TestDeltaHeartbeatVersionMapError(t *testing.T) {
	c, snap, _, out := heartbeatCache(t)

	c.mu.Lock()
	c.snapshots[ttlTestNode] = failingSnapshot{snap}
	c.sendHeartbeats(context.Background(), ttlTestNode)
	c.mu.Unlock()

	assert.Empty(t, out)
	assert.Equal(t, 1, c.GetStatusInfo(ttlTestNode).GetNumDeltaWatches(), "the watch stays")
}

func TestDeltaHeartbeatRespondError(t *testing.T) {
	c := newSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	snap := endpointSnapshot(t, "1", endpointWithTTL("a", 1, new(time.Second)))
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, snap))
	_, sub := openTTLWatch(t, c)

	// Nobody reads from the unbuffered channel, so only the canceled context can end
	// the send.
	out := make(chan DeltaResponse)
	_, err := c.CreateDeltaWatch(deltaRequest("nonce"), sub, out)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.mu.Lock()
	c.sendHeartbeats(ctx, ttlTestNode)
	c.mu.Unlock()

	assert.Equal(t, 1, c.GetStatusInfo(ttlTestNode).GetNumDeltaWatches(), "the watch stays")
}

func TestDeltaHeartbeatSkipsVirtualHosts(t *testing.T) {
	c := newSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	ttl := time.Minute
	snap, err := NewSnapshotWithTTLs("1", map[resource.Type][]types.ResourceWithTTL{
		resource.VirtualHostType: {{Resource: &route.VirtualHost{Name: "a"}, TTL: &ttl}},
	})
	require.NoError(t, err)
	require.NoError(t, c.SetSnapshot(context.Background(), ttlTestNode, snap))

	req := deltaRequest("")
	req.TypeUrl = resource.VirtualHostType
	sub := stream.NewDeltaSubscription(nil, nil, nil, true)
	out := make(chan DeltaResponse, 1)
	_, err = c.CreateDeltaWatch(req, sub, out)
	require.NoError(t, err)
	first := <-out
	sub.SetReturnedResources(first.GetReturnedResources())
	require.Len(t, first.GetReturnedResources(), 1)

	req = deltaRequest("nonce")
	req.TypeUrl = resource.VirtualHostType
	_, err = c.CreateDeltaWatch(req, sub, out)
	require.NoError(t, err)

	c.mu.Lock()
	c.sendHeartbeats(context.Background(), ttlTestNode)
	c.mu.Unlock()

	assert.Empty(t, out)
	assert.Equal(t, 1, c.GetStatusInfo(ttlTestNode).GetNumDeltaWatches(), "the watch stays")
}
