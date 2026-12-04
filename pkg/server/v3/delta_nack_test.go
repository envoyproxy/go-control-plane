package server_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/status"

	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	rsrc "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/test/resource/v3"
)

// nackWatchCall is one call of CreateDeltaWatch.
type nackWatchCall struct {
	req *discovery.DeltaDiscoveryRequest
	sub cache.Subscription
	out chan cache.DeltaResponse
}

// nackWatcher is a ConfigWatcher that never answers by itself. It hands every delta watch
// to the test, which then decides what to send.
type nackWatcher struct {
	calls chan nackWatchCall
}

func (w *nackWatcher) Fetch(context.Context, *discovery.DiscoveryRequest) (cache.Response, error) {
	return nil, nil
}

func (w *nackWatcher) CreateWatch(*cache.Request, cache.Subscription, chan cache.Response) (func(), error) {
	return func() {}, nil
}

func (w *nackWatcher) CreateDeltaWatch(req *discovery.DeltaDiscoveryRequest, sub cache.Subscription, out chan cache.DeltaResponse) (func(), error) {
	w.calls <- nackWatchCall{req: req, sub: sub, out: out}
	return func() {}, nil
}

// versionedResponse is a delta response whose resources carry the versions of the returned
// map, as the real cache does. NewTestRawDeltaResponse computes other versions.
type versionedResponse struct {
	*cache.RawDeltaResponse
	versions map[string]string
}

func (r versionedResponse) GetDeltaDiscoveryResponse() (*discovery.DeltaDiscoveryResponse, error) {
	resp, err := r.RawDeltaResponse.GetDeltaDiscoveryResponse()
	if err != nil {
		return nil, err
	}
	for _, res := range resp.GetResources() {
		res.Version = r.versions[res.GetName()]
	}
	return resp, nil
}

// nackHarness runs a delta endpoint server against a nackWatcher.
type nackHarness struct {
	t       *testing.T
	watcher *nackWatcher
	stream  *channelDeltaStream
}

func newNACKHarness(t *testing.T) *nackHarness {
	t.Helper()
	w := &nackWatcher{calls: make(chan nackWatchCall, 8)}
	st := startDeltaServer(t.Context(), t, w)
	return &nackHarness{t: t, watcher: w, stream: st}
}

func (h *nackHarness) request(req *discovery.DeltaDiscoveryRequest) {
	h.t.Helper()
	req.Node = &core.Node{Id: "node"}
	req.TypeUrl = rsrc.EndpointType
	h.stream.recv <- req
}

func (h *nackHarness) nextCall() nackWatchCall {
	h.t.Helper()
	select {
	case c := <-h.watcher.calls:
		return c
	case <-time.After(5 * time.Second):
		h.t.Fatal("no watch created")
		return nackWatchCall{}
	}
}

func (h *nackHarness) nextResponse() *discovery.DeltaDiscoveryResponse {
	h.t.Helper()
	select {
	case r := <-h.stream.sent:
		return r
	case <-time.After(5 * time.Second):
		h.t.Fatal("no response from the server")
		return nil
	}
}

// send sends a response through the watch and returns what the server wrote. The fake
// cache returns the versions in returned. Every resource has a TTL, except the ones in
// noTTL. The response has no bodies if heartbeat is true.
func (h *nackHarness) send(c nackWatchCall, returned map[string]string, heartbeat bool, noTTL ...string) *discovery.DeltaDiscoveryResponse {
	h.t.Helper()
	ttl := time.Minute
	res := make([]types.ResourceWithTTL, 0, len(returned))
	for name := range returned {
		r := types.ResourceWithTTL{Resource: resource.MakeEndpoint(name, 1234), TTL: &ttl}
		if slices.Contains(noTTL, name) {
			r.TTL = nil
		}
		res = append(res, r)
	}
	resp := cache.NewTestRawDeltaResponse(c.req, "", res, nil, returned)
	resp.Heartbeat = heartbeat
	c.out <- versionedResponse{resp, returned}
	return h.nextResponse()
}

// update sends an update through the watch.
func (h *nackHarness) update(c nackWatchCall, returned map[string]string, noTTL ...string) *discovery.DeltaDiscoveryResponse {
	h.t.Helper()
	return h.send(c, returned, false, noTTL...)
}

