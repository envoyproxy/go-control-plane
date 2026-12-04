package server_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/status"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	rsrc "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/test/resource/v3"
)

const (
	e2eNode     = "node"
	e2eInterval = 10 * time.Millisecond
)

// e2eEvent is one response that the test client received.
type e2eEvent struct {
	// versions maps the name of each resource in the response to its version.
	versions map[string]string
	// bodies is the set of names of the resources that have a body.
	bodies map[string]bool
	// ttls maps the name of each resource to its TTL. A resource without a TTL has no
	// entry.
	ttls map[string]time.Duration
	// heartbeat is true if the response has at least one resource and no resource has a
	// body.
	heartbeat bool
	// nacked is true if the client rejected the response.
	nacked bool
}

// envoyLikeClient behaves like Envoy for delta xDS:
//   - It rejects a response as a whole, and then it changes nothing.
//   - It accepts a resource without a body only if the version of the resource is the
//     version that it holds. Otherwise, it rejects the response.
//   - It can reject any response that has a body for a given name.
type envoyLikeClient struct {
	st *channelDeltaStream

	mu       sync.Mutex
	versions map[string]string
	reject   map[string]bool
	events   []e2eEvent
	// early is sent once, before the client rejects a response.
	early *earlyRequest
}

// earlyRequest is a request that the client sends before it rejects a response, and
// has no nonce.
type earlyRequest struct {
	subscribe   []string
	unsubscribe []string
	// wait is the number of further responses that the client reads before it answers
	// any response.
	wait int
}

func (c *envoyLikeClient) run(ctx context.Context) {
	recv := func() (*discovery.DeltaDiscoveryResponse, bool) {
		select {
		case resp := <-c.st.sent:
			return resp, true
		case <-ctx.Done():
			return nil, false
		}
	}
	send := func(req *discovery.DeltaDiscoveryRequest) bool {
		req.Node = &core.Node{Id: e2eNode}
		req.TypeUrl = rsrc.EndpointType
		select {
		case c.st.recv <- req:
			return true
		case <-ctx.Done():
			return false
		}
	}
	for {
		resp, ok := recv()
		if !ok {
			return
		}
		responses := []*discovery.DeltaDiscoveryResponse{resp}
		nacks := []bool{c.handle(resp)}
		if early := c.takeEarlyRequest(nacks[0]); early != nil {
			if !send(&discovery.DeltaDiscoveryRequest{
				ResourceNamesSubscribe:   early.subscribe,
				ResourceNamesUnsubscribe: early.unsubscribe,
			}) {
				return
			}
			for range early.wait {
				more, ok := recv()
				if !ok {
					return
				}
				responses = append(responses, more)
				nacks = append(nacks, c.handle(more))
			}
		}
		for i, r := range responses {
			req := &discovery.DeltaDiscoveryRequest{ResponseNonce: r.GetNonce()}
			if nacks[i] {
				req.ErrorDetail = &status.Status{Message: "rejected"}
			}
			if !send(req) {
				return
			}
		}
	}
}

// rejects reports whether the client rejects the response. The caller must hold c.mu.
func (c *envoyLikeClient) rejects(resp *discovery.DeltaDiscoveryResponse) bool {
	for _, r := range resp.GetResources() {
		if r.GetResource() != nil {
			if c.reject[r.GetName()] {
				return true
			}
		} else if c.versions[r.GetName()] != r.GetVersion() {
			return true
		}
	}
	return false
}

// handle applies the response if the client accepts it, records it, and reports whether
// the client rejected it.
func (c *envoyLikeClient) handle(resp *discovery.DeltaDiscoveryResponse) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	event := e2eEvent{
		versions:  map[string]string{},
		bodies:    map[string]bool{},
		ttls:      map[string]time.Duration{},
		heartbeat: len(resp.GetResources()) > 0,
		nacked:    c.rejects(resp),
	}
	for _, r := range resp.GetResources() {
		event.versions[r.GetName()] = r.GetVersion()
		if r.GetTtl() != nil {
			event.ttls[r.GetName()] = r.GetTtl().AsDuration()
		}
		if r.GetResource() != nil {
			event.bodies[r.GetName()] = true
			event.heartbeat = false
		}
	}
	if !event.nacked {
		for _, r := range resp.GetResources() {
			c.versions[r.GetName()] = r.GetVersion()
		}
		for _, name := range resp.GetRemovedResources() {
			delete(c.versions, name)
		}
	}
	c.events = append(c.events, event)
	return event.nacked
}

