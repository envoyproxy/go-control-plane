package cache

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	cluster "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	core "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	"github.com/envoyproxy/go-control-plane/pkg/cache/types"
	"github.com/envoyproxy/go-control-plane/pkg/log"
	"github.com/envoyproxy/go-control-plane/pkg/resource/v3"
	"github.com/envoyproxy/go-control-plane/pkg/server/stream/v3"
)

// deltaOutcome is what a delta client observed in one response.
type deltaOutcome struct {
	system   string
	updated  map[string]string // Name to version.
	encoded  map[string]string // Name to the encoded resource, in hex.
	removed  []string
	returned map[string]string
}

// deltaTestClient is a delta xDS client for one type on one node. Like a real client, it
// records the versions that it receives.
type deltaTestClient struct {
	node  string
	typ   string
	sub   stream.Subscription
	ch    chan DeltaResponse
	nonce string
	open  bool
}

func newDeltaTestClient(node, typ string, subscribed []string, initial map[string]string) *deltaTestClient {
	return &deltaTestClient{
		node: node,
		typ:  typ,
		sub:  stream.NewDeltaSubscription(subscribed, nil, initial, true),
		ch:   make(chan DeltaResponse, 4),
	}
}

// watch opens a watch if none is open.
func (c *deltaTestClient) watch(t *testing.T, cache SnapshotCache) {
	t.Helper()
	if c.open {
		return
	}
	c.open = true
	_, err := cache.CreateDeltaWatch(&DeltaRequest{Node: &core.Node{Id: c.node}, TypeUrl: c.typ, ResponseNonce: c.nonce}, &c.sub, c.ch)
	require.NoError(t, err)
}

// drain returns the pending response, or nil if no response is pending.
func (c *deltaTestClient) drain(t *testing.T) *deltaOutcome {
	t.Helper()
	select {
	case r := <-c.ch:
		out, err := r.GetDeltaDiscoveryResponse()
		require.NoError(t, err)
		o := &deltaOutcome{
			system:   out.GetSystemVersionInfo(),
			updated:  map[string]string{},
			encoded:  map[string]string{},
			returned: r.GetReturnedResources(),
		}
		for _, res := range out.GetResources() {
			o.updated[res.GetName()] = res.GetVersion()
			o.encoded[res.GetName()] = hex.EncodeToString(res.GetResource().GetValue())
		}
		o.removed = append(o.removed, out.GetRemovedResources()...)
		// Order of removed names is not defined.
		slices.Sort(o.removed)
		c.sub.SetReturnedResources(o.returned)
		c.open = false
		c.nonce = "1"
		return o
	default:
		return nil
	}
}

