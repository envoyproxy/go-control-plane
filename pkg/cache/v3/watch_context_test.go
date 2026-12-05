package cache

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"

	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

// returnsSoon runs f and fails the test if f does not return within one second.
func returnsSoon(t *testing.T, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		require.FailNow(t, "the call blocked after the watch context ended")
	}
}

func clusterSnapshot(t *testing.T) *Snapshot {
	t.Helper()
	snap, err := NewSnapshot("1", map[resource.Type][]types.Resource{
		resource.ClusterType: {&cluster.Cluster{Name: "c"}},
	})
	require.NoError(t, err)
	return snap
}

// The response channels in these tests have no buffer, so a send blocks until the server reads
// it or the watch context ends.

func TestSnapshotCacheSendStopsWhenWatchContextEnds(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	node := &core.Node{Id: "n"}

	t.Run("sotw", func(t *testing.T) {
		c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
		ctx, cancel := context.WithCancel(t.Context())
		req := &Request{Node: node, TypeUrl: resource.ClusterType, ResourceNames: []string{"c"}}
		_, err := c.CreateWatch(ctx, req, stream.NewSotwSubscription(req.GetResourceNames(), true), make(chan Response))
		require.NoError(t, err)
		cancel()
		returnsSoon(t, func() { assert.NoError(t, c.SetSnapshot(t.Context(), "n", clusterSnapshot(t))) })
	})

	t.Run("delta", func(t *testing.T) {
		c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
		ctx, cancel := context.WithCancel(t.Context())
		req := &DeltaRequest{Node: node, TypeUrl: resource.ClusterType, ResourceNamesSubscribe: []string{"c"}}
		_, err := c.CreateDeltaWatch(ctx, req, stream.NewDeltaSubscription(req.GetResourceNamesSubscribe(), nil, nil, true), make(chan DeltaResponse))
		require.NoError(t, err)
		cancel()
		returnsSoon(t, func() { assert.NoError(t, c.SetSnapshot(t.Context(), "n", clusterSnapshot(t))) })
	})
}

func TestLinearCacheSendStopsWhenWatchContextEnds(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())

	t.Run("sotw", func(t *testing.T) {
		c := NewLinearCache(resource.ClusterType)
		ctx, cancel := context.WithCancel(t.Context())
		req := &Request{TypeUrl: resource.ClusterType, ResourceNames: []string{"c"}, VersionInfo: c.getVersion()}
		_, err := c.CreateWatch(ctx, req, stream.NewSotwSubscription(req.GetResourceNames(), true), make(chan Response))
		require.NoError(t, err)
		cancel()
		returnsSoon(t, func() { assert.NoError(t, c.UpdateResource("c", &cluster.Cluster{Name: "c"})) })
	})

	t.Run("delta", func(t *testing.T) {
		c := NewLinearCache(resource.ClusterType)
		ctx, cancel := context.WithCancel(t.Context())
		req := &DeltaRequest{TypeUrl: resource.ClusterType, ResourceNamesSubscribe: []string{"c"}}
		_, err := c.CreateDeltaWatch(ctx, req, stream.NewDeltaSubscription(req.GetResourceNamesSubscribe(), nil, nil, true), make(chan DeltaResponse))
		require.NoError(t, err)
		cancel()
		returnsSoon(t, func() { assert.NoError(t, c.UpdateResource("c", &cluster.Cluster{Name: "c"})) })
	})
}

// TestSnapshotCacheOtherWatchStillAnswered checks that a watch with an ended context does not
// stop the response to another watch.
func TestSnapshotCacheOtherWatchStillAnswered(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))

	ended, cancel := context.WithCancel(t.Context())
	reqA := &DeltaRequest{Node: &core.Node{Id: "a"}, TypeUrl: resource.ClusterType, ResourceNamesSubscribe: []string{"c"}}
	_, err := c.CreateDeltaWatch(ended, reqA, stream.NewDeltaSubscription([]string{"c"}, nil, nil, true), make(chan DeltaResponse))
	require.NoError(t, err)
	cancel()

	live := make(chan DeltaResponse, 1)
	reqB := &DeltaRequest{Node: &core.Node{Id: "b"}, TypeUrl: resource.ClusterType, ResourceNamesSubscribe: []string{"c"}}
	_, err = c.CreateDeltaWatch(t.Context(), reqB, stream.NewDeltaSubscription([]string{"c"}, nil, nil, true), live)
	require.NoError(t, err)

	snap := clusterSnapshot(t)
	returnsSoon(t, func() {
		assert.NoError(t, c.SetSnapshot(t.Context(), "a", snap))
		assert.NoError(t, c.SetSnapshot(t.Context(), "b", snap))
	})
	require.Len(t, live, 1)
}