// takeEarlyRequest returns the early request for a response that the client rejects, and
// forgets it. It returns nil if there is none.
func (c *envoyLikeClient) takeEarlyRequest(nacked bool) *earlyRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !nacked {
		return nil
	}
	early := c.early
	c.early = nil
	return early
}

func (c *envoyLikeClient) setReject(name string, reject bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reject[name] = reject
}

// drop makes the client forget a resource, as a TTL expiry does.
func (c *envoyLikeClient) drop(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.versions, name)
}

func (c *envoyLikeClient) snapshotEvents() []e2eEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]e2eEvent(nil), c.events...)
}

// waitEvent waits for the first event at index from or later that satisfies match. It
// returns the index of that event.
func (c *envoyLikeClient) waitEvent(t *testing.T, from int, match func(e2eEvent) bool) int {
	t.Helper()
	found := -1
	require.Eventually(t, func() bool {
		events := c.snapshotEvents()
		for i := from; i < len(events); i++ {
			if match(events[i]) {
				found = i
				return true
			}
		}
		return false
	}, 5*time.Second, time.Millisecond, "no matching response")
	return found
}

// e2eSnapshot makes a snapshot of endpoints. A name maps to its port. The names in ttl
// have a TTL of the given duration.
func e2eSnapshot(t *testing.T, version string, ports map[string]uint32, ttl map[string]time.Duration) *cache.Snapshot {
	t.Helper()
	var resources []types.ResourceWithTTL
	for name, port := range ports {
		res := types.ResourceWithTTL{Resource: resource.MakeEndpoint(name, port)}
		if d, ok := ttl[name]; ok {
			res.TTL = &d
		}
		resources = append(resources, res)
	}
	snapshot, err := cache.NewSnapshotWithTTLs(version, map[rsrc.Type][]types.ResourceWithTTL{rsrc.EndpointType: resources})
	require.NoError(t, err)
	return snapshot
}

// startE2E starts a delta server on a heartbeating cache, and a client that has
// subscribed to the endpoints in subscribe, or to all endpoints if there are none. It waits until the client has accepted the first response.
func startE2E(t *testing.T, first *cache.Snapshot, subscribe ...string) (cache.SnapshotCache, *envoyLikeClient) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	c := cache.NewSnapshotCacheWithHeartbeating(ctx, false, cache.IDHash{}, log.NewTestLogger(t), e2eInterval)
	require.NoError(t, c.SetSnapshot(ctx, e2eNode, first))

	st := startDeltaServer(ctx, t, c)
	client := &envoyLikeClient{st: st, versions: map[string]string{}, reject: map[string]bool{}}

	var wg sync.WaitGroup
	wg.Go(func() { client.run(st.ctx) })
	t.Cleanup(func() {
		cancel()
		wg.Wait()
	})

	st.recv <- &discovery.DeltaDiscoveryRequest{Node: &core.Node{Id: e2eNode}, TypeUrl: rsrc.EndpointType, ResourceNamesSubscribe: subscribe}
	client.waitEvent(t, 0, func(e e2eEvent) bool { return !e.nacked && len(e.bodies) > 0 })
	return c, client
}

func isHeartbeatOf(names ...string) func(e2eEvent) bool {
	return func(e e2eEvent) bool {
		if !e.heartbeat || len(e.versions) != len(names) {
			return false
		}
		for _, name := range names {
			if _, ok := e.versions[name]; !ok {
				return false
			}
		}
		return true
	}
}

