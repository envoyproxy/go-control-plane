package cache

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

const benchChangedPerUpdate = 10

func benchCluster(i, gen int) *cluster.Cluster {
	return &cluster.Cluster{
		Name:           fmt.Sprintf("cluster-%06d", i),
		ConnectTimeout: durationpb.New(time.Duration(1+gen%5) * time.Second),
		AltStatName:    "gen-" + strconv.Itoa(gen),
	}
}

type benchDeltaClient struct {
	sub   stream.Subscription
	ch    chan DeltaResponse
	nonce string
}

func (c *benchDeltaClient) watch(b *testing.B, cache SnapshotCache) {
	b.Helper()
	_, err := cache.CreateDeltaWatch(&DeltaRequest{Node: &core.Node{Id: "n"}, TypeUrl: resource.ClusterType, ResponseNonce: c.nonce}, &c.sub, c.ch)
	require.NoError(b, err)
}

func (c *benchDeltaClient) recv(b *testing.B, want int) {
	b.Helper()
	select {
	case r := <-c.ch:
		out, err := r.GetDeltaDiscoveryResponse()
		require.NoError(b, err)
		if len(out.GetResources()) != want {
			b.Fatalf("got %d resources, want %d", len(out.GetResources()), want)
		}
		c.sub.SetReturnedResources(r.GetReturnedResources())
		c.nonce = "1"
	case <-time.After(10 * time.Second):
		b.Fatal("no delta response")
	}
}

// benchMode is one way of producing the next snapshot from the current one.
type benchMode struct {
	name string
	opts []SnapshotCacheOption
	// next builds the snapshot that replaces the resources at slots with changed.
	// res holds the current resources and is updated in place by full rebuilds.
	next func(current *Snapshot, res []types.Resource, version string, slots []int, changed []types.Resource) (*Snapshot, error)
}

func benchFullRebuild(_ *Snapshot, res []types.Resource, version string, slots []int, changed []types.Resource) (*Snapshot, error) {
	for j, slot := range slots {
		res[slot] = changed[j]
	}
	return NewSnapshot(version, map[resource.Type][]types.Resource{resource.ClusterType: res})
}

func BenchmarkSnapshotCacheUpdate(b *testing.B) {
	modes := []benchMode{
		{name: "full", next: benchFullRebuild},
		{name: "full-reuse", opts: []SnapshotCacheOption{WithReuseUnchangedResources()}, next: benchFullRebuild},
		{
			name: "with-changes",
			next: func(current *Snapshot, _ []types.Resource, version string, _ []int, changed []types.Resource) (*Snapshot, error) {
				return current.WithChanges(map[resource.Type]ChangeSet{resource.ClusterType: {Version: version, Resources: changed}})
			},
		},
	}
	for _, mode := range modes {
		for _, n := range []int{1000, 10000, 50000} {
			b.Run(fmt.Sprintf("mode=%s/n=%d", mode.name, n), func(b *testing.B) {
				res := make([]types.Resource, n)
				for i := range res {
					res[i] = benchCluster(i, 0)
				}
				c := NewSnapshotCache(false, IDHash{}, nil, mode.opts...)
				current, err := NewSnapshot("0", map[resource.Type][]types.Resource{resource.ClusterType: res})
				require.NoError(b, err)
				require.NoError(b, c.SetSnapshot(context.Background(), "n", current))
				cl := &benchDeltaClient{sub: stream.NewDeltaSubscription(nil, nil, nil, true), ch: make(chan DeltaResponse, 1)}
				cl.watch(b, c)
				cl.recv(b, n)

				b.ReportAllocs()
				b.ResetTimer()
				for it := 1; it <= b.N; it++ {
					cl.watch(b, c)
					slots := make([]int, benchChangedPerUpdate)
					changed := make([]types.Resource, benchChangedPerUpdate)
					for j := range changed {
						slots[j] = (it*benchChangedPerUpdate + j) % n
						changed[j] = benchCluster(slots[j], it)
					}
					next, err := mode.next(current, res, strconv.Itoa(it), slots, changed)
					require.NoError(b, err)
					require.NoError(b, c.SetSnapshot(context.Background(), "n", next))
					cl.recv(b, benchChangedPerUpdate)
					current = next
				}
			})
		}
	}
}
