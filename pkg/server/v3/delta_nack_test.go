package server_test

import (
	"context"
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
	"github.com/envoyproxy/go-control-plane/pkg/server/v3"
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
	ctx, cancel := context.WithCancel(t.Context())
	w := &nackWatcher{calls: make(chan nackWatchCall, 8)}
	st := &channelDeltaStream{
		ctx:  ctx,
		recv: make(chan *discovery.DeltaDiscoveryRequest, 8),
		sent: make(chan *discovery.DeltaDiscoveryResponse, 8),
	}
	s := server.NewServer(ctx, w, server.CallbackFuncs{})
	done := make(chan error, 1)
	go func() { done <- s.DeltaEndpoints(st) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Error("the server did not stop")
		}
	})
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

// respond sends a response through the watch and returns what the server wrote.
func (h *nackHarness) respond(c nackWatchCall, heartbeat bool, versions map[string]string) *discovery.DeltaDiscoveryResponse {
	h.t.Helper()
	res := make([]types.ResourceWithTTL, 0, len(versions))
	for name := range versions {
		res = append(res, types.ResourceWithTTL{Resource: resource.MakeEndpoint(name, 1234)})
	}
	resp := cache.NewTestRawDeltaResponse(c.req, "", res, nil, versions)
	resp.Heartbeat = heartbeat
	c.out <- resp
	return h.nextResponse()
}

func (h *nackHarness) nack(resp *discovery.DeltaDiscoveryResponse, unsubscribe ...string) {
	h.t.Helper()
	h.request(&discovery.DeltaDiscoveryRequest{
		ResponseNonce:            resp.GetNonce(),
		ErrorDetail:              &status.Status{Message: "rejected"},
		ResourceNamesUnsubscribe: unsubscribe,
	})
}

// versionsOf returns the version of each resource in the response, by name.
func versionsOf(resp *discovery.DeltaDiscoveryResponse) map[string]string {
	versions := make(map[string]string, len(resp.GetResources()))
	for _, r := range resp.GetResources() {
		versions[r.GetName()] = r.GetVersion()
	}
	return versions
}

func rejectedOf(t *testing.T, sub cache.Subscription) map[string]string {
	t.Helper()
	r, ok := sub.(interface{ RejectedVersions() map[string]string })
	require.True(t, ok, "the subscription does not expose rejected versions")
	return r.RejectedVersions()
}

func TestDeltaNACKOfUpdateRecordsRejectedVersions(t *testing.T) {
	h := newNACKHarness(t)
	h.request(&discovery.DeltaDiscoveryRequest{ResourceNamesSubscribe: []string{"a", "b"}})
	first := h.nextCall()

	want := map[string]string{"a": "v2", "b": "v1"}
	resp := h.respond(first, false, want)
	h.nack(resp)

	// The fake cache returns the versions in want. The server sends the hashes of the bodies.
	next := h.nextCall()
	assert.Equal(t, versionsOf(resp), rejectedOf(t, next.sub))
	assert.Equal(t, want, next.sub.ReturnedResources())
}

func TestDeltaNACKOfHeartbeatForgetsVersions(t *testing.T) {
	h := newNACKHarness(t)
	h.request(&discovery.DeltaDiscoveryRequest{ResourceNamesSubscribe: []string{"a", "b"}})
	first := h.nextCall()

	// The client knows a@v1 and b@v1. The server sends a heartbeat for both.
	resp := h.respond(first, false, map[string]string{"a": "v1", "b": "v1"})
	h.request(&discovery.DeltaDiscoveryRequest{ResponseNonce: resp.GetNonce()})
	second := h.nextCall()
	hb := h.respond(second, true, map[string]string{"a": "v1", "b": "v1"})
	assert.Nil(t, hb.GetResources()[0].GetResource())
	h.nack(hb)

	next := h.nextCall()
	assert.Empty(t, rejectedOf(t, next.sub))
	assert.NotContains(t, next.sub.ReturnedResources(), "a")
	assert.NotContains(t, next.sub.ReturnedResources(), "b")
}

func TestDeltaACKChangesNothing(t *testing.T) {
	h := newNACKHarness(t)
	h.request(&discovery.DeltaDiscoveryRequest{ResourceNamesSubscribe: []string{"a", "b"}})
	first := h.nextCall()

	want := map[string]string{"a": "v2", "b": "v1"}
	resp := h.respond(first, false, want)
	h.request(&discovery.DeltaDiscoveryRequest{ResponseNonce: resp.GetNonce()})

	next := h.nextCall()
	assert.Empty(t, rejectedOf(t, next.sub))
	assert.Equal(t, want, next.sub.ReturnedResources())
}

func TestDeltaLateNACKIsIgnored(t *testing.T) {
	h := newNACKHarness(t)
	h.request(&discovery.DeltaDiscoveryRequest{ResourceNamesSubscribe: []string{"a", "b"}})
	first := h.nextCall()

	old := h.respond(first, false, map[string]string{"a": "v1"})
	latest := map[string]string{"a": "v2", "b": "v1"}
	h.respond(first, false, latest)
	h.nack(old)

	next := h.nextCall()
	assert.Empty(t, rejectedOf(t, next.sub))
	assert.Equal(t, latest, next.sub.ReturnedResources())
}

func TestDeltaNACKWithSubscriptionChange(t *testing.T) {
	h := newNACKHarness(t)
	h.request(&discovery.DeltaDiscoveryRequest{ResourceNamesSubscribe: []string{"a", "b"}})
	first := h.nextCall()

	want := map[string]string{"a": "v2", "b": "v1"}
	resp := h.respond(first, false, want)
	h.nack(resp, "b")

	next := h.nextCall()
	assert.Equal(t, versionsOf(resp), rejectedOf(t, next.sub))
	assert.Equal(t, map[string]struct{}{"a": {}}, next.sub.SubscribedResources())
}

func TestDeltaResponseClearsRejectedVersions(t *testing.T) {
	h := newNACKHarness(t)
	h.request(&discovery.DeltaDiscoveryRequest{ResourceNamesSubscribe: []string{"a", "b"}})
	first := h.nextCall()

	versions := map[string]string{"a": "v2", "b": "v1"}
	h.nack(h.respond(first, false, versions))

	// The server sends the same resources again. The client accepts them.
	second := h.nextCall()
	require.NotEmpty(t, rejectedOf(t, second.sub))
	resp := h.respond(second, false, versions)
	h.request(&discovery.DeltaDiscoveryRequest{ResponseNonce: resp.GetNonce()})

	third := h.nextCall()
	assert.Empty(t, rejectedOf(t, third.sub))
}