func TestDeltaNACKedUpdateKeepsHeartbeatsAtHeldVersion(t *testing.T) {
	ttl := map[string]time.Duration{"a": time.Minute, "b": time.Minute}
	c, client := startE2E(t, e2eSnapshot(t, "1", map[string]uint32{"a": 1, "b": 1}, ttl))
	first := client.snapshotEvents()[0]

	client.setReject("a", true)
	require.NoError(t, c.SetSnapshot(t.Context(), e2eNode, e2eSnapshot(t, "2", map[string]uint32{"a": 2, "b": 1}, ttl)))

	nack := client.waitEvent(t, 1, func(e e2eEvent) bool { return e.nacked })
	update := client.snapshotEvents()[nack]
	assert.True(t, update.bodies["a"])
	assert.NotEqual(t, first.versions["a"], update.versions["a"])
	assert.NotContains(t, update.versions, "b", "b did not change")

	// Heartbeats carry a at the held version and b at the current version. The client
	// rejects none of them.
	beat := client.waitEvent(t, nack+1, isHeartbeatOf("a", "b"))
	client.waitEvent(t, beat+1, isHeartbeatOf("a", "b"))
	for _, e := range client.snapshotEvents()[nack+1:] {
		assert.False(t, e.nacked)
		assert.True(t, e.heartbeat, "the server does not send the rejected update again")
		assert.Equal(t, first.versions["a"], e.versions["a"])
		assert.Equal(t, first.versions["b"], e.versions["b"])
		assert.Equal(t, time.Minute, e.ttls["a"])
	}
}

func TestDeltaNACKedHeartbeatResendsOnce(t *testing.T) {
	ttl := map[string]time.Duration{"a": time.Minute, "b": time.Minute}
	_, client := startE2E(t, e2eSnapshot(t, "1", map[string]uint32{"a": 1, "b": 1}, ttl))
	beat := client.waitEvent(t, 1, isHeartbeatOf("a", "b"))

	client.drop("b")
	nack := client.waitEvent(t, beat+1, func(e e2eEvent) bool { return e.nacked })
	assert.True(t, client.snapshotEvents()[nack].heartbeat)

	// The server sends b with a body one time. Later, heartbeats contain b again.
	resend := client.waitEvent(t, nack+1, func(e e2eEvent) bool { return e.bodies["b"] })
	assert.False(t, client.snapshotEvents()[resend].nacked)
	later := client.waitEvent(t, resend+1, isHeartbeatOf("a", "b"))
	client.waitEvent(t, later+1, isHeartbeatOf("a", "b"))

	bodies := 0
	for _, e := range client.snapshotEvents()[nack+1:] {
		assert.False(t, e.nacked)
		if e.bodies["b"] {
			bodies++
		}
	}
	assert.Equal(t, 1, bodies)
}

func TestDeltaNACKedResendDoesNotLoop(t *testing.T) {
	// Only b has a TTL, so the heartbeat has only b.
	ttl := map[string]time.Duration{"b": time.Minute}
	_, client := startE2E(t, e2eSnapshot(t, "1", map[string]uint32{"a": 1, "b": 1}, ttl))
	beat := client.waitEvent(t, 1, isHeartbeatOf("b"))

	client.setReject("b", true)
	client.drop("b")
	nack := client.waitEvent(t, beat+1, func(e e2eEvent) bool { return e.nacked })
	assert.True(t, client.snapshotEvents()[nack].heartbeat)
	resend := client.waitEvent(t, nack+1, func(e e2eEvent) bool { return e.bodies["b"] })
	require.True(t, client.snapshotEvents()[resend].nacked)

	// The client rejected the resend. The server sends nothing more for b, in 6 intervals.
	time.Sleep(6 * e2eInterval)
	assert.Len(t, client.snapshotEvents(), resend+1)
}