// heartbeat sends a heartbeat through the watch.
func (h *nackHarness) heartbeat(c nackWatchCall, returned map[string]string) *discovery.DeltaDiscoveryResponse {
	h.t.Helper()
	return h.send(c, returned, true)
}

// remove sends a response through the watch that removes the names.
func (h *nackHarness) remove(c nackWatchCall, returned map[string]string, names ...string) *discovery.DeltaDiscoveryResponse {
	h.t.Helper()
	c.out <- versionedResponse{cache.NewTestRawDeltaResponse(c.req, "", nil, names, returned), returned}
	return h.nextResponse()
}

func (h *nackHarness) ack(resp *discovery.DeltaDiscoveryResponse) {
	h.t.Helper()
	h.request(&discovery.DeltaDiscoveryRequest{ResponseNonce: resp.GetNonce()})
}

func (h *nackHarness) nack(resp *discovery.DeltaDiscoveryResponse, unsubscribe ...string) {
	h.t.Helper()
	h.request(&discovery.DeltaDiscoveryRequest{
		ResponseNonce:            resp.GetNonce(),
		ErrorDetail:              &status.Status{Message: "rejected"},
		ResourceNamesUnsubscribe: unsubscribe,
	})
}

// start opens the stream, subscribes to the names, and returns the first watch.
func (h *nackHarness) start(names ...string) nackWatchCall {
	h.t.Helper()
	h.request(&discovery.DeltaDiscoveryRequest{ResourceNamesSubscribe: names})
	return h.nextCall()
}

// settle sends an update that the client accepts. It returns the next watch.
func (h *nackHarness) settle(c nackWatchCall, returned map[string]string) nackWatchCall {
	h.t.Helper()
	h.ack(h.update(c, returned))
	return h.nextCall()
}

func heldOf(t *testing.T, sub cache.Subscription) map[string]string {
	t.Helper()
	r, ok := sub.(cache.HeldVersionsSubscription)
	require.True(t, ok, "the subscription does not expose held versions")
	return r.HeldVersions()
}

func TestDeltaNACKOfUpdateKeepsConfirmedVersions(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a", "b", "c", "d"), map[string]string{"a": "v1", "b": "v1"})

	// The client has a@v1 and b@v1. The update has a new version of a, the new resource c,
	// and the resource d without a TTL.
	resp := h.update(c, map[string]string{"a": "v2", "b": "v1", "c": "v2", "d": "v2"}, "d")
	h.nack(resp)

	// The held versions list only the names where the client holds another version than
	// the returned version. b is the same version in both. c is new, so the client has no
	// version of it, and the server resets it to send it again.
	next := h.nextCall()
	assert.Equal(t, map[string]string{"a": "v1"}, heldOf(t, next.sub))
	assert.Equal(t, map[string]string{"a": "v2", "b": "v1", "c": "", "d": "v2"}, next.sub.ReturnedResources())
}

func TestDeltaNACKOfUpdateKeepsOlderHeldVersion(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a"), map[string]string{"a": "v1"})

	h.nack(h.update(c, map[string]string{"a": "v2"}))
	c = h.nextCall()
	require.Equal(t, map[string]string{"a": "v1"}, heldOf(t, c.sub))

	// The client still holds v1, so a NACK of v3 does not record v2.
	h.nack(h.update(c, map[string]string{"a": "v3"}))
	next := h.nextCall()
	assert.Equal(t, map[string]string{"a": "v1"}, heldOf(t, next.sub))
}

func TestDeltaNACKOfHeartbeatResetsVersions(t *testing.T) {
	h := newNACKHarness(t)
	returned := map[string]string{"a": "v1", "b": "v1"}
	c := h.settle(h.start("a", "b"), returned)

	hb := h.heartbeat(c, returned)
	require.NotEmpty(t, hb.GetResources())
	assert.Nil(t, hb.GetResources()[0].GetResource())
	h.nack(hb)

	// The cache sends both names again. The client held both before.
	next := h.nextCall()
	assert.Equal(t, map[string]string{"a": "v1", "b": "v1"}, heldOf(t, next.sub))
	assert.Equal(t, map[string]string{"a": "", "b": ""}, next.sub.ReturnedResources())
	// The earlier copy of the subscription keeps its returned versions.
	assert.Equal(t, map[string]string{"a": "v1", "b": "v1"}, c.sub.ReturnedResources())
}

