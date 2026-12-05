package server_test

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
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
//   - It can reject any update of a given name. It accepts a body at the version that it
//     holds.
type envoyLikeClient struct {
	st *channelDeltaStream

	mu       sync.Mutex
	versions map[string]string
	reject   map[string]bool
	events   []e2eEvent
	// early is sent one time, before the client rejects a response.
	early *earlyRequest
	// subscribed is the set of names that the client requests. If it is nil, the client
	// has a wildcard subscription.
	subscribed map[string]bool
	// rejectedBodies maps a name to the versions of its body that the client rejected, and
	// to the number of times that it rejected each one.
	rejectedBodies map[string]map[string]int
	// violations lists the bodies that the server sent too often at a rejected version.
	violations []string
	// noTTL is the set of names whose held version has no TTL. Envoy sets or clears the TTL
	// of a name with each resource that it accepts, and a name without a TTL does not
	// expire.
	noTTL map[string]bool
	// stop ends the stream of the client.
	stop func()
	// delay is the time in nanoseconds that the client waits before it answers.
	delay atomic.Int64
}

// earlyRequest is a request that the client sends before it rejects a response, and
// has no nonce.
type earlyRequest struct {
	subscribe   []string
	unsubscribe []string
	// wait is the number of further responses that the client reads before it answers
	// any response.
	wait int
	// until, if it is not nil, makes the client read further responses until it returns
	// true for one of them, before the client answers any response.
	until func(*discovery.DeltaDiscoveryResponse) bool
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
			for i := 0; i < early.wait || early.until != nil; i++ {
				more, ok := recv()
				if !ok {
					return
				}
				responses = append(responses, more)
				nacks = append(nacks, c.handle(more))
				if early.until != nil && early.until(more) {
					break
				}
			}
		}
		if d := time.Duration(c.delay.Load()); d > 0 {
			select {
			case <-time.After(d):
			case <-ctx.Done():
				return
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

// rejectsBody reports whether the client rejects the body of the name at the version. The
// client rejects an update of a name that it is told to reject. It accepts the version
// that it holds. The caller must hold c.mu.
func (c *envoyLikeClient) rejectsBody(name, version string) bool {
	return c.reject[name] && c.versions[name] != version
}

// maxRejectedBodies is the largest number of times that the server can send a body that
// the client rejects. The first send and the sends of the split resend count. A resend
// of N names takes at most log2(N) splits, so for 5 names the limit is the first send,
// 3 splits and 1 more.
const maxRejectedBodies = 5

// recordBody checks a body that the client received, and counts it if the client
// rejects it. The caller must hold c.mu.
func (c *envoyLikeClient) recordBody(name, version string) {
	if !c.rejectsBody(name, version) {
		return
	}
	if c.rejectedBodies[name] == nil {
		c.rejectedBodies[name] = map[string]int{}
	}
	c.rejectedBodies[name][version]++
	if n := c.rejectedBodies[name][version]; n > maxRejectedBodies {
		c.violations = append(c.violations, fmt.Sprintf("body of %s at version %.8s rejected %d times", name, version, n))
	}
}

// rejects reports whether the client rejects the response. The caller must hold c.mu.
func (c *envoyLikeClient) rejects(resp *discovery.DeltaDiscoveryResponse) bool {
	for _, r := range resp.GetResources() {
		switch {
		case r.GetResource() != nil:
			if c.rejectsBody(r.GetName(), r.GetVersion()) {
				return true
			}
		case c.versions[r.GetName()] != r.GetVersion():
			return true
		case c.subscribed != nil && !c.subscribed[r.GetName()]:
			// A resource without a body is a heartbeat only for a requested name.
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
			c.recordBody(r.GetName(), r.GetVersion())
		}
	}
	if !event.nacked {
		for _, r := range resp.GetResources() {
			// The client ignores a resource that it no longer requests.
			if c.subscribed == nil || c.subscribed[r.GetName()] {
				c.versions[r.GetName()] = r.GetVersion()
				if c.noTTL == nil {
					c.noTTL = map[string]bool{}
				}
				c.noTTL[r.GetName()] = r.GetTtl() == nil
			}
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
	if early != nil && c.subscribed != nil {
		for _, name := range early.subscribe {
			c.subscribed[name] = true
		}
		for _, name := range early.unsubscribe {
			delete(c.subscribed, name)
			delete(c.versions, name)
		}
	}
	return early
}

func (c *envoyLikeClient) setReject(name string, reject bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reject[name] = reject
}

// drop makes the client forget the resources, as a TTL expiry does.
func (c *envoyLikeClient) drop(names ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, name := range names {
		delete(c.versions, name)
	}
}

// subscribe makes the client request the names, with a request that has no nonce. The
// client forgets the rejected bodies of the names, because the server sends them again.
func (c *envoyLikeClient) subscribe(names ...string) {
	c.mu.Lock()
	for _, name := range names {
		c.subscribed[name] = true
		delete(c.rejectedBodies, name)
	}
	c.mu.Unlock()
	c.st.recv <- &discovery.DeltaDiscoveryRequest{Node: &core.Node{Id: e2eNode}, TypeUrl: rsrc.EndpointType, ResourceNamesSubscribe: names}
}

// unsubscribe makes the client stop the request for the names, with a request that has
// no nonce. The client removes the resources.
func (c *envoyLikeClient) unsubscribe(names ...string) {
	c.mu.Lock()
	for _, name := range names {
		delete(c.subscribed, name)
		delete(c.versions, name)
	}
	c.mu.Unlock()
	c.st.recv <- &discovery.DeltaDiscoveryRequest{Node: &core.Node{Id: e2eNode}, TypeUrl: rsrc.EndpointType, ResourceNamesUnsubscribe: names}
}

// settle waits until the client has received at least minQuiet events that are accepted
// heartbeats, after the last event that is not one. If the client holds nothing, no
// heartbeats come. Then it waits until no response comes for 30 intervals. The server
// then has no pending recovery.
func (c *envoyLikeClient) settle(t *testing.T, minQuiet int) {
	t.Helper()
	lastLen, lastChange := -1, time.Now()
	require.Eventually(t, func() bool {
		events := c.snapshotEvents()
		if len(events) != lastLen {
			lastLen, lastChange = len(events), time.Now()
		}
		quiet := 0
		for i := len(events) - 1; i >= 0 && events[i].heartbeat && !events[i].nacked; i-- {
			quiet++
		}
		return quiet >= minQuiet || time.Since(lastChange) >= 30*e2eInterval
	}, 15*time.Second, e2eInterval, "the client does not settle")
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
	}, 15*time.Second, time.Millisecond, "no matching response")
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

	streamCtx, stopStream := context.WithCancel(ctx)
	st := startDeltaServer(streamCtx, t, c)
	client := &envoyLikeClient{st: st, stop: stopStream, versions: map[string]string{}, reject: map[string]bool{}, rejectedBodies: map[string]map[string]int{}}
	if len(subscribe) > 0 {
		client.subscribed = map[string]bool{}
		for _, name := range subscribe {
			client.subscribed[name] = true
		}
	}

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

	// The client rejected the resend of b alone, so b expired and its content is bad. The
	// server sends nothing more for b, in 6 intervals.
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

func TestDeltaHeartbeatBetweenRejectedUpdateAndItsNACKOmitsTheName(t *testing.T) {
	ttl := map[string]time.Duration{"a": time.Minute, "b": time.Minute, "c": time.Minute, "x": time.Minute}
	ports := map[string]uint32{"a": 1, "b": 1, "c": 1, "x": 1}
	c, client := startE2E(t, e2eSnapshot(t, "1", ports, ttl), "a", "b", "c", "x")
	first := client.snapshotEvents()[0]

	// The client unsubscribes from x, and then it reads a heartbeat before it answers the
	// rejected update.
	client.setReject("a", true)
	client.mu.Lock()
	client.early = &earlyRequest{unsubscribe: []string{"x"}, wait: 1}
	client.mu.Unlock()
	ports["a"] = 2
	require.NoError(t, c.SetSnapshot(t.Context(), e2eNode, e2eSnapshot(t, "2", ports, ttl)))

	nack := client.waitEvent(t, 1, func(e e2eEvent) bool { return e.nacked && e.bodies["a"] })
	rejectedVersion := client.snapshotEvents()[nack].versions["a"]

	// The server does not know if the client holds a@v1 or a@v2 before it gets the answer.
	// For this reason, the heartbeat has no a. The client accepts the heartbeat.
	between := client.waitEvent(t, nack+1, func(e e2eEvent) bool { return e.heartbeat })
	assert.False(t, client.snapshotEvents()[between].nacked)
	assert.NotContains(t, client.snapshotEvents()[between].versions, "a")

	// After the answer, the heartbeats carry a at the held version.
	beat := client.waitEvent(t, between+1, isHeartbeatOf("a", "b", "c"))
	client.waitEvent(t, beat+1, isHeartbeatOf("a", "b", "c"))
	for _, e := range client.snapshotEvents()[between:] {
		assert.False(t, e.nacked)
		assert.True(t, e.heartbeat, "the server does not send a response with bodies")
		assert.NotEqual(t, rejectedVersion, e.versions["a"], "the client receives a@v2 again")
	}
	assert.Equal(t, first.versions["a"], client.snapshotEvents()[beat].versions["a"])
}

func hasBody(resp *discovery.DeltaDiscoveryResponse) bool {
	for _, r := range resp.GetResources() {
		if r.GetResource() != nil {
			return true
		}
	}
	return false
}

func TestDeltaRejectedHeartbeatThenUnansweredRejectedUpdateSendsUpdateOnce(t *testing.T) {
	ttl := map[string]time.Duration{"a": time.Minute, "b": time.Minute, "c": time.Minute}
	ports := map[string]uint32{"a": 1, "b": 1, "c": 1}
	c, client := startE2E(t, e2eSnapshot(t, "1", ports, ttl), "a", "b", "c")
	first := client.snapshotEvents()[0]

	// b expires, so the client rejects the next heartbeat. Before it answers, it sends a
	// request that gets no response. Then a changes, and the client rejects that update
	// too. The client answers both responses together.
	client.setReject("a", true)
	client.mu.Lock()
	client.early = &earlyRequest{unsubscribe: []string{"x"}, until: hasBody}
	client.mu.Unlock()
	client.drop("b")
	heartbeat := client.waitEvent(t, 1, func(e e2eEvent) bool { return e.nacked && e.heartbeat })
	ports["a"] = 2
	require.NoError(t, c.SetSnapshot(t.Context(), e2eNode, e2eSnapshot(t, "2", ports, ttl)))
	update := client.waitEvent(t, heartbeat+1, func(e e2eEvent) bool { return e.nacked && e.bodies["a"] })
	rejectedVersion := client.snapshotEvents()[update].versions["a"]

	// b comes back with a body, and the heartbeats of a, b and c go on.
	client.waitEvent(t, update+1, func(e e2eEvent) bool { return e.bodies["b"] && !e.nacked })
	beat := client.waitEvent(t, update+1, isHeartbeatOf("a", "b", "c"))
	client.waitEvent(t, beat+1, isHeartbeatOf("a", "b", "c"))

	sent := 0
	for _, e := range client.snapshotEvents() {
		if e.bodies["a"] && e.versions["a"] == rejectedVersion {
			sent++
		}
	}
	assert.Equal(t, 1, sent, "the server sends a@v2 one time")
	last := client.snapshotEvents()[beat+1]
	assert.Equal(t, first.versions["a"], last.versions["a"])
	assert.False(t, last.nacked)
}

func TestDeltaRejectedResendKeepsHeartbeatsOfOtherResources(t *testing.T) {
	ttl := map[string]time.Duration{"a": time.Minute, "b": time.Minute}
	_, client := startE2E(t, e2eSnapshot(t, "1", map[string]uint32{"a": 1, "b": 1}, ttl), "a", "b")
	beat := client.waitEvent(t, 1, isHeartbeatOf("a", "b"))

	// The client rejects updates of a, and then a expires. The client rejects the next
	// heartbeat, and then it rejects the resend of a.
	client.setReject("a", true)
	client.drop("a")
	rejected := client.waitEvent(t, beat+1, func(e e2eEvent) bool { return e.nacked && e.bodies["a"] })

	// The server sends a alone in a heartbeat, and the client rejects it. Then the server
	// stops the heartbeats of a. The heartbeats of b go on.
	alone := client.waitEvent(t, rejected+1, func(e e2eEvent) bool { return e.nacked && isHeartbeatOf("a")(e) })
	resendA := client.waitEvent(t, alone+1, func(e e2eEvent) bool { return e.nacked && e.bodies["a"] })
	only := client.waitEvent(t, resendA+1, isHeartbeatOf("b"))
	client.waitEvent(t, only+1, isHeartbeatOf("b"))
	for _, e := range client.snapshotEvents()[only:] {
		assert.False(t, e.nacked)
		assert.NotContains(t, e.versions, "a")
	}
}

func TestDeltaRejectedHeartbeatKeepsHeartbeatsOfHeldName(t *testing.T) {
	ttl := map[string]time.Duration{"a": time.Minute, "b": time.Minute}
	ports := map[string]uint32{"a": 1, "b": 1}
	c, client := startE2E(t, e2eSnapshot(t, "1", ports, ttl), "a", "b")
	first := client.snapshotEvents()[0]

	// The client rejects a@v2 and holds a@v1. Then b expires, and the client rejects the
	// next heartbeat.
	client.setReject("a", true)
	ports["a"] = 2
	require.NoError(t, c.SetSnapshot(t.Context(), e2eNode, e2eSnapshot(t, "2", ports, ttl)))
	nack := client.waitEvent(t, 1, func(e e2eEvent) bool { return e.nacked })
	beat := client.waitEvent(t, nack+1, isHeartbeatOf("a", "b"))
	client.drop("b")
	rejected := client.waitEvent(t, beat+1, func(e e2eEvent) bool { return e.nacked && e.heartbeat })

	// b comes back, and the heartbeats of a at the held version go on.
	client.waitEvent(t, rejected+1, func(e e2eEvent) bool { return e.bodies["b"] && !e.nacked })
	later := client.waitEvent(t, rejected+1, isHeartbeatOf("a", "b"))
	client.waitEvent(t, later+1, isHeartbeatOf("a", "b"))
	for _, e := range client.snapshotEvents()[later:] {
		assert.False(t, e.nacked)
		assert.Equal(t, first.versions["a"], e.versions["a"])
	}
}

func TestDeltaRejectedHeartbeatStopsOnlyTheExpiredHeldName(t *testing.T) {
	ttl := map[string]time.Duration{"a": time.Minute, "b": time.Minute}
	ports := map[string]uint32{"a": 1, "b": 1}
	c, client := startE2E(t, e2eSnapshot(t, "1", ports, ttl), "a", "b")

	// The client rejects a@v2, and then a expires. The client rejects the next heartbeat.
	client.setReject("a", true)
	ports["a"] = 2
	require.NoError(t, c.SetSnapshot(t.Context(), e2eNode, e2eSnapshot(t, "2", ports, ttl)))
	nack := client.waitEvent(t, 1, func(e e2eEvent) bool { return e.nacked })
	beat := client.waitEvent(t, nack+1, isHeartbeatOf("a", "b"))
	client.drop("a")

	// The server sends a alone in a heartbeat, and the client rejects it. Then the
	// server stops the heartbeats of a, and the heartbeats of b go on.
	rejected := client.waitEvent(t, beat+1, func(e e2eEvent) bool { return e.nacked && e.heartbeat })
	alone := client.waitEvent(t, rejected+1, func(e e2eEvent) bool { return e.nacked && isHeartbeatOf("a")(e) })
	only := client.waitEvent(t, alone+1, isHeartbeatOf("b"))
	client.waitEvent(t, only+1, isHeartbeatOf("b"))
	for _, e := range client.snapshotEvents()[only:] {
		assert.False(t, e.nacked)
		assert.NotContains(t, e.versions, "a")
	}
}

func TestDeltaRejectedResendKeepsHeartbeatsOfTheVersionTheClientHolds(t *testing.T) {
	ttl := map[string]time.Duration{"b": time.Minute, "d": time.Minute}
	ports := map[string]uint32{"b": 1, "d": 1}
	c, client := startE2E(t, e2eSnapshot(t, "1", ports, ttl), "b", "d")
	first := client.snapshotEvents()[0]

	// The client rejects updates of b and holds b@v1. Then d expires, and the client
	// rejects the next heartbeat. The client answers late. Before that, b changes. No
	// watch is open, so the server sends nothing for b.
	client.setReject("b", true)
	client.delay.Store(int64(10 * e2eInterval))
	client.drop("d")
	rejected := client.waitEvent(t, 1, func(e e2eEvent) bool { return e.nacked && e.heartbeat })
	ports["b"] = 2
	require.NoError(t, c.SetSnapshot(t.Context(), e2eNode, e2eSnapshot(t, "2", ports, ttl)))
	client.delay.Store(0)

	// The server sends b@v2 and d again. The client rejects b@v2. It holds b@v1 and
	// accepts d. The heartbeats of b at v1 go on.
	resend := client.waitEvent(t, rejected+1, func(e e2eEvent) bool { return e.nacked && e.bodies["b"] })
	rejectedVersion := client.snapshotEvents()[resend].versions["b"]
	atHeld := func(e e2eEvent) bool { return e.heartbeat && !e.nacked && e.versions["b"] == first.versions["b"] }
	beat := client.waitEvent(t, resend+1, atHeld)
	client.waitEvent(t, beat+1, atHeld)
	for _, e := range client.snapshotEvents()[resend+1:] {
		assert.NotEqual(t, rejectedVersion, e.versions["b"], "the client receives b@v2 again")
	}
}

func TestDeltaExpiredNameThatSharedARejectedResendGetsItsBodyAlone(t *testing.T) {
	ttl := map[string]time.Duration{"a": time.Minute, "b": time.Minute}
	_, client := startE2E(t, e2eSnapshot(t, "1", map[string]uint32{"a": 1, "b": 1}, ttl), "a", "b")
	beat := client.waitEvent(t, 1, isHeartbeatOf("a", "b"))

	// Both names expire, and the client rejects the content of a. The client rejects the
	// resend of a and b together because of a. b is healthy, but it shared the resend.
	client.setReject("a", true)
	client.drop("a", "b")
	shared := client.waitEvent(t, beat+1, func(e e2eEvent) bool { return e.nacked && e.bodies["a"] && e.bodies["b"] })

	// The server finds a, and stops it. It sends b alone with a body, and the client
	// accepts it. The heartbeats of b go on.
	alone := client.waitEvent(t, shared+1, func(e e2eEvent) bool {
		return !e.nacked && e.bodies["b"] && len(e.versions) == 1
	})
	later := client.waitEvent(t, alone+1, isHeartbeatOf("b"))
	client.waitEvent(t, later+1, isHeartbeatOf("b"))
	for _, e := range client.snapshotEvents()[later:] {
		assert.False(t, e.nacked)
		assert.NotContains(t, e.versions, "a", "the server stopped a")
	}
}