// TestWatchWithoutContextSends checks a watch that a caller built without a done channel. A
// send on it works as before.
func TestWatchWithoutContextSends(t *testing.T) {
	sotw := make(chan Response, 1)
	ResponseWatch{Response: sotw}.sendResponse(&RawResponse{})
	assert.Len(t, sotw, 1)

	delta := make(chan DeltaResponse, 1)
	DeltaResponseWatch{Response: delta}.sendResponse(&RawDeltaResponse{})
	assert.Len(t, delta, 1)
}

type ctxKey struct{}

// ctxRecorder is a Cache that records the ctxKey value of the context of each watch.
type ctxRecorder struct {
	Cache

	got []any
}

func (r *ctxRecorder) CreateWatch(ctx context.Context, _ *Request, _ Subscription, _ chan Response) (func(), error) {
	r.got = append(r.got, ctx.Value(ctxKey{}))
	return func() {}, nil
}

func (r *ctxRecorder) CreateDeltaWatch(ctx context.Context, _ *DeltaRequest, _ Subscription, _ chan DeltaResponse) (func(), error) {
	r.got = append(r.got, ctx.Value(ctxKey{}))
	return func() {}, nil
}

func TestMuxCachePassesContext(t *testing.T) {
	rec := &ctxRecorder{}
	mux := &MuxCache{
		Classify:      func(*Request) string { return "k" },
		ClassifyDelta: func(*DeltaRequest) string { return "k" },
		Caches:        map[string]Cache{"k": rec},
	}
	ctx := context.WithValue(t.Context(), ctxKey{}, "watch")

	_, err := mux.CreateWatch(ctx, &Request{}, nil, nil)
	require.NoError(t, err)
	_, err = mux.CreateDeltaWatch(ctx, &DeltaRequest{}, nil, nil)
	require.NoError(t, err)

	assert.Equal(t, []any{"watch", "watch"}, rec.got)
}

// TestImmediateResponseHasWatchContext checks that a response that CreateWatch or
// CreateDeltaWatch sends at once has the watch context as its context.
func TestImmediateResponseHasWatchContext(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	require.NoError(t, c.SetSnapshot(t.Context(), "n", clusterSnapshot(t)))
	ctx := context.WithValue(t.Context(), ctxKey{}, "watch")
	node := &core.Node{Id: "n"}

	sotw := make(chan Response, 1)
	req := &Request{Node: node, TypeUrl: resource.ClusterType, ResourceNames: []string{"c"}}
	_, err := c.CreateWatch(ctx, req, stream.NewSotwSubscription(req.GetResourceNames(), true), sotw)
	require.NoError(t, err)
	require.Len(t, sotw, 1)
	assert.Equal(t, "watch", (<-sotw).GetContext().Value(ctxKey{}))

	delta := make(chan DeltaResponse, 1)
	dreq := &DeltaRequest{Node: node, TypeUrl: resource.ClusterType, ResourceNamesSubscribe: []string{"c"}}
	_, err = c.CreateDeltaWatch(ctx, dreq, stream.NewDeltaSubscription(dreq.GetResourceNamesSubscribe(), nil, nil, true), delta)
	require.NoError(t, err)
	require.Len(t, delta, 1)
	assert.Equal(t, "watch", (<-delta).GetContext().Value(ctxKey{}))
}

// TestCreateWatchWithEndedContextReturnsNoError creates watches with a context that is already
// done, for a node that has a snapshot. The cache either sends the response or drops it, but
// it never returns an error. The test repeats the call, because a select picks a ready case at
// random.
func TestCreateWatchWithEndedContextReturnsNoError(t *testing.T) {
	c := NewSnapshotCache(false, IDHash{}, log.NewTestLogger(t))
	require.NoError(t, c.SetSnapshot(t.Context(), "n", clusterSnapshot(t)))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	node := &core.Node{Id: "n"}

	for range 300 {
		req := &Request{Node: node, TypeUrl: resource.ClusterType, ResourceNames: []string{"c"}}
		_, err := c.CreateWatch(ctx, req, stream.NewSotwSubscription(req.GetResourceNames(), true), make(chan Response, 1))
		require.NoError(t, err)

		dreq := &DeltaRequest{Node: node, TypeUrl: resource.ClusterType, ResourceNamesSubscribe: []string{"c"}}
		_, err = c.CreateDeltaWatch(ctx, dreq, stream.NewDeltaSubscription(dreq.GetResourceNamesSubscribe(), nil, nil, true), make(chan DeltaResponse, 1))
		require.NoError(t, err)
	}
}