func TestDeltaHeldResourceGetsCurrentVersionAfterChange(t *testing.T) {
	ttl := map[string]time.Duration{"a": time.Minute, "b": time.Minute}
	c, client := startE2E(t, e2eSnapshot(t, "1", map[string]uint32{"a": 1, "b": 1}, ttl))
	first := client.snapshotEvents()[0]

	client.setReject("a", true)
	require.NoError(t, c.SetSnapshot(t.Context(), e2eNode, e2eSnapshot(t, "2", map[string]uint32{"a": 2, "b": 1}, ttl)))
	nack := client.waitEvent(t, 1, func(e e2eEvent) bool { return e.nacked })
	client.waitEvent(t, nack+1, isHeartbeatOf("a", "b"))

	// The client accepts the next change of a.
	client.setReject("a", false)
	require.NoError(t, c.SetSnapshot(t.Context(), e2eNode, e2eSnapshot(t, "3", map[string]uint32{"a": 3, "b": 1}, ttl)))
	accepted := client.waitEvent(t, nack+1, func(e e2eEvent) bool { return e.bodies["a"] && !e.nacked })
	current := client.snapshotEvents()[accepted].versions["a"]
	assert.NotEqual(t, first.versions["a"], current)

	// After that, the heartbeats carry the current version.
	client.waitEvent(t, accepted+1, func(e e2eEvent) bool {
		return isHeartbeatOf("a", "b")(e) && e.versions["a"] == current
	})
	for _, e := range client.snapshotEvents()[accepted+1:] {
		assert.False(t, e.nacked)
		assert.Equal(t, current, e.versions["a"])
	}
}

func TestDeltaTTLChangeArrivesAfterHeartbeats(t *testing.T) {
	ttl := map[string]time.Duration{"a": time.Minute}
	c, client := startE2E(t, e2eSnapshot(t, "1", map[string]uint32{"a": 1}, ttl))
	beat := client.waitEvent(t, 1, isHeartbeatOf("a"))
	beat = client.waitEvent(t, beat+1, isHeartbeatOf("a"))

	changed := map[string]time.Duration{"a": 2 * time.Minute}
	require.NoError(t, c.SetSnapshot(t.Context(), e2eNode, e2eSnapshot(t, "2", map[string]uint32{"a": 1}, changed)))
	update := client.waitEvent(t, beat+1, func(e e2eEvent) bool { return e.bodies["a"] })
	assert.Equal(t, 2*time.Minute, client.snapshotEvents()[update].ttls["a"])
	assert.False(t, client.snapshotEvents()[update].nacked)
}

func TestDeltaNACKedHeartbeatAfterNACKedUpdateRecoversOthers(t *testing.T) {
	ttl := map[string]time.Duration{"a": time.Minute, "b": time.Minute, "c": time.Minute}
	c, client := startE2E(t, e2eSnapshot(t, "1", map[string]uint32{"a": 1, "b": 1, "c": 1}, ttl))
	first := client.snapshotEvents()[0]

	// The client rejects a@v2 and keeps a@v1.
	client.setReject("a", true)
	require.NoError(t, c.SetSnapshot(t.Context(), e2eNode, e2eSnapshot(t, "2", map[string]uint32{"a": 2, "b": 1, "c": 1}, ttl)))
	rejected := client.waitEvent(t, 1, func(e e2eEvent) bool { return e.nacked })
	rejectedVersion := client.snapshotEvents()[rejected].versions["a"]
	beat := client.waitEvent(t, rejected+1, isHeartbeatOf("a", "b", "c"))

	// b expires. The next heartbeat has b, which the client does not hold, so the client
	// rejects it.
	client.drop("b")
	nack := client.waitEvent(t, beat+1, func(e e2eEvent) bool { return e.nacked })
	assert.True(t, client.snapshotEvents()[nack].heartbeat)

	// The server sends b with a body again, and the client accepts it. Later heartbeats
	// carry c.
	resend := client.waitEvent(t, nack+1, func(e e2eEvent) bool { return e.bodies["b"] })
	assert.False(t, client.snapshotEvents()[resend].nacked)
	assert.NotContains(t, client.snapshotEvents()[resend].versions, "a", "the server does not send a@v2 again")
	heartbeatOfC := func(e e2eEvent) bool { return e.heartbeat && e.versions["c"] == first.versions["c"] }
	later := client.waitEvent(t, resend+1, heartbeatOfC)
	client.waitEvent(t, later+1, heartbeatOfC)

	for _, e := range client.snapshotEvents()[nack+1:] {
		assert.False(t, e.nacked)
		if e.bodies["a"] {
			assert.NotEqual(t, rejectedVersion, e.versions["a"], "the client receives a@v2 again")
		}
	}
}