func TestDeltaNACKOfHeartbeatKeepsHeldNames(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a", "b"), map[string]string{"a": "v1", "b": "v1"})

	// The client rejects a@v2 and holds a@v1. Then it rejects a heartbeat of a and b.
	h.nack(h.update(c, map[string]string{"a": "v2", "b": "v1"}, "b"))
	c = h.nextCall()
	// The real cache keeps the returned versions in a heartbeat, so a stays at v2.
	h.nack(h.heartbeat(c, map[string]string{"a": "v2", "b": "v1"}))

	// The client can hold a@v1, so the held entry of a stays, and the returned version of
	// a stays. The server does not send a@v2 again. The returned version of b becomes "",
	// and the client held b@v1 before.
	next := h.nextCall()
	assert.Equal(t, map[string]string{"a": "v1", "b": "v1"}, heldOf(t, next.sub))
	assert.Equal(t, map[string]string{"a": "v2", "b": ""}, next.sub.ReturnedResources())
}

func TestDeltaACKChangesNothing(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a", "b"), map[string]string{"a": "v1", "b": "v1"})

	returned := map[string]string{"a": "v2", "b": "v1"}
	h.ack(h.update(c, returned))

	next := h.nextCall()
	assert.Empty(t, heldOf(t, next.sub))
	assert.Equal(t, returned, next.sub.ReturnedResources())
}

func TestDeltaUnansweredUpdateStopsHeartbeatsOfItsNames(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a", "b"), map[string]string{"a": "v1", "b": "v1"})

	// A heartbeat of a before the client answers can carry a version that the client does
	// not hold. The held version "" stops it.
	resp := h.update(c, map[string]string{"a": "v2", "b": "v1"})
	h.request(&discovery.DeltaDiscoveryRequest{ResourceNamesSubscribe: []string{"x"}})
	assert.Equal(t, map[string]string{"a": "", "b": ""}, heldOf(t, h.nextCall().sub))

	// The client accepts the update, and the held entries go.
	h.ack(resp)
	assert.Empty(t, heldOf(t, h.nextCall().sub))
}

func TestDeltaUnansweredResponseCountsAsAccepted(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a"), map[string]string{"a": "v1"})

	// Envoy answers each response in order. If the client answers only the last one, it
	// accepted the earlier ones.
	h.update(c, map[string]string{"a": "v2"})
	third := h.update(c, map[string]string{"a": "v3"})
	h.nack(third)

	assert.Equal(t, map[string]string{"a": "v2"}, heldOf(t, h.nextCall().sub))
}

func TestDeltaLateNACKLeavesNamesToTheLaterUpdate(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a", "b"), map[string]string{"a": "v1"})

	old := h.update(c, map[string]string{"a": "v2"})
	latest := map[string]string{"a": "v3", "b": "v1"}
	newer := h.update(c, latest)
	h.nack(old)

	// The later update sent a again, so heartbeats of a and b wait for its answer.
	next := h.nextCall()
	assert.Equal(t, map[string]string{"a": "", "b": ""}, heldOf(t, next.sub))
	assert.Equal(t, latest, next.sub.ReturnedResources())

	h.ack(newer)
	assert.Empty(t, heldOf(t, h.nextCall().sub))
}

func TestDeltaLateNACKsKeepTheHeldVersionBeforeBoth(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a"), map[string]string{"a": "v1"})

	// The client rejects R2 {a@v2} and R3 {a@v3}. It holds a@v1 all the time.
	second := h.update(c, map[string]string{"a": "v2"})
	third := h.update(c, map[string]string{"a": "v3"})
	h.nack(second)
	h.nextCall()
	h.nack(third)

	assert.Equal(t, map[string]string{"a": "v1"}, heldOf(t, h.nextCall().sub))
}

