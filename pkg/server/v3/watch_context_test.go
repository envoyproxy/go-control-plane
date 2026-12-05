package server_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	rsrc "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/config"
	"github.com/envoyproxy/go-control-plane/pkg/server/sotw/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/v3"
)

// watchContextRecorder is a cache.Cache that records the Done channel of the context of each
// watch, and whether the context was done when the server called the cancel function of the
// watch.
type watchContextRecorder struct {
	cache.Cache

	mu             sync.Mutex
	dones          []<-chan struct{}
	doneAtCancel   []bool
	cancelObserved int
}

func isClosed(done <-chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func (r *watchContextRecorder) record(ctx context.Context) func() {
	done := ctx.Done()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.dones = append(r.dones, done)
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.cancelObserved++
		r.doneAtCancel = append(r.doneAtCancel, isClosed(done))
	}
}

func (r *watchContextRecorder) CreateWatch(ctx context.Context, _ *discovery.DiscoveryRequest, _ cache.Subscription, _ chan cache.Response) (func(), error) {
	return r.record(ctx), nil
}

func (r *watchContextRecorder) CreateDeltaWatch(ctx context.Context, _ *discovery.DeltaDiscoveryRequest, _ cache.Subscription, _ chan cache.DeltaResponse) (func(), error) {
	return r.record(ctx), nil
}

// requireEndedWithStream checks that the server created at least one watch, that each watch context
// is done, and that each one was done before the server canceled its watch.
func (r *watchContextRecorder) requireEndedWithStream(t *testing.T) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	require.NotEmpty(t, r.dones)
	for i, done := range r.dones {
		require.True(t, isClosed(done), "context of watch %d is not done", i)
	}
	require.NotZero(t, r.cancelObserved)
	for i, done := range r.doneAtCancel {
		assert.True(t, done, "context of watch %d was not done when the server canceled the watch", i)
	}
}

func TestDeltaWatchContextEndsWithStream(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	rec := &watchContextRecorder{}
	str := makeMockDeltaStream(t)
	defer str.cancel()
	str.recv <- &discovery.DeltaDiscoveryRequest{Node: node, TypeUrl: rsrc.ClusterType}
	close(str.recv)

	s := server.NewServer(t.Context(), rec, server.CallbackFuncs{})
	require.NoError(t, s.DeltaAggregatedResources(str))

	rec.requireEndedWithStream(t)
	// The server cancels the watch context itself. The stream context is not done.
	require.NoError(t, str.ctx.Err())
}

// TestDeltaWatchContextEndsOnCallbackError makes the stream handler return with a callback
// error before the stream ends.
func TestDeltaWatchContextEndsOnCallbackError(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	rec := &watchContextRecorder{}
	str := makeMockDeltaStream(t)
	defer str.cancel()
	str.recv <- &discovery.DeltaDiscoveryRequest{Node: node, TypeUrl: rsrc.ClusterType}
	str.recv <- &discovery.DeltaDiscoveryRequest{Node: node, TypeUrl: rsrc.EndpointType}
	close(str.recv)

	errCallback := errors.New("callback failed")
	requests := 0
	callbacks := server.CallbackFuncs{
		StreamDeltaRequestFunc: func(context.Context, int64, *discovery.DeltaDiscoveryRequest) error {
			requests++
			if requests == 2 {
				return errCallback
			}
			return nil
		},
	}
	s := server.NewServer(t.Context(), rec, callbacks)
	require.ErrorIs(t, s.DeltaAggregatedResources(str), errCallback)

	rec.requireEndedWithStream(t)
	require.NoError(t, str.ctx.Err())
}

func TestSotwWatchContextEndsWithStream(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	for _, tc := range []struct {
		name string
		opts []config.XDSOption
		run  func(server.Server, *mockStream) error
	}{
		{name: "xds", run: func(s server.Server, str *mockStream) error { return s.StreamClusters(str) }},
		{name: "ads", run: func(s server.Server, str *mockStream) error { return s.StreamAggregatedResources(str) }},
		{
			name: "ordered ads",
			opts: []config.XDSOption{sotw.WithOrderedADS()},
			run:  func(s server.Server, str *mockStream) error { return s.StreamAggregatedResources(str) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &watchContextRecorder{}
			str := makeMockStream(t)
			str.recv <- &discovery.DiscoveryRequest{Node: node, TypeUrl: rsrc.ClusterType}
			close(str.recv)

			opts := append([]config.XDSOption{sotw.WithLogger(log.NewTestLogger(t))}, tc.opts...)
			s := server.NewServer(t.Context(), rec, server.CallbackFuncs{}, opts...)
			require.NoError(t, tc.run(s, str))

			rec.requireEndedWithStream(t)
			require.NoError(t, str.ctx.Err())
		})
	}
}
