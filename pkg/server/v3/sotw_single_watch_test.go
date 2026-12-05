package server_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	rsrc "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/sotw/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/v3"
)

// createdWatch is a watch registered with a recordingWatcher.
type createdWatch struct {
	req *discovery.DiscoveryRequest
	out chan cache.Response
}

// recordingWatcher is a ConfigWatcher that never responds on its own. It hands
// every created watch to the test so the test decides what is sent, and on
// which channel, including channels the server has already abandoned.
type recordingWatcher struct {
	created chan createdWatch

	mu     sync.Mutex
	counts int
}

func newRecordingWatcher() *recordingWatcher {
	return &recordingWatcher{created: make(chan createdWatch, 16)}
}

func (w *recordingWatcher) CreateWatch(req *discovery.DiscoveryRequest, _ cache.Subscription, out chan cache.Response) (func(), error) {
	w.mu.Lock()
	w.counts++
	w.mu.Unlock()
	w.created <- createdWatch{req: req, out: out}
	return func() {}, nil
}

func (w *recordingWatcher) CreateDeltaWatch(*discovery.DeltaDiscoveryRequest, cache.Subscription, chan cache.DeltaResponse) (func(), error) {
	return func() {}, nil
}

func (w *recordingWatcher) Fetch(context.Context, *discovery.DiscoveryRequest) (cache.Response, error) {
	return nil, errors.New("missing")
}

func (w *recordingWatcher) watchCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.counts
}

func (w *recordingWatcher) next(t *testing.T) createdWatch {
	t.Helper()
	select {
	case cw := <-w.created:
		return cw
	case <-time.After(5 * time.Second):
		require.FailNow(t, "timed out waiting for a watch to be created")
		return createdWatch{}
	}
}

// endpointResponse builds a response for req carrying a single endpoint resource.
func endpointResponse(t *testing.T, req *discovery.DiscoveryRequest, version string) cache.Response {
	t.Helper()
	res, err := anypb.New(endpoint)
	require.NoError(t, err)
	return &cache.PassthroughResponse{
		Request: req,
		DiscoveryResponse: &discovery.DiscoveryResponse{
			VersionInfo: version,
			TypeUrl:     rsrc.EndpointType,
			Resources:   []*anypb.Any{res},
		},
		ReturnedResources: map[string]string{clusterName: version},
	}
}

func receiveSent(t *testing.T, str *mockStream) *discovery.DiscoveryResponse {
	t.Helper()
	select {
	case res := <-str.sent:
		return res
	case <-time.After(5 * time.Second):
		require.FailNow(t, "timed out waiting for a response")
		return nil
	}
}

func runStream(s server.Server, str *mockStream, typeURL string) <-chan error {
	done := make(chan error, 1)
	go func() { done <- s.StreamHandler(str, typeURL) }()
	return done
}

func waitStream(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		require.FailNow(t, "timed out waiting for the stream to end")
		return nil
	}
}

func TestSotwSingleWatchRequestResponse(t *testing.T) {
	w := newRecordingWatcher()
	s := server.NewServer(t.Context(), w, server.CallbackFuncs{}, sotw.WithLogger(log.NewTestLogger(t)))
	str := makeMockStream(t)
	done := runStream(s, str, rsrc.EndpointType)

	req := &discovery.DiscoveryRequest{Node: node}
	str.recv <- req
	first := w.next(t)
	first.out <- endpointResponse(t, first.req, "1")
	res := receiveSent(t, str)
	assert.Equal(t, "1", res.GetVersionInfo())

	// A stale nonce is ignored: no new watch is created.
	str.recv <- &discovery.DiscoveryRequest{Node: node, ResponseNonce: "xyz"}
	// An ACK with the matching nonce re-creates the watch.
	str.recv <- &discovery.DiscoveryRequest{Node: node, VersionInfo: "1", ResponseNonce: res.GetNonce()}
	second := w.next(t)
	assert.NotEqual(t, first.out, second.out, "re-request must use a fresh response channel")
	second.out <- endpointResponse(t, second.req, "2")
	assert.Equal(t, "2", receiveSent(t, str).GetVersionInfo())

	close(str.recv)
	require.NoError(t, waitStream(t, done))
	assert.Equal(t, 2, w.watchCount())
}

func TestSotwSingleWatchAbandonedChannelIsNeverSent(t *testing.T) {
	w := newRecordingWatcher()
	s := server.NewServer(t.Context(), w, server.CallbackFuncs{}, sotw.WithLogger(log.NewTestLogger(t)))
	str := makeMockStream(t)
	done := runStream(s, str, rsrc.EndpointType)

	str.recv <- &discovery.DiscoveryRequest{Node: node}
	first := w.next(t)
	first.out <- endpointResponse(t, first.req, "1")
	res := receiveSent(t, str)

	// Re-request: the first channel is abandoned.
	str.recv <- &discovery.DiscoveryRequest{Node: node, VersionInfo: "1", ResponseNonce: res.GetNonce()}
	second := w.next(t)

	// A misbehaving cache answers on the abandoned channel, then on the live one.
	first.out <- endpointResponse(t, first.req, "stale")
	second.out <- endpointResponse(t, second.req, "2")
	assert.Equal(t, "2", receiveSent(t, str).GetVersionInfo())

	close(str.recv)
	require.NoError(t, waitStream(t, done))
	assert.Empty(t, str.sent)
	// The abandoned value still sitting in its buffer proves the server never received from it.
	assert.Len(t, first.out, 1)
}