func TestDeltaLateNACKsKeepTheVersionOfTheLastAcceptedUpdate(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a"), map[string]string{"a": "v1"})

	// R2, R3 and R4 are unanswered. The client rejects R2, accepts R3, and rejects R4.
	second := h.update(c, map[string]string{"a": "v2"})
	third := h.update(c, map[string]string{"a": "v3"})
	fourth := h.update(c, map[string]string{"a": "v4"})
	h.nack(second)
	h.nextCall()
	h.ack(third)
	h.nextCall()
	h.nack(fourth)

	assert.Equal(t, map[string]string{"a": "v3"}, heldOf(t, h.nextCall().sub))
}

func TestDeltaNACKOfUpdateAfterUnsubscribeRecordsNothing(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a", "b"), map[string]string{"a": "v1", "b": "v1"})

	resp := h.update(c, map[string]string{"a": "v2", "b": "v1"})
	h.request(&discovery.DeltaDiscoveryRequest{ResourceNamesUnsubscribe: []string{"a"}})
	h.nextCall()
	h.nack(resp)

	// The client no longer tracks a, so the server records no held version for it.
	assert.Empty(t, heldOf(t, h.nextCall().sub))
}

func TestDeltaUpdateWithoutTTLEndsTheTracking(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a", "b"), map[string]string{"a": "v1"})

	// The update sends a again without a TTL. The client accepts it, so the server does
	// not track a. A later NACK of an update of a records nothing.
	h.ack(h.update(c, map[string]string{"a": "v2", "b": "v1"}, "a"))
	c = h.nextCall()
	assert.Empty(t, heldOf(t, c.sub))
	h.nack(h.update(c, map[string]string{"a": "v3", "b": "v1"}, "a"))
	assert.Empty(t, heldOf(t, h.nextCall().sub))
}

func TestDeltaRejectedUpdateWithoutTTLKeepsTheTracking(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a"), map[string]string{"a": "v1"})

	// The client rejects an update that sends a without a TTL. It holds a@v1 with its TTL.
	h.nack(h.update(c, map[string]string{"a": "v2"}, "a"))

	assert.Equal(t, map[string]string{"a": "v1"}, heldOf(t, h.nextCall().sub))
}

func TestDeltaNACKOfHeartbeatAfterUnsubscribeChangesNothing(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a", "b", "x"), map[string]string{"a": "v1", "b": "v1", "x": "v1"})

	// The client rejects a@v2 and holds a@v1.
	h.nack(h.update(c, map[string]string{"a": "v2", "b": "v1", "x": "v1"}, "b", "x"))
	c = h.nextCall()
	hb := h.heartbeat(c, map[string]string{"a": "v2", "b": "v1", "x": "v1"})

	// The client unsubscribes from x while the heartbeat is in flight. Then it rejects
	// the heartbeat, because x is not a heartbeat for it.
	h.request(&discovery.DeltaDiscoveryRequest{ResourceNamesUnsubscribe: []string{"x"}})
	h.nextCall()
	h.nack(hb)

	next := h.nextCall()
	assert.Equal(t, map[string]string{"a": "v1"}, heldOf(t, next.sub))
	assert.Equal(t, map[string]string{"a": "v2", "b": "v1"}, next.sub.ReturnedResources())
}

func TestDeltaRepeatedNACKRecordsOnce(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a"), map[string]string{"a": "v1"})

	resp := h.update(c, map[string]string{"a": "v2"})
	h.nack(resp)
	require.Equal(t, map[string]string{"a": "v1"}, heldOf(t, h.nextCall().sub))

	// The client unsubscribes from a and subscribes again. This deletes the held entry.
	h.request(&discovery.DeltaDiscoveryRequest{ResourceNamesUnsubscribe: []string{"a"}})
	require.Empty(t, heldOf(t, h.nextCall().sub))
	h.request(&discovery.DeltaDiscoveryRequest{ResourceNamesSubscribe: []string{"a"}})
	h.nextCall()

	// The same nonce again does nothing, so the entry stays deleted.
	h.nack(resp)
	assert.Empty(t, heldOf(t, h.nextCall().sub))
}

