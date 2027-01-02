package delta_test

import (
	"context"
	"testing"
	"time"

	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	discovery "github.com/envoyproxy/go-control-plane/envoy/service/discovery/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/cache/v3"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/delta/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/v3"
	"google.golang.org/grpc"
)

type memDeltaStream struct {
	grpc.ServerStream
	ctx  context.Context
	recv chan *discovery.DeltaDiscoveryRequest
	sent chan *discovery.DeltaDiscoveryResponse
}

func (m *memDeltaStream) Context() context.Context { return m.ctx }
func (m *memDeltaStream) Send(r *discovery.DeltaDiscoveryResponse) error {
	m.sent <- r
	return nil
}
func (m *memDeltaStream) Recv() (*discovery.DeltaDiscoveryRequest, error) {
	r, ok := <-m.recv
	if !ok {
		return nil, context.Canceled
	}
	return r, nil
}

func makeDeltaSnap(t *testing.T, version string, epNames ...string) *cache.Snapshot {
	t.Helper()
	var eps []types.Resource
	for _, name := range epNames {
		eps = append(eps, &endpoint.ClusterLoadAssignment{ClusterName: name})
	}
	snap, err := cache.NewSnapshot(version, map[resource.Type][]types.Resource{
		resource.ClusterType:  {&cluster.Cluster{Name: "c1"}},
		resource.EndpointType: eps,
	})
	if err != nil {
		t.Fatalf("NewSnapshot(%s): %v", version, err)
	}
	return snap
}

func TestDeltaStaleResponseAfterUnsubscribe(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	node := &core.Node{Id: "node-1"}
	snapCache := cache.NewSnapshotCache(false, cache.IDHash{}, nil)
	if err := snapCache.SetSnapshot(ctx, node.Id, makeDeltaSnap(t, "v1", "ep-1")); err != nil {
		t.Fatalf("SetSnapshot v1: %v", err)
	}

	reqCount := 0
	callbacks := &server.CallbackFuncs{
		StreamDeltaRequestFunc: func(_ context.Context, _ int64, _ *discovery.DeltaDiscoveryRequest) error {
			reqCount++
			if reqCount == 3 {
				// Simulate a concurrent SetSnapshot completing between processAll()
				// and watch.Cancel() while processing the unsubscribe request.
				done := make(chan error, 1)
				go func() {
					done <- snapCache.SetSnapshot(ctx, node.Id, makeDeltaSnap(t, "v2", "ep-1"))
				}()
				if err := <-done; err != nil {
					return err
				}
			}
			return nil
		},
	}

	srv := delta.NewServer(ctx, snapCache, callbacks)
	stream := &memDeltaStream{
		ctx:  ctx,
		recv: make(chan *discovery.DeltaDiscoveryRequest, 8),
		sent: make(chan *discovery.DeltaDiscoveryResponse, 8),
	}

	srvDone := make(chan error, 1)
	go func() {
		srvDone <- srv.DeltaStreamHandler(stream, resource.EndpointType)
	}()

	// 1. Subscribe to ep-1 and receive v1.
	stream.recv <- &discovery.DeltaDiscoveryRequest{
		Node:                   node,
		ResourceNamesSubscribe: []string{"ep-1"},
	}
	resp1 := <-stream.sent
	if len(resp1.Resources) != 1 || resp1.Resources[0].Name != "ep-1" {
		t.Fatalf("expected initial ep-1, got resources=%v", resp1.Resources)
	}

	// 2. ACK v1 so the server holds an open watch for ep-1.
	stream.recv <- &discovery.DeltaDiscoveryRequest{
		Node:          node,
		ResponseNonce: resp1.Nonce,
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if info := snapCache.GetStatusInfo(node.Id); info != nil && info.GetNumDeltaWatches() == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// 3. Unsubscribe from ep-1 and subscribe to ep-2 (not yet in snapshot).
	// The concurrent v2 update to ep-1 lands after processAll() and before watch.Cancel().
	stream.recv <- &discovery.DeltaDiscoveryRequest{
		Node:                     node,
		ResourceNamesSubscribe:   []string{"ep-2"},
		ResourceNamesUnsubscribe: []string{"ep-1"},
	}

	select {
	case stale := <-stream.sent:
		var got []string
		for _, r := range stale.Resources {
			got = append(got, r.Name)
		}
		t.Fatalf("received stale response after unsubscribing from ep-1: resources=%v removed=%v", got, stale.RemovedResources)
	case <-time.After(100 * time.Millisecond):
	}

	// 4. Verify v3 delivers ep-2 cleanly with no spurious removal of ep-1.
	if err := snapCache.SetSnapshot(ctx, node.Id, makeDeltaSnap(t, "v3", "ep-1", "ep-2")); err != nil {
		t.Fatalf("SetSnapshot v3: %v", err)
	}
	resp := <-stream.sent
	if len(resp.Resources) != 1 || resp.Resources[0].Name != "ep-2" || len(resp.RemovedResources) != 0 {
		t.Fatalf("unexpected v3 response: resources=%v removed=%v", resp.Resources, resp.RemovedResources)
	}

	close(stream.recv)
	<-srvDone
}