func TestSotwSingleWatchSwitchesToSecondType(t *testing.T) {
	w := newRecordingWatcher()
	s := server.NewServer(t.Context(), w, server.CallbackFuncs{}, sotw.WithLogger(log.NewTestLogger(t)))
	str := makeMockStream(t)
	done := runStream(s, str, rsrc.EndpointType)

	str.recv <- &discovery.DiscoveryRequest{Node: node}
	eds := w.next(t)
	eds.out <- endpointResponse(t, eds.req, "1")
	edsRes := receiveSent(t, str)
	assert.Equal(t, rsrc.EndpointType, edsRes.GetTypeUrl())

	// A second type URL on the same non-ADS stream moves it off the single-watch path.
	str.recv <- &discovery.DiscoveryRequest{Node: node, TypeUrl: rsrc.ClusterType}
	cds := w.next(t)
	require.Equal(t, rsrc.ClusterType, cds.req.GetTypeUrl())
	clusterRes, err := anypb.New(cluster)
	require.NoError(t, err)
	cds.out <- &cache.PassthroughResponse{
		Request: cds.req,
		DiscoveryResponse: &discovery.DiscoveryResponse{
			VersionInfo: "c1",
			TypeUrl:     rsrc.ClusterType,
			Resources:   []*anypb.Any{clusterRes},
		},
		ReturnedResources: map[string]string{clusterName: "c1"},
	}
	assert.Equal(t, rsrc.ClusterType, receiveSent(t, str).GetTypeUrl())

	// The first type still works: ACK re-creates its watch and responses flow.
	str.recv <- &discovery.DiscoveryRequest{Node: node, VersionInfo: "1", ResponseNonce: edsRes.GetNonce()}
	eds2 := w.next(t)
	require.Equal(t, rsrc.EndpointType, eds2.req.GetTypeUrl())
	eds2.out <- endpointResponse(t, eds2.req, "2")
	res := receiveSent(t, str)
	assert.Equal(t, rsrc.EndpointType, res.GetTypeUrl())
	assert.Equal(t, "2", res.GetVersionInfo())

	close(str.recv)
	require.NoError(t, waitStream(t, done))
}

func TestSotwSingleWatchNilResponseClosesStream(t *testing.T) {
	config := makeMockConfigWatcher()
	s := server.NewServer(t.Context(), config, server.CallbackFuncs{}, sotw.WithLogger(log.NewTestLogger(t)))
	str := makeMockStream(t)
	// Runs after the test body, so the stream has already ended for the reason under test.
	// Closing recv lets the StreamHandler reader goroutine exit.
	t.Cleanup(func() { close(str.recv) })
	str.recv <- &discovery.DiscoveryRequest{Node: node}
	done := runStream(s, str, nilType)

	err := waitStream(t, done)
	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Equal(t, "resource watch 2 -> failed", status.Convert(err).Message())
}

func TestSotwSingleWatchClosedResponseChannelClosesStream(t *testing.T) {
	w := newRecordingWatcher()
	s := server.NewServer(t.Context(), w, server.CallbackFuncs{}, sotw.WithLogger(log.NewTestLogger(t)))
	str := makeMockStream(t)
	// Runs after the test body, so the stream has already ended for the reason under test.
	// Closing recv lets the StreamHandler reader goroutine exit.
	t.Cleanup(func() { close(str.recv) })
	done := runStream(s, str, rsrc.EndpointType)

	str.recv <- &discovery.DiscoveryRequest{Node: node}
	close(w.next(t).out)

	err := waitStream(t, done)
	require.Error(t, err)
	assert.Equal(t, codes.Unavailable, status.Code(err))
	assert.Equal(t, "resource watch 2 -> failed", status.Convert(err).Message())
}

func TestSotwSingleWatchServerContextCancel(t *testing.T) {
	w := newRecordingWatcher()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := server.NewServer(ctx, w, server.CallbackFuncs{}, sotw.WithLogger(log.NewTestLogger(t)))
	str := makeMockStream(t)
	// Runs after the test body, so the stream has already ended for the reason under test.
	// Closing recv lets the StreamHandler reader goroutine exit.
	t.Cleanup(func() { close(str.recv) })
	done := runStream(s, str, rsrc.EndpointType)

	str.recv <- &discovery.DiscoveryRequest{Node: node}
	w.next(t)
	cancel()
	require.NoError(t, waitStream(t, done))
}

func TestSotwSingleWatchSendErrorIsReturnedUnwrapped(t *testing.T) {
	w := newRecordingWatcher()
	s := server.NewServer(t.Context(), w, server.CallbackFuncs{}, sotw.WithLogger(log.NewTestLogger(t)))
	str := makeMockStream(t)
	// Runs after the test body, so the stream has already ended for the reason under test.
	// Closing recv lets the StreamHandler reader goroutine exit.
	t.Cleanup(func() { close(str.recv) })
	str.sendError = true
	done := runStream(s, str, rsrc.EndpointType)

	str.recv <- &discovery.DiscoveryRequest{Node: node}
	cw := w.next(t)
	cw.out <- endpointResponse(t, cw.req, "1")

	err := waitStream(t, done)
	require.EqualError(t, err, "send error")
}