func TestDeltaNACKWithSubscriptionChange(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a", "b"), map[string]string{"a": "v1", "b": "v1"})

	resp := h.update(c, map[string]string{"a": "v2", "b": "v2"})
	h.nack(resp, "b")

	// The NACK keeps a and b, and then the unsubscribe deletes the entry of b.
	next := h.nextCall()
	assert.Equal(t, map[string]string{"a": "v1"}, heldOf(t, next.sub))
	assert.Equal(t, map[string]struct{}{"a": {}}, next.sub.SubscribedResources())
}

func TestDeltaUpdateClearsHeldVersions(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a"), map[string]string{"a": "v1"})
	h.nack(h.update(c, map[string]string{"a": "v2"}))

	// The server sends the resource again. The client accepts it.
	c = h.nextCall()
	require.NotEmpty(t, heldOf(t, c.sub))
	h.ack(h.update(c, map[string]string{"a": "v3"}))

	next := h.nextCall()
	assert.Empty(t, heldOf(t, next.sub))
}

func TestDeltaHeartbeatKeepsHeldVersions(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a"), map[string]string{"a": "v1"})
	h.nack(h.update(c, map[string]string{"a": "v2"}))

	// A heartbeat does not change the version that the client holds. The real cache keeps
	// the returned versions in a heartbeat, so a stays at v2.
	c = h.nextCall()
	require.NotEmpty(t, heldOf(t, c.sub))
	h.ack(h.heartbeat(c, map[string]string{"a": "v2"}))

	next := h.nextCall()
	assert.Equal(t, map[string]string{"a": "v1"}, heldOf(t, next.sub))
}

func TestDeltaRemovalClearsHeldVersions(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("*"), map[string]string{"a": "v1"})
	h.nack(h.update(c, map[string]string{"a": "v2"}))

	// The server removes a. The client holds no version of it, so the held entry goes.
	c = h.nextCall()
	require.Equal(t, map[string]string{"a": "v1"}, heldOf(t, c.sub))
	h.ack(h.remove(c, map[string]string{}, "a"))

	next := h.nextCall()
	assert.Empty(t, heldOf(t, next.sub))
}

// sendNames sends one response with the named resources through the watch. The versions
// of the resources are in returned.
func (h *nackHarness) sendNames(c nackWatchCall, returned map[string]string, names ...string) *discovery.DeltaDiscoveryResponse {
	h.t.Helper()
	ttl := time.Minute
	res := make([]types.ResourceWithTTL, 0, len(names))
	for _, name := range names {
		res = append(res, types.ResourceWithTTL{Resource: resource.MakeEndpoint(name, 1234), TTL: &ttl})
	}
	c.out <- versionedResponse{cache.NewTestRawDeltaResponse(c.req, "", res, nil, returned), returned}
	return h.nextResponse()
}

func responseNames(resp *discovery.DeltaDiscoveryResponse) []string {
	names := make([]string, 0, len(resp.GetResources()))
	for _, r := range resp.GetResources() {
		names = append(names, r.GetName())
	}
	return names
}

// heartbeatParts sends a heartbeat for the names of returned through the watch, and returns
// the n responses that the server writes for it. The server splits a heartbeat that has
// probe names.
func (h *nackHarness) heartbeatParts(c nackWatchCall, returned map[string]string, n int) []*discovery.DeltaDiscoveryResponse {
	h.t.Helper()
	ttl := time.Minute
	res := make([]types.ResourceWithTTL, 0, len(returned))
	for name := range returned {
		res = append(res, types.ResourceWithTTL{Resource: resource.MakeEndpoint(name, 1234), TTL: &ttl})
	}
	resp := cache.NewTestRawDeltaResponse(c.req, "", res, nil, returned)
	resp.Heartbeat = true
	c.out <- versionedResponse{resp, returned}
	parts := make([]*discovery.DeltaDiscoveryResponse, 0, n)
	for range n {
		parts = append(parts, h.nextResponse())
	}
	return parts
}

