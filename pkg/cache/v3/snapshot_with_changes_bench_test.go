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

// benchDeltaClient is a wildcard delta client on one node. Like the delta server, it applies
// each response to its subscription and then sends an ACK.
type benchDeltaClient struct {
	node      string
	sub       stream.Subscription
	ch        chan DeltaResponse
	nonce     string
	responses int // The number of responses that the client received.
}

func (c *benchDeltaClient) watch(b *testing.B, cache SnapshotCache) {
	b.Helper()
	// The delta server passes the subscription by value.
	_, err := cache.CreateDeltaWatch(&DeltaRequest{Node: &core.Node{Id: c.node}, TypeUrl: resource.ClusterType, ResponseNonce: c.nonce}, c.sub, c.ch)
	require.NoError(b, err)
}

// recv waits for one response, checks its size, applies it, and sets the nonce for the next ACK.
func (c *benchDeltaClient) recv(b *testing.B, want int) {
	b.Helper()
	select {
	case r := <-c.ch:
		out, err := r.GetDeltaDiscoveryResponse()
		require.NoError(b, err)
		if len(out.GetResources()) != want {
			b.Fatalf("got %d resources, want %d", len(out.GetResources()), want)
		}
		require.True(b, applyDeltaResponse(&c.sub, r), "the response does not describe its changes, so the benchmark would not use ApplyReturnedResources")
		c.responses++
		c.nonce = strconv.Itoa(c.responses)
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
				return current.WithChanges(resource.ClusterType, version, changed, nil)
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
				cl := &benchDeltaClient{node: "n", sub: stream.NewDeltaSubscription(nil, nil, nil, true), ch: make(chan DeltaResponse, 1)}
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

// BenchmarkSnapshotCacheFleetUpdate measures one update of a fleet of delta streams. Each
// stream is a wildcard CDS client on its own node. The nodes share snapshots in groups of
// the same size. In one operation, the benchmark makes a new snapshot for each group. Each
// new snapshot changes benchChangedPerUpdate clusters. The benchmark sets each new snapshot
// on every node of its group. Then every client receives its response, applies it, and
// sends an ACK.
//
// snapshots=1 is one Snapshot that all nodes share. snapshots equal to streams is one
// Snapshot for each node. The case with 143 snapshots of 250 clusters and 7 streams for
// each snapshot has the shape of a production control plane.
func BenchmarkSnapshotCacheFleetUpdate(b *testing.B) {
	type fleet struct{ streams, clusters, snapshots int }
	fleets := []fleet{{streams: 143 * 7, clusters: 250, snapshots: 143}}
	for _, streams := range []int{1000, 10000} {
		for _, clusters := range []int{1000, 10000} {
			fleets = append(fleets, fleet{streams, clusters, 1})
			// One snapshot of 10000 clusters for each of 10000 streams needs more memory
			// than a typical development machine has.
			if streams != 10000 || clusters != 10000 {
				fleets = append(fleets, fleet{streams, clusters, streams})
			}
		}
	}
	for _, f := range fleets {
		b.Run(fmt.Sprintf("streams=%d/clusters=%d/snapshots=%d", f.streams, f.clusters, f.snapshots), func(b *testing.B) {
			benchFleetUpdate(b, f.streams, f.clusters, f.snapshots)
		})
	}
}

// benchFleetUpdate runs one fleet. Stream i uses snapshot i % snapshots. streams must be a
// multiple of snapshots, so that each snapshot has the same number of streams.
func benchFleetUpdate(b *testing.B, streams, n, snapshots int) {
	b.Helper()
	require.Zero(b, streams%snapshots, "streams must be a multiple of snapshots")
	ctx := context.Background()
	res := make([]types.Resource, n)
	for i := range res {
		res[i] = benchCluster(i, 0)
	}

	c := NewSnapshotCache(false, IDHash{}, nil)
	current := make([]*Snapshot, snapshots)
	for g := range current {
		s, err := NewSnapshot("0", map[resource.Type][]types.Resource{resource.ClusterType: res})
		require.NoError(b, err)
		current[g] = s
	}
	clients := make([]*benchDeltaClient, streams)
	for i := range clients {
		clients[i] = &benchDeltaClient{
			node: "node-" + strconv.Itoa(i),
			sub:  stream.NewDeltaSubscription(nil, nil, nil, true),
			ch:   make(chan DeltaResponse, 1),
		}
		require.NoError(b, c.SetSnapshot(ctx, clients[i].node, current[i%snapshots]))
		clients[i].watch(b, c)
		clients[i].recv(b, n)
		clients[i].watch(b, c)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for it := 1; it <= b.N; it++ {
		changed := make([]types.Resource, benchChangedPerUpdate)
		for j := range changed {
			changed[j] = benchCluster((it*benchChangedPerUpdate+j)%n, it)
		}
		version := strconv.Itoa(it)
		for g, s := range current {
			next, err := s.WithChanges(resource.ClusterType, version, changed, nil)
			require.NoError(b, err)
			current[g] = next
		}
		for i, cl := range clients {
			require.NoError(b, c.SetSnapshot(ctx, cl.node, current[i%snapshots]))
		}
		for _, cl := range clients {
			cl.recv(b, benchChangedPerUpdate)
			cl.watch(b, c)
		}
	}
}
