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
	c.out <- resp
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
	c.out <- cache.NewTestRawDeltaResponse(c.req, "", nil, names, returned)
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

func TestDeltaNACKOfUpdateRecordsHeldVersions(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a", "b", "c", "d"), map[string]string{"a": "v1", "b": "v1"})

	// The client has a@v1 and b@v1. The update has a new version of a, the new resource c,
	// and the resource d without a TTL.
	resp := h.update(c, map[string]string{"a": "v2", "b": "v1", "c": "v2", "d": "v2"}, "d")
	h.nack(resp)

	next := h.nextCall()
	assert.Equal(t, map[string]string{"a": "v1", "b": "v1", "c": ""}, heldOf(t, next.sub))
	assert.Equal(t, map[string]string{"a": "v2", "b": "v1", "c": "v2", "d": "v2"}, next.sub.ReturnedResources())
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

	next := h.nextCall()
	assert.Empty(t, heldOf(t, next.sub))
	assert.Equal(t, map[string]string{"a": "", "b": ""}, next.sub.ReturnedResources())
	// The earlier copy of the subscription keeps its returned versions.
	assert.Equal(t, map[string]string{"a": "v1", "b": "v1"}, c.sub.ReturnedResources())
}

func TestDeltaNACKOfHeartbeatStopsHeldNames(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a", "b"), map[string]string{"a": "v1", "b": "v1"})

	// The client rejects a@v2 and holds a@v1. Then it rejects a heartbeat of a and b.
	h.nack(h.update(c, map[string]string{"a": "v2", "b": "v1"}, "b"))
	c = h.nextCall()
	// The real cache keeps the returned versions in a heartbeat, so a stays at v2.
	h.nack(h.heartbeat(c, map[string]string{"a": "v2", "b": "v1"}))

	// The update tracks only a, because b has no TTL there. The held entry of a
	// becomes "", and the returned version of a stays. The server does not send a@v2
	// again. The returned version of b becomes "".
	next := h.nextCall()
	assert.Equal(t, map[string]string{"a": ""}, heldOf(t, next.sub))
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

func TestDeltaLateNACKSkipsNamesSentAgain(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a", "b"), map[string]string{"a": "v1"})

	old := h.update(c, map[string]string{"a": "v2"})
	latest := map[string]string{"a": "v3", "b": "v1"}
	h.update(c, latest)
	h.nack(old)

	// A later response sent a again, so the NACK of the old response records nothing for a.
	next := h.nextCall()
	assert.Empty(t, heldOf(t, next.sub))
	assert.Equal(t, latest, next.sub.ReturnedResources())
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

func TestDeltaLateNACKsPatchOneUpdateAtATime(t *testing.T) {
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
	assert.Equal(t, map[string]string{"b": "v1"}, heldOf(t, h.nextCall().sub))
}

func TestDeltaLateNACKRecordsNamesNotSentAgain(t *testing.T) {
	h := newNACKHarness(t)
	c := h.settle(h.start("a", "b"), map[string]string{"a": "v1"})

	old := h.update(c, map[string]string{"a": "v2"})
	latest := map[string]string{"a": "v2", "b": "v1"}
	h.update(c, latest, "a")
	h.nack(old)

	// The later response has no TTL for a, so it does not track a. The NACK records a.
	next := h.nextCall()
	assert.Equal(t, map[string]string{"a": "v1"}, heldOf(t, next.sub))
	assert.Equal(t, latest, next.sub.ReturnedResources())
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

	// The server records a and b, and then the unsubscribe deletes the entry of b.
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

	// A heartbeat does not change the version that the client holds.
	c = h.nextCall()
	require.NotEmpty(t, heldOf(t, c.sub))
	h.ack(h.heartbeat(c, map[string]string{"a": "v1"}))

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