func TestDeltaRejectedResendOfConfirmedVersionIsProbedThenStopped(t *testing.T) {
	h := newNACKHarness(t)
	all := map[string]string{"a": "v1", "b": "v1"}
	c := h.settle(h.start("a", "b"), all)

	// The client rejects a heartbeat. The server resets a and b, and the cache sends them
	// again. The client rejects the resend, because a expired and its content is bad.
	h.nack(h.heartbeat(c, all))
	c = h.nextCall()
	assert.Equal(t, map[string]string{"a": "", "b": ""}, c.sub.ReturnedResources())
	h.nack(h.sendNames(c, all, "a", "b"))
	c = h.nextCall()
	assert.Empty(t, heldOf(t, c.sub), "the returned version is the confirmed version")

	// The next heartbeat is rejected too. The names go to the probe set, and the next
	// heartbeat tests them one by one. The client rejects a and accepts b.
	h.nack(h.heartbeat(c, all))
	c = h.nextCall()
	parts := h.heartbeatParts(c, all, 2)
	assert.Equal(t, []string{"a"}, responseNames(parts[0]))
	assert.Equal(t, []string{"b"}, responseNames(parts[1]))
	h.nack(parts[0])
	h.ack(parts[1])

	// The resend of a shared a rejected resend with b, so the server cannot tell if the
	// content of a is bad. It sends a again, alone. The client rejects it, so only a stops.
	h.nextCall()
	c = h.nextCall()
	assert.Equal(t, map[string]string{"a": "", "b": "v1"}, c.sub.ReturnedResources())
	h.nack(h.sendNames(c, all, "a"))
	assert.Equal(t, map[string]string{"a": ""}, heldOf(t, h.nextCall().sub), "only a stops")
}

func TestDeltaHeartbeatNACKSplitsHeartbeatsOfHeldNames(t *testing.T) {
	h := newNACKHarness(t)
	v1 := map[string]string{"a": "v1", "b": "v1", "c": "v1", "d": "v1"}
	c := h.settle(h.start("a", "b", "c", "d"), v1)

	// The client rejects a@v2 and b@v2, and holds a@v1 and b@v1.
	v2 := map[string]string{"a": "v2", "b": "v2", "c": "v1", "d": "v1"}
	h.nack(h.update(c, v2, "c", "d"))
	c = h.nextCall()
	require.Equal(t, map[string]string{"a": "v1", "b": "v1"}, heldOf(t, c.sub))

	// The client rejects a heartbeat. The server does not stop a and b, because the
	// client can hold them. It resets c and d, and sends them again.
	h.nack(h.heartbeat(c, v2))
	c = h.nextCall()
	assert.Equal(t, map[string]string{"a": "v1", "b": "v1", "c": "v1", "d": "v1"}, heldOf(t, c.sub))
	assert.Equal(t, map[string]string{"a": "v2", "b": "v2", "c": "", "d": ""}, c.sub.ReturnedResources())
	h.ack(h.sendNames(c, v2, "c", "d"))
	c = h.nextCall()

	// The next heartbeat is in three parts: the names that are not probed, and one part
	// for each probed name. The client rejects the part of a.
	parts := h.heartbeatParts(c, v2, 3)
	assert.Equal(t, []string{"c", "d"}, responseNames(parts[0]))
	assert.Equal(t, []string{"a"}, responseNames(parts[1]))
	assert.Equal(t, []string{"b"}, responseNames(parts[2]))
	h.ack(parts[0])
	h.nack(parts[1])
	h.ack(parts[2])

	// The server sends a again, alone. The client rejects it, so only a stops. The client
	// holds b.
	h.nextCall()
	h.nextCall()
	c = h.nextCall()
	h.nack(h.sendNames(c, v2, "a"))
	next := h.nextCall()
	assert.Equal(t, map[string]string{"a": "", "b": "v1"}, heldOf(t, next.sub))
}