// TestSetSnapshotWithChangesMatchesRebuiltSnapshots compares two caches. The first cache gets
// chains of snapshots from WithChanges, some chains with snapshots that are not set, and some
// snapshots from NewSnapshot. The second cache gets the same content, always from NewSnapshot.
// Each delta response from the two caches must be identical.
func TestSetSnapshotWithChangesMatchesRebuiltSnapshots(t *testing.T) {
	const (
		node  = "n"
		names = 20
		steps = 60
		seeds = 12
	)
	for _, reuse := range []bool{false, true} {
		t.Run(map[bool]string{false: "default", true: "reuse"}[reuse], func(t *testing.T) {
			for seed := range int64(seeds) {
				var opts []SnapshotCacheOption
				if reuse {
					opts = append(opts, WithReuseUnchangedResources())
				}
				logger := log.NewTestLogger(t)
				derived := NewSnapshotCache(false, IDHash{}, logger, opts...)
				rebuilt := NewSnapshotCache(false, IDHash{}, logger, opts...)

				rng := rand.New(rand.NewSource(seed)) //nolint:gosec // Fixed seeds make the sequences reproducible.
				typeURLs := []string{resource.ClusterType, resource.EndpointType}
				state := map[string]map[string]types.Resource{resource.ClusterType: {}, resource.EndpointType: {}}
				versions := map[string]string{resource.ClusterType: "0", resource.EndpointType: "0"}
				newResource := func(typ, name string, gen int) types.Resource {
					if typ == resource.ClusterType {
						return &cluster.Cluster{Name: name, AltStatName: strconv.Itoa(gen)}
					}
					return &endpoint.ClusterLoadAssignment{
						ClusterName: name,
						Policy:      &endpoint.ClusterLoadAssignment_Policy{WeightedPriorityHealth: gen%2 == 0},
					}
				}
				for i := range names {
					for _, typ := range typeURLs {
						name := fmt.Sprintf("r%02d", i)
						state[typ][name] = newResource(typ, name, 0)
					}
				}
				// scratch builds the current content with NewSnapshot.
				scratch := func() *Snapshot {
					in := map[resource.Type][]types.Resource{}
					for typ, rs := range state {
						for _, r := range rs {
							in[typ] = append(in[typ], r)
						}
					}
					s, err := NewSnapshot("x", in)
					require.NoError(t, err)
					for _, typ := range typeURLs {
						idx := GetResponseType(typ)
						r := s.Resources[idx]
						r.Version = versions[typ]
						s.Resources[idx] = r
					}
					return s
				}
				newClients := func() []*deltaTestClient {
					return []*deltaTestClient{
						newDeltaTestClient(node, resource.ClusterType, nil, nil),
						newDeltaTestClient(node, resource.ClusterType, []string{"r01", "r02", "r05", "zz"}, nil),
						newDeltaTestClient(node, resource.EndpointType, nil, nil),
					}
				}
				clientsA, clientsB := newClients(), newClients()
				compare := func(step int) {
					t.Helper()
					for i := range clientsA {
						require.Equal(t, clientsB[i].drain(t), clientsA[i].drain(t), "seed %d step %d client %d", seed, step, i)
					}
				}
				rewatch := func() {
					for i := range clientsA {
						clientsA[i].watch(t, derived)
						clientsB[i].watch(t, rebuilt)
					}
				}

				cur := scratch()
				require.NoError(t, derived.SetSnapshot(context.Background(), node, cur))
				require.NoError(t, rebuilt.SetSnapshot(context.Background(), node, scratch()))
				rewatch()
				compare(-1)
				fromParentSeveralTypes := 0

				for step := range steps {
					// Some clients do not receive every snapshot, so the cache must respond to older versions.
					if rng.Intn(3) > 0 {
						rewatch()
						compare(step)
					}

					// One or two types change in one call.
					changedTypes := typeURLs
					if rng.Intn(2) == 0 {
						changedTypes = []string{typeURLs[rng.Intn(2)]}
					}
					changes := map[resource.Type]ChangeSet{}
					for _, typ := range changedTypes {
						var update []types.Resource
						var del []string
						seen := map[string]bool{}
						for range rng.Intn(4) {
							name := fmt.Sprintf("r%02d", rng.Intn(names+10))
							if seen[name] {
								continue
							}
							seen[name] = true
							// The same generation gives byte-identical content.
							update = append(update, newResource(typ, name, rng.Intn(3)))
						}
						for range rng.Intn(3) {
							if name := fmt.Sprintf("r%02d", rng.Intn(names+10)); !seen[name] {
								del = append(del, name)
							}
						}
						versions[typ] = strconv.Itoa(step + 1)
						for _, r := range update {
							state[typ][GetResourceName(r)] = r
						}
						for _, name := range del {
							delete(state[typ], name)
						}
						changes[typ] = ChangeSet{Version: versions[typ], Resources: update, Delete: del}
					}

					// Each step sets cur on the node. So the cache builds the VersionMap of a derived
					// snapshot from its parent when the parent has a VersionMap.
					parent := cur
					wantFromParent := false
					switch mode := rng.Intn(10); {
					case mode < 7:
						next, err := cur.WithChanges(changes)
						require.NoError(t, err)
						cur = next
						wantFromParent = parent.VersionMap != nil
					case mode < 8:
						// Set only the second derived snapshot. The first derived snapshot is not set.
						midChanges := map[resource.Type]ChangeSet{}
						versionOnly := map[resource.Type]ChangeSet{}
						for typ, change := range changes {
							change.Version = "mid"
							midChanges[typ] = change
							versionOnly[typ] = ChangeSet{Version: versions[typ]}
						}
						mid, err := cur.WithChanges(midChanges)
						require.NoError(t, err)
						next, err := mid.WithChanges(versionOnly)
						require.NoError(t, err)
						cur = next
					default:
						cur = scratch()
					}
					require.NoError(t, derived.SetSnapshot(context.Background(), node, cur))
					if wantFromParent {
						require.True(t, versionMapFromParent(cur, parent), "seed %d step %d: the VersionMap comes from the parent", seed, step)
						if len(changes) > 1 {
							fromParentSeveralTypes++
						}
					}
					require.NoError(t, rebuilt.SetSnapshot(context.Background(), node, scratch()))
					compare(step)

					// A version map that the cache built must equal a version map hashed from all resources.
					if cur.VersionMap != nil {
						require.True(t, reflect.DeepEqual(freshVersionMap(t, cur), cur.VersionMap), "seed %d step %d", seed, step)
					}
				}
				require.Positive(t, fromParentSeveralTypes, "seed %d: no derived snapshot of several types took the parent path", seed)
			}
		})
	}
}
