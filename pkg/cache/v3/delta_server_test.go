package cache_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	rsrc "github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/delta/v3"
)

// streamTimeout bounds each wait for the server in these tests.
const streamTimeout = 10 * time.Second

// deltaTestStream is a delta stream for a test. The test writes requests to recv and reads
// responses from sent.
type deltaTestStream struct {
	grpc.ServerStream
	ctx  context.Context
	recv chan *discovery.DeltaDiscoveryRequest
	sent chan *discovery.DeltaDiscoveryResponse
}

func (s *deltaTestStream) Context() context.Context { return s.ctx }

func (s *deltaTestStream) Send(resp *discovery.DeltaDiscoveryResponse) error {
	select {
	case s.sent <- resp:
		return nil
	case <-s.ctx.Done():
		return s.ctx.Err()
	}
}

func (s *deltaTestStream) Recv() (*discovery.DeltaDiscoveryRequest, error) {
	select {
	case req := <-s.recv:
		return req, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

// next returns the next response of the stream.
func (s *deltaTestStream) next(t *testing.T) *discovery.DeltaDiscoveryResponse {
	t.Helper()
	select {
	case resp := <-s.sent:
		return resp
	case <-time.After(streamTimeout):
		require.FailNow(t, "no response from the server")
		return nil
	}
}

// versionedCluster returns a cluster whose version changes with gen.
func versionedCluster(name string, gen int) types.Resource {
	return &cluster.Cluster{Name: name, AltStatName: strconv.Itoa(gen)}
}

// TestDeltaServerSendsOnlyChangedResources runs a delta stream through the server while the
// snapshot changes one cluster at a time with WithChanges. After the first response, each
// response must send only the changed cluster.
func TestDeltaServerSendsOnlyChangedResources(t *testing.T) {
	const updates = 10
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	snapshotCache := cache.NewSnapshotCache(false, cache.IDHash{}, log.NewTestLogger(t))
	srv := delta.NewServer(ctx, snapshotCache, nil)

	snap, err := cache.NewSnapshot("1", map[rsrc.Type][]types.Resource{
		rsrc.ClusterType: {versionedCluster("a", 0), versionedCluster("b", 0)},
	})
	require.NoError(t, err)
	require.NoError(t, snapshotCache.SetSnapshot(ctx, "n", snap))

	str := &deltaTestStream{
		ctx:  ctx,
		recv: make(chan *discovery.DeltaDiscoveryRequest, 1),
		sent: make(chan *discovery.DeltaDiscoveryResponse, 1),
	}
	done := make(chan error, 1)
	go func() { done <- srv.DeltaStreamHandler(str, rsrc.ClusterType) }()

	node := &core.Node{Id: "n"}
	str.recv <- &discovery.DeltaDiscoveryRequest{Node: node, TypeUrl: rsrc.ClusterType}
	resp := str.next(t)
	require.Len(t, resp.GetResources(), 2)
	str.recv <- &discovery.DeltaDiscoveryRequest{Node: node, TypeUrl: rsrc.ClusterType, ResponseNonce: resp.GetNonce()}

	for i := 1; i <= updates; i++ {
		// SetSnapshot responds only to an open watch. Wait until the ACK opens one.
		require.Eventually(t, func() bool {
			return snapshotCache.GetStatusInfo("n").GetNumDeltaWatches() == 1
		}, streamTimeout, time.Millisecond)

		next, err := snap.WithChanges(rsrc.ClusterType, strconv.Itoa(i+1), []types.Resource{versionedCluster("a", i)}, nil)
		require.NoError(t, err)
		require.NoError(t, snapshotCache.SetSnapshot(ctx, "n", next))
		snap = next

		resp = str.next(t)
		require.Len(t, resp.GetResources(), 1)
		assert.Equal(t, "a", resp.GetResources()[0].GetName())
		str.recv <- &discovery.DeltaDiscoveryRequest{Node: node, TypeUrl: rsrc.ClusterType, ResponseNonce: resp.GetNonce()}
	}
	require.Eventually(t, func() bool {
		return snapshotCache.GetStatusInfo("n").GetNumDeltaWatches() == 1
	}, streamTimeout, time.Millisecond)

	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(streamTimeout):
		require.FailNow(t, "the stream did not stop")
	}
}