func TestDeltaHeartbeatSplitGoesDeeperAfterEachNACK(t *testing.T) {
	h := newNACKHarness(t)
	v1 := map[string]string{"a": "v1", "b": "v1", "c": "v1", "d": "v1", "e": "v1"}
	c := h.settle(h.start("a", "b", "c", "d", "e"), v1)

	// The client rejects an update of all names, and holds v1 for all of them.
	v2 := map[string]string{"a": "v2", "b": "v2", "c": "v2", "d": "v2", "e": "v2"}
	h.nack(h.update(c, v2))
	c = h.nextCall()

	// The client rejects a heartbeat of all names. The server probes all of them.
	h.nack(h.heartbeat(c, v2))
	c = h.nextCall()

	// The next heartbeat is in two parts. The client rejects both of them.
	parts := h.heartbeatParts(c, v2, 2)
	assert.Equal(t, []string{"a", "b"}, responseNames(parts[0]))
	assert.Equal(t, []string{"c", "d", "e"}, responseNames(parts[1]))
	h.nack(parts[0])
	h.nack(parts[1])
	h.nextCall()
	c = h.nextCall()

	// Each part splits again, so the split goes deeper after each rejection.
	parts = h.heartbeatParts(c, v2, 4)
	assert.Equal(t, []string{"a"}, responseNames(parts[0]))
	assert.Equal(t, []string{"b"}, responseNames(parts[1]))
	assert.Equal(t, []string{"c"}, responseNames(parts[2]))
	assert.Equal(t, []string{"d", "e"}, responseNames(parts[3]))
}

func TestDeltaRejectedResendKeepsTheVersionBeforeTheReset(t *testing.T) {
	h := newNACKHarness(t)
	all := map[string]string{"a": "v1", "b": "v1"}
	c := h.settle(h.start("a", "b"), all)

	// The client rejects a heartbeat. The server resets a and b. The cache sends a again
	// alone, with new content, and the client rejects it. It can still hold a@v1.
	h.nack(h.heartbeat(c, all))
	c = h.nextCall()
	h.nack(h.sendNames(c, map[string]string{"a": "v2", "b": ""}, "a"))

	next := h.nextCall()
	assert.Equal(t, map[string]string{"a": "v1", "b": "v1"}, heldOf(t, next.sub))
}

// sendParts sends one response with the named resources through the watch, and returns
// the n responses that the server writes for it.
func (h *nackHarness) sendParts(c nackWatchCall, returned map[string]string, n int, names ...string) []*discovery.DeltaDiscoveryResponse {
	h.t.Helper()
	ttl := time.Minute
	res := make([]types.ResourceWithTTL, 0, len(names))
	for _, name := range names {
		res = append(res, types.ResourceWithTTL{Resource: resource.MakeEndpoint(name, 1234), TTL: &ttl})
	}
	c.out <- versionedResponse{cache.NewTestRawDeltaResponse(c.req, "", res, nil, returned), returned}
	parts := make([]*discovery.DeltaDiscoveryResponse, 0, n)
	for range n {
		parts = append(parts, h.nextResponse())
	}
	return parts
}

func TestDeltaRejectedFirstSendOfSeveralNamesIsIsolated(t *testing.T) {
	h := newNACKHarness(t)
	c := h.start("a", "b", "c", "d")
	all := map[string]string{"a": "v1", "b": "v1", "c": "v1", "d": "v1"}

	// The client rejects the first response of four new names, because of a.
	h.nack(h.update(c, all))
	c = h.nextCall()
	assert.Equal(t, map[string]string{"a": "", "b": "", "c": "", "d": ""}, c.sub.ReturnedResources())

	// The server sends the names again in halves. The client rejects {a, b} and accepts
	// {c, d}.
	parts := h.sendParts(c, all, 2, "a", "b", "c", "d")
	assert.Equal(t, []string{"a", "b"}, responseNames(parts[0]))
	assert.Equal(t, []string{"c", "d"}, responseNames(parts[1]))
	h.nack(parts[0])
	h.ack(parts[1])
	h.nextCall()
	c = h.nextCall()
	assert.Equal(t, map[string]string{"a": "", "b": "", "c": "v1", "d": "v1"}, c.sub.ReturnedResources())

	// The server sends {a, b} in halves again. The client rejects {a} and accepts {b}. The
	// rejection of a response with one resource stops a.
	parts = h.sendParts(c, all, 2, "a", "b")
	assert.Equal(t, []string{"a"}, responseNames(parts[0]))
	assert.Equal(t, []string{"b"}, responseNames(parts[1]))
	h.nack(parts[0])
	h.ack(parts[1])
	h.nextCall()
	next := h.nextCall()
	assert.Equal(t, map[string]string{"a": ""}, heldOf(t, next.sub), "only a stops")
	assert.Equal(t, all, next.sub.ReturnedResources(), "the cache does not send a again")
}