func TestDeltaNACKArrivingAfterLaterResponseKeepsHeartbeats(t *testing.T) {
	ttl := map[string]time.Duration{"a": time.Minute, "b": time.Minute, "c": time.Minute, "d": time.Minute}
	ports := map[string]uint32{"a": 1, "b": 1, "c": 1, "d": 1}
	c, client := startE2E(t, e2eSnapshot(t, "1", ports, ttl), "a", "b", "c")
	first := client.snapshotEvents()[0]

	// Before the client rejects the update of a, it subscribes to d. The server answers
	// with a response for d, so the NACK is not for the last response.
	client.setReject("a", true)
	client.mu.Lock()
	client.early = &earlyRequest{subscribe: []string{"d"}}
	client.mu.Unlock()
	ports["a"] = 2
	require.NoError(t, c.SetSnapshot(t.Context(), e2eNode, e2eSnapshot(t, "2", ports, ttl)))

	nack := client.waitEvent(t, 1, func(e e2eEvent) bool { return e.nacked })
	rejectedVersion := client.snapshotEvents()[nack].versions["a"]
	client.waitEvent(t, nack+1, func(e e2eEvent) bool { return e.bodies["d"] })

	// The heartbeats carry a at the held version, and the client rejects none of them.
	beat := client.waitEvent(t, nack+1, isHeartbeatOf("a", "b", "c", "d"))
	client.waitEvent(t, beat+1, isHeartbeatOf("a", "b", "c", "d"))
	for _, e := range client.snapshotEvents()[nack+1:] {
		assert.False(t, e.nacked)
		if e.heartbeat {
			assert.Equal(t, first.versions["a"], e.versions["a"])
		}
		assert.NotEqual(t, rejectedVersion, e.versions["a"], "the client receives a@v2 again")
	}
}

func TestDeltaHeartbeatBetweenRejectedUpdateAndItsNACKKeepsHeartbeats(t *testing.T) {
	ttl := map[string]time.Duration{"a": time.Minute, "b": time.Minute, "c": time.Minute, "x": time.Minute}
	ports := map[string]uint32{"a": 1, "b": 1, "c": 1, "x": 1}
	c, client := startE2E(t, e2eSnapshot(t, "1", ports, ttl), "a", "b", "c", "x")
	first := client.snapshotEvents()[0]

	// The client unsubscribes from x, and then it reads a heartbeat before it answers the
	// rejected update. It rejects that heartbeat too, because it does not hold a@v2.
	client.setReject("a", true)
	client.mu.Lock()
	client.early = &earlyRequest{unsubscribe: []string{"x"}, wait: 1}
	client.mu.Unlock()
	ports["a"] = 2
	require.NoError(t, c.SetSnapshot(t.Context(), e2eNode, e2eSnapshot(t, "2", ports, ttl)))

	nack := client.waitEvent(t, 1, func(e e2eEvent) bool { return e.nacked && e.bodies["a"] })
	rejectedVersion := client.snapshotEvents()[nack].versions["a"]
	rejectedHeartbeat := client.waitEvent(t, nack+1, func(e e2eEvent) bool { return e.nacked && e.heartbeat })

	// After both rejections, the heartbeats carry a at the held version.
	beat := client.waitEvent(t, rejectedHeartbeat+1, isHeartbeatOf("a", "b", "c"))
	client.waitEvent(t, beat+1, isHeartbeatOf("a", "b", "c"))
	for _, e := range client.snapshotEvents()[rejectedHeartbeat+1:] {
		assert.False(t, e.nacked)
		assert.True(t, e.heartbeat, "the server does not send a response with bodies")
		assert.Equal(t, first.versions["a"], e.versions["a"])
		assert.NotEqual(t, rejectedVersion, e.versions["a"], "the client receives a@v2 again")
	}
}
